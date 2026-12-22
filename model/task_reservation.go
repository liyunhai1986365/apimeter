package model

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/types"
	"gorm.io/gorm"
)

var ErrTaskWalletReservation = errors.New("insufficient wallet quota for task")

// A reservation which never reached dispatch can be released by another worker.
// Dispatch changes the status before the POST, so a slow provider never races a refund.
const taskReservationTTL = 15 * time.Minute

// If a retry crosses a subscription reset, only holds from the new period
// still exist. Keep that portion in the reservation's existing charge data.
type SubscriptionHold struct {
	Period     int64 `json:"subscription_period"`
	Quota      int   `json:"subscription_period_quota"`
	ReceiptID  int   `json:"subscription_receipt_id,omitempty"`
	ReceiptAt  int64 `json:"subscription_receipt_at,omitempty"`
	TokenQuota *int  `json:"subscription_token_hold,omitempty"`
}

// Pre-upgrade reservations stored the snapshot only after a cross-period top-up.
func (issue *TaskSubmissionIssue) subscriptionHold() (SubscriptionHold, error) {
	hold := SubscriptionHold{Period: issue.CreatedAt, Quota: issue.ReservedQuota}
	if issue.ChargeData != "" {
		if issue.Status == TaskChargePending {
			var charge TaskSubmissionCharge
			if err := common.UnmarshalJsonStr(issue.ChargeData, &charge); err != nil {
				return hold, err
			}
			if charge.SubscriptionHold != nil {
				hold = *charge.SubscriptionHold
			}
			return hold, nil
		}
		err := common.UnmarshalJsonStr(issue.ChargeData, &hold)
		return hold, err
	}
	return hold, nil
}

// A live synchronous request owns its charge until its handler records the
// result. A stopped gateway cannot deliver the result and its hold can expire.
func KeepResourceReservation(ctx context.Context, requestID string) (func(), error) {
	return keepResourceReservation(ctx, requestID, taskReservationTTL/3)
}

