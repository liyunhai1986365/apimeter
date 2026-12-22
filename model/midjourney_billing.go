package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// The execution channel can differ from the channel whose quota was billed.
// The two hidden fields are intentionally absent from Midjourney's public JSON.
func (issue *TaskSubmissionIssue) PublishMidjourney(tx *gorm.DB, task *Midjourney) error {
	if issue.Status != MidjourneyChargePending || task.Id != 0 || task.UserId != issue.UserID || task.MjId != issue.PublicTaskID || task.Quota < 0 {
		return errors.New("invalid Midjourney billing receipt")
	}
	task.TokenId, task.BillingChannelId = issue.TokenID, issue.ChannelID
	if err := tx.Create(task).Error; err != nil {
		return err
	}
	if task.TokenId == 0 && task.Quota > 0 {
		// Legacy rows with no token are ambiguous. Prove new playground
		// debits explicitly without adding a public field or changing the schema.
		return CreateTaskSubmissionTx(tx, &TaskSubmissionIssue{RequestID: fmt.Sprintf("mj-paid-%d", task.Id), Status: TaskChargeSettled, UserID: task.UserId, PublicTaskID: task.MjId, ReservedQuota: task.Quota})
	}
	return nil
}

func (task *Midjourney) updateOpen(tx *gorm.DB, from string, refund bool) *gorm.DB {
	q := tx.Model(&Midjourney{}).Where("id = ? AND user_id = ? AND channel_id = ? AND mj_id = ? AND status = ? AND progress <> ? AND status NOT IN ?", task.Id, task.UserId, task.ChannelId, task.MjId, from, "100%", []string{"FAILURE", "SUCCESS"}).
		Where("quota = ? AND token_id = ? AND billing_channel_id = ?", task.Quota, task.TokenId, task.BillingChannelId)
	changed := *task
	if refund {
		changed.Quota = 0
	}
	return q.Select("*").Omit("id", "user_id", "token_id", "channel_id", "billing_channel_id", "mj_id").Updates(&changed)
}

// Only a verified terminal failure can claim a previously billed row. A lost
// COMMIT reply leaves either the open row or a non-replayable terminal CAS.
func (task *Midjourney) CommitFailure(ctx context.Context, from string, posting *TaskSubmissionIssue) (bool, error) {
	if task.Status != "FAILURE" || task.Progress != "100%" || task.Quota <= 0 || task.Id <= 0 || task.MjId == "" {
		return false, errors.New("invalid Midjourney failure")
	}
	ctx, cancel := context.WithTimeout(ctx, imageQuotaTransactionTimeout)
	defer cancel()
	var guards []*imageQuotaCacheMutation
	defer func() {
		for _, guard := range guards {
			// Invalidate even on ambiguous COMMIT. No speculative refund
			// may become spendable while the transaction is in progress.
			if err := common.RDB.Eval(context.Background(), publishBalanceScript, guard.keys(), guard.owner, newQuotaCacheEpoch(), imageQuotaCacheLease.Milliseconds(), guard.id, "invalidate", 0, 0, common.GetTimestamp()).Err(); err != nil {
				common.SysError("invalidate Midjourney balance: " + err.Error())
			}
		}
	}()
	protect := func(key string, id int, kind string) error {
		if !common.RedisEnabled {
			return nil
		}
		g, err := beginImageQuotaCacheMutation(ctx, key, id, kind)
		guards = append(guards, g)
		return err
	}
	won := false
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		cas := task.updateOpen(tx, from, true)
		if cas.Error != nil || cas.RowsAffected == 0 {
			return cas.Error
		}
		if task.TokenId == 0 {
			proof, err := GetTaskSubmission(tx, fmt.Sprintf("mj-paid-%d", task.Id))
			if err != nil || proof.Status != TaskChargeSettled || proof.UserID != task.UserId || proof.PublicTaskID != task.MjId || proof.ReservedQuota != task.Quota {
				return errors.New("unverified legacy Midjourney debit requires reconciliation")
			}
		}
		if err := protect(getUserCacheKey(task.UserId), task.UserId, "wallet"); err != nil {
			return err
		}
		user := tx.Unscoped().Model(&User{}).Where("id = ?", task.UserId).UpdateColumn("quota", gorm.Expr("quota + ?", task.Quota))
		if user.Error != nil {
			return user.Error
		}
		if user.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		if task.TokenId > 0 {
			var token Token
			if err := lockForUpdate(tx.Unscoped()).Where("id = ? AND user_id = ?", task.TokenId, task.UserId).Take(&token).Error; err != nil {
				return err
			}
			if err := protect(getTokenCacheKey(token.Key), task.TokenId, "token"); err != nil {
				return err
			}
			ok, err := debitTokenQuotaDB(tx.Unscoped().Where("user_id = ?", task.UserId), task.TokenId, -task.Quota)
			if err != nil {
				return err
			}
			if !ok {
				return gorm.ErrRecordNotFound
			}
		}
		won = true
		return CreateTaskSubmissionTx(tx, posting)
	})
	if err != nil || !won {
		return false, err
	}
	task.Quota = 0
	return true, nil
}

// Do not reuse another operation's request ID, even after a lost COMMIT reply.
func (issue *TaskSubmissionIssue) RecordMidjourney() error {
	err := DB.Transaction(func(tx *gorm.DB) error { return CreateTaskSubmissionTx(tx, issue) })
	if err == nil {
		return nil
	}
	stored, check := GetTaskSubmission(DB, issue.RequestID)
	if check == nil && (stored.Status == MidjourneyChargePending || stored.Status == TaskChargeSettled) && stored.UserID == issue.UserID && stored.TokenID == issue.TokenID && stored.ChannelID == issue.ChannelID && stored.PublicTaskID == issue.PublicTaskID && stored.PublicTaskID != "" {
		return nil
	}
	return err
}
