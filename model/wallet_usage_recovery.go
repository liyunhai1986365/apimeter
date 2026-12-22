package model

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const walletOutcomeEvent = "wallet_usage_recovery"

// RequestID and Status are columns on the primary receipt and excluded from
// its JSON payload. The log database must retain both to restore that receipt.
type walletOutcome struct {
	RequestID string
	Status    string
	Issue     TaskSubmissionIssue
}

func walletOutcomeEvents(db *gorm.DB) *gorm.DB {
	return db.Model(&BillingStatementEvent{}).Where("event_type = ?", walletOutcomeEvent)
}

// The response's measured usage cannot be reconstructed from a reservation.
// If the primary receipt is temporarily unwritable, save the outcome in the
// existing log database before releasing this session. All parts commit once.
func saveWalletOutcome(issue *TaskSubmissionIssue) error {
	data, err := common.Marshal(walletOutcome{issue.RequestID, issue.Status, *issue})
	if err != nil {
		return err
	}
	key := submissionTaskID(issue.RequestID)
	return LOG_DB.Transaction(func(tx *gorm.DB) error {
		if err := lockRemoteLogKey(tx, key); err != nil {
			return err
		}
		var existing BillingStatementEvent
		row := walletOutcomeEvents(tx).Where("statement_no = ?", key).Limit(1).Find(&existing)
		if row.Error != nil || row.RowsAffected > 0 {
			return row.Error
		}
		chunks := submissionChunks(string(data))
		events := make([]BillingStatementEvent, len(chunks))
		for i, chunk := range chunks {
			events[i] = BillingStatementEvent{StatementNo: key, EventType: walletOutcomeEvent, ActorType: BillingActorSystem,
				Revision: i + 1, UserId: issue.UserID, Detail: chunk}
		}
		return tx.CreateInBatches(&events, 16).Error
	})
}

// A journal can only exist for a request admitted to the primary database.
// Avoid log database scans during idle polling and ordinary task recovery.
func hasInFlightWalletUsage(ctx context.Context) bool {
	var row SystemTask
	return submissionRows(DB.WithContext(ctx)).Where("status IN ?", []string{SyncReady, WalletUsageInFlight, SyncReview, RealtimeActive}).Select("id").Limit(1).Find(&row).RowsAffected > 0
}

func hasWalletOutcome() bool {
	if !hasInFlightWalletUsage(context.Background()) {
		return false
	}
	var row BillingStatementEvent
	return walletOutcomeEvents(LOG_DB).Where("revision = 1").Select("id").Limit(1).Find(&row).RowsAffected > 0
}

func RestoreWalletOutcomes(ctx context.Context, limit int) error {
	if !hasInFlightWalletUsage(ctx) {
		return nil
	}
	logDB := LOG_DB.WithContext(ctx)
	var keys []string
	if err := walletOutcomeEvents(logDB).Where("revision = 1 AND created_at <= ?", common.GetTimestamp()).Order("created_at,id").Limit(limit).Pluck("statement_no", &keys).Error; err != nil {
		return err
	}
	var failures error
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return errors.Join(failures, err)
		}
		if err := restoreWalletOutcome(ctx, logDB, key); err != nil {
			retry := walletOutcomeEvents(logDB).Where("statement_no = ? AND revision = 1", key).
				UpdateColumn("created_at", common.GetTimestamp()+VideoSettlementRetrySeconds)
			failures = errors.Join(failures, err, retry.Error)
		}
	}
	return failures
}

func restoreWalletOutcome(ctx context.Context, logDB *gorm.DB, key string) error {
	var chunks []string
	if err := walletOutcomeEvents(logDB).Where("statement_no = ?", key).Order("revision").Pluck("detail", &chunks).Error; err != nil || len(chunks) == 0 {
		return err
	}
	var outcome walletOutcome
	if err := common.UnmarshalJsonStr(strings.Join(chunks, ""), &outcome); err != nil {
		return err
	}
	if submissionTaskID(outcome.RequestID) != key {
		return fmt.Errorf("wallet usage journal identity mismatch: %s", key)
	}
	outcome.Issue.RequestID, outcome.Issue.Status = outcome.RequestID, outcome.Status
	if err := DB.WithContext(ctx).Transaction(outcome.Issue.finishWalletUsageTx); err != nil {
		return err
	}
	// The primary receipt now owns the work. A lost acknowledgement or two
	// concurrent workers both replay the same terminal intent on that receipt.
	return walletOutcomeEvents(logDB).Where("statement_no = ?", key).Delete(&BillingStatementEvent{}).Error
}
