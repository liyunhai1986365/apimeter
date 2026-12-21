package model

import (
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		panic("failed to open test db: " + err.Error())
	}
	DB = db
	LOG_DB = db

	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	common.BatchUpdateEnabled = false
	common.LogConsumeEnabled = true
	initCol()

	sqlDB, err := db.DB()
	if err != nil {
		panic("failed to get sql.DB: " + err.Error())
	}
	sqlDB.SetMaxOpenConns(1)

	if err := db.AutoMigrate(
		&Task{},
		&User{},
		&UserSession{},
		&AuthFlow{},
		&ExternalIdentityClaim{},
		&CreditQuotaRecord{},
		&Token{},
		&Workspace{},
		&WorkspaceMember{},
		&Log{},
		&Channel{},
		&Ability{},
		&NewAPISupplier{},
		&NewAPISupplierChannel{},
		&QuotaData{},
		&QuotaFlushReceipt{},
		&TopUp{},
		&StripeAutoRecharge{},
		&BalanceForecast{},
		&AffiliateTopUpReward{},
		&AffiliateConsumeReward{},
		&AffiliateWithdrawal{},
		&SubscriptionPlan{},
		&SubscriptionOrder{},
		&UserSubscription{},
		&SubscriptionPreConsumeRecord{},
		&Agent{},
		&AgentDomain{},
		&AgentUser{},
		&AgentPricingRule{},
		&AgentGroupRatio{},
		&AgentAnnouncement{},
		&AgentLedger{},
		&AgentWithdrawal{},
		&PerfMetric{},
		&BillingUsageItem{},
		&AccountLedgerEntry{},
		&BillingStatement{},
		&BillingStatementSummary{},
		&BillingStatementDispute{},
		&BillingStatementAdjustment{},
		&BillingStatementEvent{},
		&BillingBalanceAdjustmentOperation{},
		&RetryRouteEvent{},
		&Midjourney{},
		&SystemTask{},
		&SystemTaskLock{},
		&SystemInstance{},
		&TwoFA{},
		&TwoFABackupCode{},
		&PasskeyCredential{},
		&UserOAuthBinding{},
		&Option{},
		&CasbinRule{},
		&AuthzRole{},
	); err != nil {
		panic("failed to migrate: " + err.Error())
	}

	os.Exit(m.Run())
}

func truncateTables(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		DB.Exec("DELETE FROM tasks")
		DB.Exec("DELETE FROM auth_flows")
		DB.Exec("DELETE FROM external_identity_claims")
		DB.Exec("DELETE FROM user_sessions")
		DB.Exec("DELETE FROM users")
		DB.Exec("DELETE FROM credit_quota_records")
		DB.Exec("DELETE FROM tokens")
		DB.Exec("DELETE FROM workspaces")
		DB.Exec("DELETE FROM workspace_members")
		DB.Exec("DELETE FROM logs")
		DB.Exec("DELETE FROM channels")
		DB.Exec("DELETE FROM abilities")
		DB.Exec("DELETE FROM new_api_suppliers")
		DB.Exec("DELETE FROM new_api_supplier_channels")
		DB.Exec("DELETE FROM quota_data")
		DB.Exec("DELETE FROM top_ups")
		DB.Exec("DELETE FROM stripe_auto_recharges")
		DB.Exec("DELETE FROM balance_forecasts")
		DB.Exec("DELETE FROM affiliate_top_up_rewards")
		DB.Exec("DELETE FROM affiliate_consume_rewards")
		DB.Exec("DELETE FROM affiliate_withdrawals")
		DB.Exec("DELETE FROM subscription_orders")
		DB.Exec("DELETE FROM subscription_plans")
		DB.Exec("DELETE FROM user_subscriptions")
		DB.Exec("DELETE FROM subscription_pre_consume_records")
		DB.Exec("DELETE FROM agents")
		DB.Exec("DELETE FROM agent_domains")
		DB.Exec("DELETE FROM agent_users")
		DB.Exec("DELETE FROM agent_pricing_rules")
		DB.Exec("DELETE FROM agent_group_ratios")
		DB.Exec("DELETE FROM agent_announcements")
		DB.Exec("DELETE FROM agent_ledgers")
		DB.Exec("DELETE FROM agent_withdrawals")
		DB.Exec("DELETE FROM perf_metrics")
		DB.Exec("DELETE FROM billing_usage_items")
		DB.Exec("DELETE FROM account_ledger_entries")
		DB.Exec("DELETE FROM billing_statements")
		DB.Exec("DELETE FROM billing_statement_summaries")
		DB.Exec("DELETE FROM billing_statement_disputes")
		DB.Exec("DELETE FROM billing_statement_adjustments")
		DB.Exec("DELETE FROM billing_statement_events")
		DB.Exec("DELETE FROM billing_balance_adjustment_operations")
		DB.Exec("DELETE FROM midjourneys")
		DB.Exec("DELETE FROM system_tasks")
		DB.Exec("DELETE FROM system_task_locks")
		DB.Exec("DELETE FROM system_instances")
		DB.Exec("DELETE FROM two_fas")
		DB.Exec("DELETE FROM two_fa_backup_codes")
		DB.Exec("DELETE FROM passkey_credentials")
		DB.Exec("DELETE FROM user_oauth_bindings")
		DB.Exec("DELETE FROM retry_route_events")
		DB.Exec("DELETE FROM options")
		DB.Exec("DELETE FROM casbin_rule")
		DB.Exec("DELETE FROM authz_roles")
	})
}

