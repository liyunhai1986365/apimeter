package relay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	kit "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupViolationFeeWithRefund(t *testing.T) (func() bool, model.TaskSubmissionIssue) {
	t.Helper()
	c, info := setupImageReservationAccounts(t, false, false)
	if !common.RedisEnabled {
		useImageTaskTestRedis(t, miniredis.RunT(t).Addr())
	}
	common.BatchUpdateEnabled, common.LogConsumeEnabled = true, true
	info.StartTime, info.UserQuota = time.Now(), 100000
	c.Set(common.RequestIdKey, info.RequestId)
	require.NoError(t, model.DB.AutoMigrate(&model.BillingStatementEvent{}, &model.AccountLedgerEntry{}))
	refund := model.TaskSubmissionIssue{RequestID: "independent-refund", UserID: info.UserId, TokenID: info.TokenId, FundingSource: model.BillingSourceWallet, Status: model.TaskRefundPending, ReservedQuota: 17, TokenQuota: 17}
	require.NoError(t, refund.Record())
	_, err := model.GetUserCache(info.UserId)
	require.NoError(t, err)
	_, err = model.GetTokenByKey(info.TokenKey, false)
	require.NoError(t, err)
	waitForRelayTaskTestWorkers(t)
	return func() bool {
		return service.ChargeViolationFeeIfNeeded(c, info, kit.NewErrorWithStatusCode(errors.New("Content violates usage guidelines"), kit.ErrorCodeBadResponse, 400))
	}, refund
}

func checkViolationFeeWithRefund(t *testing.T, charge func() bool, refund model.TaskSubmissionIssue) {
	t.Helper()
	db := model.DB
	const balance = 100000 - 25000 + 17
	require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
	// Verify recovery before a duplicate client attempt can mask missing work.
	var posted model.User
	require.NoError(t, db.First(&posted, refund.UserID).Error)
	require.Equal(t, balance, posted.Quota)
	for range 2 {
		require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
		require.NoError(t, model.RefundTaskSubmission(t.Context(), refund.RequestID))
		require.True(t, charge())
	}
	waitForRelayTaskTestWorkers(t)
	row, err := model.GetTaskSubmission(db, refund.RequestID)
	require.NoError(t, err)
	require.Equal(t, model.TaskRefunded, row.Status)
	var u model.User
	var k model.Token
	var logs []model.Log
	var items []model.BillingUsageItem
	require.NoError(t, db.First(&u, refund.UserID).Error)
	require.NoError(t, db.First(&k, refund.TokenID).Error)
	require.NoError(t, db.Where("type=?", model.LogTypeConsume).Find(&logs).Error)
	require.NoError(t, db.Find(&items).Error)
	for key, field := range map[string]string{
		fmt.Sprintf("user:%d", u.Id):          "Quota",
		"token:" + common.GenerateHMAC(k.Key): "RemainQuota",
	} {
		live, err := common.RDB.HGet(t.Context(), key, field).Int()
		require.NoError(t, err)
		require.Equal(t, balance, live)
		require.False(t, common.RDB.HExists(t.Context(), key, "ImageQuotaPending").Val())
	}
	cachedUser, err := model.GetUserCache(u.Id)
	require.NoError(t, err)
	cachedToken, err := model.GetTokenByKey(k.Key, false)
	require.NoError(t, err)
	require.Equal(t, balance, u.Quota)
	require.Equal(t, balance, k.RemainQuota)
	require.Equal(t, 25000-17, k.UsedQuota)
	require.Equal(t, 25000, u.UsedQuota)
	require.Equal(t, 1, u.RequestCount)
	require.Equal(t, balance, cachedUser.Quota)
	require.Equal(t, balance, cachedToken.RemainQuota)
	require.Equal(t, k.UsedQuota, cachedToken.UsedQuota)
	require.Len(t, logs, 1)
	require.Len(t, items, 1)
	require.Equal(t, 25000, logs[0].Quota)
	require.EqualValues(t, 25000, items[0].SettlementAmount)
	require.Equal(t, logs[0].Id, items[0].LogId)
	t.Logf("after replay SQL=%d/%d Redis=%d/%d logs=%d bills=%d", u.Quota, k.RemainQuota, cachedUser.Quota, cachedToken.RemainQuota, len(logs), len(items))
}