func keepResourceReservation(ctx context.Context, requestID string, interval time.Duration) (func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	db := DB.WithContext(ctx)
	renew := func(from string) *gorm.DB {
		now := common.GetTimestamp()
		return submissionRows(db).Where("task_id = ? AND status = ?", submissionTaskID(requestID), from).
			UpdateColumns(map[string]any{"status": ResourceInFlight, "created_at": now, "updated_at": now + int64(taskReservationTTL/time.Second)})
	}
	claim := renew(TaskReserved)
	if claim.Error != nil || claim.RowsAffected != 1 {
		cancel()
		if claim.Error != nil {
			return nil, claim.Error
		}
		return nil, errors.New("resource reservation no longer available")
	}
	// Short requests stop the timer before any heartbeat starts.
	timer := time.AfterFunc(interval, func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if err := renew(ResourceInFlight).Error; err != nil && ctx.Err() == nil {
				common.SysError(fmt.Sprintf("renew resource reservation %s: %v", requestID, err))
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	return func() { timer.Stop(); cancel() }, nil
}

// Hold the reservation through the balance updates so dispatch, top-up and
// refund each see the previous writer's committed status.
func lockTaskSubmission(tx *gorm.DB, requestID string, issue *TaskSubmissionIssue) error {
	if tx.Dialector.Name() == common.DatabaseTypeSQLite {
		// SQLite needs a write reservation before the first read. Upgrading a
		// read lock later can deadlock with a concurrent dispatch or refund.
		if err := submissionRows(tx).Where("task_id = ?", submissionTaskID(requestID)).
			UpdateColumn("status", gorm.Expr("status")).Error; err != nil {
			return err
		}
	}
	stored, err := GetTaskSubmission(lockForUpdate(tx), requestID)
	if err == nil {
		*issue = *stored
	}
	return err
}

// The ordinary request receipt already records the subscription debit. Charge
// its token in that transaction, after a due cycle may replace the balance.
func ReserveSubscriptionRequest(requestID string, accounts ImageTaskQuotaReservation, quota int) (*SubscriptionPreConsumeResult, error) {
	if requestID == "" || accounts.UserID <= 0 || quota <= 0 {
		return nil, errors.New("invalid subscription reservation")
	}
	now := GetDBTimestamp()
	var sub SubscriptionPreConsumeResult
	err := commitSubscriptionRequest(requestID, common.GetUUID(), func(tx *gorm.DB, receipt *imageQuotaReceipt) (*imageQuotaCacheMutation, error) {
		if err := preConsumeSubscriptionTx(tx, requestID, accounts.UserID, accounts.SubscriptionID, int64(quota), now, &sub); err != nil {
			return nil, err
		}
		receipt.subscriptionReceiptID = int64(sub.Hold.ReceiptID)
		if accounts.TrackSyncDispatch {
			if sub.reused {
				return nil, errors.New("duplicate synchronous subscription request")
			}
			data, err := common.Marshal(sub.Hold)
			if err != nil {
				return nil, err
			}
			issue := TaskSubmissionIssue{RequestID: requestID, Status: SyncReady, NextRetryAt: syncDeadline(), UserID: accounts.UserID, TokenID: accounts.TokenID, FundingSource: BillingSourceSubscription, SubscriptionID: sub.UserSubscriptionId, ReservedQuota: quota, ChargeData: string(data)}
			if !accounts.SkipToken {
				issue.TokenQuota = quota
			}
			if err := CreateTaskSubmissionTx(tx, &issue); err != nil {
				return nil, err
			}
		}
		if sub.reused || accounts.SkipToken {
			return nil, nil
		}
		return reserveSubscriptionTokenTx(tx, tx.Statement.Context, accounts, quota)
	})
	if err != nil {
		return nil, err
	}
	return &sub, nil
}

const subscriptionSettledPrefix = "settled/"

// ExtendSubscriptionRequest only debits the amount above the largest committed
// quote. Both accounts and the receipt documenting that increase commit together.
func ExtendSubscriptionRequest(requestID string, accounts ImageTaskQuotaReservation, target int) (int, SubscriptionHold, error) {
	var reserved int
	var hold SubscriptionHold
	err := commitSubscriptionRequest(requestID, common.GetUUID(), func(tx *gorm.DB, receipt *imageQuotaReceipt) (*imageQuotaCacheMutation, error) {
		var record SubscriptionPreConsumeRecord
		if err := lockForUpdate(tx).Where("request_id = ? AND user_id = ? AND user_subscription_id = ?", requestID, accounts.UserID, accounts.SubscriptionID).Take(&record).Error; err != nil {
			return nil, err
		}
		if record.Status != "consumed" && record.Status != subscriptionExtended {
			return nil, errors.New("subscription reservation is no longer open")
		}
		var sub UserSubscription
		if err := lockForUpdate(tx).First(&sub, accounts.SubscriptionID).Error; err != nil {
			return nil, err
		}
		cycle, err := subscriptionCycleTx(tx, &sub)
		if err != nil {
			return nil, err
		}
		reserved, hold, err = record.reservationTx(tx, cycle, sub.LastResetTime)
		if err != nil || target <= reserved {
			return nil, err
		}
		delta := target - reserved
		if err := updateSubscriptionUsageTx(tx, &sub, int64(delta)); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrImageTaskSubscriptionReservation, err)
		}
		growth := SubscriptionPreConsumeRecord{RequestId: record.topUpPrefix() + common.GetUUID(), UserId: accounts.UserID,
			UserSubscriptionId: sub.Id, PreConsumed: int64(delta), Status: "top_up"}
		if err := tx.Create(&growth).Error; err != nil {
			return nil, err
		}
		if record.Status != subscriptionExtended {
			if err := tx.Model(&record).Update("status", subscriptionExtended).Error; err != nil {
				return nil, err
			}
		}
		receipt.subscriptionReceiptID, receipt.owner = int64(growth.Id), "grow:"+growth.RequestId
		_, _, hold = cycle.adjust(hold, sub.LastResetTime, delta)
		hold.ReceiptID, hold.ReceiptAt = growth.Id, growth.CreatedAt
		reserved = target
		if accounts.SkipToken {
			return nil, nil
		}
		return reserveSubscriptionTokenTx(tx, tx.Statement.Context, accounts, delta)
	})
	return reserved, hold, err
}

