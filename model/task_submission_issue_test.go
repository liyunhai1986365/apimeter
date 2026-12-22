package model

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestInFlightResourceRenewsReservation(t *testing.T) {
	truncateTables(t)
	issue := TaskSubmissionIssue{RequestID: common.NewRequestId(), Status: TaskReserved}
	require.NoError(t, CreateTaskSubmissionTx(DB, &issue))
	stop, err := keepResourceReservation(t.Context(), issue.RequestID, 10*time.Millisecond)
	require.NoError(t, err)
	t.Cleanup(stop)
	expired := common.GetTimestamp() - int64(taskReservationTTL/time.Second)
	require.NoError(t, submissionRows(DB).Where("id = ?", issue.ID).UpdateColumns(map[string]any{"created_at": expired, "updated_at": expired}).Error)
	require.Eventually(t, func() bool {
		renewed, err := GetTaskSubmission(DB, issue.RequestID)
		return err == nil && renewed.Status == ResourceInFlight && renewed.NextRetryAt > common.GetTimestamp()
	}, time.Second, 5*time.Millisecond)
	// A worker can have selected this row before the handler's heartbeat.
	require.NoError(t, ApplyTaskSubmission(t.Context(), issue.RequestID, nil))
	stored, err := GetTaskSubmission(DB, issue.RequestID)
	require.NoError(t, err)
	require.Equal(t, ResourceInFlight, stored.Status)
}

func TestTaskRefundWithRedisAndBatchedChatDebits(t *testing.T) {
	for _, unlimited := range []bool{false, true} {
		name := "limited"
		if unlimited {
			name = "unlimited"
		}
		t.Run(name, func(t *testing.T) {
			truncateTables(t)
			resetBatchUpdateTestState(t)
			useUserCacheMiniRedis(t)
			common.BatchUpdateEnabled = true
			user := createReserveTestUser(t, 100)
			token := Token{UserId: user.Id, Key: common.GetRandomString(32), RemainQuota: 100, UnlimitedQuota: unlimited}
			require.NoError(t, DB.Create(&token).Error)
			reserve := func(ok bool, err error) { t.Helper(); require.NoError(t, err); require.True(t, ok) }
			// An unrelated 10-unit debit must also survive a restart in batch mode.
			reserve(TryReserveUserQuota(user.Id, 10))
			reserve(TryReserveTokenQuota(token.Id, token.Key, 10, false))
			reserve(TryReserveTaskUserQuota(user.Id, 40))
			reserve(TryReserveTaskTokenQuota(token.Id, token.Key, 40, unlimited))
			issue := TaskSubmissionIssue{RequestID: common.NewRequestId(), Status: TaskRefundPending,
				UserID: user.Id, TokenID: token.Id, ReservedQuota: 40, TokenQuota: 40}
			require.NoError(t, issue.Record())
			cacheEquals := func(want int) {
				t.Helper()
				wallet, err := GetUserCache(user.Id)
				require.NoError(t, err)
				require.Equal(t, want, wallet.Quota)
				key, err := GetTokenByKey(token.Key, false)
				require.NoError(t, err)
				require.Equal(t, want, key.RemainQuota)
				require.Equal(t, 100-want, key.UsedQuota)
			}
			sqlEquals := func(want int) {
				t.Helper()
				require.Equal(t, want, getUserQuotaFromDB(t, user.Id))
				token := getTokenFromDB(t, token.Id)
				require.Equal(t, want, token.RemainQuota)
				require.Equal(t, 100-want, token.UsedQuota)
			}
			cacheEquals(50)
			sqlEquals(50)
			require.NoError(t, DB.Exec("CREATE TRIGGER fail_video_refund BEFORE UPDATE OF remain_quota ON tokens WHEN NEW.remain_quota > OLD.remain_quota BEGIN SELECT RAISE(ABORT,'test'); END").Error)
			t.Cleanup(func() { DB.Exec("DROP TRIGGER IF EXISTS fail_video_refund") })
			require.Error(t, RefundTaskSubmission(t.Context(), issue.RequestID))
			cacheEquals(50)
			sqlEquals(50)
			require.NoError(t, DB.Exec("DROP TRIGGER fail_video_refund").Error)
			const workers = 6
			done := make(chan error, workers)
			for range workers {
				go func() { done <- RefundTaskSubmission(t.Context(), issue.RequestID) }()
			}
			for range workers {
				require.NoError(t, <-done)
			}
			cacheEquals(90)
			sqlEquals(90)
			batchUpdate()
			cacheEquals(90)
			sqlEquals(90)
		})
	}
}

