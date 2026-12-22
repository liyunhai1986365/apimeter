package model

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"

	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Inject the error after the real driver has committed the outer transaction,
// not between two statements while rollback is still possible.
type lostQuotaAckPool struct {
	gorm.ConnPool
	pool *sql.DB
	lost atomic.Bool
}

func (p *lostQuotaAckPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &lostQuotaAckTx{tx, p}, nil
}

type lostQuotaAckTx struct {
	*sql.Tx
	pool *lostQuotaAckPool
}

func (tx *lostQuotaAckTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.pool.lost.CompareAndSwap(false, true) {
		return errors.New("commit acknowledgement lost")
	}
	return nil
}

func dashboardRetryDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := singleConnectionBillingDB(t, &QuotaData{}, &SystemTask{})
	t.Setenv("DASHBOARD_RETRY_DIR", t.TempDir())
	old, oldRetry, oldKeys := CacheQuotaData, quotaRetry, quotaCacheKeys
	t.Cleanup(func() { CacheQuotaData, quotaRetry, quotaCacheKeys = old, oldRetry, oldKeys })
	CacheQuotaData = make(map[string]*QuotaData)
	quotaRetry = quotaRetryState{}
	return db
}

func TestDashboardAmbiguousCommit(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "insert"
		if existing {
			name = "increment"
		}
		t.Run(name, func(t *testing.T) {
			db := dashboardRetryDB(t)
			pool, err := db.DB()
			require.NoError(t, err)
			delta := QuotaDataLogParams{UserID: 1, ModelName: "x", CreatedAt: 3600, Quota: 20, TokenUsed: 42}
			if existing {
				require.NoError(t, db.Create(&QuotaData{UserID: 1, ModelName: "x", CreatedAt: 3600}).Error)
			}
			fault := &lostQuotaAckPool{ConnPool: db.Statement.ConnPool, pool: pool}
			DB = db.Session(&gorm.Session{NewDB: true, Context: t.Context()})
			DB.Statement.ConnPool = fault
			var blocked atomic.Bool
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:receipt_read_failure", func(q *gorm.DB) {
				if q.Statement.Table == "system_tasks" && fault.lost.Load() && blocked.CompareAndSwap(false, true) {
					q.AddError(errors.New("receipt temporarily unavailable"))
				}
			}))
			LogQuotaData(delta)
			now := time.Now()
			saveQuotaDataCache(now)
			require.True(t, fault.lost.Load())
			require.True(t, blocked.Load())
			var first QuotaData
			require.NoError(t, db.First(&first).Error)
			require.Equal(t, 1, first.Count)
			require.Equal(t, 20, first.Quota)
			files, err := os.ReadDir(quotaRetryDir())
			require.NoError(t, err)
			require.Len(t, files, 1)
			// Restart with only the durable retry file and DB receipt.
			DB = db
			quotaRetry = quotaRetryState{}
			SaveQuotaDataCache()
			SaveQuotaDataCache()
			var final QuotaData
			require.NoError(t, db.First(&final).Error)
			require.Equal(t, 1, final.Count)
			require.Equal(t, 20, final.Quota)
			require.Equal(t, 42, final.TokenUsed)
			LogQuotaData(delta)
			SaveQuotaDataCache()
			require.NoError(t, db.First(&final).Error)
			require.Equal(t, 2, final.Count)
			require.Equal(t, 40, final.Quota)
			files, err = os.ReadDir(quotaRetryDir())
			require.NoError(t, err)
			require.Empty(t, files)
			var receipts int64
			require.NoError(t, db.Model(&SystemTask{}).Where("type = ?", systemTaskTypeQuotaReceipt).Count(&receipts).Error)
			require.Zero(t, receipts)
		})
	}
}

func TestDashboardBackoffSpillAndRecovery(t *testing.T) {
	db := dashboardRetryDB(t)
	quotaCacheKeys = func() int { return quotaBatchSize }
	var attempts atomic.Int32
	var down atomic.Bool
	down.Store(true)
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:blocked", func(q *gorm.DB) {
		if q.Statement.Table == "quota_data" && down.Load() && attempts.Add(1)%2 == 0 {
			q.AddError(errors.New("write failed midway"))
		}
	}))
	const n = quotaBatchSize * 2
	for i := range n {
		LogQuotaData(QuotaDataLogParams{UserID: i + 1, CreatedAt: 3600, Quota: 10})
	}
	files, err := os.ReadDir(quotaRetryDir())
	require.NoError(t, err)
	require.NotEmpty(t, files)
	now := time.Now()
	saveQuotaDataCache(now)
	require.Empty(t, CacheQuotaData)
	require.Empty(t, quotaRetry.memory)
	require.Equal(t, time.Minute, quotaRetry.delay)
	var rows int64
	require.NoError(t, db.Model(&QuotaData{}).Count(&rows).Error)
	require.Zero(t, rows)
	before := attempts.Load()
	for i := range 2 {
		LogQuotaData(QuotaDataLogParams{UserID: i + 1, CreatedAt: 3600, Quota: 10})
	}
	saveQuotaDataCache(now.Add(time.Second))
	require.Equal(t, before, attempts.Load())
	saveQuotaDataCache(now.Add(time.Minute))
	require.Equal(t, 2*time.Minute, quotaRetry.delay)
	down.Store(false)
	saveQuotaDataCache(now.Add(time.Hour))
	require.Zero(t, quotaRetry.delay)
	var result struct{ Count, Quota int }
	require.NoError(t, db.Model(&QuotaData{}).Select("SUM(count) AS count,SUM(quota) AS quota").Scan(&result).Error)
	require.Equal(t, n+2, result.Count)
	require.Equal(t, 10*n+20, result.Quota)
}

