package controller

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupLogStatTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	originalDB, originalLogs, originalLogType := model.DB, model.LOG_DB, common.LogSqlType
	t.Cleanup(func() {
		model.DB, model.LOG_DB = originalDB, originalLogs
		common.SetLogDatabaseType(originalLogType)
		model.InitColForTest()
	})
	db := testdb.AssetOpener(t, "file:"+t.Name()+"?mode=memory&cache=shared")()
	common.SetLogDatabaseType(db.Dialector.Name())
	model.InitColForTest()
	require.NoError(t, db.AutoMigrate(&model.Workspace{}, &model.Token{}, &model.Log{}))
	model.DB, model.LOG_DB = db, db
	return db
}

func TestLogStatRequestFilters(t *testing.T) {
	db := setupLogStatTestDB(t)
	const period = "?p=1&page_size=1&start_timestamp=1789833600&end_timestamp=1797774960"
	require.NoError(t, db.Create(&[]model.Log{
		{RequestId: "A", UpstreamRequestId: "up-1", Type: model.LogTypeConsume, CreatedAt: 1789833600, Quota: 100, ModelName: "m", Other: `{"cost_quota":60}`},
		{RequestId: "A", UpstreamRequestId: "up-1", Type: model.LogTypeRefund, CreatedAt: 1797774960, Quota: 20, ModelName: "m", Other: `{"cost_quota":12}`},
		{RequestId: "A", UpstreamRequestId: "up-2", Type: model.LogTypeConsume, CreatedAt: 1797774959, Quota: 50, ModelName: "n", Other: `{"cost_quota":25}`},
		{RequestId: "B", UpstreamRequestId: "up-1", Type: model.LogTypeConsume, CreatedAt: 1797774959, Quota: 900, ModelName: "m"},
		{RequestId: "A", UpstreamRequestId: "up-1", Type: model.LogTypeConsume, CreatedAt: 1797774961, Quota: 999},
		{RequestId: "A", UpstreamRequestId: "up-1", Type: model.LogTypeError, CreatedAt: 1797774959, Quota: 999},
		{RequestId: "A", UpstreamRequestId: "up-1", Type: model.LogTypeConsume, CreatedAt: 1797774959, Quota: 999, ModelName: "m", Other: `{"billing_source":"user_owned_provider","cost_quota":300}`},
	}).Error)
	for _, tc := range []struct {
		query             string
		net, cost, profit int
	}{
		{"&request_id=A", 130, 73, 57},
		{"&request_id=B", 900, 900, 0},
		{"&upstream_request_id=up-1", 980, 948, 32},
		{"&request_id=A&upstream_request_id=up-1", 80, 48, 32},
		{"&request_id=A&upstream_request_id=up-1&type=6", -20, -12, -8},
		{"&request_id=B&upstream_request_id=up-2", 0, 0, 0},
		{"&request_id=missing", 0, 0, 0},
		{"", 1030, 973, 57},
	} {
		t.Run(tc.query, func(t *testing.T) {
			for _, endpoint := range []struct {
				path   string
				handle gin.HandlerFunc
			}{{"/api/log/stat", GetLogsStat}, {"/api/log/model_profit_stats", GetLogsModelProfitStats}} {
				ctx, rec := newAuthenticatedContext(t, http.MethodGet, endpoint.path+period+tc.query, nil, 11)
				ctx.Set("role", common.RoleRootUser)
				endpoint.handle(ctx)
				var resp struct {
					Success bool
					Data    model.ModelProfitStatsSummary
				}
				require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
				require.True(t, resp.Success, rec.Body.String())
				require.Equal(t, tc.net, resp.Data.Quota)
				require.Equal(t, tc.cost, resp.Data.CostQuota)
				require.Equal(t, tc.profit, resp.Data.ProfitQuota)
			}
		})
	}
}

