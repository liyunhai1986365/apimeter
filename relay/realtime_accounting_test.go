package relay

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/require"
)

func TestRealtimeCumulativeSettlement(t *testing.T) {
	oldLog := common.LogConsumeEnabled
	t.Cleanup(func() { common.LogConsumeEnabled = oldLog })
	oldGroups, oldRatios := ratio_setting.GroupRatio2JSONString(), ratio_setting.ModelRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldGroups))
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldRatios))
	})
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"ws-finance":1}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
	for _, sub := range []bool{false, true} {
		for _, mode := range []string{"normal", "lost", "fixed", "fixed-lost", "insufficient", "insufficient-lost"} {
			t.Run(fmt.Sprintf("sub=%t/%s", sub, mode), func(t *testing.T) {
				c, info := setupImageReservationAccounts(t, sub, sub)
				common.LogConsumeEnabled = true
				common.BatchUpdateEnabled = mode != "normal"
				info.StartTime = time.Now()
				if mode == "insufficient" {
					info.UserSetting.QuotaNotifyState = map[string]int{dto.NotifyTypeQuotaExceed + "_insufficient": 0}
				}
				info.WalletUsageRequest = true
				info.UserGroup, info.UsingGroup, info.TokenGroup = "default", "default", "default"
				info.OriginModelName, info.UpstreamModelName = "ws-finance", "ws-finance"
				info.ChannelRatio = 0.8
				info.PriceData.UsePrice = mode == "fixed" || mode == "fixed-lost"
				info.PriceData.ModelPrice = 60 / float64(common.QuotaPerUnit)
				c.Set(common.RequestIdKey, info.RequestId)
				db := model.DB
				require.NoError(t, db.AutoMigrate(&model.BillingStatementEvent{}, &model.AccountLedgerEntry{}))
				if sub && (mode == "insufficient" || mode == "insufficient-lost") {
					require.NoError(t, db.AutoMigrate(&model.Agent{}, &model.AgentLedger{}))
					require.NoError(t, db.Create(&model.Agent{Id: 726, Slug: "ws-agent"}).Error)
					info.AgentContext = &types.AgentContext{AgentID: 726, GroupRatios: map[string]float64{"default": 1},
						Groups: map[string]types.AgentGroup{"default": {GroupName: "default", SystemGroupName: "default", Available: true, AgentRatio: 0.5}}}
				}
				require.Nil(t, service.PreConsumeBilling(c, 40, info))
				usage := &dto.RealtimeUsage{}
				for _, n := range []int{100, 200, 300} {
					usage.TotalTokens, usage.InputTokens, usage.InputTokenDetails.TextTokens = n, n, n
					require.NoError(t, service.PreWssConsumeQuota(c, info, usage))
				}
				if !sub && !info.PriceData.UsePrice {
					held, err := model.GetTaskSubmission(db, info.RequestId)
					require.NoError(t, err)
					require.Equal(t, 300, held.ReservedQuota)
					require.Equal(t, 2, strings.Count(held.ReservationOwners, "reserve:"))
				}
				want := 300
				if info.PriceData.UsePrice {
					want = 60
				}
				if mode == "insufficient" || mode == "insufficient-lost" {
					usage.TotalTokens, usage.InputTokens, usage.InputTokenDetails.TextTokens = 100001, 100001, 100001
					require.Error(t, service.PreWssConsumeQuota(c, info, usage))
					var k model.Token
					require.NoError(t, db.First(&k, 722).Error)
					require.Equal(t, 99700, k.RemainQuota)
					// Already delivered wallet usage can incur debt. Subscription
					// overages must keep the paid hold and record the shortfall.
					if !sub {
						want = 100001
					}

				}
				if mode == "lost" || mode == "fixed-lost" || mode == "insufficient-lost" {
					require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
					var count int64
					require.NoError(t, db.Model(&model.Log{}).Count(&count).Error)
					require.Zero(t, count)
					require.NoError(t, db.Model(&model.SystemTask{}).Where("status = ?", model.RealtimeActive).UpdateColumn("updated_at", 0).Error)
					require.True(t, model.HasPendingTaskRefunds())
				} else {
					for range 2 {
						service.PostWssConsumeQuota(c, info, "ws-finance", usage, "")
					}
				}
				for range 2 {
					require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
				}
				var u model.User
				var k model.Token
				var logs []model.Log
				var items []model.BillingUsageItem
				require.NoError(t, db.First(&u, 721).Error)
				require.NoError(t, db.First(&k, 722).Error)
				require.Equal(t, 100000-want, k.RemainQuota)
				require.Equal(t, want, k.UsedQuota)
				if sub {
					var plan model.UserSubscription
					require.NoError(t, db.First(&plan, 725).Error)
					require.EqualValues(t, want, plan.AmountUsed)
					require.Equal(t, 100000, u.Quota)
				} else {
					require.Equal(t, 100000-want, u.Quota)
				}
				require.Equal(t, want, u.UsedQuota)
				require.Equal(t, 1, u.RequestCount)
				require.NoError(t, db.Find(&logs).Error)
				require.Len(t, logs, 1)
				if sub && want == 300 && usage.TotalTokens > 100000 {
					require.Contains(t, logs[0].Other, `"uncollected_quota":99701`)
					other, err := common.StrToMap(logs[0].Other)
					require.NoError(t, err)
					require.Equal(t, 300.0, other["cost_base_quota"])
					require.Equal(t, 240.0, other["cost_quota"])
					require.Equal(t, 60.0, other["profit_quota"])
					require.Equal(t, 0.2, other["profit_rate"])
					require.Contains(t, logs[0].Content, "charged 300 of 100001 quota")
					require.Equal(t, 150.0, other["agent_profit_quota"])
					require.Equal(t, 300.0, other["charged_quota"])
					var ledgers []model.AgentLedger
					require.NoError(t, db.Find(&ledgers).Error)
					require.Len(t, ledgers, 1)
					require.Equal(t, logs[0].Id, ledgers[0].LogId)
					require.Equal(t, 300, ledgers[0].ChargedQuota)
					require.Equal(t, 150, ledgers[0].ProfitQuota)
				}
				require.Equal(t, want, logs[0].Quota)
				require.NoError(t, db.Find(&items).Error)
				require.Len(t, items, 1)
				require.EqualValues(t, want, items[0].SettlementAmount)
			})
		}
	}
}

