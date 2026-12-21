package model

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Commit a projection on a second connection after the raw scan, before
// the legacy classification (or the overflow reread). Neither the current
// read nor a later read may lose the refund or count it twice.
func TestBillingRefundProjectionDuringRead(t *testing.T) {
	for _, n := range []int{255, 256, 257, 512, 513} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			db := singleConnectionBillingDB(t, &Log{}, &BillingUsageItem{}, &Task{}, &AccountLedgerEntry{})
			if db.Dialector.Name() == "sqlite" {
				require.NoError(t, db.Exec("PRAGMA journal_mode=WAL").Error)
			}
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(2)
			logs := make([]Log, n)
			for i := range logs {
				logs[i] = Log{UserId: 88, Type: LogTypeRefund, CreatedAt: 1791024000, Quota: 12, ModelName: "same-model", Other: fmt.Sprintf(`{"task_id":"video-%d"}`, i)}
			}
			require.NoError(t, db.CreateInBatches(&logs, 24).Error)
			query := BillingBreakdownQuery{UserId: 88, Month: "2026-10"}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			amount := func() int64 {
				rows, err := GetBillingBreakdownRowsContext(ctx, query)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				return rows[0].SettlementAmount
			}
			want := int64(-n * 12)
			require.Equal(t, want, amount())
			var injected atomic.Bool
			write := func(q *gorm.DB) {
				if injected.CompareAndSwap(false, true) {
					// The reader is paused at the batch boundary and still owns
					// its connection. Wait until the writer actually commits.
					done := make(chan error, 1)
					go func() { done <- projectFundingLog(db.WithContext(ctx), &logs[0]) }()
					if err := <-done; err != nil {
						q.AddError(err)
					}
				}
			}
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:project", func(q *gorm.DB) {
				if q.Statement.Table == "logs" {
					write(q)
				}
			}))
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:classify", func(q *gorm.DB) {
				if q.Statement.Table == "tasks" {
					write(q)
				}
			}))
			require.Equal(t, want, amount())
			require.True(t, injected.Load())
			query.NoPagination = true
			require.Equal(t, want, amount())
			filter := BillingUsageItemQuery{UserId: 88, BillingMonth: query.Month, Limit: 500}
			totals, err := GetBillingUsageTotals(filter)
			require.NoError(t, err)
			require.Equal(t, want, totals.SettlementAmount)
			var sum int64
			for filter.Offset < n {
				items, err := GetBillingUsageItems(filter)
				require.NoError(t, err)
				require.Len(t, items, min(500, n-filter.Offset))
				for _, item := range items {
					sum += item.SettlementAmount
				}
				filter.Offset += len(items)
			}
			require.Equal(t, want, sum)
		})
	}
}
