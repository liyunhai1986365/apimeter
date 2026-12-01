package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOrderedGroupRelayErrorLogs(t *testing.T) {
	t.Run("database", func(t *testing.T) { testOrderedGroupRelayErrorLogs(t, false) })
	t.Run("channel-cache", func(t *testing.T) { testOrderedGroupRelayErrorLogs(t, true) })
}

func testOrderedGroupRelayErrorLogs(t *testing.T, memoryCache bool) {
	require.NoError(t, i18n.Init())
	preserveSmartRetryTestConfiguration(t)
	db := openConfigurableResourceTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Workspace{}))
	oldEnabled := constant.ErrorLogEnabled
	t.Cleanup(func() { constant.ErrorLogEnabled = oldEnabled })
	constant.ErrorLogEnabled = true
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","second":"Second","third":"Third"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"second":2,"third":1}`))
	const name = "unpriced-routing-test"
	user := model.User{Username: "route-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100000}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Name: "ordered", Key: "orderedtestkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100000,
		Group: "default", GroupPolicy: `{"type":"ordered","groups":["default","second","third"]}`}
	require.NoError(t, db.Create(&token).Error)
	channel := model.Channel{Name: "backup", Type: constant.ChannelTypeOpenAI, Key: "fixture", Status: common.ChannelStatusEnabled,
		Group: "second", Models: name, Setting: common.GetPointer(`{"protocol":{"native_modes":["openai.chat"]}}`)}
	require.NoError(t, db.Create(&channel).Error)
	require.NoError(t, db.Create(&model.Ability{ChannelId: channel.Id, Group: "second", Model: name, Enabled: true, Priority: common.GetPointer(int64(1))}).Error)
	common.MemoryCacheEnabled = memoryCache
	model.InitChannelCache()

	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set(common.RequestIdKey, c.GetHeader("X-Test-Request-ID")) })
	r.POST("/v1/chat/completions", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) { Relay(c, types.RelayFormatOpenAI) })
	r.POST("/v1/messages", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) { t.Error("unexpected Messages relay") })
	r.POST("/v1beta/models/*model", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) { t.Error("unexpected Gemini relay") })
	r.GET("/api/log/", GetAllLogs)
	r.GET("/api/log/self", func(c *gin.Context) {
		c.Set("workspace_access_scope", &service.WorkspaceAccessScope{OwnerUserId: user.Id})
	}, GetUserLogs)

	for _, tc := range []struct {
		id, path, body, code, group, modelName string
		status, channelID                      int
	}{
		{"no-gemini", "/v1beta/models/" + name + ":generateContent", `{"contents":[]}`, "model_not_found", "second", name, 503, 0},
		{"no-messages", "/v1/messages", `{"model":"unpriced-routing-test","messages":[{"role":"user","content":"hello"}]}`, "model_not_found", "second", name, 503, 0},
		{"unknown-model", "/v1/messages", `{"model":"absent-model","messages":[]}`, "model_not_found", "default", "absent-model", 503, 0},
		{"no-price", "/v1/chat/completions", `{"model":"unpriced-routing-test","messages":[{"role":"user","content":"hello"}]}`, "model_price_error", "second", name, 400, channel.Id},
	} {
		t.Run(tc.id, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+token.Key)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Test-Request-ID", tc.id)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), tc.code)
			for _, path := range []string{"/api/log/", "/api/log/self"} {
				rec = httptest.NewRecorder()
				r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?request_id="+tc.id, nil))
				var logs struct {
					Success bool
					Data    struct{ Items []model.Log }
				}
				require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &logs))
				require.True(t, logs.Success, rec.Body.String())
				require.Len(t, logs.Data.Items, 1)
				row := logs.Data.Items[0]
				require.Equal(t, tc.id, row.RequestId)
				require.Equal(t, model.LogTypeError, row.Type)
				require.Equal(t, tc.modelName, row.ModelName)
				require.Equal(t, tc.group, row.Group)
				require.Zero(t, row.Quota)
				if path == "/api/log/" {
					require.Equal(t, tc.channelID, row.ChannelId)
					require.Equal(t, token.Id, row.TokenId)
					require.Contains(t, row.Other, tc.code)
				}
			}
		})
	}
	require.NoError(t, db.First(&user, user.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	require.Equal(t, 100000, user.Quota)
	require.Equal(t, 100000, token.RemainQuota)
}
