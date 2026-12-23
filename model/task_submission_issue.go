package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/types"
	"gorm.io/gorm"
)

const (
	WalletUsageInFlight       = "wallet_usage_in_flight"
	MidjourneyChargePending   = "mj_charge_pending"
	WalletUsagePending        = "wallet_usage_pending"
	SubscriptionUsagePending  = "subscription_usage_pending"
	TaskReserved              = "reserved"
	TaskTerminalPending       = "terminal_pending"
	ResourceChargePending     = "resource_charge_pending"
	ResourceInFlight          = "resource_in_flight"
	TaskSubmissionUnconfirmed = "task_submission_unconfirmed"
	TaskPersistenceFailed     = "task_persistence_failed"
	TaskRefundPending         = "refund_pending"
	TaskRefunded              = "refunded"
	TaskChargePending         = "charge_pending"
	TaskChargeSettled         = "charge_settled"
)

// TaskSubmissionCharge freezes the accepted task's price, log and revenue split for replay.
type TaskSubmissionCharge struct {
	ViolationFee        bool                        `json:"violation_fee,omitempty"`
	OverageLogOnly      bool                        `json:"overage_log_only,omitempty"`
	Midjourney          *Midjourney                 `json:"midjourney,omitempty"`
	ImageConsumption    bool                        `json:"image_consumption,omitempty"`
	SubscriptionHold    *SubscriptionHold           `json:"subscription_hold,omitempty"`
	ReverseLogRequestID string                      `json:"reverse_log_request_id,omitempty"`
	PreviousQuota       int                         `json:"previous_quota,omitempty"`
	ReplayedUsage       bool                        `json:"replayed_usage,omitempty"`
	TrackUsage          bool                        `json:"track_usage,omitempty"`
	TaskRowID           int64                       `json:"task_row_id"`
	Status              TaskStatus                  `json:"status"`
	Quota               int                         `json:"quota"`
	SkipToken           bool                        `json:"skip_token,omitempty"`
	Log                 *Log                        `json:"log,omitempty"`
	Agent               *types.AgentBillingSnapshot `json:"agent,omitempty"`
}

// TaskSubmissionIssue stores accounting work or a receipt requiring reconciliation.
// Only explicit charge and refund intents are replayed.
type SandDispatch struct {
	Profile   string `json:"profile"`
	Account   string `json:"account"`
	BaseURL   string `json:"base_url"`
	QueryPath string `json:"query_path"`
	Ark       bool   `json:"ark,omitempty"`
}

type TaskSubmissionIssue struct {
	// Session-local proof that both cache guards finished after the SQL commit.
	// Never infer this from a stored receipt or a previous process.
	ConfirmedRealtimeOwner string `json:"-"`

	ImageTaskRowID    int64         `json:"image_task_row_id,omitempty"`
	SandDispatch      *SandDispatch `json:"sand_dispatch,omitempty"`
	ID                int64         `json:"-"`
	CreatedAt         int64         `json:"created_at"`
	UpdatedAt         int64         `json:"-"`
	RequestID         string        `json:"-"`
	Status            string        `json:"-"`
	NextRetryAt       int64         `json:"-"`
	ChannelID         int           `json:"channel_id,omitempty"`
	UserID            int           `json:"user_id,omitempty"`
	TokenID           int           `json:"token_id,omitempty"`
	ModelName         string        `json:"model_name,omitempty"`
	PublicTaskID      string        `json:"public_task_id,omitempty"`
	UpstreamTaskID    string        `json:"upstream_task_id,omitempty"`
	UpstreamRequestID string        `json:"upstream_request_id,omitempty"`
	FundingSource     string        `json:"funding_source,omitempty"`
	SubscriptionID    int           `json:"subscription_id,omitempty"`
	ReservedQuota     int           `json:"reserved_quota,omitempty"`
	TokenQuota        int           `json:"token_quota,omitempty"`
	ExtraReserved     int           `json:"extra_reserved,omitempty"`
	CacheOwner        string        `json:"cache_owner,omitempty"`
	ReservationOwners string        `json:"reservation_owners,omitempty"`
	ChargeData        string        `json:"charge_data,omitempty"`
	overflow          int
}