// A terminal receipt distinguishes a committed settlement from a rolled-back
// attempt, including after a worker loses the COMMIT or Redis acknowledgement.
func SettleSubscriptionRequest(requestID string, accounts ImageTaskQuotaReservation, hold SubscriptionHold, reserved, actual int) (types.SubscriptionSettlement, error) {
	return SettleSubscriptionRequestWithUsage(requestID, accounts, hold, reserved, actual, nil)
}

// SettleSubscriptionRequestWithUsage stores the exact usage to publish in the
// same primary transaction as the final debit. Other settlement callers retain
// their original limit-error contract when they have no delivered usage to post.
func SettleSubscriptionRequestWithUsage(requestID string, accounts ImageTaskQuotaReservation, hold SubscriptionHold, reserved, actual int, stage func(*gorm.DB, types.SubscriptionSettlement) error) (types.SubscriptionSettlement, error) {
	result := types.SubscriptionSettlement{Consumed: int64(actual)}
	nonce := rand.Text()
	err := commitSubscriptionRequest(requestID, subscriptionSettledPrefix+nonce, func(tx *gorm.DB, receipt *imageQuotaReceipt) (*imageQuotaCacheMutation, error) {
		guard, err := settleSubscriptionRequestTx(tx, receipt, requestID, nonce, accounts, hold, reserved, actual, &result, stage != nil)
		if err == nil && stage != nil {
			err = stage(tx, result)
		}
		return guard, err
	})
	return result, err
}

func settleSubscriptionRequestTx(tx *gorm.DB, receipt *imageQuotaReceipt, requestID, nonce string, accounts ImageTaskQuotaReservation, hold SubscriptionHold, reserved, actual int, result *types.SubscriptionSettlement, delivered bool) (*imageQuotaCacheMutation, error) {
	var record SubscriptionPreConsumeRecord
	if err := lockForUpdate(tx).Where("request_id = ? AND user_id = ? AND user_subscription_id = ?", requestID, accounts.UserID, accounts.SubscriptionID).Take(&record).Error; err != nil {
		return nil, err
	}
	receipt.subscriptionReceiptID = int64(record.Id)
	replayed := strings.HasPrefix(record.Status, subscriptionSettledPrefix)
	extended := record.Status == subscriptionExtended
	if !replayed && record.Status != "consumed" && !extended {
		return nil, errors.New("subscription reservation is no longer open")
	}
	delta := actual - reserved
	adjustBalance := !replayed && (extended || delta != 0)
	account := tx.Select("id", "amount_total", "amount_used")
	if adjustBalance {
		account = lockForUpdate(tx).Select("id", "amount_total", "amount_used", "last_reset_time", "token_id")
	}
	var sub UserSubscription
	if err := account.First(&sub, accounts.SubscriptionID).Error; err != nil {
		// Previously settled and fully prepaid deliveries survive removal of the plan.
		if adjustBalance || !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}
	result.Total, result.Used = sub.AmountTotal, sub.AmountUsed
	if replayed {
		result.Replayed = true
		if amount, _, ok := strings.Cut(strings.TrimPrefix(record.Status, subscriptionSettledPrefix), "."); ok {
			committed, err := strconv.ParseInt(amount, 36, 64)
			if err != nil {
				return nil, err
			}
			result.Consumed = committed
		}
		return nil, nil
	}
	if adjustBalance {
		cycle, err := subscriptionCycleTx(tx, &sub)
		if err != nil {
			return nil, err
		}
		if extended {
			total, persisted, err := record.reservationTx(tx, cycle, sub.LastResetTime)
			if err != nil {
				return nil, err
			}
			if total >= reserved {
				delta, hold = actual-total, persisted
			}
		}
		funded, linked, _ := cycle.adjust(hold, sub.LastResetTime, delta)
		// The delivered response cannot be recalled. Finalize the paid
		// reservation and record the uncollected overage for reconciliation.
		if delivered && funded > 0 && sub.AmountTotal > 0 && int64(funded) > sub.AmountTotal-sub.AmountUsed {
			result.Uncollected = int64(delta)
			result.Consumed -= result.Uncollected
			delta = 0
		} else {
			before := sub.AmountUsed
			if err := updateSubscriptionUsageTx(tx, &sub, int64(funded)); err != nil {
				return nil, err
			}
			result.Used = sub.AmountUsed
			result.Applied = sub.AmountUsed - before
			if sub.TokenId == accounts.TokenID {
				delta = linked
			}
		}
	}
	// The bounded receipt records the committed amount and identifies a
	// Redis mutation whose primary COMMIT acknowledgement may have been lost.
	status := (subscriptionSettledPrefix + strconv.FormatInt(result.Consumed, 36) + "." + nonce)[:32]
	receipt.owner = status + ":" + requestID
	if err := tx.Model(&record).Update("status", status).Error; err != nil {
		return nil, err
	}
	if accounts.SkipToken || delta == 0 {
		return nil, nil
	}
	accounts.TokenUnlimited = true
	return reserveSubscriptionTokenTx(tx, tx.Statement.Context, accounts, delta)
}

