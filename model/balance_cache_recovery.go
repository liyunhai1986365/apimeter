package model

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const balanceCachePending = "balance_cache_pending"

// Persist only account IDs. Never serialize secret keys, or replay an amount
// after an uncertain commit. Evicting a new hash again is harmless.
func (m *imageQuotaCacheMutation) invalidation() *TaskSubmissionIssue {
	issue := &TaskSubmissionIssue{RequestID: "invalidate-" + m.owner, Status: balanceCachePending, CacheOwner: m.owner}
	if m.kind == "wallet" {
		issue.UserID = m.id
	} else {
		issue.TokenID = m.id
	}
	return issue
}

func retryBalanceInvalidation(ctx context.Context, requestID string) error {
	db := DB.WithContext(ctx)
	issue, err := GetTaskSubmission(db, requestID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil || issue.Status != balanceCachePending {
		return err
	}
	id := issue.UserID
	key := getUserCacheKey(id)
	if issue.TokenID > 0 {
		id = issue.TokenID
		var token Token
		if err := db.Unscoped().Select("id", commonKeyCol).First(&token, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				// Hard deletion removed the token and its lookup key.
				return submissionRows(db).Where("id = ? AND status = ?", issue.ID, balanceCachePending).Delete(&SystemTask{}).Error
			}
			return err
		}
		key = getTokenCacheKey(token.Key)
	}
	if id <= 0 || issue.CacheOwner == "" {
		return errors.New("invalid balance cache receipt")
	}
	guard := imageQuotaCacheMutation{cacheKey: key, id: id, owner: issue.CacheOwner}
	if err := common.RDB.Eval(ctx, publishBalanceScript, guard.keys(), guard.owner, newQuotaCacheEpoch(), imageQuotaCacheLease.Milliseconds(), id, "invalidate", 0, 0, common.GetTimestamp()).Err(); err != nil {
		submissionRows(db).Where("id = ? AND status = ?", issue.ID, balanceCachePending).UpdateColumn("updated_at", common.GetTimestamp()+VideoSettlementRetrySeconds)
		return fmt.Errorf("balance cache invalidation: %w", err)
	}
	return submissionRows(db).Where("id = ? AND status = ?", issue.ID, balanceCachePending).Delete(&SystemTask{}).Error
}

func RetryBalanceInvalidations(ctx context.Context, limit int) error {
	if !common.RedisEnabled {
		return nil
	}
	// A Redis outage must not delay unrelated task polling by one network
	// timeout per queued invalidation.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return RetryDueSubmissionIssues(ctx, limit, []string{balanceCachePending}, retryBalanceInvalidation)
}