func (issue *TaskSubmissionIssue) Record() error {
	return DB.Transaction(issue.RecordTx)
}

// FinishWalletUsage records measured usage or an explicit refund on an existing
// reservation. An outage of new inserts cannot prevent an in-flight request
// from writing its ordinary one-row result. The first terminal intent wins.
func (issue *TaskSubmissionIssue) FinishWalletUsage() error {
	if issue.Status != WalletUsagePending && issue.Status != TaskRefundPending {
		return errors.New("invalid wallet usage outcome")
	}

	err := DB.Transaction(issue.finishWalletUsageTx)
	if err == nil || errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, errWalletOutcomeConflict) {
		return err
	}
	if recoveryErr := saveWalletOutcome(issue); recoveryErr != nil {
		return errors.Join(err, recoveryErr)
	}
	return nil
}

// FinishWalletUsageBeforeDelivery publishes a synchronous HTTP success once
// the exact charge has a committed owner. Updating the primary row can then
// block or be interrupted without losing the usage already shown to the client.
func (issue *TaskSubmissionIssue) FinishWalletUsageBeforeDelivery(deliver func()) error {
	if issue.Status != WalletUsagePending {
		return errors.New("invalid wallet delivery outcome")
	}
	if err := saveWalletOutcome(issue); err != nil {
		// A separately deployed log database can be offline.
		if err := DB.Transaction(issue.finishWalletUsageTx); err != nil {
			return err
		}
		deliver()
		return nil
	}
	deliver()
	err := DB.Transaction(issue.finishWalletUsageTx)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, errWalletOutcomeConflict) {
			return err
		}
		return nil // Recovery owns the committed outcome.
	}
	// Consumption is keyed by the same request. A failed cleanup is safe to replay.
	requestID := issue.RequestID
	if err := walletOutcomeEvents(LOG_DB).Where("statement_no = ?", submissionTaskID(requestID)).Delete(&BillingStatementEvent{}).Error; err != nil {
		common.SysError("remove wallet outcome " + requestID + ": " + err.Error())
	}
	return nil
}

var errWalletOutcomeConflict = errors.New("conflicting wallet outcome")

func (issue *TaskSubmissionIssue) finishWalletUsageTx(tx *gorm.DB) error {
	var stored TaskSubmissionIssue
	if err := lockTaskSubmission(tx, issue.RequestID, &stored); err != nil {
		return err
	}
	if stored.UserID != issue.UserID || stored.TokenID != issue.TokenID || stored.FundingSource != BillingSourceWallet {
		return fmt.Errorf("%w: different funding account", errWalletOutcomeConflict)
	}
	switch stored.Status {
	case SyncReady, SyncReview, WalletUsageInFlight, RealtimeActive:
		if stored.Status == RealtimeActive && issue.Status != WalletUsagePending {
			return errWalletOutcomeConflict
		}
		stored.ChannelID, stored.ModelName = issue.ChannelID, issue.ModelName
		stored.Status, stored.ChargeData = issue.Status, issue.ChargeData
		stored.NextRetryAt, stored.UpdatedAt = 0, common.GetTimestamp()
		return SaveTaskSubmissionTx(tx, &stored)
	case WalletUsagePending, TaskChargeSettled:
		if issue.Status == WalletUsagePending {
			return nil
		}
	case TaskRefundPending, TaskRefunded:
		if issue.Status == TaskRefundPending {
			return nil
		}
	}
	return fmt.Errorf("%w: request %s already %s", errWalletOutcomeConflict, issue.RequestID, stored.Status)
}

// RecordChargeTx transfers ownership of any split-period subscription reservation
// into the durable accepted charge before replacing its reservation payload.
func (issue *TaskSubmissionIssue) RecordChargeTx(tx *gorm.DB, charge *TaskSubmissionCharge) error {
	return issue.recordTx(tx, charge)
}

func (issue *TaskSubmissionIssue) RecordTx(tx *gorm.DB) error {
	return issue.recordTx(tx, nil)
}

