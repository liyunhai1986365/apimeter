package model

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestLegacySyncBeforeLimitAndOutcome(t *testing.T) {
	db := singleConnectionBillingDB(t, &SystemTask{}, &BillingStatementEvent{}, &User{}, &Token{})
	ctx := t.Context()
	now := common.GetTimestamp()
	add := func(id, status string, touched, due int64) {
		t.Helper()
		issue := TaskSubmissionIssue{RequestID: id, Status: status, UserID: 31, TokenID: 41, FundingSource: BillingSourceWallet, UpdatedAt: touched, NextRetryAt: due}
		require.NoError(t, CreateTaskSubmissionTx(db, &issue))
	}
	get := func(id string) string {
		t.Helper()
		saved, err := GetTaskSubmission(db, id)
		require.NoError(t, err)
		return saved.Status
	}
	for i := range 128 {
		add(fmt.Sprintf("legacy-%03d", i), WalletUsageInFlight, now-930, 0)
	}
	require.False(t, HasPendingTaskRefunds())
	add("new", WalletUsageInFlight, now-930, now-30)
	add("subscription", SubscriptionInFlight, now-930, now-30)
	add("zero-subscription", SubscriptionInFlight, now-930, 0)
	add("renewed", WalletUsageInFlight, now-930, now+900)
	add("recent", WalletUsageInFlight, now, now-30)
	require.True(t, HasPendingTaskRefunds())
	require.NoError(t, ReviewUnconfirmedUsage(ctx, 100))
	require.Equal(t, SyncReview, get("new"))
	require.Equal(t, SyncReview, get("subscription"))
	require.Equal(t, SyncReview, get("zero-subscription"))
	require.Equal(t, WalletUsageInFlight, get("renewed"))
	require.Equal(t, WalletUsageInFlight, get("recent"))
	require.False(t, HasPendingTaskRefunds())
	var protected int64
	require.NoError(t, submissionRows(db).Where("status = ? AND updated_at = 0", WalletUsageInFlight).Count(&protected).Error)
	require.EqualValues(t, 128, protected)

	// Confirmed outcomes take precedence even for a protected v1.0.36 hold.
	result := TaskSubmissionIssue{RequestID: "legacy-000", Status: WalletUsagePending, UserID: 31, TokenID: 41, ChargeData: "{}"}
	require.NoError(t, saveWalletOutcome(&result))
	require.True(t, HasPendingTaskRefunds())
	require.NoError(t, RestoreWalletOutcomes(ctx, 1))
	require.Equal(t, WalletUsagePending, get(result.RequestID))

	// A late refund journal behind a page of unresolved holds must credit
	// both accounts exactly once, even if the recovery pass runs again.
	require.NoError(t, db.Create(&User{Id: 31, Username: "legacy", Quota: 60}).Error)
	require.NoError(t, db.Create(&Token{Id: 41, UserId: 31, Key: "legacy", RemainQuota: 60, UsedQuota: 40}).Error)
	hold := TaskSubmissionIssue{RequestID: "late-refund", Status: WalletUsageInFlight,
		UserID: 31, TokenID: 41, FundingSource: BillingSourceWallet, ReservedQuota: 40, TokenQuota: 40, UpdatedAt: now - 86400}
	require.NoError(t, CreateTaskSubmissionTx(db, &hold))
	hold.Status = TaskRefundPending
	require.NoError(t, saveWalletOutcome(&hold))
	for range 2 {
		require.NoError(t, RestoreWalletOutcomes(ctx, 1))
		require.NoError(t, RetryPendingTaskRefunds(ctx, 1))
	}
	require.Equal(t, TaskRefunded, get(hold.RequestID))
	var user User
	var token Token
	require.NoError(t, db.First(&user, 31).Error)
	require.NoError(t, db.First(&token, 41).Error)
	require.Equal(t, 100, user.Quota)
	require.Equal(t, 100, token.RemainQuota)
	require.Zero(t, token.UsedQuota)
	require.False(t, hasWalletOutcome())

	for _, status := range []string{SyncReady, RealtimeActive, TaskRefundPending, ResourceInFlight, TaskTerminalPending} {
		add(status, status, now-930, 0)
		var found []string
		require.NoError(t, RetryDueSubmissionIssues(ctx, 1, []string{status}, func(_ context.Context, id string) error { found = append(found, id); return nil }))
		require.Equal(t, []string{status}, found)
	}
}

