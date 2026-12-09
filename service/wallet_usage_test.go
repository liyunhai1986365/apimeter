package service

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWalletUsageRollsBackAndReplaysOriginalCharge(t *testing.T) {
	for _, table := range []string{"users", "tokens", "logs", "billing_usage_items", "remote usage projection", "remote log before channel update", "unwritable outcome receipt", "unwritable receipt and separate log database"} {
		t.Run(table, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "wallet.db")), &gorm.Config{})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			logDB := db
			remoteCommitted := table == "remote log before channel update"
			backup := strings.HasPrefix(table, "unwritable")
			split := remoteCommitted || table == "remote usage projection" || table == "unwritable receipt and separate log database"
			if split {
				logDB, err = gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "logs.db")), &gorm.Config{})
				require.NoError(t, err)
				require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.BillingStatementEvent{}, &model.BillingUsageItem{}))
				logPool, err := logDB.DB()
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, logPool.Close()) })
			}
			previousDB, previousLog := model.DB, model.LOG_DB
			model.DB, model.LOG_DB = db, logDB
			t.Cleanup(func() {
				model.DB, model.LOG_DB = previousDB, previousLog
				require.NoError(t, pool.Close())
			})
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Log{}, &model.SystemTask{}, &model.BillingUsageItem{}, &model.BillingStatementEvent{}))
			seedUser(t, 801, 1000)
			seedToken(t, 802, 801, "wallet-test-key", 1000)
			seedChannel(t, 803)
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			ctx.Set(common.RequestIdKey, t.Name())
			info := &relaycommon.RelayInfo{RequestId: t.Name(), UserId: 801, TokenId: 802, TokenKey: "wallet-test-key",
				WalletUsageRequest: true, ForcePreConsume: true, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 803}}
			// Reject the first receipt before admission. A reservation must
			// leave both balances unchanged until its request ID is durable.
			require.NoError(t, db.Exec("CREATE TRIGGER reject_receipt BEFORE INSERT ON system_tasks BEGIN SELECT RAISE(ABORT,'unavailable receipt'); END").Error)
			require.NotNil(t, PreConsumeBilling(ctx, 50, info))
			require.Nil(t, info.Billing)
			require.Equal(t, 1000, getUserQuota(t, 801))
			require.Equal(t, 1000, getTokenRemainQuota(t, 802))
			require.NoError(t, db.Exec("DROP TRIGGER reject_receipt").Error)
			require.Nil(t, PreConsumeBilling(ctx, 50, info))
			params := model.RecordConsumeLogParams{ChannelId: 803, TokenId: 802, Quota: 200, Other: map[string]any{}}
			op := "UPDATE"
			if table == "logs" || table == "billing_usage_items" || table == "remote usage projection" {
				op = "INSERT"
			}
			target := table
			failureDB := db
			if backup {
				target = "system_tasks"
			} else if remoteCommitted {
				target = "channels"
			} else if table == "remote usage projection" {
				failureDB = logDB
				target = "billing_usage_items"
			}
			// Once the request is in flight, normal settlement can update
			// the existing receipt even if inserts subsequently fail.
			require.NoError(t, db.Exec("CREATE TRIGGER reject_later_receipt BEFORE INSERT ON system_tasks BEGIN SELECT RAISE(ABORT,'no new receipts'); END").Error)
			require.NoError(t, failureDB.Exec("CREATE TRIGGER reject_charge BEFORE "+op+" ON "+target+" BEGIN SELECT RAISE(ABORT,'injected failure'); END").Error)
			recordRelayUsage(ctx, info, params, true)
			check := func(balance, usage, count int) {
				t.Helper()
				var u model.User
				var key model.Token
				var ch model.Channel
				var logs []model.Log
				require.NoError(t, db.First(&u, 801).Error)
				require.NoError(t, db.First(&key, 802).Error)
				require.NoError(t, db.First(&ch, 803).Error)
				require.NoError(t, logDB.Where("request_id = ?", t.Name()).Find(&logs).Error)
				require.Equal(t, balance, u.Quota)
				require.Equal(t, balance, key.RemainQuota)
				require.Equal(t, 1000-balance, key.UsedQuota)
				require.Equal(t, usage, u.UsedQuota)
				require.EqualValues(t, usage, ch.UsedQuota)
				require.Equal(t, count, u.RequestCount)
				if remoteCommitted {
					// The independent log writer can commit before the wallet transaction.
					require.Len(t, logs, 1)
				} else {
					require.Len(t, logs, count)
				}
				var items []model.BillingUsageItem
				require.NoError(t, logDB.Where("user_id = ?", u.Id).Find(&items).Error)
				require.Len(t, items, len(logs))
				if len(logs) > 0 {
					require.Equal(t, 200, logs[0].Quota)
					require.Equal(t, logs[0].Id, items[0].LogId)
					require.EqualValues(t, 200, items[0].SettlementAmount)
				}
			}
			check(950, 0, 0)
			if backup {
				var events []model.BillingStatementEvent
				require.NoError(t, logDB.Where("event_type = ?", "wallet_usage_recovery").Find(&events).Error)
				require.Len(t, events, 1)
				require.Contains(t, events[0].Detail, info.RequestId)
			}
			require.NoError(t, failureDB.Exec("DROP TRIGGER reject_charge").Error)
			params.Quota = 999
			done := make(chan error, 2)
			for range 2 {
				go func() { done <- RetryTaskSubmissionAccounting(t.Context(), 10) }()
			}
			for range 2 {
				require.NoError(t, <-done)
			}
			recordRelayUsage(ctx, info, params, true)
			require.NoError(t, RetryTaskSubmissionAccounting(t.Context(), 10))
			recordRelayUsage(ctx, info, params, true)
			check(800, 200, 1)
		})
	}
}