func (issue *TaskSubmissionIssue) recordTx(tx *gorm.DB, charge *TaskSubmissionCharge) error {
	stored, err := claimTaskSubmissionTx(tx, issue.RequestID)
	if err != nil {
		return err
	}
	if charge != nil {
		if issue.SubscriptionID > 0 && (stored.Status == TaskReserved || stored.Status == TaskSubmissionUnconfirmed) {
			hold, err := stored.subscriptionHold()
			if err != nil {
				return err
			}
			charge.SubscriptionHold = &hold
		}
		payload, err := common.Marshal(charge)
		if err != nil {
			return err
		}
		issue.ChargeData = string(payload)
	}
	if stored.Status == "" {
		issue.ID = stored.ID
		return SaveTaskSubmissionTx(tx, issue)
	}
	if stored.UserID == issue.UserID && stored.TokenID == issue.TokenID {
		allowed := stored.Status == TaskReserved || stored.Status == TaskSubmissionUnconfirmed
		if issue.Status == TaskRefundPending || issue.Status == ResourceChargePending {
			allowed = stored.Status == TaskReserved || stored.Status == ResourceInFlight
			if issue.Status == TaskRefundPending && issue.SubscriptionID > 0 && stored.SubscriptionID == issue.SubscriptionID && (stored.Status == SyncReady || stored.Status == SubscriptionInFlight || stored.Status == SyncReview) {
				allowed = true
				stored.ReservedQuota, stored.TokenQuota = issue.ReservedQuota, issue.TokenQuota
			}
		}
		if allowed {
			stored.Status, stored.ChannelID, stored.ModelName = issue.Status, issue.ChannelID, issue.ModelName
			stored.PublicTaskID, stored.UpstreamTaskID, stored.UpstreamRequestID = issue.PublicTaskID, issue.UpstreamTaskID, issue.UpstreamRequestID
			stored.NextRetryAt, stored.UpdatedAt = issue.NextRetryAt, common.GetTimestamp()
			if issue.ChargeData != "" {
				stored.ChargeData = issue.ChargeData
			}
			return SaveTaskSubmissionTx(tx, stored)
		}
		if issue.Status == WalletUsagePending && stored.Status == TaskChargeSettled {
			return nil
		}
		if stored.Status == issue.Status || issue.Status == TaskRefundPending && stored.Status == TaskRefunded {
			return nil
		}
	}
	return fmt.Errorf("submission %s already %s", issue.RequestID, stored.Status)
}

func HasPendingTaskRefunds() bool {
	var row SystemTask
	statuses := append(RecoverableTaskIssueStatuses(), RealtimeActive, WalletUsageInFlight, SubscriptionInFlight)
	if common.RedisEnabled {
		statuses = append(statuses, balanceCachePending)
	}
	return dueTaskIssues(DB, statuses).Select("id").Limit(1).Find(&row).RowsAffected > 0 || hasWalletOutcome()
}

func RecoverableTaskIssueStatuses() []string {
	return []string{SyncReady, TaskReserved, ResourceInFlight, TaskRefundPending, TaskChargePending, TaskTerminalPending, ResourceChargePending, SubscriptionUsagePending, WalletUsagePending, MidjourneyChargePending}
}

func dueTaskIssues(db *gorm.DB, statuses []string) *gorm.DB {
	now := common.GetTimestamp()
	rows := submissionRows(db).Where("status IN ? AND updated_at <= ? AND (status NOT IN ? OR created_at <= ?)", statuses, now, []string{ResourceInFlight, WalletUsageInFlight, SubscriptionInFlight}, now-int64(taskReservationTTL/time.Second))
	// Filter before both the scheduler's LIMIT 1 and the recovery page's LIMIT.
	if slices.Contains(statuses, WalletUsageInFlight) {
		rows = rows.Where("NOT ("+legacySyncWallet+")", WalletUsageInFlight)
	}
	return rows
}

func RetryPendingTaskRefunds(ctx context.Context, limit int) error {
	return RetryDueSubmissionIssues(ctx, limit, []string{TaskRefundPending}, RefundTaskSubmission)
}