func TestLogStatSelfScopeAndRecentRates(t *testing.T) {
	db := setupLogStatTestDB(t)
	require.NoError(t, db.Create(&[]model.Workspace{
		{Id: 21, UserId: 11, Name: "allowed"}, {Id: 22, UserId: 11, Name: "other"},
	}).Error)
	require.NoError(t, db.Create(&[]model.Token{
		{Id: 31, UserId: 11, WorkspaceId: 21, Name: "key", Key: "alpha"},
		{Id: 32, UserId: 11, WorkspaceId: 22, Name: "key", Key: "beta"},
	}).Error)
	now := time.Now().Unix()
	makeRow := func(owner, token, quota int, request, upstream string, timestamp int64) model.Log {
		return model.Log{CreatedAt: timestamp, UserId: owner, TokenId: token, RequestId: request, UpstreamRequestId: upstream, Type: model.LogTypeConsume, Quota: quota, PromptTokens: 5, CompletionTokens: 2, TokenName: "key", ModelName: "m_1", ChannelId: 9, Group: "test"}
	}
	require.NoError(t, db.Create(&[]model.Log{
		makeRow(11, 31, 10, "A", "U", now), makeRow(11, 31, 20, "A", "U", now-120),
		makeRow(11, 31, 40, "B", "U", now), makeRow(11, 31, 80, "A", "V", now),
		makeRow(11, 32, 160, "A", "U", now), makeRow(12, 31, 320, "A", "U", now),
	}).Error)
	for _, tc := range []struct {
		workspaces []int
		extra      string
		quota, rpm int
	}{
		{[]int{21}, "", 30, 1},
		{[]int{21}, "&workspace_name=other", 0, 0},
		{[]int{}, "", 0, 0},
		{[]int{21, 22}, "", 190, 2},
		{[]int{21, 22}, "&workspace_name=allowed", 30, 1},
	} {
		ctx, rec := newAuthenticatedContext(t, http.MethodGet, "/api/log/self/stat?request_id=A&upstream_request_id=U&token_name=key&channel=%229%22&group=test&model_name=m_1&username=ignored"+tc.extra, nil, 33)
		ctx.Set("role", common.RoleRootUser)
		ctx.Set("workspace_access_scope", &service.WorkspaceAccessScope{OwnerUserId: 11, ActorUserId: 33, IsSubaccount: true, WorkspaceIds: tc.workspaces})
		GetLogsSelfStat(ctx)
		var resp struct {
			Success bool
			Data    map[string]int
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
		require.True(t, resp.Success, rec.Body.String())
		require.Equal(t, map[string]int{"quota": tc.quota, "rpm": tc.rpm, "tpm": 7 * tc.rpm}, resp.Data)
	}
}

func TestLogStatRejectsMalformedFilters(t *testing.T) {
	setupLogStatTestDB(t)
	for _, query := range []string{"request_id=", "request_id=+", "request_id=A&request_id=B", "request_id=%zz", "upstream_request_id=%20", "start_timestamp=x", "end_timestamp=-1", "start_timestamp=100&end_timestamp=99", "channel=no", "type=invalid"} {
		ctx, rec := newAuthenticatedContext(t, http.MethodGet, "/api/log/stat?"+query, nil, 1)
		GetLogsStat(ctx)
		var result struct {
			Success bool
			Message string
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &result))
		require.False(t, result.Success, query)
		require.NotEmpty(t, result.Message)
	}
}

func TestLogStatConcurrencyAndCancellation(t *testing.T) {
	ctx := context.Background()
	wide := model.LogStatFilter{StartTimestamp: 1789833600, EndTimestamp: 1797774960}
	for range cap(largeLogStatSlots) {
		release, err := acquireLogStatSlot(ctx, wide)
		require.NoError(t, err)
		defer release()
	}
	for _, filter := range []model.LogStatFilter{{RequestID: "A"}, {UpstreamRequestID: "B"}, {StartTimestamp: 100, EndTimestamp: 200}} {
		release, err := acquireLogStatSlot(ctx, filter)
		require.NoError(t, err)
		release()
	}
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		release, err := acquireLogStatSlot(waitCtx, model.LogStatFilter{})
		if release != nil {
			release()
		}
		done <- err
	}()
	require.Eventually(t, func() bool { return len(largeLogStatWaiters) == 1 }, time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.Empty(t, largeLogStatWaiters)
	for range cap(largeLogStatWaiters) {
		largeLogStatWaiters <- struct{}{}
		defer func() { <-largeLogStatWaiters }()
	}
	_, err := acquireLogStatSlot(ctx, wide)
	require.ErrorIs(t, err, errLogStatBusy)
}
