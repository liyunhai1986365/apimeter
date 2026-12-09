package controller

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

func TestSubscriptionChatPosting(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tokens, paid int
		failLog      bool
	}{
		{"normal", 300, 300, false},
		{"log unavailable", 300, 300, true},
		{"plan limit", 6000, 500, false},
		{"same MySQL writer, separate log schema", 300, 300, true},
		{"plan limit and log unavailable", 6000, 500, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			split := tc.name == "same MySQL writer, separate log schema"
			if split && os.Getenv("ASSET_TEST_MYSQL_DSN") == "" {
				t.Skip("requires isolated MySQL schemas")
			}
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"id":"chat-test","object":"chat.completion","model":"chat-test","choices":[{"index":0,"message":{"role":"assistant","content":"delivered"},"finish_reason":"stop"}],"usage":{"prompt_tokens":%d,"total_tokens":%d}}`, tc.tokens, tc.tokens)
			}))
			defer up.Close()
			router := seedanceTestRouter(t, up.URL, "local", "chat-test")
			router.POST("/v1/chat/completions", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) { Relay(c, types.RelayFormatOpenAI) })
			sub := taskCycleSubscription(t, true)
			if tc.name == "plan limit and log unavailable" {
				useTaskTestRedis(t, 5)
				token, err := model.GetTokenByKey("seedancetest1", false)
				require.NoError(t, err)
				require.EqualValues(t, sub.AmountTotal, token.RemainQuota)
				t.Cleanup(func() { require.NoError(t, model.InvalidateUserTokensCache(1)) })
			}
			oldLog, oldRatio, oldPrice := common.LogConsumeEnabled, ratio_setting.ModelRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
			common.LogConsumeEnabled = true
			t.Cleanup(func() {
				common.LogConsumeEnabled = oldLog
				require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldRatio))
				require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(oldPrice))
			})
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString("{}"))
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"chat-test":1}`))
			db := model.DB
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 20).Update("type", constant.ChannelTypeOpenAI).Error)
			var logs *gorm.DB
			if split {
				logs = setupMySQLFundingLogSchema(t, false)
				blockTaskLogKind(t, logs, model.LogTypeConsume)
			} else if tc.failLog {
				require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:chat_log_failed", func(tx *gorm.DB) {
					if tx.Statement.Table == "logs" {
						tx.AddError(errors.New("temporary log failure"))
					}
				}))
			}
			resp := seedanceCall(router, http.MethodPost, "/v1/chat/completions", `{"model":"chat-test","messages":[{"role":"user","content":"hi"}]}`, 1)
			if split {
				require.NoError(t, logs.Exec("DROP TRIGGER block_task_log").Error)
			} else if tc.failLog {
				require.NoError(t, db.Callback().Create().Remove("test:chat_log_failed"))
			}
			require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
			require.Contains(t, resp.Body.String(), "delivered")
			id := resp.Header().Get(common.RequestIdKey)
			require.NotEmpty(t, id)
			var receipt model.SubscriptionPreConsumeRecord
			require.NoError(t, db.Where("request_id = ?", id).Take(&receipt).Error)
			require.EqualValues(t, 500, receipt.PreConsumed)
			require.Contains(t, receipt.Status, "settled/")
			if tc.failLog {
				intent := submissionByRequest(t, db, id)
				require.NotEmpty(t, intent.ChargeData)
			}
			for range 2 {
				require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
				var token model.Token
				var user model.User
				var channel model.Channel
				require.NoError(t, db.First(sub, sub.Id).Error)
				require.NoError(t, db.First(&token, 1).Error)
				require.NoError(t, db.First(&user, 1).Error)
				require.NoError(t, db.First(&channel, 20).Error)
				require.EqualValues(t, tc.paid, sub.AmountUsed)
				require.EqualValues(t, tc.paid, token.UsedQuota)
				require.EqualValues(t, sub.AmountTotal-int64(tc.paid), token.RemainQuota)
				if common.RedisEnabled {
					cached, err := model.GetTokenByKey(token.Key, false)
					require.NoError(t, err)
					require.Equal(t, token.RemainQuota, cached.RemainQuota)
					require.Equal(t, token.UsedQuota, cached.UsedQuota)
				}
				require.Equal(t, tc.paid, user.UsedQuota)
				require.Equal(t, 1, user.RequestCount)
				require.EqualValues(t, tc.paid, channel.UsedQuota)
				var logs []model.Log
				require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", id, model.LogTypeConsume).Find(&logs).Error)
				require.Len(t, logs, 1)
				require.Equal(t, tc.paid, logs[0].Quota)
				require.Equal(t, tc.tokens, logs[0].PromptTokens)
				require.EqualValues(t, tc.paid, gjson.Get(logs[0].Other, "subscription_consumed").Int())
				if tc.paid < tc.tokens {
					require.Equal(t, "subscription_limit", gjson.Get(logs[0].Other, "settlement_error").String())
					require.EqualValues(t, tc.tokens, gjson.Get(logs[0].Other, "requested_quota").Int())
					require.EqualValues(t, tc.tokens-tc.paid, gjson.Get(logs[0].Other, "uncollected_quota").Int())
				}
				require.EventuallyWithT(t, func(check *assert.CollectT) {
					items, err := model.GetBillingUsageItems(model.BillingUsageItemQuery{UserId: 1, RequestId: id})
					require.NoError(check, err)
					require.Len(check, items, 1)
					require.EqualValues(check, tc.paid, items[0].SettlementAmount)
					require.Equal(check, "subscription", items[0].BillingSource)
				}, 3*time.Second, 5*time.Millisecond)
			}
		})
	}
}