func RetryDueSubmissionIssues(ctx context.Context, limit int, statuses []string, apply func(context.Context, string) error) error {
	var rows []string
	if err := dueTaskIssues(DB.WithContext(ctx), statuses).Order("updated_at, id").Limit(limit).Pluck("locked_by", &rows).Error; err != nil {
		return err
	}
	var failures error
	for _, requestID := range rows {
		if err := ctx.Err(); err != nil {
			return errors.Join(failures, err)
		}
		if err := apply(ctx, requestID); err != nil {
			failures = errors.Join(failures, fmt.Errorf("request %s: %w", requestID, err))
		}
	}
	return failures
}

// RefundTaskSubmission commits the funding credit, token credit and receipt
// together. The pending intent survives rollback and process restart.
func RefundTaskSubmission(ctx context.Context, requestID string) error {
	return ApplyTaskSubmission(ctx, requestID, nil)
}

func ApplyTaskSubmission(ctx context.Context, requestID string, post func(*gorm.DB, *TaskSubmissionIssue, *TaskSubmissionCharge) error) (err error) {
	ctx, cancel := context.WithTimeout(ctx, imageQuotaTransactionTimeout)
	defer cancel()
	var tokenCache, walletCache *imageQuotaCacheMutation
	var receipt *imageQuotaReceipt
	var atCommit bool
	err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var issue TaskSubmissionIssue
		if err := lockTaskSubmission(tx, requestID, &issue); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) && post != nil {
				return nil
			}
			return err
		}
		var charge *TaskSubmissionCharge
		walletCredit, tokenCredit := issue.ReservedQuota, issue.TokenQuota
		finalStatus := TaskRefunded
		switch issue.Status {
		case TaskRefunded, TaskChargeSettled:
			return nil
		case TaskTerminalPending, ResourceChargePending, SubscriptionUsagePending:
			if post == nil {
				return errors.New("terminal task requires its accounting work")
			}
			var work TaskSubmissionCharge
			if err := common.UnmarshalJsonStr(issue.ChargeData, &work); err != nil {
				return err
			}
			if err := post(tx, &issue, &work); err != nil {
				return err
			}
			if issue.Status == ResourceChargePending {
				// Keep the original reservation receipt for Redis recovery after a lost COMMIT acknowledgement.
				issue.Status, issue.ChargeData = TaskChargeSettled, ""
				return SaveTaskSubmissionTx(tx, &issue)
			}
			return deleteTaskSubmissionTx(tx, &issue)
		case TaskChargePending, WalletUsagePending, MidjourneyChargePending:
			if post == nil {
				return errors.New("task charge requires its accounting work")
			}
			charge = &TaskSubmissionCharge{}
			if err := common.UnmarshalJsonStr(issue.ChargeData, charge); err != nil {
				return err
			}
			walletCredit -= charge.Quota
			tokenCredit -= charge.Quota
			if charge.SkipToken {
				tokenCredit = 0
			}
			if issue.FundingSource == "user_owned_provider" {
				walletCredit, tokenCredit = 0, 0
			}
			finalStatus = TaskChargeSettled
			err := applyPendingTaskFunding(tx, &issue, charge, walletCredit, &tokenCredit)
			if errors.Is(err, gorm.ErrRecordNotFound) && issue.Status == TaskChargePending {
				if err := cancelUnfundedTask(tx, &issue, charge); err != nil {
					return err
				}
				charge, finalStatus = nil, TaskRefunded
				walletCredit, tokenCredit = issue.ReservedQuota, issue.TokenQuota
			} else if err != nil {
				return err
			}
		case TaskSubmissionUnconfirmed, TaskPersistenceFailed:
			// A worker can select an expired reservation just before dispatch wins.
			if post != nil {
				return nil
			}
			return errors.New("submission requires reconciliation")
		case WalletUsageInFlight, SubscriptionInFlight, SyncReview, RealtimeActive:
			if post != nil {
				return nil
			} // dispatch won after an expiry scan
			return errors.New("cannot refund an unconfirmed request")
		case SyncReady, TaskReserved, ResourceInFlight:
			now := common.GetTimestamp()
			if issue.NextRetryAt > now || issue.Status == ResourceInFlight && issue.UpdatedAt > now-int64(taskReservationTTL/time.Second) {
				return nil
			}
		case TaskRefundPending:
		default:
			return errors.New("submission requires reconciliation")
		}
		if issue.TokenID <= 0 {
			tokenCredit = 0
		}
		var subscriptionRefund *subscriptionRefundReceipt
		if issue.SubscriptionID > 0 && charge == nil {
			var err error
			subscriptionRefund = &subscriptionRefundReceipt{}
			tokenCredit, err = refundTaskSubscriptionTx(tx, &issue, tokenCredit, subscriptionRefund)
			if err != nil {
				return err
			}
		}
		// Match applyPendingTaskFunding: lock the wallet before the token.
		// Redis staging below already locks the token with FOR UPDATE.
		// The credit is still rolled back if either cache guard fails.
		if issue.SubscriptionID == 0 && walletCredit != 0 && charge == nil {
			result := tx.Unscoped().Model(&User{}).Where("id = ?", issue.UserID).UpdateColumn("quota", gorm.Expr("quota + ?", walletCredit))
			if result.Error != nil {
				return result.Error
			}
		}
		if common.RedisEnabled {
			receipt = &imageQuotaReceipt{owner: common.GetUUID(), refundID: issue.ID}
			cacheCtx := context.WithValue(ctx, imageQuotaReceiptKey{}, receipt)
			stage := func(key string, id int, kind string, amount int) (*imageQuotaCacheMutation, error) {
				if issue.Status == WalletUsagePending || issue.Status == MidjourneyChargePending {
					if err := rollbackWalletUsageHolds(cacheCtx, key, kind, issue.ID); err != nil {
						return nil, err
					}
				}
				guard, err := beginImageQuotaCacheMutation(cacheCtx, key, id, kind)
				if err == nil {
					_, err = guard.reserve(cacheCtx, -amount, true)
				}
				return guard, err
			}
			var err error
			if tokenCredit != 0 {
				var token Token
				row := lockForUpdate(tx.Unscoped()).Select("id", commonKeyCol).Where("id = ? AND user_id = ?", issue.TokenID, issue.UserID).Find(&token)
				if row.Error != nil {
					return row.Error
				}
				if row.RowsAffected == 0 {
					if charge != nil {
						return gorm.ErrRecordNotFound
					}
					// HardDelete removes the owner's tokens. A missing credit
					// destination must not roll back the remaining refund.
					tokenCredit = 0
				} else {
					tokenCache, err = stage(getTokenCacheKey(token.Key), issue.TokenID, "token", tokenCredit)
					if err != nil {
						return err
					}
				}
			}
			if issue.SubscriptionID == 0 && walletCredit != 0 {
				walletCache, err = stage(getUserCacheKey(issue.UserID), issue.UserID, "wallet", walletCredit)
				if err != nil {
					return err
				}
			}
			issue.CacheOwner = receipt.owner
		}
		if tokenCredit != 0 {
			result := tx.Unscoped().Model(&Token{}).Where("id = ? AND user_id = ?", issue.TokenID, issue.UserID).
				Updates(map[string]any{"remain_quota": gorm.Expr("remain_quota + ?", tokenCredit), "used_quota": gorm.Expr("used_quota - ?", tokenCredit), "accessed_time": common.GetTimestamp()})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				if charge != nil {
					return gorm.ErrRecordNotFound
				}
				tokenCredit = 0
			}
		}
		if charge != nil {
			if err := post(tx, &issue, charge); err != nil {
				return err
			}
			if issue.Status == TaskChargePending {
				if err := completeSubmissionTaskTx(tx, charge); err != nil {
					return err
				}
			}
		}
		issue.Status, issue.ChargeData = finalStatus, ""
		if subscriptionRefund != nil {
			subscriptionRefund.TokenCredit = tokenCredit
			data, err := common.Marshal(subscriptionRefund)
			if err != nil {
				return err
			}
			issue.ChargeData = string(data)
		}
		saveErr := SaveTaskSubmissionTx(tx, &issue)
		atCommit = saveErr == nil
		return saveErr
	})
	committed := err == nil
	if !committed && atCommit && receipt != nil {
		checkCtx, stop := context.WithTimeout(context.Background(), imageQuotaTransactionTimeout)
		var known bool
		committed, known = receipt.outcome(checkCtx)
		stop()
		if !known {
			return err
		}
		if committed {
			err = nil
		}
	}
	walletCache.finish(committed)
	tokenCache.finish(committed)
	if err != nil {
		// Leave the first synchronous posting failure due for the worker.
		// Subsequent failures back off so one request cannot monopolize a batch.
		retryAt := gorm.Expr("CASE WHEN status IN ? AND updated_at = 0 THEN 1 ELSE ? END", []string{SubscriptionUsagePending, WalletUsagePending, TaskTerminalPending, MidjourneyChargePending}, common.GetTimestamp()+VideoSettlementRetrySeconds)
		// A persistently broken account must not starve later refunds.
		scheduleCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		reschedule := submissionRows(DB.WithContext(scheduleCtx)).Where("task_id = ? AND status IN ?", submissionTaskID(requestID), RecoverableTaskIssueStatuses()).
			UpdateColumn("updated_at", retryAt)
		err = errors.Join(err, reschedule.Error)
	}
	return err
}