func insertTask(t *testing.T, task *Task) {
	t.Helper()
	task.CreatedAt = time.Now().Unix()
	task.UpdatedAt = time.Now().Unix()
	require.NoError(t, DB.Create(task).Error)
}

// ---------------------------------------------------------------------------
// Snapshot / Equal — pure logic tests (no DB)
// ---------------------------------------------------------------------------

func TestSnapshotEqual_Same(t *testing.T) {
	s := taskSnapshot{
		Status:     TaskStatusInProgress,
		Progress:   "50%",
		StartTime:  1000,
		FinishTime: 0,
		FailReason: "",
		ResultURL:  "",
		Data:       json.RawMessage(`{"key":"value"}`),
	}
	assert.True(t, s.Equal(s))
}

func TestSnapshotEqual_DifferentStatus(t *testing.T) {
	a := taskSnapshot{Status: TaskStatusInProgress, Data: json.RawMessage(`{}`)}
	b := taskSnapshot{Status: TaskStatusSuccess, Data: json.RawMessage(`{}`)}
	assert.False(t, a.Equal(b))
}

func TestSnapshotEqual_DifferentProgress(t *testing.T) {
	a := taskSnapshot{Status: TaskStatusInProgress, Progress: "30%", Data: json.RawMessage(`{}`)}
	b := taskSnapshot{Status: TaskStatusInProgress, Progress: "60%", Data: json.RawMessage(`{}`)}
	assert.False(t, a.Equal(b))
}

func TestSnapshotEqual_DifferentData(t *testing.T) {
	a := taskSnapshot{Status: TaskStatusInProgress, Data: json.RawMessage(`{"a":1}`)}
	b := taskSnapshot{Status: TaskStatusInProgress, Data: json.RawMessage(`{"a":2}`)}
	assert.False(t, a.Equal(b))
}

func TestSnapshotEqual_NilVsEmpty(t *testing.T) {
	a := taskSnapshot{Status: TaskStatusInProgress, Data: nil}
	b := taskSnapshot{Status: TaskStatusInProgress, Data: json.RawMessage{}}
	// bytes.Equal(nil, []byte{}) == true
	assert.True(t, a.Equal(b))
}

