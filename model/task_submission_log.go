package model

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Independent servers use an internal event in the existing log database.
const remoteLogReceiptEvent = "task_log_receipt"

type remoteLogReceipt struct {
	RequestID string `json:"request_id"`
	LogID     int    `json:"log_id"`
}

func remoteLogEventKey(key string) string {
	return hex.EncodeToString(common.Sha256Raw([]byte(key)))
}

// On MySQL and PostgreSQL, negative IDs are outside the generated sequence. A
// small set of rows serializes commits for the same key on all three engines,
// including when the first commit's acknowledgement was lost.
func lockRemoteLogKey(tx *gorm.DB, key string) error {
	if tx.Dialector.Name() == common.DatabaseTypeSQLite {
		// SQLite serializes writers. Acquire that reservation before reading
		// the receipt. An empty ROWID table can generate negative IDs after
		// an explicit negative insert, so do not use synthetic lock rows here.
		return tx.Model(&BillingStatementEvent{}).Where("1 = 0").UpdateColumn("revision", gorm.Expr("revision")).Error
	}
	hash := common.Sha256Raw([]byte(key))
	lock := BillingStatementEvent{Id: -1 - int(hash[0]), EventType: "task_log_lock", ActorType: BillingActorSystem}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&lock).Error; err != nil {
		return err
	}
	return lockForUpdate(tx).Select("id").Where("id = ? AND event_type = ?", lock.Id, lock.EventType).Take(&BillingStatementEvent{}).Error
}

func findRemoteLogReceipt(tx *gorm.DB, key string) (int, error) {
	var event BillingStatementEvent
	row := lockForUpdate(tx).Select("detail").Where("statement_no = ? AND event_type = ?", remoteLogEventKey(key), remoteLogReceiptEvent).Limit(1).Find(&event)
	if row.Error != nil || row.RowsAffected == 0 {
		return 0, row.Error
	}
	var receipt remoteLogReceipt
	if err := common.UnmarshalJsonStr(event.Detail, &receipt); err != nil {
		return 0, err
	}
	if receipt.RequestID != key || receipt.LogID <= 0 {
		return 0, errors.New("invalid remote log receipt")
	}
	return receipt.LogID, nil
}

func WriteTaskConsumeLog(log *Log) error {
	return WriteTaskBillingLogOnce(log.RequestId, log)
}

func WriteTaskBillingLogOnce(receiptID string, log *Log) error {
	if receiptID == "" {
		return errors.New("missing task log request ID")
	}
	return LOG_DB.Transaction(func(tx *gorm.DB) error {
		return writeTaskBillingLogOnce(tx, receiptID, log, nil)
	})
}

// WriteChargeLog uses the funding receipt even when an older gateway already
// committed the log on a separate server and lost its COMMIT acknowledgement.
func (issue *TaskSubmissionIssue) WriteChargeLog(tx *gorm.DB, log *Log) error {
	// Older entry points generated the request ID for billing after the
	// context was created. Their frozen consume log can have an empty ID.
	if log.RequestId == "" {
		log.RequestId = issue.RequestID
	}
	if issue.RequestID != log.RequestId || issue.UserID != log.UserId {
		return errors.New("task charge log does not match its submission")
	}
	if _, err := issue.fillLogFunding(log); err != nil {
		return err
	}
	return writeFundingLogTx(tx, issue.RequestID, log, issue)
}