func TestDashboardSpoolUnavailable(t *testing.T) {
	db := dashboardRetryDB(t)
	dir := quotaRetryDir()
	bad := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(bad, []byte("file"), 0600))
	t.Setenv("DASHBOARD_RETRY_DIR", bad)
	LogQuotaData(QuotaDataLogParams{UserID: 7, CreatedAt: 3600, Quota: 10})
	SaveQuotaDataCache()
	var got QuotaData
	require.NoError(t, db.First(&got).Error)
	require.Equal(t, 10, got.Quota)
}

func TestDashboardReceiptConcurrentReplay(t *testing.T) {
	db := dashboardRetryDB(t)
	pool, err := db.DB()
	require.NoError(t, err)
	if db.Dialector.Name() != "sqlite" {
		pool.SetMaxOpenConns(4)
	}
	batch := quotaBatch{id: common.GetUUID(), rows: []*QuotaData{{UserID: 7, CreatedAt: 3600, Count: 1, Quota: 20}}}
	done := make(chan error, 4)
	for range 4 {
		go func() { done <- batch.apply(db, "") }()
	}
	for range 4 {
		require.NoError(t, <-done)
	}
	var got []QuotaData
	require.NoError(t, db.Find(&got).Error)
	require.Len(t, got, 1)
	require.Equal(t, 20, got[0].Quota)
	require.Equal(t, 1, got[0].Count)
}

func TestDashboardDamagedRetryFile(t *testing.T) {
	db := dashboardRetryDB(t)
	path := filepath.Join(quotaRetryDir(), common.GetUUID()+".json")
	require.NoError(t, os.WriteFile(path, []byte("[null]"), 0600))
	LogQuotaData(QuotaDataLogParams{UserID: 2, CreatedAt: 3600, Quota: 10})
	SaveQuotaDataCache()
	var got QuotaData
	require.NoError(t, db.First(&got).Error)
	require.Equal(t, 10, got.Quota)
	require.FileExists(t, path)
}

func TestDashboardDualFailureCoalescesUnattemptedEvents(t *testing.T) {
	for _, mode := range []string{"database-first", "disk-first"} {
		t.Run(mode, func(t *testing.T) {
			db := dashboardRetryDB(t)
			dir := quotaRetryDir()
			bad := filepath.Join(dir, "file")
			require.NoError(t, os.WriteFile(bad, []byte("file"), 0600))
			t.Setenv("DASHBOARD_RETRY_DIR", bad)
			down := true
			require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:dual_failure", func(q *gorm.DB) {
				if down && q.Statement.Table == "quota_data" {
					q.AddError(errors.New("database unavailable"))
				}
			}))
			now := time.Now()
			var first string
			for i := range 64 {
				LogQuotaData(QuotaDataLogParams{UserID: 7, CreatedAt: 3600, Quota: 7, TokenUsed: 11, CacheReadTokens: 2})
				// Include both backoff and actual attempts.
				saveQuotaDataCache(now.Add(time.Duration(i/4) * time.Hour))
				require.Len(t, quotaRetry.memory, 1)
				if i == 0 {
					first = quotaRetry.memory[0].id
				}
				require.Equal(t, first, quotaRetry.memory[0].id)
				require.Equal(t, 7, quotaRetry.memory[0].rows[0].Quota)
			}
			require.Len(t, CacheQuotaData, 1)
			if mode == "disk-first" {
				t.Setenv("DASHBOARD_RETRY_DIR", dir)
				saveQuotaDataCache(now.Add(17 * time.Hour))
				require.Empty(t, quotaRetry.memory)
				require.Empty(t, CacheQuotaData)
			}
			down = false
			for range 2 {
				saveQuotaDataCache(now.Add(19 * time.Hour))
			}
			require.Empty(t, quotaRetry.memory)
			require.Empty(t, CacheQuotaData)
			var rows []QuotaData
			require.NoError(t, db.Find(&rows).Error)
			require.Len(t, rows, 1)
			require.Equal(t, 64, rows[0].Count)
			require.Equal(t, 448, rows[0].Quota)
			require.Equal(t, 704, rows[0].TokenUsed)
			require.Equal(t, 128, rows[0].CacheReadTokens)
		})
	}
}
