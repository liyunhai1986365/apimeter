package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestRelayRetryBillsSelectedGroup(t *testing.T) {
	const modelName = "gpt-retry-billing"
	for _, tc := range []struct {
		name, mode                              string
		primary, backup, tokenQuota, wantCharge int
		status                                  int
	}{
		{"ratio", "ratio", 1, 5, 1000000, 15, 200},
		{"fixed", "fixed", 1, 5, 1000000, 2500, 200},
		{"expression", "expression", 1, 5, 1000000, 15, 200},
		{"free_to_paid_expression", "expression", 0, 5, 1000000, 15, 200},
		{"paid_to_free", "ratio", 5, 0, 1000000, 0, 200},
		{"fixed_topup_denied", "fixed", 1, 5, 600, 0, 403},
		{"free_to_paid_without_credit", "expression", 0, 5, 3, 0, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var primaryCalls, backupCalls atomic.Int32
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				primaryCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(503)
				_, _ = w.Write([]byte(`{"error":{"message":"overloaded","type":"server_error"}}`))
			}))
			t.Cleanup(primary.Close)
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				backupCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"result","object":"chat.completion","model":"gpt-retry-billing","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
			}))
			t.Cleanup(backup.Close)
			r := seedanceTestRouter(t, primary.URL, "local", modelName)
			db := model.DB
			r.POST("/v1/chat/completions", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) { Relay(c, types.RelayFormatOpenAI) })
			ratios := ratio_setting.ModelRatio2JSONString()
			initialModes, err := common.Marshal(billing_setting.GetBillingModeCopy())
			require.NoError(t, err)
			initialExprs, err := common.Marshal(billing_setting.GetBillingExprCopy())
			require.NoError(t, err)
			enabled := constant.ErrorLogEnabled
			constant.ErrorLogEnabled = true
			t.Cleanup(func() { constant.ErrorLogEnabled = enabled })
			consumeLogs, retries := common.LogConsumeEnabled, common.RetryTimes
			t.Cleanup(func() {
				require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(ratios))
				billing_setting.UpdateBillingField(billing_setting.BillingModeField, string(initialModes))
				billing_setting.UpdateBillingField(billing_setting.BillingExprField, string(initialExprs))
				common.LogConsumeEnabled, common.RetryTimes = consumeLogs, retries
			})
			common.LogConsumeEnabled, common.RetryTimes = true, 1
			if tc.mode != "fixed" {
				require.NoError(t, ratio_setting.UpdateModelPriceByJSONString("{}"))
				require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"gpt-retry-billing":1}`))
			}
			if tc.mode == "expression" {
				billing_setting.UpdateBillingField(billing_setting.BillingModeField, `{"gpt-retry-billing":"tiered_expr"}`)
				billing_setting.UpdateBillingField(billing_setting.BillingExprField, `{"gpt-retry-billing":"tier(\"base\", 2*p+4*c)"}`)
			}
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"default","backup":"backup"}`))
			require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(fmt.Sprintf(`{"default":%d,"backup":%d}`, tc.primary, tc.backup)))
			require.NoError(t, db.Model(&model.Token{}).Where("id = 1").Updates(map[string]any{"group_policy": `{"type":"ordered","groups":["default","backup"]}`, "remain_quota": tc.tokenQuota}).Error)
			require.NoError(t, db.Model(&model.Channel{}).Where("id = 20").Updates(map[string]any{"type": constant.ChannelTypeOpenAI, "retry_enabled": false}).Error)
			require.NoError(t, db.Create(&model.Channel{Id: 21, Type: constant.ChannelTypeOpenAI, Key: "local", Name: "backup", Group: "backup", Models: modelName, BaseURL: &backup.URL, Status: common.ChannelStatusEnabled}).Error)
			require.NoError(t, db.Create(&model.Ability{Group: "backup", Model: modelName, ChannelId: 21, Enabled: true}).Error)

			resp := seedanceCall(r, http.MethodPost, "/v1/chat/completions", `{"model":"gpt-retry-billing","messages":[{"role":"user","content":"hi"}]}`, 1)
			require.Equal(t, tc.status, resp.Code, resp.Body.String())
			require.EqualValues(t, 1, primaryCalls.Load())
			if tc.status == http.StatusOK {
				require.EqualValues(t, 1, backupCalls.Load())
				var log model.Log
				require.NoError(t, db.Where("request_id = ? AND type = ?", resp.Header().Get(common.RequestIdKey), model.LogTypeConsume).First(&log).Error)
				require.Equal(t, "backup", log.Group)
				require.Equal(t, "backup", gjson.Get(log.Other, "pricing_group").String())
				require.Equal(t, tc.wantCharge, log.Quota)
			} else {
				require.Zero(t, backupCalls.Load())
				requestID := resp.Header().Get(common.RequestIdKey)
				rows, _, err := model.GetUserLogs(1, model.LogTypeError, 0, 0, "", "", 0, 10, "", requestID, "", "", nil)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.EqualValues(t, 403, gjson.Get(rows[0].Other, "status_code").Int())
				admin, _, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 0, "", requestID, "")
				require.NoError(t, err)
				require.Len(t, admin, 2)
				require.Zero(t, admin[0].ChannelId)
				require.Equal(t, 20, admin[1].ChannelId)
			}
			// A failed attempt's refund can finish on the worker pool.
			require.Eventually(t, func() bool {
				var user model.User
				var token model.Token
				return db.First(&user, 1).Error == nil && db.First(&token, 1).Error == nil &&
					user.Quota == 10000000-tc.wantCharge && token.RemainQuota == tc.tokenQuota-tc.wantCharge
			}, 3*time.Second, 10*time.Millisecond)
		})
	}
}
