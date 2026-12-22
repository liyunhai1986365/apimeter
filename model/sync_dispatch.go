package model

import (
	"context"
	"errors"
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

func reviewUnconfirmedUsage(ctx context.Context, requestID string) error {
	now := common.GetTimestamp()
	row := submissionRows(DB.WithContext(ctx)).Where("task_id = ? AND status IN ? AND updated_at <= ? AND created_at <= ?", submissionTaskID(requestID), dispatchedStatuses, now, now-int64(taskReservationTTL/time.Second)).UpdateColumn("status", SyncReview)
	if row.Error == nil && row.RowsAffected == 1 {
		common.SysError("synchronous settlement requires reconciliation request=" + requestID)
	}
	return row.Error
}

func ReviewUnconfirmedUsage(ctx context.Context, limit int) error {
	return RetryDueSubmissionIssues(ctx, limit, dispatchedStatuses, reviewUnconfirmedUsage)
}
