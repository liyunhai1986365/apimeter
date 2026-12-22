package relay

import (
	"errors"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	kit "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestBatchWalletViolationFeeRecovery(t *testing.T) {
	for _, mode := range []string{"token-failure", "normal", "log-disabled", "non-batch", "subscription"} {
		t.Run(mode, func(t *testing.T) {
			sub := mode == "subscription"
			c, i := setupImageReservationAccounts(t, sub, sub)
			common.BatchUpdateEnabled = mode != "non-batch"
			common.LogConsumeEnabled = mode != "log-disabled"
			if sub {
				i.SubscriptionId = 725
			}
			i.StartTime = time.Now()
			i.UserQuota = 100000
			c.Set(common.RequestIdKey, i.RequestId)
			db := model.DB
			require.NoError(t, db.AutoMigrate(&model.BillingStatementEvent{}, &model.AccountLedgerEntry{}, &model.QuotaFlushReceipt{}))
			t.Setenv("DASHBOARD_RETRY_DIR", t.TempDir())
			apiErr := kit.NewErrorWithStatusCode(errors.New("Content violates usage guidelines"), kit.ErrorCodeBadResponse, 400)
			check := func(wallet, token, used, logs int) {
				t.Helper()
				var u model.User
				var k model.Token
				var ch model.Channel
				var rows []model.Log
				require.NoError(t, db.First(&u, i.UserId).Error)
				require.NoError(t, db.First(&k, i.TokenId).Error)
				require.NoError(t, db.First(&ch, i.ChannelId).Error)
				require.NoError(t, db.Where("type=?", model.LogTypeConsume).Find(&rows).Error)
				require.Equal(t, wallet, u.Quota)
				require.Equal(t, token, k.RemainQuota)
				require.Equal(t, 100000-token, k.UsedQuota)
				require.Equal(t, used, u.UsedQuota)
				require.EqualValues(t, used, ch.UsedQuota)
				require.Equal(t, used/25000, u.RequestCount)
				require.Len(t, rows, logs)
				if logs == 1 {
					require.Equal(t, i.RequestId, rows[0].RequestId)
					require.Equal(t, 25000, rows[0].Quota)
				}
				var items int64
				require.NoError(t, db.Model(&model.BillingUsageItem{}).Count(&items).Error)
				require.EqualValues(t, logs, items)
			}
			if mode == "token-failure" {
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:fail-fee-token", func(tx *gorm.DB) {
					if tx.Statement.Table == "tokens" {
						tx.AddError(errors.New("temporary token failure"))
					}
				}))
				require.False(t, service.ChargeViolationFeeIfNeeded(c, i, apiErr))
				check(100000, 100000, 0, 0)
				require.NoError(t, db.Callback().Update().Remove("test:fail-fee-token"))
			} else {
				require.True(t, service.ChargeViolationFeeIfNeeded(c, i, apiErr))
			}
			waitForRelayTaskTestWorkers(t)
			if db.Dialector.Name() == "sqlite" {
				pool, err := db.DB()
				require.NoError(t, err)
				pool.SetMaxOpenConns(1)
			}
			done := make(chan error, 2)
			for range 2 {
				go func() { done <- service.RetryTaskSubmissionAccounting(t.Context(), 10) }()
			}
			first, second := <-done, <-done
			require.NoError(t, first)
			require.NoError(t, second)
			if common.BatchUpdateEnabled && !sub {
				require.True(t, service.ChargeViolationFeeIfNeeded(c, i, apiErr))
			}
			model.FlushUsageStatistics()
			wallet, logs := 75000, 1
			if sub {
				wallet = 100000
			}
			if !common.LogConsumeEnabled {
				logs = 0
			}
			check(wallet, 75000, 25000, logs)
		})
	}
}