func (issue *TaskSubmissionIssue) fillLogFunding(log *Log) (bool, error) {
	if issue.FundingSource == "" {
		return false, nil
	}
	source := gjson.Get(log.Other, "billing_source").String()
	if source != "" && source != issue.FundingSource {
		return false, fmt.Errorf("task log funding source disagrees with receipt %s", issue.RequestID)
	}
	subID := issue.SubscriptionID
	missingSub := false
	if issue.FundingSource == BillingSourceSubscription && subID > 0 {
		stored := gjson.Get(log.Other, "subscription_id")
		missingSub = stored.Int() == 0
		if !missingSub && stored.Int() != int64(subID) {
			return false, fmt.Errorf("task log subscription disagrees with receipt %s", issue.RequestID)
		}
	}
	if source != "" && !missingSub {
		return false, nil
	}
	var fields map[string]json.RawMessage
	if log.Other != "" {
		if err := common.UnmarshalJsonStr(log.Other, &fields); err != nil {
			return false, err
		}
	}
	if fields == nil {
		fields = make(map[string]json.RawMessage)
	}
	funding, err := common.Marshal(issue.FundingSource)
	if err != nil {
		return false, err
	}
	fields["billing_source"] = funding
	if missingSub {
		fields["subscription_id"] = json.RawMessage(strconv.Itoa(subID))
	}
	data, err := common.Marshal(fields)
	if err != nil {
		return false, err
	}
	log.Other = string(data)
	return true, nil
}

func (issue *TaskSubmissionIssue) repairCommittedLogFunding(tx *gorm.DB, log *Log, forceProjection, archived bool) error {
	if issue.FundingSource == "" {
		return nil
	}
	previous := gjson.Get(log.Other, "billing_source").String()
	if previous == "" {
		previous = BillingSourceWallet
	}
	changed, err := issue.fillLogFunding(log)
	if err != nil || (!changed && !forceProjection) {
		return err
	}
	if changed {
		if err := tx.Model(log).UpdateColumn("other", log.Other).Error; err != nil {
			return err
		}
	}
	ledgerChanged, err := issue.repairLedgerFunding(tx, log)
	if err != nil {
		return err
	}
	reclassified := ledgerChanged || (changed && previous != issue.FundingSource)
	if log.Type == LogTypeConsume {
		// Correct existing usage and any issued statement in this transaction.
		// Its caller also publishes any missing usage from the committed log.
		q := tx.Where("log_id = ? AND user_id = ?", log.Id, log.UserId)
		var row *gorm.DB
		if shouldSkipPlatformBillingSource(issue.FundingSource) {
			row = q.Delete(&BillingUsageItem{})
		} else {
			snapshot := log.Other
			if !archived {
				snapshot = billingUsagePriceSnapshot(snapshot, log.Content)
			} else if count := gjson.Get(snapshot, "billing_request_count"); count.Exists() {
				snapshot = billingSnapshotWithCount(snapshot, count.Int())
			}
			row = q.Model(&BillingUsageItem{}).Where("billing_source IS NULL OR billing_source <> ?", issue.FundingSource).
				UpdateColumns(map[string]any{"billing_source": issue.FundingSource, "price_snapshot": snapshot})
			if row.Error == nil && row.RowsAffected == 0 && changed {
				if err := tx.Model(&BillingUsageItem{}).Where("log_id = ? AND user_id = ?", log.Id, log.UserId).
					UpdateColumn("price_snapshot", snapshot).Error; err != nil {
					return err
				}
			}
		}
		if row.Error != nil {
			return row.Error
		}
		reclassified = reclassified || row.RowsAffected > 0
	}
	if !reclassified {
		return nil
	}
	// A remote commit can predate both the main-db recovery and issuance of
	// the month's statement. Its durable projections may outlive other raw logs.
	month := time.Unix(log.CreatedAt, 0).UTC().Format("2006-01")
	var issued BillingStatement
	row := lockForUpdate(tx).Where("user_id = ? AND period = ? AND period_value = ?", log.UserId, BillingStatementPeriodMonth, month).Limit(1).Find(&issued)
	if row.Error != nil || row.RowsAffected == 0 {
		return row.Error
	}
	_, _, err = generateMonthlyBillingStatementFromProjections(tx, log.UserId, month, issued.PeriodStart, issued.PeriodEnd, issued.StatementNo, true)
	return err
}

