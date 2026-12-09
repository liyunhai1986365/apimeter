package relay

import (
	"fmt"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSubscriptionReplayDuringReceiptCleanup(t *testing.T) {
	for _, split := range []bool{false, true} {
		for _, pending := range []bool{false, true} {
			t.Run(fmt.Sprintf("split=%t/already_pending=%t", split, pending), func(t *testing.T) {
				c, info := setupImageReservationSession(t, true, true)
				if split {
					model.LOG_DB = testdb.AssetOpener(t, "file:"+t.Name()+"-logs?mode=memory&cache=shared")()
				}
				require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}, &model.BillingStatementEvent{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
				common.LogConsumeEnabled = true
				info.StartTime, info.OriginModelName, info.PriceData.ModelPrice = time.Now(), "receipt-replay", .012
				c.Set(common.RequestIdKey, info.RequestId)
				replay := *info
				require.Nil(t, service.PreConsumeBilling(c, 10000, &replay))
				usage := &dto.Usage{PromptTokens: 1, TotalTokens: 1}
				service.PostTextConsumeQuota(c, info, usage, nil)
				waitForRelayTaskTestWorkers(t)
				var log model.Log
				require.NoError(t, model.LOG_DB.Where("request_id = ?", info.RequestId).Take(&log).Error)
				log.Id = 0
				n, err := model.DeleteOldLogBatch(t.Context(), common.GetTimestamp()+1, 100)
				require.NoError(t, err)
				require.EqualValues(t, 1, n)
				if pending {
					// An older worker has staged a replay and exited before applying it.
					payload, err := common.Marshal(model.TaskSubmissionCharge{Log: &log, Quota: 6000, ReplayedUsage: true, TrackUsage: true})
					require.NoError(t, err)
					issue := model.TaskSubmissionIssue{RequestID: info.RequestId, Status: model.SubscriptionUsagePending,
						UserID: info.UserId, TokenID: info.TokenId, ChannelID: info.ChannelId, SubscriptionID: info.SubscriptionId,
						FundingSource: "subscription", ChargeData: string(payload)}
					require.NoError(t, model.CreateTaskSubmissionTx(model.DB, &issue))
				} else {
					// Observe whether a live replay even attempts to enqueue work after publication.
					var staged int
					const callback = "test:staged_subscription_replay"
					require.NoError(t, model.DB.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
						if tx.Statement.Table == "system_tasks" {
							staged++
						}
					}))
					service.PostTextConsumeQuota(c, &replay, usage, nil)
					require.NoError(t, model.DB.Callback().Create().Remove(callback))
					assert.Zero(t, staged)
				}
				require.NoError(t, model.DB.Model(&model.SubscriptionPreConsumeRecord{}).Where("user_id = ?", info.UserId).
					UpdateColumn("updated_at", common.GetTimestamp()-8*86400).Error)
				_, err = model.CleanupSubscriptionPreConsumeRecords(7 * 86400)
				require.NoError(t, err)
				for range 2 {
					require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
					waitForRelayTaskTestWorkers(t)
					var user model.User
					require.NoError(t, model.DB.First(&user, info.UserId).Error)
					require.Equal(t, 1, user.RequestCount)
					require.Equal(t, 6000, user.UsedQuota)
					var logs int64
					require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id = ?", info.RequestId).Count(&logs).Error)
					require.Zero(t, logs)
					items, err := model.GetBillingUsageItems(model.BillingUsageItemQuery{UserId: info.UserId, RequestId: info.RequestId})
					require.NoError(t, err)
					require.Len(t, items, 1)
					require.EqualValues(t, 6000, items[0].SettlementAmount)
				}
			})
		}
	}
}