func TestSyncLateOutcomeAndExpiry(t *testing.T) {
	for _, sub := range []bool{false, true} {
		for _, refund := range []bool{false, true} {
			t.Run(fmt.Sprintf("sub=%t/refund=%t", sub, refund), func(t *testing.T) {
				c, info := setupImageReservationAccounts(t, sub, sub)
				common.LogConsumeEnabled = true
				info.TrackSyncDispatch, info.WalletUsageRequest, info.StartTime = true, true, time.Now()
				info.PriceData.ModelPrice = 70 / float64(common.QuotaPerUnit)
				info.OriginModelName = "ws-fixed"
				db := model.DB
				require.NoError(t, db.AutoMigrate(&model.BillingStatementEvent{}, &model.AccountLedgerEntry{}))
				require.Nil(t, service.PreConsumeBilling(c, 40, info))
				require.NoError(t, service.BeginSyncDispatch(info, 723))
				// Expire a modern deadline. Zero denotes a legacy wallet hold.
				require.NoError(t, db.Model(&model.SystemTask{}).Where("locked_by = ?", info.RequestId).UpdateColumns(map[string]any{"updated_at": 1, "created_at": 1}).Error)
				require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
				receipt, err := model.GetTaskSubmission(db, info.RequestId)
				require.NoError(t, err)
				require.Equal(t, model.SyncReview, receipt.Status)
				want := 70
				if refund {
					want = 0
					require.NoError(t, info.Billing.RefundNow(c))
				} else {
					service.PostWssConsumeQuota(c, info, "ws-fixed", &dto.RealtimeUsage{TotalTokens: 10, InputTokens: 10}, "")
				}
				require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
				var k model.Token
				require.NoError(t, db.First(&k, 722).Error)
				require.Equal(t, 100000-want, k.RemainQuota)
				if sub {
					var plan model.UserSubscription
					require.NoError(t, db.First(&plan, 725).Error)
					require.EqualValues(t, want, plan.AmountUsed)
				} else {
					var u model.User
					require.NoError(t, db.First(&u, 721).Error)
					require.Equal(t, 100000-want, u.Quota)
				}
			})
		}
	}
}