// Transfer only this posting and the subsequent running balances in the two
// affected accounts. The wallet and subscription that funded the request live
// on the main DB and have already settled.
func (issue *TaskSubmissionIssue) repairLedgerFunding(tx *gorm.DB, log *Log) (bool, error) {
	if err := lockBillingLedgerUser(tx, log.UserId); err != nil {
		return false, err
	}
	var rows []AccountLedgerEntry
	if err := tx.Where("log_id = ? AND user_id = ? AND request_id = ?", log.Id, log.UserId, log.RequestId).
		Order("id").Find(&rows).Error; err != nil {
		return false, err
	}
	changed := false
	for _, row := range rows {
		if row.AccountType == issue.FundingSource {
			continue
		}
		changed = true
		before, err := priorLedgerBalance(tx, row.UserId, issue.FundingSource, row.Id)
		if err != nil {
			return false, err
		}
		shift := func(source string, delta int64) error {
			return tx.Model(&AccountLedgerEntry{}).Where("user_id = ? AND id > ? AND account_type = ?", row.UserId, row.Id, source).
				UpdateColumns(map[string]any{"balance_before": gorm.Expr("balance_before + ?", delta), "balance_after": gorm.Expr("balance_after + ?", delta)}).Error
		}
		if err := shift(row.AccountType, -row.Amount); err != nil {
			return false, err
		}
		if err := shift(issue.FundingSource, row.Amount); err != nil {
			return false, err
		}
		if err := tx.Model(&row).UpdateColumns(map[string]any{"account_type": issue.FundingSource, "balance_before": before, "balance_after": before + row.Amount}).Error; err != nil {
			return false, err
		}
	}
	return changed, nil
}

func writeTaskBillingLogOnce(tx *gorm.DB, receiptID string, log *Log, issue *TaskSubmissionIssue) error {
	if err := lockRemoteLogKey(tx, receiptID); err != nil {
		return err
	}
	id, err := findRemoteLogReceipt(tx, receiptID)
	if err != nil {
		return err
	}
	if id > 0 {
		return readCommittedTaskLog(tx, id, log, issue)
	}
	if err := tx.Create(log).Error; err != nil {
		return err
	}
	if err := projectFundingLog(tx, log); err != nil {
		return err
	}
	data, err := common.Marshal(remoteLogReceipt{RequestID: receiptID, LogID: log.Id})
	if err != nil {
		return err
	}
	return tx.Create(&BillingStatementEvent{StatementNo: remoteLogEventKey(receiptID), EventType: remoteLogReceiptEvent, ActorType: BillingActorSystem, Detail: string(data)}).Error
}

// Log rotation can remove a committed row while the main database still owns
// its frozen accounting work. Reuse the receipt's ID so existing projections
// and any retried agent posting refer to the same charge.
func readCommittedTaskLog(tx *gorm.DB, id int, frozen *Log, issue *TaskSubmissionIssue) error {
	var stored Log
	row := lockForUpdate(tx).Where("id = ?", id).Limit(1).Find(&stored)
	if row.Error != nil {
		return row.Error
	}
	restored := row.RowsAffected == 0
	if restored {
		stored = *frozen
		stored.Id = id
		if err := tx.Create(&stored).Error; err != nil {
			return err
		}
	} else if stored.UserId != frozen.UserId || stored.Type != frozen.Type || stored.RequestId != frozen.RequestId {
		return errors.New("remote log does not match its receipt")
	}
	if issue != nil {
		if err := issue.repairCommittedLogFunding(tx, &stored, restored, false); err != nil {
			return err
		}
	}
	*frozen = stored
	return projectFundingLog(tx, &stored)
}