func TestSnapshot_Roundtrip(t *testing.T) {
	task := &Task{
		Status:     TaskStatusInProgress,
		Progress:   "42%",
		StartTime:  1234,
		FinishTime: 5678,
		FailReason: "timeout",
		PrivateData: TaskPrivateData{
			ResultURL: "https://example.com/result.mp4",
		},
		Data: json.RawMessage(`{"model":"test-model"}`),
	}
	snap := task.Snapshot()
	assert.Equal(t, task.Status, snap.Status)
	assert.Equal(t, task.Progress, snap.Progress)
	assert.Equal(t, task.StartTime, snap.StartTime)
	assert.Equal(t, task.FinishTime, snap.FinishTime)
	assert.Equal(t, task.FailReason, snap.FailReason)
	assert.Equal(t, task.PrivateData.ResultURL, snap.ResultURL)
	assert.JSONEq(t, string(task.Data), string(snap.Data))
}

func TestGetAllUnFinishSyncTasksIncludesQueuedTaskWithCompleteProgress(t *testing.T) {
	truncateTables(t)
	insertTask(t, &Task{
		TaskID:   "task_queued_progress_complete",
		Status:   TaskStatusQueued,
		Progress: "100%",
	})
	insertTask(t, &Task{
		TaskID:   "task_success",
		Status:   TaskStatusSuccess,
		Progress: "100%",
	})

	tasks := GetAllUnFinishSyncTasks(10)

	require.Len(t, tasks, 1)
	assert.Equal(t, "task_queued_progress_complete", tasks[0].TaskID)
}

func TestHasUnfinishedMidjourneyTasksMatchesPollingQuery(t *testing.T) {
	truncateTables(t)

	require.NoError(t, DB.Create(&Midjourney{
		MjId:     "mj_incomplete_blank_status",
		Status:   "",
		Progress: "0%",
	}).Error)

	assert.True(t, HasUnfinishedMidjourneyTasks())
}

func TestCountActiveSystemInstancesUsesLastSeenAt(t *testing.T) {
	truncateTables(t)

	now := int64(1_782_800_000)
	require.NoError(t, UpsertSystemInstance("active-node", map[string]any{"role": "runner"}, now-300, now-10))
	require.NoError(t, UpsertSystemInstance("stale-node", map[string]any{"role": "runner"}, now-300, now-300))

	count, err := CountActiveSystemInstances(now)

	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
}

// ---------------------------------------------------------------------------
// UpdateWithStatus CAS — DB integration tests
// ---------------------------------------------------------------------------

func TestUpdateWithStatus_Win(t *testing.T) {
	truncateTables(t)

	task := &Task{
		TaskID:   "task_cas_win",
		Status:   TaskStatusInProgress,
		Progress: "50%",
		Data:     json.RawMessage(`{}`),
	}
	insertTask(t, task)

	task.Status = TaskStatusSuccess
	task.Progress = "100%"
	won, err := task.UpdateWithStatus(TaskStatusInProgress)
	require.NoError(t, err)
	assert.True(t, won)

	var reloaded Task
	require.NoError(t, DB.First(&reloaded, task.ID).Error)
	assert.EqualValues(t, TaskStatusSuccess, reloaded.Status)
	assert.Equal(t, "100%", reloaded.Progress)
}

func TestUpdateWithStatus_Lose(t *testing.T) {
	truncateTables(t)

	task := &Task{
		TaskID: "task_cas_lose",
		Status: TaskStatusFailure,
		Data:   json.RawMessage(`{}`),
	}
	insertTask(t, task)

	task.Status = TaskStatusSuccess
	won, err := task.UpdateWithStatus(TaskStatusInProgress) // wrong fromStatus
	require.NoError(t, err)
	assert.False(t, won)

	var reloaded Task
	require.NoError(t, DB.First(&reloaded, task.ID).Error)
	assert.EqualValues(t, TaskStatusFailure, reloaded.Status) // unchanged
}