func commitSubscriptionRequest(requestID, owner string, apply func(*gorm.DB, *imageQuotaReceipt) (*imageQuotaCacheMutation, error)) error {
	ctx, cancel := context.WithTimeout(context.Background(), imageQuotaTransactionTimeout)
	defer cancel()
	receipt := &imageQuotaReceipt{owner: owner + ":" + requestID}
	ctx = context.WithValue(ctx, imageQuotaReceiptKey{}, receipt)
	var guard *imageQuotaCacheMutation
	atCommit := false
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		guard, err = apply(tx, receipt)
		atCommit = err == nil
		return err
	})
	if err != nil && atCommit {
		check, stop := context.WithTimeout(context.Background(), imageQuotaTransactionTimeout)
		committed, known := receipt.outcome(check)
		stop()
		if !known {
			return err
		}
		if committed {
			err = nil
		}
	}
	guard.finish(err == nil)
	return err
}

func reserveSubscriptionTokenTx(tx *gorm.DB, ctx context.Context, accounts ImageTaskQuotaReservation, quota int) (*imageQuotaCacheMutation, error) {
	var guard *imageQuotaCacheMutation

	if common.RedisEnabled {
		var err error
		guard, err = beginImageQuotaCacheMutation(ctx, getTokenCacheKey(accounts.TokenKey), accounts.TokenID, "token")
		if err != nil {
			return guard, err
		}
		result, err := guard.reserve(ctx, quota, accounts.TokenUnlimited)
		if err != nil {
			return guard, err
		}
		if result == cacheQuotaInsufficient {
			return guard, ErrImageTaskTokenReservation
		}

	}
	q := tx.Where("user_id = ?", accounts.UserID)
	if !accounts.TokenUnlimited {
		q = q.Where("remain_quota >= ?", quota)
	}
	changed, err := debitTokenQuotaDB(q, accounts.TokenID, quota)
	if err == nil && !changed {
		err = ErrImageTaskTokenReservation
	}
	return guard, err
}

func ReserveTaskSubmission(issue *TaskSubmissionIssue, previous int, tokenKey string, unlimited, skipToken bool) (*SubscriptionPreConsumeResult, error) {
	return reserveSubmission(issue, previous, tokenKey, unlimited, skipToken, false)
}

// ReserveWalletUsage leaves an in-flight receipt even for a trust-bypassed
// request. Only a retry after paid admission may reserve additional wallet debt.
func ReserveWalletUsage(issue *TaskSubmissionIssue, previous int, tokenKey string, unlimited, skipToken, allowDebt bool) error {
	if issue.Status != SyncReady {
		issue.Status = WalletUsageInFlight
	}
	issue.NextRetryAt = syncDeadline()
	_, err := reserveSubmission(issue, previous, tokenKey, unlimited, skipToken, allowDebt)
	return err
}