func TestViolationFeeRefundLockOrder(t *testing.T) {
	if os.Getenv("ASSET_TEST_MYSQL_DSN") == "" && os.Getenv("ASSET_TEST_POSTGRES_DSN") == "" {
		t.Skip("requires row locks on an isolated MySQL or PostgreSQL database")
	}
	charge, refund := setupViolationFeeWithRefund(t)
	db := model.DB
	// Pause the charge while it holds users. Release it when the refund
	// attempts its wallet update, or after it has already locked tokens
	// (the old reversed order). Both transactions execute real SQL.
	locked, resume := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	var release sync.Once
	signal := func() { release.Do(func() { close(resume) }) }
	require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:hold-fee-wallet", func(tx *gorm.DB) {
		if tx.Statement.Table == "users" && first.CompareAndSwap(false, true) {
			close(locked)
			select {
			case <-resume:
			case <-time.After(5 * time.Second):
				tx.AddError(errors.New("refund did not reach first lock"))
			}
		}
	}))
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:refund-wallet", func(tx *gorm.DB) {
		if tx.Statement.Table == "users" && first.Load() {
			signal()
		}
	}))
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:refund-token", func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" && tx.Statement.Clauses["FOR"].Expression != nil && first.Load() {
			signal()
		}
	}))
	done := make(chan bool, 1)
	go func() { done <- charge() }()
	select {
	case <-locked:
	case <-done:
		t.Fatal("fee did not lock wallet")
	case <-time.After(8 * time.Second):
		signal()
		<-done
		t.Fatal("timeout waiting for fee")
	}
	err := model.RefundTaskSubmission(t.Context(), refund.RequestID)
	charged := <-done
	require.NoError(t, err)
	require.True(t, charged)
	checkViolationFeeWithRefund(t, charge, refund)
}

func TestViolationFeeRefundCommitReplyLost(t *testing.T) {
	for _, mode := range []string{"fee-intent", "fee-post", "refund"} {
		t.Run(mode, func(t *testing.T) {
			charge, refund := setupViolationFeeWithRefund(t)
			db := model.DB
			lost := db.Session(&gorm.Session{NewDB: true, Context: context.Background()})
			lost.Statement.ConnPool = &imageCommitReplyLoss{ConnPool: db.Statement.ConnPool, committed: true}
			defer func() { model.DB, model.LOG_DB = db, db }()
			if mode == "fee-post" {
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:block-token", func(tx *gorm.DB) {
					if tx.Statement.Table == "tokens" {
						tx.AddError(errors.New("injected token write failure"))
					}
				}))
				require.False(t, charge())
				require.NoError(t, db.Callback().Update().Remove("test:block-token"))
			}
			if mode != "refund" {
				require.NoError(t, model.RefundTaskSubmission(t.Context(), refund.RequestID))
			} else {
				require.True(t, charge())
			}
			waitForRelayTaskTestWorkers(t)
			model.DB, model.LOG_DB = lost, lost
			switch mode {
			case "fee-intent":
				require.False(t, charge())
			case "fee-post":
				require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
			case "refund":
				require.NoError(t, model.RefundTaskSubmission(t.Context(), refund.RequestID))
			}
			waitForRelayTaskTestWorkers(t)
			model.DB, model.LOG_DB = db, db
			var u model.User
			require.NoError(t, db.First(&u, refund.UserID).Error)
			if mode == "fee-intent" {
				require.Equal(t, 100017, u.Quota)
			} else {
				require.Equal(t, 75017, u.Quota)
			}
			checkViolationFeeWithRefund(t, charge, refund)
		})
	}
}
