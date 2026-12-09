package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSmartRetryDistributeAndRelayReachBackup(t *testing.T) {
	for _, strategy := range model.RoutingStrategies() {
		t.Run(strategy, func(t *testing.T) {
			preserveSmartRetryTestConfiguration(t)
			db := openConfigurableResourceTestDB(t)
			originalRetries, originalConsumeLog := common.RetryTimes, common.LogConsumeEnabled
			originalErrorLog := constant.ErrorLogEnabled
			originalModelRatios, originalAuto := ratio_setting.ModelRatio2JSONString(), setting.AutoGroups2JsonString()
			t.Cleanup(func() {
				common.RetryTimes = originalRetries
				common.LogConsumeEnabled = originalConsumeLog
				constant.ErrorLogEnabled = originalErrorLog
				require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(originalModelRatios))
				require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAuto))
			})
			common.RetryTimes = 5
			common.LogConsumeEnabled = false
			constant.ErrorLogEnabled = true
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"gpt-smart-retry-test":0}`))
			require.NoError(t, db.AutoMigrate(&model.RoutingStrategySnapshot{}))
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"default","primary":"primary","backup":"backup"}`))
			require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["primary","backup"]`))
			require.NoError(t, model.UpsertRoutingStrategySnapshot(&model.RoutingStrategySnapshot{Strategy: strategy, UserGroup: "default", Groups: `["primary","backup"]`, Scores: `{}`, Config: `{}`}))
			require.NoError(t, db.Create(&model.User{Id: 999, Username: "smart-retry-test", Quota: 1000000, Group: "default", Status: common.UserStatusEnabled}).Error)
			require.NoError(t, db.Create(&model.Token{Id: 999, UserId: 999, Key: "test-smart-token", RemainQuota: 1000000}).Error)
			var rejectBackup atomic.Bool
			var calls [2]atomic.Int32
			for i, group := range []string{"primary", "backup"} {
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls[i].Add(1)
					w.Header().Set("Content-Type", "application/json")
					if i == 0 {
						w.Header().Set(common.RequestIdKey, "primary-upstream-id")
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = w.Write([]byte(`{"error":{"message":"overloaded","type":"server_error"}}`))
						return
					}
					if rejectBackup.Load() {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"error":{"message":"Content violates usage guidelines","type":"invalid_request_error"}}`))
						return
					}
					_, _ = w.Write([]byte(`{"id":"chatcmpl-test","object":"chat.completion","model":"gpt-smart-retry-test","choices":[{"index":0,"message":{"role":"assistant","content":"backup ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
				}))
				t.Cleanup(upstream.Close)
				enabled := i != 0
				priority := int64(10)
				weight := uint(100)
				channel := &model.Channel{Id: 700 + i, Type: constant.ChannelTypeOpenAI, Key: "test-key", Status: common.ChannelStatusEnabled, Name: group, Group: group, Models: "gpt-smart-retry-test", BaseURL: &upstream.URL, Priority: &priority, Weight: &weight, RetryEnabled: &enabled}
				require.NoError(t, db.Create(channel).Error)
				require.NoError(t, db.Create(&model.Ability{Group: group, Model: "gpt-smart-retry-test", ChannelId: channel.Id, Enabled: true, Priority: &priority, Weight: weight}).Error)
			}
			service.InitHttpClient()
			router := gin.New()
			router.Use(middleware.RequestId())
			router.POST("/v1/chat/completions", func(c *gin.Context) {
				common.SetContextKey(c, constant.ContextKeyUserId, 999)
				common.SetContextKey(c, constant.ContextKeyTokenId, 999)
				common.SetContextKey(c, constant.ContextKeyTokenKey, "test-smart-token")
				common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
				common.SetContextKey(c, constant.ContextKeyUsingGroup, "auto")
				common.SetContextKey(c, constant.ContextKeyTokenGroup, "auto")
				common.SetContextKey(c, constant.ContextKeyTokenGroupPolicy, `{"type":"routing_strategy","strategy":"`+strategy+`"}`)
				common.SetContextKey(c, constant.ContextKeyTokenCrossGroupRetry, false)
			}, middleware.Distribute(), func(c *gin.Context) { Relay(c, types.RelayFormatOpenAI) })
			postChat := func() *httptest.ResponseRecorder {
				recorder := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-smart-retry-test","messages":[{"role":"user","content":"hello"}]}`))
				request.Header.Set("Content-Type", "application/json")
				router.ServeHTTP(recorder, request)
				return recorder
			}
			recorder := postChat()
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Contains(t, recorder.Body.String(), "backup ok")
			require.Equal(t, int32(1), calls[0].Load())
			require.Equal(t, int32(1), calls[1].Load())
			requestID := recorder.Header().Get(common.RequestIdKey)
			require.NotEmpty(t, requestID)
			admin, _, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 0, "", requestID, "")
			require.NoError(t, err)
			require.Len(t, admin, 1)
			require.Equal(t, 700, admin[0].ChannelId)
			require.Contains(t, admin[0].Content, "503")
			user, total, err := model.GetUserLogs(999, model.LogTypeUnknown, 0, 0, "", "", 0, 10, "", requestID, "", "", nil)
			require.NoError(t, err)
			require.Empty(t, user)
			require.Zero(t, total)

			common.LogConsumeEnabled = true
			rejectBackup.Store(true)
			recorder = postChat()
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			requestID = recorder.Header().Get(common.RequestIdKey)
			admin, _, err = model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 0, "", requestID, "")
			require.NoError(t, err)
			require.Len(t, admin, 2)
			require.Equal(t, "primary-upstream-id", admin[1].UpstreamRequestId)
			require.Equal(t, 701, admin[0].ChannelId)
			require.Empty(t, admin[0].UpstreamRequestId)

			user, total, err = model.GetUserLogs(999, model.LogTypeUnknown, 0, 0, "", "", 0, 10, "", requestID, "", "", nil)
			require.NoError(t, err)
			require.EqualValues(t, 2, total)
			require.Len(t, user, 2)
			require.Equal(t, model.LogTypeConsume, user[0].Type)
			require.Positive(t, user[0].Quota)
			require.Contains(t, user[0].Other, `"violation_fee":true`)
			require.Equal(t, model.LogTypeError, user[1].Type)
			require.Contains(t, user[1].Content, "400")

		})
	}
}
