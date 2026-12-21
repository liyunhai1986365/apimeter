package model

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Run each workload in a separate process. Only measure MySQL status counters
// on an isolated server. The same fixture runs against the pre-change revision.
func TestBillingMemoryLoad(t *testing.T) {
	mode := os.Getenv("BILLING_MEMORY_LOAD")
	if mode == "" {
		t.Skip("opt-in: statement, breakdown, fallback or parallel")
	}
	require.Contains(t, []string{"statement", "breakdown", "fallback", "parallel"}, mode)
	n := common.GetEnvOrDefault("BILLING_MEMORY_ROWS", 8192)
	require.Positive(t, n)
	oldMain, oldLog := DB, LOG_DB
	t.Cleanup(func() { DB, LOG_DB = oldMain, oldLog; InitColForTest() })
	db := testdb.AssetOpener(t, filepath.Join(t.TempDir(), "billing.db"))()
	DB, LOG_DB = db, db
	InitColForTest()
	pool, err := db.DB()
	require.NoError(t, err)
	workers := 1
	if mode == "parallel" {
		workers = 2
	}
	pool.SetMaxOpenConns(workers)
	require.NoError(t, db.AutoMigrate(&Log{}, &BillingUsageItem{}, &AccountLedgerEntry{}, &BillingStatement{}, &BillingStatementSummary{}, &BillingStatementAdjustment{}, &BillingStatementEvent{}))
	const month = "2026-10"
	at := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC).Unix()
	other := `{"group_ratio":0.5,"padding":"` + strings.Repeat("x", 8192) + `"}`
	for i := 0; i < n; i += 64 {
		var logs []Log
		var posted []BillingUsageItem
		for j := i; j < min(i+64, n); j++ {
			if mode == "breakdown" {
				posted = append(posted, BillingUsageItem{UserId: 7, LogId: j + 1, BilledAt: at + int64(j), BillingDate: "2026-10-05", BillingMonth: month, ModelName: "billing-test", Group: "default", GroupRatio: 0.5, InputTokens: 12, OriginalAmount: 20, DiscountAmount: 10, SettlementAmount: 10, PriceSnapshot: other})
			} else {
				logs = append(logs, Log{UserId: 7, CreatedAt: at + int64(j), Type: LogTypeConsume, ModelName: "billing-test", Group: "default", Quota: 10, PromptTokens: 12, Other: other})
			}
		}
		if len(logs) > 0 {
			require.NoError(t, db.Create(&logs).Error)
		} else {
			require.NoError(t, db.Create(&posted).Error)
		}
	}
	var reads, writes atomic.Int64
	countRead := func(tx *gorm.DB) {
		if !tx.DryRun {
			reads.Add(1)
		}
	}
	countWrite := func(tx *gorm.DB) {
		if !tx.DryRun {
			writes.Add(1)
		}
	}
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:billing_reads", countRead))
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:billing_rows", countRead))
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:billing_create", countWrite))
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("test:billing_delete", countWrite))
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:billing_update", countWrite))
	status := func() (int64, int64) {
		if db.Dialector.Name() != "mysql" {
			return 0, 0
		}
		var k string
		var rows, sent int64
		require.NoError(t, pool.QueryRow("SHOW GLOBAL STATUS LIKE 'Innodb_rows_read'").Scan(&k, &rows))
		require.NoError(t, pool.QueryRow("SHOW GLOBAL STATUS LIKE 'Bytes_sent'").Scan(&k, &sent))
		return rows, sent
	}
	rows0, sent0 := status()
	var usage syscall.Rusage
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))
	setup := usage.Maxrss
	start := time.Now()
	var count, settled, input, original int64
	if mode == "statement" {
		bill, summaries, err := GenerateMonthlyBillingStatement(7, month)
		require.NoError(t, err)
		require.Len(t, summaries, 1)
		require.Zero(t, bill.DifferenceAmount)
		count, settled, input, original = bill.RequestCount, bill.SettlementAmount, bill.InputTokens, bill.OriginalAmount
	} else {
		query := BillingBreakdownQuery{UserId: 7, Month: month}
		var results [2][]BillingBreakdownRow
		var errs [2]error
		if workers == 1 {
			results[0], errs[0] = GetBillingBreakdownRows(query)
		} else {
			var wg sync.WaitGroup
			begin := make(chan struct{})
			for i := range workers {
				wg.Go(func() {
					<-begin
					results[i], errs[i] = GetBillingBreakdownRows(query)
				})
			}
			close(begin)
			wg.Wait()
		}
		for i := range workers {
			require.NoError(t, errs[i])
			require.Len(t, results[i], 1)
			require.Equal(t, results[0], results[i])
		}
		r := results[0][0]
		count, settled, input, original = r.RequestCount, r.SettlementAmount, r.InputTokens, r.OriginalAmount
	}
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))
	rows1, sent1 := status()
	require.EqualValues(t, n, count)
	require.EqualValues(t, n*10, settled)
	require.EqualValues(t, n*12, input)
	require.EqualValues(t, n*20, original)
	t.Logf("mode=%s rows=%d setupMiB=%.2f peakMiB=%.2f allocMiB=%.2f elapsedMs=%.2f reads=%d writes=%d innodbRows=%d bytesSent=%d", mode, n, float64(setup)/1024, float64(usage.Maxrss)/1024, float64(after.TotalAlloc-before.TotalAlloc)/(1<<20), float64(elapsed.Microseconds())/1e3, reads.Load(), writes.Load(), rows1-rows0, sent1-sent0)
}

// Run this opt-in test alone in a fresh process on either revision. The delay
// is injected after the flush has detached its data (or acquired the old lock).
func TestDashboardFlushLatencyLoad(t *testing.T) {
	if os.Getenv("DASHBOARD_FLUSH_LOAD") == "" {
		t.Skip("opt-in blocked flush comparison")
	}
	old := DB
	t.Cleanup(func() { DB = old })
	DB = testdb.AssetOpener(t, filepath.Join(t.TempDir(), "dashboard.db"))()
	require.NoError(t, DB.AutoMigrate(&QuotaData{}, &QuotaFlushReceipt{}))
	blocked := make(chan struct{})
	require.NoError(t, DB.Callback().Create().Before("gorm:create").Register("test:stall", func(tx *gorm.DB) {
		if tx.Statement.Table != "quota_data" {
			return
		}
		close(blocked)
		time.Sleep(250 * time.Millisecond)
	}))
	param := QuotaDataLogParams{UserID: 33, ModelName: "test", CreatedAt: 3600, Quota: 2}
	LogQuotaData(param)
	done := make(chan struct{})
	go func() {
		defer close(done)
		SaveQuotaDataCache()
	}()
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("flush failed to start")
	}
	start := time.Now()
	LogQuotaData(param)
	wait := time.Since(start)
	<-done
	SaveQuotaDataCache()
	var row QuotaData
	require.NoError(t, DB.First(&row).Error)
	require.Equal(t, 2, row.Count)
	require.Equal(t, 4, row.Quota)
	t.Logf("stallMs=250 writerWaitUs=%d", wait.Microseconds())
}
