package model

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestStatisticsBatchLostCommitAndRestart(t *testing.T) {
	resetBatchUpdateTestState(t)
	t.Setenv("DASHBOARD_RETRY_DIR", t.TempDir())
	old := DB
	t.Cleanup(func() { DB = old })
	db := testdb.AssetOpener(t, filepath.Join(t.TempDir(), "stats.db"))()
	DB = db
	require.NoError(t, db.AutoMigrate(&User{}, &Channel{}, &QuotaFlushReceipt{}))
	common.BatchUpdateEnabled = true
	require.NoError(t, db.Create(&User{Id: 1, Username: "stats", Quota: 100}).Error)
	require.NoError(t, db.Create(&Channel{Id: 1, Name: "stats", Key: "fake"}).Error)
	pool, err := db.DB()
	require.NoError(t, err)
	fault := &lostQuotaAckPool{ConnPool: db.Statement.ConnPool, pool: pool}
	DB = db.Session(&gorm.Session{NewDB: true, Context: t.Context()})
	DB.Statement.ConnPool = fault
	blocked := false
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:statistics_receipt", func(q *gorm.DB) {
		if q.Statement.Table == "quota_flush_receipts" && !blocked && fault.lost.Load() {
			blocked = true
			q.AddError(errors.New("receipt unavailable"))
		}
	}))
	UpdateUserUsedQuotaAndRequestCount(1, 30)
	UpdateChannelUsedQuota(1, 30)
	batchUpdate()
	require.True(t, fault.lost.Load())
	require.True(t, blocked)
	dir := filepath.Join(quotaRetryDir(), "statistics")
	pending, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	DB = db
	var workers sync.WaitGroup
	for range 8 {
		workers.Add(1)
		go func() { defer workers.Done(); UpdateUserUsedQuotaAndRequestCount(1, 2); UpdateChannelUsedQuota(1, 2) }()
	}
	workers.Wait()
	for range 2 {
		workers.Add(1)
		go func() { defer workers.Done(); FlushUsageStatistics() }()
	}
	workers.Wait()
	var u User
	var ch Channel
	require.NoError(t, db.First(&u, 1).Error)
	require.NoError(t, db.First(&ch, 1).Error)
	require.Equal(t, 100, u.Quota)
	require.Equal(t, 46, u.UsedQuota)
	require.Equal(t, 9, u.RequestCount)
	require.EqualValues(t, 46, ch.UsedQuota)
	pending, err = os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestStatisticsSpoolUnavailable(t *testing.T) {
	for _, mode := range []string{"healthy-db", "lost-ack", "spool-recovers"} {
		t.Run(mode, func(t *testing.T) {
			resetBatchUpdateTestState(t)
			previous := unstoredUsage
			unstoredUsage = nil
			t.Cleanup(func() { unstoredUsage = previous })
			dir := t.TempDir()
			bad := filepath.Join(dir, "file")
			require.NoError(t, os.WriteFile(bad, []byte("invalid directory"), 0600))
			t.Setenv("DASHBOARD_RETRY_DIR", bad)
			db := singleConnectionBillingDB(t, &User{}, &Channel{}, &QuotaFlushReceipt{})
			common.BatchUpdateEnabled = true
			require.NoError(t, db.Create(&User{Id: 1, Username: "stats", Quota: 100}).Error)
			require.NoError(t, db.Create(&Channel{Id: 1, Name: "stats", Key: "fake"}).Error)
			if mode != "healthy-db" {
				pool, err := db.DB()
				require.NoError(t, err)
				fault := &lostQuotaAckPool{ConnPool: db.Statement.ConnPool, pool: pool}
				DB = db.Session(&gorm.Session{NewDB: true, Context: t.Context()})
				DB.Statement.ConnPool = fault
				blocked := false
				require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:statistics_no_spool", func(q *gorm.DB) {
					if q.Statement.Table == "quota_flush_receipts" && !blocked && fault.lost.Load() {
						blocked = true
						q.AddError(errors.New("receipt unavailable"))
					}
				}))
			}
			update := func(n int) { UpdateUserUsedQuotaAndRequestCount(1, n); UpdateChannelUsedQuota(1, n) }
			check := func(quota, requests int) {
				t.Helper()
				var u User
				var ch Channel
				require.NoError(t, db.First(&u, 1).Error)
				require.NoError(t, db.First(&ch, 1).Error)
				require.Equal(t, 100, u.Quota)
				require.Equal(t, quota, u.UsedQuota)
				require.EqualValues(t, quota, ch.UsedQuota)
				require.Equal(t, requests, u.RequestCount)
			}
			update(30)
			FlushUsageStatistics()
			if mode == "healthy-db" {
				require.Nil(t, unstoredUsage)
				check(30, 1)
			} else {
				require.NotNil(t, unstoredUsage)
				var count int64
				require.NoError(t, db.Model(&QuotaFlushReceipt{}).Where("batch_id = ?", unstoredUsage.id).Count(&count).Error)
				require.EqualValues(t, 1, count)
				DB = db
			}
			if mode == "spool-recovers" {
				t.Setenv("DASHBOARD_RETRY_DIR", dir)
			}
			update(5)
			var wg sync.WaitGroup
			for range 2 {
				wg.Add(1)
				go func() { defer wg.Done(); FlushUsageStatistics() }()
			}
			wg.Wait()
			require.Nil(t, unstoredUsage)
			check(35, 2)
			var count int64
			require.NoError(t, db.Model(&QuotaFlushReceipt{}).Count(&count).Error)
			require.Zero(t, count)
		})
	}
}
