package model

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestQuotaReceiptIsolationAndRollback(t *testing.T) {
	db := singleConnectionBillingDB(t, &SystemTask{}, &User{}, &QuotaData{})
	require.NoError(t, db.Create(&User{Id: 1, Username: "stats", Quota: 500}).Error)
	job, err := CreateSystemTask(SystemTaskTypeLogCleanup, nil, nil)
	require.NoError(t, err)
	id := common.GetUUID()
	issue := TaskSubmissionIssue{RequestID: id, Status: TaskRefundPending, ReservedQuota: 23}
	require.NoError(t, CreateTaskSubmissionTx(db, &issue))

	// Fail after one successful update. Both the increment and its receipt
	// must roll back, so the original ID is still usable.
	delta := usageDelta{Kind: BatchUpdateTypeUsedQuota, ID: 1, Value: 19}
	require.Error(t, applyUsageStatistics(db, "", id, []usageDelta{delta, {Kind: -1}}))
	var count int64
	require.NoError(t, usageReceipts.receipt(db, id).Count(&count).Error)
	require.Zero(t, count)
	var u User
	require.NoError(t, db.First(&u, 1).Error)
	require.Zero(t, u.UsedQuota)

	// Identical source IDs in different queues must never acknowledge each other.
	dir := t.TempDir()
	batch := quotaBatch{id: id, rows: []*QuotaData{{UserID: 1, Count: 1, Quota: 19}}}
	require.NoError(t, batch.store(dir))
	path := filepath.Join(dir, id+".json")
	for range 2 {
		require.NoError(t, batch.apply(db, path))
		require.NoError(t, applyUsageStatistics(db, "", id, []usageDelta{delta}))
	}
	var records []SystemTask
	require.NoError(t, db.Where("type = ?", systemTaskTypeQuotaReceipt).Find(&records).Error)
	require.Len(t, records, 2)
	for _, row := range records {
		require.Nil(t, row.ActiveKey)
		require.Equal(t, quotaReceiptApplied, row.Status)
		item, err := GetSystemTaskByTaskID(row.TaskID)
		require.NoError(t, err)
		require.Nil(t, item)
		_, claimed, err := ClaimSystemTask(row.ID, row.Type, "runner", common.GetTimestamp()+60)
		require.NoError(t, err)
		require.False(t, claimed)
	}
	hidden, err := GetLatestSystemTask(systemTaskTypeQuotaReceipt)
	require.NoError(t, err)
	require.Nil(t, hidden)
	list, err := ListSystemTasks(10)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, job.TaskID, list[0].TaskID)
	jobs, total, err := ListSystemTasksPage(0, 10)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, jobs, 1)
	require.Equal(t, job.TaskID, jobs[0].TaskID)
	for _, find := range []func([]string) (map[string]*SystemTask, error){FindEarliestPendingSystemTasks, GetLatestSystemTasks} {
		latest, err := find([]string{job.Type, systemTaskTypeQuotaReceipt})
		require.NoError(t, err)
		require.Len(t, latest, 1)
		require.Equal(t, job.TaskID, latest[job.Type].TaskID)
	}
	// Neither a very old timestamp nor a stray cleanup marker is proof
	// that a batch is no longer replayable.
	require.NoError(t, dashboardReceipts.receipt(db, id).UpdateColumn("created_at", 1).Error)
	require.Error(t, dashboardReceipts.retireFile(db, dir, id, true))
	require.NoError(t, dashboardReceipts.receipt(db, id).Count(&count).Error)
	require.EqualValues(t, 1, count)
	require.NoError(t, dashboardReceipts.retireFile(db, dir, id, false))
	require.NoError(t, usageReceipts.receipt(db, id).Count(&count).Error)
	require.EqualValues(t, 1, count)
	// A worker that was descheduled after reading the JSON may still hold
	// the rows, but cannot apply them after another worker finished cleanup.
	require.ErrorIs(t, batch.apply(db, path), os.ErrNotExist)
	var q QuotaData
	require.NoError(t, db.First(&q).Error)
	require.Equal(t, 19, q.Quota)
	require.NoError(t, db.Model(&QuotaData{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
	require.NoError(t, db.First(&u, 1).Error)
	require.Equal(t, 19, u.UsedQuota)
	require.Equal(t, 500, u.Quota)
	got, err := GetTaskSubmission(db, id)
	require.NoError(t, err)
	require.Equal(t, issue.Status, got.Status)
	require.Equal(t, 23, got.ReservedQuota)
}

func TestQuotaReceiptUnrelatedTaskCannotAcknowledge(t *testing.T) {
	db := singleConnectionBillingDB(t, &SystemTask{})
	for _, row := range []SystemTask{
		{Type: SystemTaskTypeLogCleanup, Status: quotaReceiptApplied},
		{Type: systemTaskTypeQuotaReceipt, Status: SystemTaskStatusFailed},
	} {
		id := common.GetUUID()
		row.TaskID = string(usageReceipts) + id
		require.NoError(t, db.Create(&row).Error)
		require.Error(t, usageReceipts.applyOnce(db, "", id, func(*gorm.DB) error {
			return errors.New("unexpected counter update")
		}))
		usageReceipts.retireMemory(db, &id)
		var unchanged SystemTask
		require.NoError(t, db.First(&unchanged, row.ID).Error)
		require.Equal(t, row.TaskID, unchanged.TaskID)
	}
}

func TestQuotaReceiptCrashRecovery(t *testing.T) {
	if stage := os.Getenv("QUOTA_RECEIPT_CRASH_STAGE"); stage != "" {
		DB = testdb.OpenChild(t)
		kill := func() {
			p, err := os.FindProcess(os.Getpid())
			require.NoError(t, err)
			require.NoError(t, p.Kill())
		}
		if stage == "before-commit" {
			require.NoError(t, DB.Callback().Update().After("gorm:update").Before("gorm:commit_or_rollback_transaction").Register("test:exit", func(tx *gorm.DB) {
				if tx.Statement.Table == "users" && tx.Error == nil && tx.RowsAffected == 1 {
					kill()
				}
			}))
			FlushUsageStatistics()
		} else if stage == "after-commit" {
			dir := filepath.Join(quotaRetryDir(), "statistics")
			id := os.Getenv("QUOTA_RECEIPT_BATCH")
			require.NoError(t, applyUsageStatistics(DB, filepath.Join(dir, id+".json"), id, []usageDelta{{BatchUpdateTypeUsedQuota, 1, 17}}))
			kill()
		} else {
			stop := func(tx *gorm.DB) {
				if tx.Statement.Table == "system_tasks" && tx.Error == nil {
					kill()
				}
			}
			if stage == "after-rename" {
				require.NoError(t, DB.Callback().Delete().Before("gorm:begin_transaction").Register("test:exit", stop))
			} else {
				require.NoError(t, DB.Callback().Delete().After("gorm:commit_or_rollback_transaction").Register("test:exit", stop))
			}
			FlushUsageStatistics()
		}
		t.Fatal("did not reach crash point")
	}
	for _, stage := range []string{"before-commit", "after-commit", "after-rename", "after-delete"} {
		t.Run(stage, func(t *testing.T) {
			resetBatchUpdateTestState(t)
			db := singleConnectionBillingDB(t, &SystemTask{}, &User{})
			require.NoError(t, db.Create(&User{Id: 1, Username: "restart", Quota: 800}).Error)
			t.Setenv("DASHBOARD_RETRY_DIR", t.TempDir())
			dir := filepath.Join(quotaRetryDir(), "statistics")
			id := common.GetUUID()
			require.NoError(t, storeQuotaRetryFile(dir, id, []usageDelta{{BatchUpdateTypeUsedQuota, 1, 17}}))
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestQuotaReceiptCrashRecovery$")
			cmd.Env = append(testdb.ChildEnv(t, db), "QUOTA_RECEIPT_CRASH_STAGE="+stage, "QUOTA_RECEIPT_BATCH="+id)
			out, err := cmd.CombinedOutput()
			require.Error(t, err)
			require.NotNil(t, cmd.ProcessState, "%s", out)
			if runtime.GOOS == "linux" {
				require.False(t, cmd.ProcessState.Exited(), "expected signal termination: %s", out)
			}
			suffix := ".done"
			if stage == "before-commit" || stage == "after-commit" {
				suffix = ".json"
			}
			require.FileExists(t, filepath.Join(dir, id+suffix))
			var n int64
			require.NoError(t, usageReceipts.receipt(db, id).Count(&n).Error)
			if stage == "before-commit" || stage == "after-delete" {
				require.Zero(t, n)
			} else {
				require.EqualValues(t, 1, n)
			}
			var committed User
			require.NoError(t, db.First(&committed, 1).Error)
			if stage == "before-commit" {
				require.Zero(t, committed.UsedQuota)
			} else {
				require.Equal(t, 17, committed.UsedQuota)
			}
			for range 2 {
				FlushUsageStatistics()
			}
			var user User
			require.NoError(t, db.First(&user, 1).Error)
			require.Equal(t, 17, user.UsedQuota)
			require.Equal(t, 800, user.Quota)
			require.NoError(t, usageReceipts.receipt(db, id).Count(&n).Error)
			require.Zero(t, n)
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

// Two independent pools share a database but not a local flusher mutex.
// Compete on an identical retry and distinct batches for the same hot row.
func TestQuotaReceiptIndependentWriters(t *testing.T) {
	open := testdb.AssetOpener(t, filepath.Join(t.TempDir(), "shared.db")+"?_pragma=busy_timeout(5000)")
	master, slave := open(), open()
	require.NoError(t, master.AutoMigrate(&SystemTask{}, &User{}))
	require.NoError(t, master.Create(&User{Id: 1, Username: "hot", Quota: 900}).Error)
	for _, db := range []*gorm.DB{master, slave} {
		pool, err := db.DB()
		require.NoError(t, err)
		pool.SetMaxOpenConns(1)
	}
	const rounds = 12
	for range rounds {
		id := common.GetUUID()
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for _, db := range []*gorm.DB{master, slave} {
			wg.Go(func() {
				<-start
				errs <- applyUsageStatistics(db, "", id, []usageDelta{{BatchUpdateTypeUsedQuota, 1, 7}})
				errs <- applyUsageStatistics(db, "", common.GetUUID(), []usageDelta{{BatchUpdateTypeUsedQuota, 1, 2}})
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
	}
	var user User
	require.NoError(t, slave.First(&user, 1).Error)
	require.Equal(t, rounds*(7+2+2), user.UsedQuota)
	require.Equal(t, 900, user.Quota)
	var n int64
	require.NoError(t, master.Model(&SystemTask{}).Where("type = ?", systemTaskTypeQuotaReceipt).Count(&n).Error)
	require.EqualValues(t, 3*rounds, n)
}

func TestQuotaReceiptRetirementRetry(t *testing.T) {
	for _, mode := range []string{"durable", "disk-unavailable"} {
		t.Run(mode, func(t *testing.T) {
			resetBatchUpdateTestState(t)
			db := dashboardRetryDB(t)
			require.NoError(t, db.AutoMigrate(&User{}))
			require.NoError(t, db.Create(&User{Id: 1, Username: "retry", Quota: 100}).Error)
			previousID, previousBatch := usageRetireID, unstoredUsage
			usageRetireID, unstoredUsage = "", nil
			t.Cleanup(func() { usageRetireID, unstoredUsage = previousID, previousBatch })
			if mode == "disk-unavailable" {
				bad := filepath.Join(quotaRetryDir(), "file")
				require.NoError(t, os.WriteFile(bad, nil, 0600))
				t.Setenv("DASHBOARD_RETRY_DIR", bad)
			}
			fail := true
			require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("test:retirement", func(q *gorm.DB) {
				if fail && q.Statement.Table == "system_tasks" {
					q.AddError(errors.New("delete unavailable"))
				}
			}))
			flush := func() {
				SaveQuotaDataCache()
				FlushUsageStatistics()
			}
			for range 3 {
				LogQuotaData(QuotaDataLogParams{UserID: 1, ModelName: "retry", CreatedAt: 3600, Quota: 8})
				addNewRecord(BatchUpdateTypeUsedQuota, 1, 8)
				flush()
			}
			var n int64
			require.NoError(t, db.Model(&SystemTask{}).Count(&n).Error)
			if mode == "disk-unavailable" {
				require.EqualValues(t, 2, n)
			} else {
				require.EqualValues(t, 6, n)
			}
			fail = false
			for range 3 {
				flush()
			}
			require.NoError(t, db.Model(&SystemTask{}).Count(&n).Error)
			require.Zero(t, n)
			var u User
			require.NoError(t, db.First(&u, 1).Error)
			require.Equal(t, 24, u.UsedQuota)
			require.Equal(t, 100, u.Quota)
			var q QuotaData
			require.NoError(t, db.First(&q).Error)
			require.Equal(t, 24, q.Quota)
			require.Equal(t, 3, q.Count)
		})
	}
}
