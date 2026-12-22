package model

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const subscriptionUsagePrefix = "quota-usage/"

func subscriptionUsageKey(requestID string) string {
	return subscriptionUsagePrefix + common.Sha1([]byte(requestID))
}

// StageSubscriptionUsage preserves the first worker's exact accounting data
// through a restart or a failed log database commit. The original funding
// receipt is locked by the caller; a replay must not replace the frozen work.
func StageSubscriptionUsage(tx *gorm.DB, issue *TaskSubmissionIssue, work *TaskSubmissionCharge) error {
	if work.ReplayedUsage {
		var marker SubscriptionPreConsumeRecord
		row := lockForUpdate(tx).Select("id").Where("request_id = ? AND status = ?", subscriptionUsageKey(issue.RequestID), "posted").Limit(1).Find(&marker)
		if row.Error != nil || row.RowsAffected > 0 {
			return row.Error
		}
	}
	data, err := common.Marshal(work)
	if err != nil {
		return err
	}
	if (issue.Status == RealtimeActive || issue.Status == SubscriptionInFlight) && !work.ReplayedUsage {
		var saved TaskSubmissionIssue
		if err := lockTaskSubmission(tx, issue.RequestID, &saved); err != nil {
			return err
		}
		if (saved.Status != issue.Status && !(issue.Status == SubscriptionInFlight && saved.Status == SyncReview)) || saved.UserID != issue.UserID || saved.TokenID != issue.TokenID || saved.SubscriptionID != issue.SubscriptionID {
			return gorm.ErrRecordNotFound
		}
		saved.Status, saved.ChargeData, saved.NextRetryAt = SubscriptionUsagePending, string(data), 0
		return SaveTaskSubmissionTx(tx, &saved)
	}
	issue.Status, issue.ChargeData = SubscriptionUsagePending, string(data)
	if !work.ReplayedUsage {
		// A pending refund already owns the request. Fail the enclosing
		// charge transaction if its intent won the race.
		return CreateTaskSubmissionTx(tx, issue)
	}
	return issue.RecordTx(tx)
}

// PostSubscriptionUsageTx publishes once under the same primary transaction
// that removes the frozen work. Historical receipts may already have a log.
func PostSubscriptionUsageTx(tx *gorm.DB, issue *TaskSubmissionIssue, work *TaskSubmissionCharge, post func(*gorm.DB, *Log) error) (*Log, error) {
	marker := SubscriptionPreConsumeRecord{RequestId: subscriptionUsageKey(issue.RequestID), UserId: issue.UserID, UserSubscriptionId: issue.SubscriptionID, Status: "posting"}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&marker).Error; err != nil {
		return nil, err
	}
	claim := tx.Model(&SubscriptionPreConsumeRecord{}).Where("request_id = ? AND status = ?", marker.RequestId, "posting").UpdateColumn("status", "posted")
	if claim.Error != nil || claim.RowsAffected == 0 {
		return nil, claim.Error
	}
	log := work.Log
	separate := !logsShareFundingTransaction()
	logTable := LOG_DB.Model(&Log{})
	if !separate {
		logTable = fundingLogTable(tx, "logs")
	}
	if work.ReplayedUsage || (log == nil && DB != LOG_DB) {
		remote, done, err := previousSubscriptionLog(logTable, issue.RequestID, marker)
		if err != nil || done {
			return nil, err
		}
		if remote != nil {
			log = remote
		}
	}
	if log != nil && log.Id == 0 {
		if err := WriteFundingLogTx(tx, marker.RequestId, log); err != nil {
			return nil, err
		}
	}
	if err := post(tx, log); err != nil {
		return nil, err
	}
	return log, nil
}

// Earlier gateways updated usage before writing the consume log and did not
// create a posting marker. A matching log on a separate server owned by this
// version can instead be a partial commit whose primary counters still need posting.
func previousSubscriptionLog(logDB *gorm.DB, requestID string, marker SubscriptionPreConsumeRecord) (*Log, bool, error) {
	var candidates []Log
	if err := logDB.Where("request_id = ? AND user_id = ? AND type = ?", requestID, marker.UserId, LogTypeConsume).Find(&candidates).Error; err != nil {
		return nil, false, err
	}
	for _, item := range candidates {
		fields := gjson.GetMany(item.Other, "billing_source", "subscription_id")
		if fields[0].String() != "subscription" || fields[1].Int() != int64(marker.UserSubscriptionId) {
			continue
		}
		if DB == LOG_DB {
			return nil, true, nil
		}
		id, err := findRemoteLogReceipt(LOG_DB, marker.RequestId)
		if err != nil || id != item.Id {
			return nil, id == 0, err
		}
		return &item, false, nil
	}
	return nil, false, nil
}

// RecordUsageStatsTx publishes the signed platform charge and its request
// count together with the log and the idempotency receipt.
func RecordUsageStatsTx(tx *gorm.DB, userID, channelID, quota int) error {
	if err := tx.Model(&User{}).Where("id = ?", userID).Updates(map[string]any{
		"used_quota": gorm.Expr("used_quota + ?", quota), "request_count": gorm.Expr("request_count + 1"),
	}).Error; err != nil {
		return err
	}
	return tx.Model(&Channel{}).Where("id = ?", channelID).UpdateColumn("used_quota", gorm.Expr("used_quota + ?", quota)).Error
}