func TestUpdateWithStatus_ConcurrentWinner(t *testing.T) {
	truncateTables(t)

	task := &Task{
		TaskID: "task_cas_race",
		Status: TaskStatusInProgress,
		Quota:  1000,
		Data:   json.RawMessage(`{}`),
	}
	insertTask(t, task)

	const goroutines = 5
	wins := make([]bool, goroutines)
	var wg sync.WaitGroup
	wg.Add(goroutines)

	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			t := &Task{}
			*t = Task{
				ID:       task.ID,
				TaskID:   task.TaskID,
				Status:   TaskStatusSuccess,
				Progress: "100%",
				Quota:    task.Quota,
				Data:     json.RawMessage(`{}`),
			}
			t.CreatedAt = task.CreatedAt
			t.UpdatedAt = time.Now().Unix()
			won, err := t.UpdateWithStatus(TaskStatusInProgress)
			if err == nil {
				wins[idx] = won
			}
		}(i)
	}
	wg.Wait()

	winCount := 0
	for _, w := range wins {
		if w {
			winCount++
		}
	}
	assert.Equal(t, 1, winCount, "exactly one goroutine should win the CAS")
}

func TestTaskPendingWorkUsesPrivateData(t *testing.T) {
	previous := DB
	DB = testdb.AssetOpener(t, "file:single-task-status?mode=memory&cache=shared")()
	t.Cleanup(func() { DB = previous })
	require.NoError(t, DB.AutoMigrate(&Task{}))
	require.False(t, DB.Migrator().HasColumn(&Task{}, "billing_status"))

	task := Task{TaskID: "billing", Status: TaskStatusInProgress, SubmitTime: 1, PrivateData: TaskPrivateData{SubmissionPending: true}}
	require.NoError(t, DB.Create(&task).Error)
	require.False(t, DB.Migrator().HasIndex(&Task{}, "idx_task_poll"))
	require.Empty(t, GetAllUnFinishSyncTasks(10))
	require.Empty(t, GetTimedOutUnfinishedTasks(common.GetTimestamp(), 10))

	stale := task
	task.PrivateData.SubmissionPending = false
	task.PrivateData.PendingVideoSettlement = &VideoSettlement{Quota: 130}
	won, err := task.UpdateWithStatus(TaskStatusInProgress)
	require.NoError(t, err)
	require.True(t, won)
	var stored Task
	require.NoError(t, DB.First(&stored, task.ID).Error)
	require.EqualValues(t, TaskStatusInProgress, stored.Status)
	require.NotNil(t, stored.PrivateData.PendingVideoSettlement)
	require.Empty(t, GetTimedOutUnfinishedTasks(common.GetTimestamp(), 10))
	stale.Status = TaskStatusFailure
	won, err = stale.UpdateWithStatus(TaskStatusInProgress)
	require.NoError(t, err)
	require.False(t, won)
	task.Status = TaskStatusSuccess
	task.PrivateData.PendingVideoSettlement = nil
	won, err = task.UpdateWithStatus(TaskStatusInProgress)
	require.NoError(t, err)
	require.True(t, won)
	require.NoError(t, DB.First(&stored, task.ID).Error)
	require.EqualValues(t, TaskStatusSuccess, stored.Status)
	// Legacy NULLs read as an empty status. A stale copy must lose once a
	// current worker claims the row, including across a transaction boundary.
	legacy := Task{TaskID: "legacy-null"}
	require.NoError(t, DB.Create(&legacy).Error)
	require.NoError(t, DB.Model(&legacy).UpdateColumn("status", nil).Error)
	var loaded Task
	require.NoError(t, DB.First(&loaded, legacy.ID).Error)
	require.Empty(t, loaded.Status)
	loaded.Status = TaskStatusQueued
	err = DB.Transaction(func(tx *gorm.DB) error {
		won, err := loaded.UpdateWithStatusTx(tx, "")
		require.True(t, won)
		return err
	})
	require.NoError(t, err)
	won, err = loaded.UpdateWithStatus("")
	require.NoError(t, err)
	require.False(t, won)
}
