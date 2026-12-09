package relay

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSubscriptionSettlementLogAndBalance(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(fmt.Sprintf("reset=%t", reset), func(t *testing.T) {
			c, first := setupImageReservationSession(t, true, true)
			replay := *first
			require.Nil(t, service.PreConsumeBilling(c, 10000, &replay))
			if reset {
				runReservationScheduledReset(t)
			}
			fresh := *first
			fresh.RequestId = common.NewRequestId()
			require.Nil(t, service.PreConsumeBilling(c, 700, &fresh))
			// A previously delivered warning at 95,000 clears only when the
			// currently settled balance has recovered above its threshold.
			first.UserSetting.QuotaWarningThreshold = 95000
			first.UserSetting.QuotaNotifyState = map[string]int{"quota_exceed": 95000}
			var user model.User
			require.NoError(t, model.DB.First(&user, first.UserId).Error)
			user.SetSetting(first.UserSetting)
			require.NoError(t, model.DB.Model(&user).Update("setting", user.Setting).Error)
			require.NoError(t, service.SettleBilling(c, first, 6000))
			waitForRelayTaskTestWorkers(t)
			require.NoError(t, model.DB.First(&user, first.UserId).Error)
			_, warning := user.GetSetting().QuotaNotifyState["quota_exceed"]
			require.Equal(t, !reset, warning)
			// A stale worker can report another amount for an already committed receipt.
			require.NoError(t, replay.Billing.Settle(9000))
			used := int64(6700)
			if reset {
				used = 700
			}
			var sub model.UserSubscription
			require.NoError(t, model.DB.First(&sub, 725).Error)
			require.Equal(t, used, sub.AmountUsed)
			for _, entry := range []map[string]interface{}{service.GenerateTextOtherInfo(c, first, 1, 1, 1, 0, 0, 1, 1), service.GenerateTextOtherInfo(c, &replay, 1, 1, 1, 0, 0, 1, 1)} {
				require.EqualValues(t, 6000, entry["subscription_consumed"])
				require.EqualValues(t, used, entry["subscription_used"])
				require.EqualValues(t, sub.AmountTotal-used, entry["subscription_remain"])
			}
		})
	}
}