func TestLegacySyncCASAndConcurrentFinish(t *testing.T) {
	db := singleConnectionBillingDB(t, &SystemTask{}, &BillingStatementEvent{})
	ctx := t.Context()
	issue := TaskSubmissionIssue{RequestID: "late", Status: WalletUsageInFlight, UserID: 31, TokenID: 41, FundingSource: BillingSourceWallet, UpdatedAt: common.GetTimestamp() - 930}
	require.NoError(t, CreateTaskSubmissionTx(db, &issue))
	// Even a stale candidate supplied directly to the UPDATE must be protected.
	require.NoError(t, reviewUnconfirmedUsage(ctx, issue.RequestID))
	saved, err := GetTaskSubmission(db, issue.RequestID)
	require.NoError(t, err)
	require.Equal(t, WalletUsageInFlight, saved.Status)
	if db.Dialector.Name() != common.DatabaseTypeSQLite {
		pool, err := db.DB()
		require.NoError(t, err)
		pool.SetMaxOpenConns(4)
	}
	done := make(chan error, 9)
	start := make(chan struct{})
	for range 8 {
		go func() { <-start; done <- reviewUnconfirmedUsage(ctx, "late") }()
	}
	go func() {
		<-start
		outcome := TaskSubmissionIssue{RequestID: "late", UserID: 31, TokenID: 41, Status: TaskRefundPending}
		done <- outcome.FinishWalletUsage()
	}()
	close(start)
	for range 9 {
		require.NoError(t, <-done)
	}
	require.NoError(t, reviewUnconfirmedUsage(ctx, "late"))
	saved, err = GetTaskSubmission(db, "late")
	require.NoError(t, err)
	require.Equal(t, TaskRefundPending, saved.Status)
}

func TestLegacySyncNewWalletDeadlines(t *testing.T) {
	db := singleConnectionBillingDB(t, &SystemTask{}, &BillingStatementEvent{})
	for i, status := range []string{"", SyncReady} {
		issue := TaskSubmissionIssue{RequestID: fmt.Sprintf("new-%d", i), Status: status, UserID: 31, TokenID: 41, FundingSource: BillingSourceWallet}
		start := common.GetTimestamp()
		require.NoError(t, ReserveWalletUsage(&issue, -1, "", false, false, false))
		before, err := GetTaskSubmission(db, issue.RequestID)
		require.NoError(t, err)
		require.GreaterOrEqual(t, before.NextRetryAt, start+900)
		require.NoError(t, BeginSyncDispatch(issue.RequestID, 31, 41, 51, "test"))
		after, err := GetTaskSubmission(db, issue.RequestID)
		require.NoError(t, err)
		require.Equal(t, WalletUsageInFlight, after.Status)
		require.GreaterOrEqual(t, after.NextRetryAt, after.UpdatedAt+900)
		require.LessOrEqual(t, after.NextRetryAt, common.GetTimestamp()+900)
	}
}

func TestLegacySyncAlertPages(t *testing.T) {
	// Check individual request IDs, including the tail of a full last page.
	var alerts bytes.Buffer
	common.LogWriterMu.Lock()
	previous := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &alerts
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = previous
		common.LogWriterMu.Unlock()
	})
	for _, n := range []int{100, 101, 256, 1000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			db := singleConnectionBillingDB(t, &SystemTask{}, &BillingStatementEvent{})
			now := common.GetTimestamp()
			rows := make([]submissionRow, n)
			for i := range rows {
				id := fmt.Sprintf("old-%04d", i)
				rows[i] = submissionRow{TaskID: submissionTaskID(id), Type: SystemTaskTypeSubmissionRecovery,
					Status: WalletUsageInFlight, LockedBy: id, CreatedAt: now - 930, Result: "0", Payload: "{}"}
			}
			require.NoError(t, db.CreateInBatches(&rows, 50).Error)
			require.False(t, HasPendingTaskRefunds())
			for _, issue := range []TaskSubmissionIssue{
				{RequestID: "young", Status: WalletUsageInFlight, UpdatedAt: now},
				{RequestID: "modern", Status: WalletUsageInFlight, UpdatedAt: now - 930, NextRetryAt: now - 30},
				{RequestID: "refund", Status: TaskRefundPending, UpdatedAt: now - 930},
			} {
				require.NoError(t, CreateTaskSubmissionTx(db, &issue))
			}
			require.NoError(t, ReviewUnconfirmedUsage(t.Context(), 1))
			modern, err := GetTaskSubmission(db, "modern")
			require.NoError(t, err)
			require.Equal(t, SyncReview, modern.Status)
			alerts.Reset()
			var cursor int64
			for i := 0; i <= n/100; i++ {
				cursor, err = CheckLegacySyncUsage(t.Context(), cursor)
				require.NoError(t, err)
				if cursor == 0 {
					break
				}
				// An unavailable DB must not advance or reset the cursor.
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				next, err := CheckLegacySyncUsage(ctx, cursor)
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, cursor, next)
			}
			require.Zero(t, cursor)
			report := alerts.String()
			require.Equal(t, (n+99)/100, strings.Count(report, "pending reconciliation"))
			for _, row := range rows {
				require.Equal(t, 1, strings.Count(report, row.LockedBy))
			}
			for _, id := range []string{"young", "modern", "refund"} {
				require.NotContains(t, report, id)
			}
			// A new sweep (also after restart) must rediscover unresolved holds.
			alerts.Reset()
			_, err = CheckLegacySyncUsage(t.Context(), 0)
			require.NoError(t, err)
			require.Contains(t, alerts.String(), rows[n-1].LockedBy)
			var unchanged int64
			require.NoError(t, submissionRows(db).Where(legacySyncWallet, WalletUsageInFlight).
				Where("created_at = ?", now-930).Count(&unchanged).Error)
			require.EqualValues(t, n, unchanged)
		})
	}
}
