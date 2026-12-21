package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func singleConnectionBillingDB(t *testing.T, models ...any) *gorm.DB {
	t.Helper()
	prev, prevLog := DB, LOG_DB
	t.Cleanup(func() { DB, LOG_DB = prev, prevLog; InitColForTest() })
	db := testdb.AssetOpener(t, filepath.Join(t.TempDir(), "records.db"))()
	DB, LOG_DB = db, db
	InitColForTest()
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(models...))
	return db
}

func TestBillingWorkingSetMixedEvents(t *testing.T) {
	db := singleConnectionBillingDB(t, &Log{}, &Task{}, &BillingUsageItem{}, &AccountLedgerEntry{}, &BillingStatement{}, &BillingStatementSummary{}, &BillingStatementAdjustment{}, &BillingStatementEvent{})
	const month = "2026-10"
	at := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC).Unix()
	const n = billingReadBatch + 3
	const uid = 41
	require.NoError(t, db.Create(&Task{UserId: uid, ChannelId: 8, TaskID: "image-release", PrivateData: TaskPrivateData{AsyncImage: true}}).Error)
	// A full page of filtered events must not end the read.
	var logs []Log
	for range billingReadBatch {
		logs = append(logs, Log{UserId: uid, Type: LogTypeConsume, CreatedAt: at + 1, Quota: 999, Other: `{"billing_source":"user_owned_provider"}`})
	}
	var posted []BillingUsageItem
	var ledger []AccountLedgerEntry
	for i := range n {
		if i == 2 {
			// This signed refund lies inside the legacy ID range but has
			// already been classified. It must be counted exactly once.
			logs = append(logs, Log{UserId: uid, Type: LogTypeRefund, CreatedAt: at, ModelName: "m", Quota: 3, Other: `{"task_id":"image-release","reservation_only":false}`})
		}
		posted = append(posted, BillingUsageItem{UserId: uid, LogId: 10000 + i, BilledAt: at, BillingMonth: month, BillingDate: "2026-10-05", ModelName: "m", BillingMode: "posted", OriginalAmount: 4, SettlementAmount: 4})
		logs = append(logs, Log{UserId: uid, Type: LogTypeConsume, CreatedAt: at, ModelName: "m", Quota: 10, PromptTokens: 12, Other: `{"billing_mode":"raw","cache_tokens":2}`})
		logs = append(logs, Log{UserId: uid, Type: LogTypeRefund, CreatedAt: at, ChannelId: 8, ModelName: "m", Quota: 99, Other: `{"task_id":"image-release"}`})
		ledger = append(ledger, AccountLedgerEntry{UserId: uid, LogId: 20000 + i, OccurredAt: at, LedgerMonth: month, LedgerDate: "2026-10-05", ModelName: "m", EntryType: AccountLedgerEntryTypeRefund, Amount: 1})
	}
	logs = append(logs, Log{UserId: uid, Type: LogTypeRefund, CreatedAt: at, ChannelId: 9, ModelName: "m", Quota: 5, Other: `{"task_id":"image-release"}`})
	require.NoError(t, db.CreateInBatches(&logs, 32).Error)
	require.NoError(t, db.CreateInBatches(&posted, 32).Error)
	require.NoError(t, db.CreateInBatches(&ledger, 32).Error)
	require.NoError(t, db.Create(&Log{UserId: 999, Type: LogTypeConsume, CreatedAt: at, ModelName: "m", Quota: 9999}).Error)
	var ids []int
	for _, row := range posted {
		ids = append(ids, row.Id)
	}
	for _, row := range logs[billingReadBatch:] {
		ids = append(ids, -2*row.Id)
	}
	for _, row := range ledger {
		ids = append(ids, -2*row.Id+1)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(ids)))
	filter := BillingUsageItemQuery{UserId: uid, BillingMonth: month, Limit: 401}
	for off := 0; off < len(ids); off += filter.Limit {
		filter.Offset = off
		rows, err := GetBillingUsageItems(filter)
		require.NoError(t, err)
		require.Len(t, rows, min(filter.Limit, len(ids)-off))
		for i, row := range rows {
			require.Equal(t, ids[off+i], row.Id)
			require.Equal(t, uid, row.UserId)
		}
	}
	filter.Offset = math.MaxInt
	empty, err := GetBillingUsageItems(filter)
	require.NoError(t, err)
	require.Empty(t, empty)
	totals, err := GetBillingUsageTotals(filter)
	require.NoError(t, err)
	require.EqualValues(t, n*13-8, totals.SettlementAmount)
	require.EqualValues(t, n*2, totals.RequestCount)
	require.EqualValues(t, n*10, totals.InputTokens)
	require.EqualValues(t, n*2, totals.CacheReadTokens)
	rows, err := GetBillingBreakdownRows(BillingBreakdownQuery{UserId: uid, Month: month})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, totals.SettlementAmount, rows[0].SettlementAmount)
	require.Equal(t, "ratio", rows[0].BillingMode)
	for range 2 {
		bill, details, err := GenerateMonthlyBillingStatement(uid, month)
		require.NoError(t, err)
		require.Len(t, details, 1)
		require.EqualValues(t, 1, bill.Revision)
		require.Equal(t, totals.SettlementAmount, bill.SettlementAmount)
		require.EqualValues(t, n+8, bill.RefundAmount)
		require.Zero(t, bill.DifferenceAmount)
	}
	var events int64
	require.NoError(t, db.Model(&BillingStatementEvent{}).Count(&events).Error)
	require.EqualValues(t, 1, events)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = GetBillingBreakdownRowsContext(ctx, BillingBreakdownQuery{UserId: uid})
	require.ErrorIs(t, err, context.Canceled)
}