func reserveSubmission(issue *TaskSubmissionIssue, previous int, tokenKey string, unlimited, skipToken, allowDebt bool) (*SubscriptionPreConsumeResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), imageQuotaTransactionTimeout)
	defer cancel()
	delta := issue.ReservedQuota - max(previous, 0)
	walletUsage := (issue.Status == WalletUsageInFlight || issue.Status == SyncReady) && issue.FundingSource == BillingSourceWallet
	if issue.RequestID == "" || delta < 0 || delta == 0 && (!walletUsage || previous >= 0) {
		return nil, errors.New("invalid task reservation")
	}
	if !walletUsage {
		issue.Status = TaskReserved
		issue.NextRetryAt = common.GetTimestamp() + int64(taskReservationTTL/time.Second)
	}
	issue.TokenQuota = issue.ReservedQuota
	if skipToken {
		issue.TokenQuota = 0
	}
	var sub *SubscriptionPreConsumeResult
	var subscriptionNow int64
	if issue.FundingSource == "subscription" && previous < 0 {
		subscriptionNow = GetDBTimestamp()
	}
	receipt := &imageQuotaReceipt{owner: "reserve:" + common.GetUUID()}
	ctx = context.WithValue(ctx, imageQuotaReceiptKey{}, receipt)
	var tokenGuard, walletGuard *imageQuotaCacheMutation
	atCommit := false
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if previous < 0 {
			issue.ReservationOwners = "|" + receipt.owner + "|"
			if err := CreateTaskSubmissionTx(tx, issue); err != nil {
				return err
			}
		} else {
			var saved TaskSubmissionIssue
			if err := lockTaskSubmission(tx, issue.RequestID, &saved); err != nil {
				return err
			}
			if walletUsage && (saved.Status == SyncReady || saved.Status == SyncReview || saved.Status == WalletUsageInFlight) {
				issue.Status = saved.Status
			}
			if walletUsage && saved.Status == RealtimeActive {
				issue.Status, issue.NextRetryAt = saved.Status, saved.NextRetryAt
				// Only retire this connection's acknowledged previous top-up.
				// Initial reservations and unresolved cache markers must survive.
				if owner := issue.ConfirmedRealtimeOwner; owner != "" && strings.HasSuffix(saved.ReservationOwners, "|"+owner+"|") {
					saved.ReservationOwners = strings.TrimSuffix(saved.ReservationOwners, owner+"|")
				}
				allowDebt = false
			}
			if saved.Status != issue.Status || saved.ReservedQuota != previous || saved.UserID != issue.UserID || saved.TokenID != issue.TokenID {
				return errors.New("task reservation already transferred")
			}
			issue.ID, issue.ReservationOwners = saved.ID, saved.ReservationOwners+receipt.owner+"|"
			issue.CreatedAt, issue.ChargeData, issue.overflow = saved.CreatedAt, saved.ChargeData, saved.overflow
			issue.UpdatedAt = common.GetTimestamp()
			issue.ExtraReserved = saved.ExtraReserved + delta
		}
		receipt.refundID = issue.ID
		if delta == 0 {
			atCommit = true
			return nil
		}
		reserveCache := func(key string, id int, kind string, allowDebt bool, guard **imageQuotaCacheMutation) (bool, error) {
			if !common.RedisEnabled {
				return false, nil
			}
			var err error
			*guard, err = beginImageQuotaCacheMutation(ctx, key, id, kind)
			if err != nil {
				return false, err
			}
			outcome, err := (*guard).reserve(ctx, delta, allowDebt)
			if err != nil {
				return false, err
			}
			if outcome == cacheQuotaInsufficient {
				if kind == "wallet" {
					return false, ErrTaskWalletReservation
				}
				return false, ErrImageTaskTokenReservation
			}
			return outcome == cacheQuotaOK, nil
		}

		if issue.FundingSource == "subscription" {
			var hold SubscriptionHold
			if previous < 0 {
				sub = &SubscriptionPreConsumeResult{}
				if err := preConsumeSubscriptionTx(tx, issue.RequestID, issue.UserID, issue.SubscriptionID, int64(delta), subscriptionNow, sub); err != nil {
					return err
				}
				issue.SubscriptionID = sub.UserSubscriptionId
				hold = sub.Hold
			} else {
				var subscription UserSubscription
				if err := lockForUpdate(tx).First(&subscription, issue.SubscriptionID).Error; err != nil {
					return err
				}
				if err := updateSubscriptionUsageTx(tx, &subscription, int64(delta)); err != nil {
					return err
				}
				previousIssue := *issue
				previousIssue.ReservedQuota = previous
				previousHold, err := previousIssue.subscriptionHold()
				if err != nil {
					return err
				}
				cycle, err := subscriptionCycleTx(tx, &subscription)
				if err != nil {
					return err
				}
				_, _, hold = cycle.adjust(previousHold, subscription.LastResetTime, delta)
			}
			raw, err := common.Marshal(hold)
			if err != nil {
				return err
			}
			issue.ChargeData = string(raw)
		} else {
			_, err := reserveCache(getUserCacheKey(issue.UserID), issue.UserID, "wallet", allowDebt, &walletGuard)
			if err != nil {
				return err
			}
			q := tx.Model(&User{}).Where("id = ?", issue.UserID)
			if !allowDebt {
				q = q.Where("quota >= ?", delta)
			}
			result := q.UpdateColumn("quota", gorm.Expr("quota - ?", delta))
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrTaskWalletReservation
			}
		}
		if !skipToken {
			var err error
			tokenGuard, err = reserveSubscriptionTokenTx(tx, ctx, ImageTaskQuotaReservation{UserID: issue.UserID, TokenID: issue.TokenID,
				TokenKey: tokenKey, TokenUnlimited: unlimited}, delta)
			if err != nil {
				return err
			}
		}
		if previous < 0 && issue.FundingSource != "subscription" {
			// The first INSERT already includes the full wallet reservation.
			atCommit = true
			return nil
		}
		err := SaveTaskSubmissionTx(tx, issue)
		atCommit = err == nil
		return err
	})
	committed := err == nil
	if !committed && atCommit {
		checkCtx, stop := context.WithTimeout(context.Background(), imageQuotaTransactionTimeout)
		known := false
		committed, known = receipt.outcome(checkCtx)
		stop()
		if !known {
			return nil, err
		}
		if committed {
			err = nil
		}
	}
	tokenDone := tokenGuard.finish(committed)
	walletDone := walletGuard.finish(committed)
	if committed && issue.Status == RealtimeActive {
		issue.ConfirmedRealtimeOwner = ""
		if tokenDone && walletDone {
			issue.ConfirmedRealtimeOwner = receipt.owner
		}
	}
	return sub, err
}

// Dispatch and rejection transitions are conditional, including the lease race
// with a worker reclaiming an unused reservation.
func SetTaskDispatch(requestID string, channelID int, modelName string, dispatched bool, sand ...*SandDispatch) error {
	from, to := TaskReserved, TaskSubmissionUnconfirmed
	if !dispatched {
		from, to = to, from
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var issue TaskSubmissionIssue
		if err := lockTaskSubmission(tx, requestID, &issue); err != nil {
			return err
		}
		if issue.Status != from {
			return fmt.Errorf("task reservation no longer in %s", from)
		}
		issue.SandDispatch = nil
		if dispatched && len(sand) > 0 {
			issue.SandDispatch = sand[0]
		}
		issue.Status, issue.ChannelID, issue.ModelName = to, channelID, modelName
		issue.UpdatedAt = common.GetTimestamp()
		issue.NextRetryAt = issue.UpdatedAt + int64(taskReservationTTL/time.Second)
		return SaveTaskSubmissionTx(tx, &issue)
	})
}
