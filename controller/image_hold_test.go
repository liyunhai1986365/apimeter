package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestImageHoldPermissionsAndConfirmation(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	old, oldRedis, oldType, fetch := model.DB, common.RedisEnabled, common.MainDatabaseType(), service.ConfigurableImageTaskFetcher
	t.Cleanup(func() {
		model.DB, common.RedisEnabled, service.ConfigurableImageTaskFetcher = old, oldRedis, fetch
		common.SetMainDatabaseType(oldType)
		_ = pool.Close()
	})
	model.DB, common.RedisEnabled = db, false
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}, &model.Task{}, &model.Channel{}, &model.SystemTask{}, &model.Token{}))
	router := gin.New()
	// Avoid the unrelated asynchronous generic audit sink after test teardown.
	// The synchronous per-operation audit in the primary database is required.
	router.Use(func(c *gin.Context) { common.SetContextKey(c, constant.ContextKeyAuditLogged, true) })
	const path = "/api/task/image-holds"
	router.GET(path, middleware.AdminAuth(), GetImageHolds)
	router.POST(path+"/:id/recheck", middleware.RootAuth(), RecheckImageHold)
	require.True(t, isAllowedSecurityProofScope(securityProofScopeImageHoldRecheck))
	const valid = `{"confirmed":true,"task_id":"review","reason":"工单 712"}`
	task := model.Task{ID: 1, TaskID: "review", UserId: 32, ChannelId: 35, TokenId: 42, Status: model.TaskStatusSubmitted, Quota: 100, Platform: "1", SubmitTime: common.GetTimestamp() - 8000,
		Properties:  model.Properties{OriginModelName: "image"},
		PrivateData: model.TaskPrivateData{AsyncImage: true, BillingSource: model.BillingSourceWallet, TokenId: 42, Key: "test-private", SubmissionBaseURL: "https://example.invalid", UpstreamTaskID: "provider", BillingContext: &model.TaskBillingContext{OriginModelName: "image"}}}
	require.NoError(t, db.Create(&model.User{Id: 32, Username: "customer", AffCode: "c32"}).Error)
	require.NoError(t, db.Create(&model.Channel{Id: 35, Type: 1, Key: "other"}).Error)
	require.NoError(t, db.Create(&model.Token{Id: 42, UserId: 32, Key: "token"}).Error)
	require.NoError(t, db.Create(&task).Error)
	// Existing 4d0c91366 task, prior to the addition of the reverse link.
	require.NoError(t, model.CreateTaskSubmissionTx(db, &model.TaskSubmissionIssue{RequestID: "rcpt", Status: model.TaskChargeSettled, FundingSource: model.BillingSourceWallet, ImageTaskRowID: 1, PublicTaskID: task.TaskID, UpstreamTaskID: "provider", UserID: 32, ChannelID: 35, TokenID: 42, ReservedQuota: 100, TokenQuota: 100}))
	require.NoError(t, model.RecordImageHoldCheck(t.Context(), &task, common.GetTimestamp(), "HTTP 503"))
	queries := 0
	service.ConfigurableImageTaskFetcher = func(_ context.Context, _ *model.Channel, _ *model.Task, id, key, _ string) ([]byte, int, bool, error) {
		queries++
		require.Equal(t, "provider", id)
		require.Equal(t, "test-private", key)
		return []byte("private upstream error"), 503, true, nil
	}
	for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser, common.RoleRootUser} {
		name := fmt.Sprintf("hold-%d", role)
		user := model.User{Username: name, Role: role, Status: common.UserStatusEnabled, Group: "default", AffCode: name}
		require.NoError(t, db.Create(&user).Error)
		login, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "image-hold-test")
		require.NoError(t, err)
		identity, _, err := service.ParseDashboardAccessToken(login.AccessToken)
		require.NoError(t, err)
		proof := func(scope, method string) string {
			token, _, err := service.IssueSecurityProof(identity, method, []string{scope})
			require.NoError(t, err)
			return token
		}
		call := func(body, token string, want int) string {
			method, url := http.MethodGet, path
			if body != "" {
				method, url = http.MethodPost, path+"/1/recheck"
			}
			req := httptest.NewRequest(method, url, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+login.AccessToken)
			req.Header.Set("X-Security-Proof", token)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, want, rec.Code, rec.Body.String())
			t.Logf("role=%d %s proof=%t status=%d", role, method, token != "", rec.Code)
			require.NotContains(t, rec.Body.String(), "test-private")
			return rec.Body.String()
		}
		if role == common.RoleCommonUser {
			call("", "", 403)
		} else {
			require.Contains(t, call("", "", 200), `"total_quota":100`)
		}
		token := proof(securityProofScopeImageHoldRecheck, "2fa")
		if role != common.RoleRootUser {
			call(valid, token, 403)
			continue
		}
		call(valid, "", 403)
		call(valid, proof(securityProofScopeChannelKeyRead, "2fa"), 403)
		for _, bad := range []string{
			strings.Replace(valid, "true", "false", 1), strings.Replace(valid, "工单 712", "  ", 1),
			strings.Replace(valid, "工单 712", strings.Repeat("a", 257), 1),
			strings.Replace(valid, "工单 712", `a\nb`, 1),
			strings.Replace(valid, "}", `,"status":"failed"}`, 1),
			strings.Replace(valid, "}", `,"quota":0}`, 1),
		} {
			call(bad, token, 400)
		}
		require.Zero(t, queries)
		for _, verified := range []string{token, proof(securityProofScopeImageHoldRecheck, "passkey")} {
			response := call(valid, verified, 200)
			require.Contains(t, response, `"status":"SUBMITTED"`)
			require.Contains(t, response, `"audit_id":"systask_`)
		}
		require.Equal(t, 2, queries)
	}
}