func TestDashboardFlushDoesNotBlockWritersOrLoseDeltas(t *testing.T) {
	db := singleConnectionBillingDB(t, &QuotaData{}, &QuotaFlushReceipt{})
	t.Setenv("DASHBOARD_RETRY_DIR", t.TempDir())
	CacheQuotaDataLock.Lock()
	old := CacheQuotaData
	CacheQuotaData = make(map[string]*QuotaData)
	CacheQuotaDataLock.Unlock()
	t.Cleanup(func() { CacheQuotaDataLock.Lock(); CacheQuotaData = old; CacheQuotaDataLock.Unlock() })
	blocked, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:delay", func(q *gorm.DB) {
		if q.Statement.Table == "quota_data" && first.CompareAndSwap(false, true) {
			close(blocked)
			<-release
			q.AddError(errors.New("injected write failure"))
		}
	}))
	delta := QuotaDataLogParams{UserID: 42, CreatedAt: 7201, ModelName: "m", Quota: 7, CacheReadTokens: 2, CacheWriteTokens: 1, TokenUsed: 9}
	LogQuotaData(delta)
	var wg sync.WaitGroup
	wg.Go(SaveQuotaDataCache)
	select {
	case <-blocked:
	case <-time.After(3 * time.Second):
		close(release)
		wg.Wait()
		t.Fatal("write did not start")
	}
	writerDone := make(chan struct{})
	wg.Go(func() { LogQuotaData(delta); close(writerDone) })
	select {
	case <-writerDone:
	case <-time.After(time.Second):
		t.Error("SQL blocked the dashboard writer")
	}
	wg.Go(SaveQuotaDataCache)
	close(release)
	wg.Wait()
	const workers = 40
	for range workers {
		wg.Go(func() { LogQuotaData(delta) })
	}
	wg.Wait()
	for range 3 {
		wg.Go(func() { saveQuotaDataCache(time.Now().Add(time.Hour)) })
	}
	wg.Wait()
	var rows []QuotaData
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, workers+2, rows[0].Count)
	require.Equal(t, 7*(workers+2), rows[0].Quota)
	require.Equal(t, 3*(workers+2), rows[0].CacheTokenUsed)
	require.Equal(t, 9*(workers+2), rows[0].TokenUsed)
}

func TestBillingWorkingSetSummaryRollbackAndReissue(t *testing.T) {
	db := singleConnectionBillingDB(t, &Log{}, &BillingUsageItem{}, &AccountLedgerEntry{}, &BillingStatement{}, &BillingStatementSummary{}, &BillingStatementAdjustment{}, &BillingStatementEvent{})
	const n = billingReadBatch + 1
	const month = "2026-10"
	at := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC).Unix()
	var logs []Log
	for i := range n {
		logs = append(logs, Log{UserId: 1, CreatedAt: at, Quota: 2, Type: LogTypeConsume, ModelName: fmt.Sprintf("m-%03d", i)})
	}
	require.NoError(t, db.CreateInBatches(&logs, 32).Error)
	q := BillingBreakdownQuery{UserId: 1, Month: month, Offset: n - 1, Limit: 3}
	page, err := GetBillingBreakdownRows(q)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, logs[n-1].ModelName, page[0].ModelName)
	q.Offset = math.MaxInt
	page, err = GetBillingBreakdownRows(q)
	require.NoError(t, err)
	require.NotNil(t, page)
	require.Empty(t, page)

	original, _, err := GenerateMonthlyBillingStatement(1, month)
	require.NoError(t, err)
	require.EqualValues(t, n*2, original.SettlementAmount)
	require.NoError(t, db.Model(&logs[0]).Update("quota", 3).Error)
	var writes atomic.Int32
	injected := errors.New("fail final summary batch")
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:fail_final_batch", func(q *gorm.DB) {
		if q.Statement.Table == "billing_statement_summaries" && writes.Add(1) == 2 {
			q.AddError(injected)
		}
	}))
	_, _, err = GenerateMonthlyBillingStatement(1, month)
	require.ErrorIs(t, err, injected)
	kept, err := GetBillingStatementByNo(original.StatementNo, 1)
	require.NoError(t, err)
	require.Equal(t, original.Revision, kept.Revision)
	require.Equal(t, original.SettlementAmount, kept.SettlementAmount)
	items, err := GetBillingStatementSummaries(original.StatementNo)
	require.NoError(t, err)
	require.Len(t, items, n)
	for _, row := range items {
		require.EqualValues(t, 2, row.SettlementAmount)
	}

	// One connection forces a complete cursor close before the next read
	// or write can run. Both callers must see one and the same new revision.
	var wg sync.WaitGroup
	var bills [2]BillingStatement
	var errs [2]error
	for i := range bills {
		wg.Go(func() { bills[i], _, errs[i] = GenerateMonthlyBillingStatement(1, month) })
	}
	wg.Wait()
	for i := range bills {
		require.NoError(t, errs[i])
		require.EqualValues(t, 2, bills[i].Revision)
		require.EqualValues(t, n*2+1, bills[i].SettlementAmount)
	}
	var count int64
	require.NoError(t, db.Model(&BillingStatementEvent{}).Where("statement_no = ?", original.StatementNo).Count(&count).Error)
	require.EqualValues(t, 2, count)
}