// Saved with the terminal refund so actual credits remain auditable after the
// individual reservation receipts age out.
type subscriptionRefundReceipt struct {
	ReservationPeriod int64 `json:"reservation_period,omitempty"`
	Period            int64 `json:"subscription_period"`
	FundingCredit     int64 `json:"subscription_refunded"`
	TokenCredit       int   `json:"token_refunded"`
}

// The subscription and its linked key both reset. An independent key retains
// its debit across periods and receives the full token credit.
func refundTaskSubscriptionTx(tx *gorm.DB, issue *TaskSubmissionIssue, tokenCredit int, refund *subscriptionRefundReceipt) (int, error) {
	var receipt SubscriptionPreConsumeRecord
	row := lockForUpdate(tx).Where("request_id = ?", issue.RequestID).Limit(1).Find(&receipt)
	if row.Error != nil {
		return 0, row.Error
	}
	if strings.HasPrefix(receipt.Status, subscriptionSettledPrefix) {
		return 0, nil
	}
	var sub UserSubscription
	found := lockForUpdate(tx).Where("id = ?", issue.SubscriptionID).Limit(1).Find(&sub)
	if found.Error != nil {
		return 0, found.Error
	}
	reserved := issue.ReservedQuota
	hold, err := issue.subscriptionHold()
	if err != nil {
		return 0, err
	}
	refund.ReservationPeriod = hold.Period
	var cycle subscriptionCycle
	if found.RowsAffected != 0 {
		cycle, err = subscriptionCycleTx(tx, &sub)
		if err != nil {
			return 0, err
		}
	}
	if receipt.Status == subscriptionExtended {
		total, persisted, err := receipt.reservationTx(tx, cycle, sub.LastResetTime)
		if err != nil {
			return 0, err
		}
		if total >= reserved {
			hold, reserved = persisted, total
			issue.ReservedQuota = total
			issue.ExtraReserved = total - int(receipt.PreConsumed)
			if tokenCredit > 0 {
				tokenCredit, issue.TokenQuota = total, total
			}
		}
	}
	if found.RowsAffected != 0 {
		delta, tokenDelta, _ := cycle.adjust(hold, sub.LastResetTime, -reserved)
		if sub.TokenId == issue.TokenID {
			tokenCredit = min(tokenCredit, -tokenDelta)
		}
		if receipt.Status == "refunded" && !(SubscriptionHold{Period: receipt.CreatedAt, ReceiptID: receipt.Id, ReceiptAt: receipt.CreatedAt}).expired(cycle.funding, sub.LastResetTime) {
			delta = min(0, delta+int(receipt.PreConsumed))
		}
		before := sub.AmountUsed
		if err := updateSubscriptionUsageTx(tx, &sub, int64(delta)); err != nil {
			return 0, err
		}
		refund.Period, refund.FundingCredit = sub.LastResetTime, before-sub.AmountUsed
	}
	if row.RowsAffected > 0 && receipt.Status != "refunded" {
		if err := tx.Model(&receipt).Update("status", "refunded").Error; err != nil {
			return 0, err
		}
	}
	return tokenCredit, nil
}