func TestSubscriptionRefundPreservesPendingReceipts(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(fmt.Sprintf("reset=%t", reset), func(t *testing.T) {
			c, first := setupImageReservationSession(t, true, true)
			stale := *first
			require.Nil(t, service.PreConsumeBilling(c, 10000, &stale))
			if reset {
				runReservationScheduledReset(t)
			}
			fresh := *first
			fresh.RequestId = common.NewRequestId()
			require.Nil(t, service.PreConsumeBilling(c, 700, &fresh))
			require.NoError(t, first.Billing.Reserve(13000))
			db := model.DB
			var base, growth model.SubscriptionPreConsumeRecord
			require.NoError(t, db.Where("request_id = ?", first.RequestId).Take(&base).Error)
			require.NoError(t, db.Where("request_id LIKE ?", fmt.Sprintf("quota-grow/%d/%%", base.Id)).Take(&growth).Error)
			require.EqualValues(t, 10000, base.PreConsumed)
			require.EqualValues(t, 3000, growth.PreConsumed)
			require.Equal(t, first.SubscriptionId, base.UserSubscriptionId)
			require.Equal(t, base.UserSubscriptionId, growth.UserSubscriptionId)
			wantCredit := 13000
			if reset {
				var marker model.SubscriptionPreConsumeRecord
				require.NoError(t, db.Where("status = ? AND user_subscription_id = ?", "quota_reset", first.SubscriptionId).Take(&marker).Error)
				require.Less(t, base.Id, marker.Id)
				require.Greater(t, growth.Id, marker.Id)
				wantCredit = 3000
			}
			checkBalance := func(want int) {
				t.Helper()
				var sub model.UserSubscription
				var token model.Token
				require.NoError(t, db.First(&sub, first.SubscriptionId).Error)
				require.NoError(t, db.First(&token, first.TokenId).Error)
				require.EqualValues(t, want, sub.AmountUsed)
				require.Equal(t, want, token.UsedQuota)
				require.EqualValues(t, sub.AmountTotal-int64(want), token.RemainQuota)
				if common.RedisEnabled {
					cached, err := model.GetTokenByKey(first.TokenKey, false)
					require.NoError(t, err)
					require.Equal(t, token.UsedQuota, cached.UsedQuota)
					require.Equal(t, token.RemainQuota, cached.RemainQuota)
				}
			}
			checkBalance(wantCredit + 700)
			const callback = "test:pending_subscription_refund"
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
				if tx.Statement.Table == "user_subscriptions" {
					tx.AddError(errors.New("temporary write failure"))
				}
			}))
			refundErr := stale.Billing.RefundNow(c)
			require.NoError(t, db.Callback().Update().Remove(callback))
			require.ErrorContains(t, refundErr, "temporary write failure")
			issue, readErr := model.GetTaskSubmission(db, first.RequestId)
			require.NoError(t, readErr)
			require.Equal(t, model.TaskRefundPending, issue.Status)
			expired := common.GetTimestamp() - 8*86400
			require.NoError(t, db.Model(&model.SubscriptionPreConsumeRecord{}).Where("id IN ?", []int{base.Id, growth.Id}).UpdateColumn("updated_at", expired).Error)
			_, err := model.CleanupSubscriptionPreConsumeRecords(7 * 86400)
			require.NoError(t, err)
			for range 2 {
				require.NoError(t, model.RefundTaskSubmission(t.Context(), first.RequestId))
				checkBalance(700)
				issue, err = model.GetTaskSubmission(db, first.RequestId)
				require.NoError(t, err)
				require.Equal(t, model.TaskRefunded, issue.Status)
				require.Equal(t, 13000, issue.ReservedQuota)
				require.Equal(t, 3000, issue.ExtraReserved)
				require.Equal(t, 13000, issue.TokenQuota)
				var refund map[string]int64
				require.NoError(t, common.UnmarshalJsonStr(issue.ChargeData, &refund))
				require.EqualValues(t, wantCredit, refund["subscription_refunded"])
				require.EqualValues(t, wantCredit, refund["token_refunded"])
				var sub model.UserSubscription
				require.NoError(t, db.First(&sub, first.SubscriptionId).Error)
				require.Equal(t, sub.LastResetTime, refund["subscription_period"])
				require.NoError(t, db.First(&base, base.Id).Error)
				require.Equal(t, "refunded", base.Status)
				require.NoError(t, db.First(&growth, growth.Id).Error)
				require.EqualValues(t, 13000, base.PreConsumed+growth.PreConsumed)
			}
			require.NoError(t, db.Model(&base).UpdateColumn("updated_at", expired).Error)
			pruned, err := model.CleanupSubscriptionPreConsumeRecords(7 * 86400)
			require.NoError(t, err)
			require.EqualValues(t, 2, pruned)
		})
	}
}

func TestSubscriptionSettlementZeroAndHistoricalReceipt(t *testing.T) {
	c, first := setupImageReservationSession(t, true, false)
	replay := *first
	require.Nil(t, service.PreConsumeBilling(c, 10000, &replay))
	require.NoError(t, first.Billing.Settle(0))
	entry := service.GenerateTextOtherInfo(c, first, 1, 1, 1, 0, 0, 1, 1)
	require.EqualValues(t, 0, entry["subscription_consumed"])
	require.EqualValues(t, 100000, entry["subscription_remain"])
	// Pre-upgrade receipts have a commit nonce and no recorded final charge.
	// A replay reports its supplied usage without debiting either account.
	require.NoError(t, model.DB.Model(&model.SubscriptionPreConsumeRecord{}).Where("request_id = ?", first.RequestId).Update("status", "settled/0123456789abcdef01234567").Error)
	require.NoError(t, replay.Billing.Settle(0))
	entry = service.GenerateTextOtherInfo(c, &replay, 1, 1, 1, 0, 0, 1, 1)
	require.EqualValues(t, 0, entry["subscription_consumed"])
	require.EqualValues(t, 100000, entry["subscription_remain"])
}

