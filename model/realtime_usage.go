package model

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/types"
	"gorm.io/gorm"
)

// A completed turn replaces the cumulative quote on the existing request.
// It never enqueues an independent debit. The regular recovery worker can
// settle the last observed total after the connection's lease expires.
const RealtimeActive = "realtime_active"

func SaveRealtimeUsage(issue TaskSubmissionIssue, work TaskSubmissionCharge) error {
	raw, err := common.Marshal(work)
	if err != nil {
		return err
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var held TaskSubmissionIssue
		if issue.SubscriptionID > 0 {
			var record SubscriptionPreConsumeRecord
			if err := lockForUpdate(tx).Where("request_id = ? AND user_id = ? AND user_subscription_id = ?", issue.RequestID, issue.UserID, issue.SubscriptionID).Take(&record).Error; err != nil {
				return err
			}
			if strings.HasPrefix(record.Status, subscriptionSettledPrefix) {
				return nil
			}
			if record.Status != "consumed" && record.Status != subscriptionExtended {
				return errors.New("subscription is closed")
			}
			row, err := claimTaskSubmissionTx(tx, issue.RequestID)
			if err != nil {
				return err
			}
			if row.Status != "" && ((row.Status != RealtimeActive && row.Status != SubscriptionInFlight && row.Status != SyncReview) || row.UserID != issue.UserID || row.SubscriptionID != issue.SubscriptionID || row.TokenID != issue.TokenID) {
				return errors.New("realtime subscription is closed")
			}
			held = issue
			held.ID, held.overflow = row.ID, row.overflow
		} else {
			if err := lockTaskSubmission(tx, issue.RequestID, &held); err != nil {
				return err
			}
			if (held.Status != WalletUsageInFlight && held.Status != SyncReview && held.Status != RealtimeActive) || held.UserID != issue.UserID || held.TokenID != issue.TokenID || held.FundingSource != BillingSourceWallet {
				return errors.New("realtime wallet is closed")
			}
		}
		held.Status, held.ChargeData = RealtimeActive, string(raw)
		held.ModelName, held.ChannelID = issue.ModelName, issue.ChannelID
		held.UpdatedAt = common.GetTimestamp()
		held.NextRetryAt = held.UpdatedAt + int64(taskReservationTTL/time.Second)
		return SaveTaskSubmissionTx(tx, &held)
	})
}

// Keep idle but connected sessions out of recovery. The socket owner stops
// this timer and waits for an outstanding renewal before returning to Gin.
func MaintainRealtimeLease(requestID string) func() {
	if requestID == "" {
		return func() {}
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTicker(taskReservationTTL / 3)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				err := submissionRows(DB.WithContext(ctx)).Where("task_id = ? AND status = ?", submissionTaskID(requestID), RealtimeActive).UpdateColumn("updated_at", common.GetTimestamp()+int64(taskReservationTTL/time.Second)).Error
				if err != nil && ctx.Err() == nil {
					common.SysError("renew realtime request " + requestID + ": " + err.Error())
				}
			}
		}
	}()
	return func() { stop(); <-done }
}

// The subscription debit, reset-aware correction and accounting intent use
// the same existing transaction as a normal disconnect. The lock and lease
// check reject a stale worker if a later turn or normal close won the race.
func RecoverRealtimeUsage(ctx context.Context, requestID string) error {
	issue, err := GetTaskSubmission(DB.WithContext(ctx), requestID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil || issue.Status != RealtimeActive || issue.NextRetryAt > common.GetTimestamp() {
		return err
	}
	if issue.SubscriptionID == 0 {
		return submissionRows(DB.WithContext(ctx)).Where("task_id = ? AND status = ? AND updated_at <= ?", submissionTaskID(requestID), RealtimeActive, common.GetTimestamp()).UpdateColumns(map[string]any{"status": WalletUsagePending, "updated_at": 0}).Error
	}
	var work TaskSubmissionCharge
	if err := common.UnmarshalJsonStr(issue.ChargeData, &work); err != nil {
		return err
	}
	if work.SubscriptionHold == nil {
		return errors.New("missing realtime subscription reservation")
	}
	accounts := ImageTaskQuotaReservation{UserID: issue.UserID, TokenID: issue.TokenID, SubscriptionID: issue.SubscriptionID, SkipToken: work.SkipToken}
	if !accounts.SkipToken {
		token, err := GetTokenById(issue.TokenID)
		if err != nil {
			return err
		}
		if token.UserId != issue.UserID {
			return errors.New("realtime token owner mismatch")
		}
		accounts.TokenKey = token.Key
	}
	_, err = SettleSubscriptionRequestWithUsage(requestID, accounts, *work.SubscriptionHold, issue.ReservedQuota, work.Quota, func(tx *gorm.DB, result types.SubscriptionSettlement) error {
		// Another node committed the subscription and its accounting work
		// together. Its pending row may already have been posted and removed.
		if result.Replayed {
			return nil
		}
		var saved TaskSubmissionIssue
		if err := lockTaskSubmission(tx, requestID, &saved); err != nil {
			return err
		}
		if saved.Status != RealtimeActive || saved.NextRetryAt > common.GetTimestamp() || saved.ChargeData != issue.ChargeData {
			return errors.New("realtime checkpoint changed")
		}
		work.Quota = int(result.Consumed)
		if work.Log != nil {
			work.Log.Quota = work.Quota
			other, err := common.StrToMap(work.Log.Other)
			if err != nil {
				return err
			}
			if other == nil {
				other = make(map[string]any)
			}
			other["subscription_consumed"] = result.Consumed
			other["subscription_used"] = result.Used
			other["subscription_total"] = result.Total
			other["subscription_post_delta"] = result.Applied
			other["subscription_remain"] = max(result.Total-result.Used, 0)
			if result.Uncollected > 0 {
				other["requested_quota"] = result.Consumed + result.Uncollected
				other["uncollected_quota"] = result.Uncollected
				other["settlement_error"] = "subscription_limit"
			}
			work.Log.Other = common.MapToJsonStr(other)
		}
		return StageSubscriptionUsage(tx, &saved, &work)
	})
	return err
}
