package model

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Only sync_ready proves that the relay has not handed a request to an
// adaptor. Silence after dispatch is never evidence that a refund is due.
const (
	SyncReady            = "sync_ready"
	SyncReview           = "sync_review"
	SubscriptionInFlight = "subscription_in_flight"
)

func syncDeadline() int64 { return common.GetTimestamp() + int64(taskReservationTTL/time.Second) }

func BeginSyncDispatch(requestID string, userID, tokenID, channelID int, modelName string) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var saved TaskSubmissionIssue
		if err := lockTaskSubmission(tx, requestID, &saved); err != nil {
			return err
		}
		if saved.UserID != userID || saved.TokenID != tokenID {
			return errors.New("synchronous request owner mismatch")
		}
		switch saved.Status {
		case SyncReady:
			saved.Status = WalletUsageInFlight
			if saved.SubscriptionID > 0 {
				saved.Status = SubscriptionInFlight
			}
		case WalletUsageInFlight, SubscriptionInFlight, SyncReview:
			// A group retry can replace a free session while retaining its receipt.
		default:
			return errors.New("synchronous reservation is closed")
		}
		saved.ChannelID, saved.ModelName = channelID, modelName
		saved.UpdatedAt, saved.NextRetryAt = common.GetTimestamp(), syncDeadline()
		return SaveTaskSubmissionTx(tx, &saved)
	})
}

var dispatchedStatuses = []string{WalletUsageInFlight, SubscriptionInFlight}

// v1.0.36 never wrote a retry deadline for synchronous wallet holds and
// cannot finish a request after its status changes to sync_review. Zero
// identifies this format, not whether the old handler is still running.
const legacySyncWallet = "status = ? AND updated_at = 0"

func reviewUnconfirmedUsage(ctx context.Context, requestID string) error {
	now := common.GetTimestamp()
	rows := submissionRows(DB.WithContext(ctx)).Where("task_id = ? AND status IN ? AND updated_at <= ? AND created_at <= ?", submissionTaskID(requestID), dispatchedStatuses, now, now-int64(taskReservationTTL/time.Second))
	// Recheck the stored format even if the caller selected a stale candidate.
	row := rows.Where("NOT ("+legacySyncWallet+")", WalletUsageInFlight).UpdateColumn("status", SyncReview)
	if row.Error == nil && row.RowsAffected == 1 {
		common.SysError("synchronous settlement requires reconciliation request=" + requestID)
	}
	return row.Error
}

func ReviewUnconfirmedUsage(ctx context.Context, limit int) error {
	return RetryDueSubmissionIssues(ctx, limit, dispatchedStatuses, reviewUnconfirmedUsage)
}

// CheckLegacySyncUsage reports one read-only page. Walk backwards so newer
// arrivals cannot indefinitely postpone wrapping around to the first page.
// RestoreWalletOutcomes and direct writes by the old handler remain authoritative.
func CheckLegacySyncUsage(ctx context.Context, beforeID int64) (int64, error) {
	const pageSize = 100
	now := common.GetTimestamp()
	rows := submissionRows(DB.WithContext(ctx)).Where(legacySyncWallet, WalletUsageInFlight).
		Where("created_at <= ?", now-int64(taskReservationTTL/time.Second))
	if beforeID > 0 {
		rows = rows.Where("id < ?", beforeID)
	}
	var page []struct {
		ID        int64
		LockedBy  string
		CreatedAt int64
	}
	if err := rows.Select("id, locked_by, created_at").Order("id DESC").Limit(pageSize).Find(&page).Error; err != nil {
		return beforeID, err
	}
	if len(page) == 0 {
		return 0, nil
	}
	ids := make([]string, len(page))
	oldest := now
	for i, row := range page {
		ids[i] = row.LockedBy
		oldest = min(oldest, row.CreatedAt)
	}
	common.SysError(fmt.Sprintf("legacy synchronous settlement pending reconciliation count=%d oldest_age_seconds=%d requests=%q", len(page), now-oldest, ids))
	if len(page) < pageSize {
		return 0, nil
	}
	return page[len(page)-1].ID, nil
}