// The baseline MySQL schema uses TEXT. A frozen log can contain Unicode and
// an original response larger than 64 KiB; financial recovery must preserve
// that data while keeping it out of the system scheduler's administrative API.
func TestSubmissionSnapshotOverflowAndIsolation(t *testing.T) {
	oldDB := DB
	DB = testdb.AssetOpener(t, "file:submission_overflow?mode=memory&cache=shared")()
	t.Cleanup(func() { DB = oldDB })
	require.NoError(t, DB.AutoMigrate(&SystemTask{}))
	job, err := CreateSystemTask(SystemTaskTypeLogCleanup, nil, nil)
	require.NoError(t, err)
	snapshot := strings.Repeat("视频🌏", 15_000)
	a := TaskSubmissionIssue{RequestID: "Request-A", UserID: 41, Status: TaskRefundPending, ChargeData: snapshot}
	b := TaskSubmissionIssue{RequestID: "request-a", UserID: 42, Status: TaskRefundPending, ChargeData: "second"}
	require.NoError(t, a.Record())
	require.NoError(t, b.Record())
	got, err := GetTaskSubmission(DB, a.RequestID)
	require.NoError(t, err)
	require.Equal(t, snapshot, got.ChargeData)
	require.Greater(t, got.overflow, 1)
	// The same owner can replay a pending operation, but another owner cannot claim it.
	require.NoError(t, a.Record())
	intruder := a
	intruder.UserID = b.UserID
	require.Error(t, intruder.Record())
	list, total, err := ListSystemTasksPage(0, 100)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, job.ID, list[0].ID)
	for _, typ := range []string{SystemTaskTypeSubmissionRecovery, systemTaskTypeSubmissionPayload} {
		var row SystemTask
		require.NoError(t, DB.Where("type = ?", typ).Take(&row).Error)
		visible, err := GetSystemTaskByTaskID(row.TaskID)
		require.NoError(t, err)
		require.Nil(t, visible)
	}

	// Losing a transaction after rewriting a large payload leaves every part
	// of the original available to the next worker.
	injected := errors.New("rollback")
	require.ErrorIs(t, DB.Transaction(func(tx *gorm.DB) error {
		stored, err := GetTaskSubmission(lockForUpdate(tx), a.RequestID)
		if err != nil {
			return err
		}
		stored.ChargeData = "smaller"
		if err := SaveTaskSubmissionTx(tx, stored); err != nil {
			return err
		}
		return injected
	}), injected)
	got, err = GetTaskSubmission(DB, a.RequestID)
	require.NoError(t, err)
	require.Equal(t, snapshot, got.ChargeData)
	got.ChargeData = "saved"
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error { return SaveTaskSubmissionTx(tx, got) }))
	var chunks int64
	require.NoError(t, DB.Model(&SystemTask{}).Where("type = ?", systemTaskTypeSubmissionPayload).Count(&chunks).Error)
	require.Zero(t, chunks)
	other, err := GetTaskSubmission(DB, b.RequestID)
	require.NoError(t, err)
	require.Equal(t, "second", other.ChargeData)
}

func TestSQLiteReceiptLocksDoNotCollideWithRecoveryEvents(t *testing.T) {
	db := singleConnectionBillingDB(t, &BillingStatementEvent{})
	if db.Dialector.Name() != common.DatabaseTypeSQLite {
		t.Skip("SQLite ROWID regression")
	}
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return lockRemoteLogKey(tx, "202612210807386143870088268d9d6C7BWQwfw")
	}))
	receipt := BillingStatementEvent{StatementNo: "synthetic", EventType: remoteLogReceiptEvent}
	require.NoError(t, db.Create(&receipt).Error)
	require.Positive(t, receipt.Id)
	// A previous gateway could have allocated -210 for a real receipt.
	existing := BillingStatementEvent{Id: -210, StatementNo: "legacy", EventType: remoteLogReceiptEvent}
	require.NoError(t, db.Create(&existing).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return lockRemoteLogKey(tx, "terminal-1f92907d6aea4106a8d0a25417c43b4d")
	}))
	var row BillingStatementEvent
	require.NoError(t, db.Where("id = ?", -210).Take(&row).Error)
	require.Equal(t, existing.StatementNo, row.StatementNo)
}

func TestRealtimeReservationRetainsUnconfirmedOwners(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)
	user := createReserveTestUser(t, 100)
	token := Token{UserId: user.Id, Key: common.GetRandomString(32), RemainQuota: 100}
	require.NoError(t, DB.Create(&token).Error)
	require.NoError(t, populateUserCache(user))
	_, err := cacheInitToken(token)
	require.NoError(t, err)
	issue := TaskSubmissionIssue{RequestID: common.NewRequestId(), UserID: user.Id, TokenID: token.Id, FundingSource: BillingSourceWallet, ReservedQuota: 1}
	require.NoError(t, ReserveWalletUsage(&issue, -1, token.Key, false, false, false))
	initial := issue.ReservationOwners
	require.NoError(t, SaveRealtimeUsage(issue, TaskSubmissionCharge{Quota: 2}))
	topUp := func(n int, owner string) string {
		t.Helper()
		next := TaskSubmissionIssue{RequestID: issue.RequestID, UserID: user.Id, TokenID: token.Id, FundingSource: BillingSourceWallet, ReservedQuota: n, ConfirmedRealtimeOwner: owner}
		require.NoError(t, ReserveWalletUsage(&next, n-1, token.Key, false, false, false))
		require.NotEmpty(t, next.ConfirmedRealtimeOwner)
		return next.ConfirmedRealtimeOwner
	}
	unconfirmed := topUp(2, "")
	// Simulate losing the previous cleanup confirmation. No persisted field
	// may authorize retirement, even when the next reservation succeeds.
	previous := topUp(3, "")
	for n := 4; n <= 20; n++ {
		previous = topUp(n, previous)
	}
	held, err := GetTaskSubmission(DB, issue.RequestID)
	require.NoError(t, err)
	require.Empty(t, held.ConfirmedRealtimeOwner)
	require.Equal(t, initial+unconfirmed+"|"+previous+"|", held.ReservationOwners)
	for _, owner := range []string{unconfirmed, previous} {
		committed, known := (&imageQuotaReceipt{owner: owner, refundID: held.ID}).outcome(t.Context())
		require.True(t, known && committed)
	}
	require.Equal(t, 80, getUserQuotaFromDB(t, user.Id))
	require.Equal(t, 80, getTokenFromDB(t, token.Id).RemainQuota)
}