func applyPendingTaskFunding(tx *gorm.DB, issue *TaskSubmissionIssue, charge *TaskSubmissionCharge, credit int, tokenCredit *int) error {
	if issue.SubscriptionID > 0 {
		var sub UserSubscription
		if err := lockForUpdate(tx).First(&sub, issue.SubscriptionID).Error; err != nil {
			return err
		}
		hold := charge.SubscriptionHold
		if hold == nil {
			hold = &SubscriptionHold{Period: issue.CreatedAt, Quota: issue.ReservedQuota}
		}
		if credit == 0 {
			// An accepted task at the reserved price transfers its receipt
			// unchanged. Only a monetary adjustment needs the reset markers.
			charge.SubscriptionHold = hold
			if sub.TokenId == issue.TokenID && !charge.SkipToken {
				*tokenCredit = 0
			}
			return nil
		}
		cycle, err := subscriptionCycleTx(tx, &sub)
		if err != nil {
			return err
		}
		delta, tokenDelta, next := cycle.adjust(*hold, sub.LastResetTime, -credit)
		charge.SubscriptionHold = &next
		if sub.TokenId == issue.TokenID && !charge.SkipToken {
			*tokenCredit = -tokenDelta
		}
		return updateSubscriptionUsageTx(tx, &sub, int64(delta))
	}
	if issue.FundingSource == "user_owned_provider" || (issue.ReservedQuota == 0 && charge.Quota == 0) {
		return nil
	}
	wallet := tx.Model(&User{}).Where("id = ?", issue.UserID)
	if credit == 0 {
		return lockForUpdate(wallet).Select("id").Take(&User{}).Error
	}
	result := wallet.UpdateColumn("quota", gorm.Expr("quota + ?", credit))
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

func cancelUnfundedTask(tx *gorm.DB, issue *TaskSubmissionIssue, charge *TaskSubmissionCharge) error {
	var task Task
	if err := lockForUpdate(tx).Where("id = ? AND user_id = ?", charge.TaskRowID, issue.UserID).Where(pendingTaskField(tx, "submission_pending")).Take(&task).Error; err != nil {
		return err
	}
	from := task.Status
	task.FailVideoBilling()
	task.Quota = 0
	won, err := task.UpdateWithStatusTx(tx, from)
	if err != nil {
		return err
	}
	if !won {
		return errors.New("pending task charge lost its task")
	}
	// Main-DB logs and agent statistics rolled back with any failed charge.
	// A separate log DB may have already committed its consume receipt.
	if charge.Log != nil && DB != LOG_DB {
		// A different log writer may already have posted the consume, even
		// when today's connection can span both schemas in one transaction.
		if logsShareFundingTransaction() {
			id, err := findRemoteLogReceipt(LOG_DB, issue.RequestID)
			if err != nil || id == 0 {
				return err
			}
		}
		work, err := common.Marshal(TaskSubmissionCharge{ReverseLogRequestID: issue.RequestID, Log: charge.Log})
		if err != nil {
			return err
		}
		return CreateTaskSubmissionTx(tx, &TaskSubmissionIssue{RequestID: "terminal-" + common.GetUUID(), Status: TaskTerminalPending,
			PublicTaskID: task.TaskID, UserID: issue.UserID, ChannelID: issue.ChannelID, ChargeData: string(work)})
	}
	return nil
}

// DiscardFreeSandDispatch is only used after definite rejection or a duplicate.
func DiscardFreeSandDispatch(requestID string) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var issue TaskSubmissionIssue
		if err := lockTaskSubmission(tx, requestID, &issue); err != nil {
			return err
		}
		if issue.SandDispatch == nil || issue.Status != TaskSubmissionUnconfirmed || issue.ReservedQuota != 0 {
			return errors.New("unexpected Sand dispatch state")
		}
		return deleteTaskSubmissionTx(tx, &issue)
	})
}