// A request may lose its first worker after settlement or after posting the
// consume log. Re-enter through the ordinary relay usage handler in both cases.
func TestSubscriptionPostedSettlement(t *testing.T) {
	for _, firstPosted := range []bool{false, true} {
		t.Run(fmt.Sprintf("already_posted=%t", firstPosted), func(t *testing.T) {
			c, first := setupImageReservationSession(t, true, true)
			replay := *first
			require.Nil(t, service.PreConsumeBilling(c, 10000, &replay))
			runReservationScheduledReset(t)
			other := *first
			other.RequestId = common.NewRequestId()
			require.Nil(t, service.PreConsumeBilling(c, 700, &other))
			require.NoError(t, first.Billing.Reserve(13000))
			require.NoError(t, model.DB.AutoMigrate(&model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
			common.LogConsumeEnabled = true
			oldExport := common.DataExportEnabled
			common.DataExportEnabled = false
			t.Cleanup(func() { common.DataExportEnabled = oldExport })
			c.Set(common.RequestIdKey, first.RequestId)
			usage := &dto.Usage{PromptTokens: 1, TotalTokens: 1}
			first.OriginModelName = "receipt-model"
			first.StartTime = time.Now()
			first.PriceData.ModelPrice = .012
			if firstPosted {
				service.PostTextConsumeQuota(c, first, usage, nil)
			} else {
				require.NoError(t, first.Billing.Settle(6000))
			}
			replay.OriginModelName = first.OriginModelName
			replay.StartTime = first.StartTime
			replay.PriceData.ModelPrice = .018
			for range 2 {
				service.PostTextConsumeQuota(c, &replay, usage, nil)
				waitForRelayTaskTestWorkers(t)
				var logs []model.Log
				require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", first.RequestId, model.LogTypeConsume).Find(&logs).Error)
				require.Len(t, logs, 1)
				require.Equal(t, 6000, logs[0].Quota)
				fields, err := common.StrToMap(logs[0].Other)
				require.NoError(t, err)
				require.EqualValues(t, 6000, fields["subscription_consumed"])
				require.EqualValues(t, 99300, fields["subscription_remain"])
				items, err := model.GetBillingUsageItems(model.BillingUsageItemQuery{UserId: first.UserId, RequestId: first.RequestId})
				require.NoError(t, err)
				require.Len(t, items, 1)
				require.EqualValues(t, 6000, items[0].SettlementAmount)
				require.Equal(t, "subscription", items[0].BillingSource)
				var user model.User
				var channel model.Channel
				var token model.Token
				var sub model.UserSubscription
				require.NoError(t, model.DB.First(&user, first.UserId).Error)
				require.NoError(t, model.DB.First(&channel, first.ChannelId).Error)
				require.NoError(t, model.DB.First(&token, first.TokenId).Error)
				require.NoError(t, model.DB.First(&sub, first.SubscriptionId).Error)
				require.Equal(t, 6000, user.UsedQuota)
				require.Equal(t, 1, user.RequestCount)
				require.EqualValues(t, 6000, channel.UsedQuota)
				require.EqualValues(t, 700, sub.AmountUsed)
				require.Equal(t, 700, token.UsedQuota)
				require.Equal(t, 99300, token.RemainQuota)
			}
		})
	}
}

func TestSubscriptionUsagePostingRecovery(t *testing.T) {
	for _, mode := range []string{"same database rollback", "separate log committed", "separate log committed then logging disabled", "already logged before upgrade", "logging disabled", "fixed price realtime"} {
		t.Run(mode, func(t *testing.T) {
			c, first := setupImageReservationSession(t, true, true)
			if mode == "separate log committed" || mode == "separate log committed then logging disabled" {
				model.LOG_DB = testdb.AssetOpener(t, "file:"+t.Name()+"-logs?mode=memory&cache=shared")()
				require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}, &model.BillingStatementEvent{}))
			}
			require.NoError(t, model.LOG_DB.AutoMigrate(&model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
			common.LogConsumeEnabled = mode != "logging disabled"
			oldExport := common.DataExportEnabled
			common.DataExportEnabled = false
			t.Cleanup(func() { common.DataExportEnabled = oldExport })
			c.Set(common.RequestIdKey, first.RequestId)
			first.StartTime = time.Now()
			first.OriginModelName = "subscription-audio"
			oldPrice := ratio_setting.ModelPrice2JSONString()
			t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(oldPrice)) })
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"subscription-audio":0.012}`))
			first.UsingGroup = "default"
			_, err := helper.ModelPriceHelper(c, first, 1, &types.TokenCountMeta{})
			require.NoError(t, err)
			require.True(t, first.PriceData.UsePrice)
			require.Equal(t, 6000, first.PriceData.QuotaToPreConsume)
			replay := *first
			require.Nil(t, service.PreConsumeBilling(c, 10000, &replay))
			replay.PriceData.ModelPrice = .018
			usage := &dto.Usage{PromptTokens: 6000, TotalTokens: 6000}
			usage.PromptTokensDetails.AudioTokens = 6000
			switch mode {
			case "already logged before upgrade":
				require.NoError(t, first.Billing.Settle(6000))
				model.UpdateUserUsedQuotaAndRequestCount(first.UserId, 6000)
				model.UpdateChannelUsedQuota(first.ChannelId, 6000)
				logID := model.RecordConsumeLog(c, first.UserId, model.RecordConsumeLogParams{ChannelId: first.ChannelId, TokenId: first.TokenId, Quota: 6000, ModelName: first.OriginModelName, Other: map[string]any{"billing_source": "subscription", "subscription_id": first.SubscriptionId}})
				require.Positive(t, logID)
			case "same database rollback", "separate log committed", "separate log committed then logging disabled":
				const callback = "test:subscription_usage_rollback"
				require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
					if tx.Statement.Table == "channels" {
						tx.AddError(errors.New("channel statistics unavailable"))
					}
				}))
				service.PostAudioConsumeQuota(c, first, usage, "")
				require.NoError(t, model.DB.Callback().Update().Remove(callback))
				var count int64
				require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id = ?", first.RequestId).Count(&count).Error)
				if mode == "separate log committed" || mode == "separate log committed then logging disabled" {
					require.EqualValues(t, 1, count)
				} else {
					require.Zero(t, count)
				}
				var user model.User
				require.NoError(t, model.DB.First(&user, first.UserId).Error)
				require.Zero(t, user.UsedQuota)
				require.Zero(t, user.RequestCount)
			case "fixed price realtime":
				realtime := &dto.RealtimeUsage{InputTokens: 2, TotalTokens: 2}
				realtime.InputTokenDetails.AudioTokens = 2
				require.NoError(t, service.PreWssConsumeQuota(c, first, realtime))
				service.PostWssConsumeQuota(c, first, first.OriginModelName, realtime, "")
			case "logging disabled":
				service.PostAudioConsumeQuota(c, first, usage, "")
			}
			if mode == "separate log committed then logging disabled" {
				common.LogConsumeEnabled = false
			}
			wssUsage := &dto.RealtimeUsage{InputTokens: 9000, TotalTokens: 9000}
			wssUsage.InputTokenDetails.AudioTokens = 9000
			require.NoError(t, service.PreWssConsumeQuota(c, &replay, wssUsage))
			for range 2 {
				service.PostWssConsumeQuota(c, &replay, first.OriginModelName, wssUsage, "")
				waitForRelayTaskTestWorkers(t)
				var user model.User
				var channel model.Channel
				require.NoError(t, model.DB.First(&user, first.UserId).Error)
				require.NoError(t, model.DB.First(&channel, first.ChannelId).Error)
				require.Equal(t, 6000, user.UsedQuota)
				require.Equal(t, 1, user.RequestCount)
				require.EqualValues(t, 6000, channel.UsedQuota)
				var logs []model.Log
				require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", first.RequestId, model.LogTypeConsume).Find(&logs).Error)
				if mode == "logging disabled" {
					require.Empty(t, logs)
					continue
				}
				require.Len(t, logs, 1)
				require.Equal(t, 6000, logs[0].Quota)
				items, err := model.GetBillingUsageItems(model.BillingUsageItemQuery{UserId: first.UserId, RequestId: first.RequestId})
				require.NoError(t, err)
				require.Len(t, items, 1)
				require.EqualValues(t, 6000, items[0].SettlementAmount)
			}
		})
	}
}

func TestSubscriptionUsageReceiptCleanup(t *testing.T) {
	c, info := setupImageReservationSession(t, true, true)
	model.LOG_DB = testdb.AssetOpener(t, "file:"+t.Name()+"-logs?mode=memory&cache=shared")()
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}, &model.BillingStatementEvent{}, &model.BillingUsageItem{}))
	common.LogConsumeEnabled = true
	info.StartTime = time.Now()
	info.OriginModelName = "receipt-cleanup"
	info.PriceData.ModelPrice = 0.012
	c.Set(common.RequestIdKey, info.RequestId)
	service.PostTextConsumeQuota(c, info, &dto.Usage{PromptTokens: 1, TotalTokens: 1}, nil)
	waitForRelayTaskTestWorkers(t)
	var posted model.SubscriptionPreConsumeRecord
	require.NoError(t, model.DB.Where("status = ? AND user_id = ?", "posted", info.UserId).Take(&posted).Error)
	var committed model.BillingStatementEvent
	require.NoError(t, model.LOG_DB.Where("event_type = ?", "task_log_receipt").Take(&committed).Error)
	require.Contains(t, committed.Detail, posted.RequestId)

	// Deleting the raw log before expiry must preserve the replay receipt.
	n, err := model.DeleteOldLogBatch(t.Context(), time.Now().Unix()+1, 100)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	n, err = model.CleanupSubscriptionPreConsumeRecords(7 * 86400)
	require.NoError(t, err)
	require.Zero(t, n)

	// A remote receipt without a committed primary posting can be pending.
	pending := &model.Log{RequestId: "quota-usage/pending-request", UserId: info.UserId, Type: model.LogTypeConsume}
	require.NoError(t, model.WriteTaskConsumeLog(pending))
	require.NoError(t, model.DB.Model(&model.SubscriptionPreConsumeRecord{}).Where("user_id = ?", info.UserId).
		UpdateColumn("updated_at", time.Now().Add(-8*24*time.Hour).Unix()).Error)
	const callback = "test:fail_receipt_cleanup"
	require.NoError(t, model.LOG_DB.Callback().Delete().Before("gorm:delete").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "billing_statement_events" {
			tx.AddError(errors.New("log database unavailable"))
		}
	}))
	_, err = model.CleanupSubscriptionPreConsumeRecords(7 * 86400)
	require.Error(t, err)
	require.NoError(t, model.LOG_DB.Callback().Delete().Remove(callback))
	require.NoError(t, model.DB.First(&posted, posted.Id).Error)

	n, err = model.CleanupSubscriptionPreConsumeRecords(7 * 86400)
	require.NoError(t, err)
	require.Positive(t, n)
	var remaining []model.BillingStatementEvent
	require.NoError(t, model.LOG_DB.Where("event_type = ?", "task_log_receipt").Find(&remaining).Error)
	require.Len(t, remaining, 1)
	require.Contains(t, remaining[0].Detail, pending.RequestId)
	n, err = model.CleanupSubscriptionPreConsumeRecords(7 * 86400)
	require.NoError(t, err)
	require.Zero(t, n)
}