// ReverseUnsettledLog offsets a consume entry that committed on a separate
// log server before the primary transaction rolled back and the account disappeared.
func (issue *TaskSubmissionIssue) ReverseUnsettledLog(reversalID, publicID string, frozen *Log) error {
	submitID := issue.RequestID
	return LOG_DB.Transaction(func(tx *gorm.DB) error {
		if err := lockRemoteLogKey(tx, submitID); err != nil {
			return err
		}
		originalID, err := findRemoteLogReceipt(tx, submitID)
		if err != nil || originalID == 0 {
			return err
		}
		completed, err := findRemoteLogReceipt(tx, reversalID)
		if err != nil || completed != 0 {
			return err
		}
		var original Log
		var archived *Log
		if frozen != nil {
			original = *frozen
			if original.RequestId == "" {
				original.RequestId = submitID
			}
			if original.RequestId != submitID || original.UserId != issue.UserID || original.Type != LogTypeConsume {
				return errors.New("reversal log does not match its submission")
			}
			if err := readCommittedTaskLog(tx, originalID, &original, issue); err != nil {
				return err
			}
		} else {
			// Reversals enqueued by older versions only stored the request ID.
			row := lockForUpdate(tx).Where("id = ?", originalID).Limit(1).Find(&original)
			if row.Error != nil {
				return row.Error
			}
			if row.RowsAffected == 0 {
				var item BillingUsageItem
				if err := tx.Where("log_id = ? AND request_id = ? AND user_id = ?", originalID, submitID, issue.UserID).Take(&item).Error; err != nil {
					return fmt.Errorf("locate original charge for reversal %s: %w", reversalID, err)
				}
				original = Log{Id: item.LogId, UserId: item.UserId, Type: LogTypeConsume, RequestId: item.RequestId,
					TokenId: item.TokenId, TokenName: item.TokenName, ModelName: item.ModelName, Group: item.Group,
					CreatedAt: item.BilledAt, ChannelId: issue.ChannelID, Quota: int(item.SettlementAmount), Other: item.PriceSnapshot}
				saved := original
				archived = &saved
				if _, err := issue.fillLogFunding(&original); err != nil {
					return err
				}
			} else if original.RequestId != submitID || original.UserId != issue.UserID || original.Type != LogTypeConsume {
				return errors.New("remote reversal receipt points to another log")
			} else if err := issue.repairCommittedLogFunding(tx, &original, false, false); err != nil {
				return err
			}
		}
		other := map[string]any{"task_id": publicID, "reason": "original billing account no longer exists",
			"pre_consumed_quota": original.Quota, "refund_quota": original.Quota, "actual_quota": 0, "task_cost_state": TaskCostSettled}
		if issue.SubscriptionID > 0 && issue.ChargeData != "" {
			var receipt subscriptionRefundReceipt
			if err := common.UnmarshalJsonStr(issue.ChargeData, &receipt); err != nil {
				return err
			}
			// The ledger offsets the entire remote charge. Only the committed
			// primary receipt knows which balances actually received a credit.
			other["refund_quota"] = receipt.FundingCredit
			other["subscription_refunded"] = receipt.FundingCredit
			other["token_refunded"] = receipt.TokenCredit
			other["subscription_period"] = receipt.Period
			if receipt.ReservationPeriod != 0 {
				other["reservation_period"] = receipt.ReservationPeriod
			}
		}
		for _, key := range []string{"billing_source", "subscription_id"} {
			if v := gjson.Get(original.Other, key); v.Exists() {
				other[key] = json.RawMessage(v.Raw)
			}
		}
		refund := &Log{UserId: original.UserId, Username: original.Username, TokenId: original.TokenId, TokenName: original.TokenName,
			ChannelId: original.ChannelId, ModelName: original.ModelName, Group: original.Group,
			CreatedAt: common.GetTimestamp(), RequestId: submitID, Type: LogTypeRefund, Quota: original.Quota,
			Other: common.MapToJsonStr(other)}
		if err := writeTaskBillingLogOnce(tx, reversalID, refund, issue); err != nil {
			return err
		}
		if archived != nil {
			// The refund also supplies the per-user ledger lock when all of
			// this user's raw logs have already rotated.
			return issue.repairCommittedLogFunding(tx, archived, true, true)
		}
		return nil
	})
}
