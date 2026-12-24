package model

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	ImageHoldAgeSeconds     int64 = 2 * 60 * 60
	imageHoldCheckType            = "image_hold_check"
	imageHoldUnverified           = "unverified"
	imageHoldUnverifiedIdle       = "unverified_idle"
	ImageHoldAuditType            = "image_hold_audit"
	imageHoldReceiptPrefix        = "hold:"
)

// Only these states have passed the initial debit proof check.
var verifiedHoldStates = []SystemTaskStatus{"unresolved", "unqueried"}

type ImageHoldFilter struct {
	Page, PageSize, UserID, ChannelID int
	TaskID                            string
}

type ImageHold struct {
	ID             int64      `json:"id"`
	TaskID         string     `json:"task_id"`
	UserID         int        `json:"user_id"`
	ChannelID      int        `json:"channel_id"`
	UpstreamTaskID string     `json:"upstream_task_id"`
	Quota          int        `json:"quota"`
	SubmitTime     int64      `json:"submit_time"`
	LastCheckedAt  int64      `json:"last_checked_at"`
	Reason         string     `json:"reason"`
	Status         TaskStatus `json:"status"`
	FundingSource  string     `json:"funding_source"`
}

type ImageHoldPage struct {
	// Diagnostics are never actionable holds or part of the reported amount.
	UnverifiedTotal  int64       `json:"-"`
	UnverifiedItems  []ImageHold `json:"-" gorm:"-"`
	Total            int64       `json:"total"`
	TotalQuota       int64       `json:"total_quota"`
	OldestSubmitTime int64       `json:"oldest_submit_time"`
	Items            []ImageHold `json:"items" gorm:"-"`
}

func IsImageHoldCandidate(t *Task, now int64) bool {
	if t == nil || t.ID <= 0 || t.Quota <= 0 || t.SubmitTime <= 0 || now-t.SubmitTime <= ImageHoldAgeSeconds ||
		t.TaskID == "" || t.UserId <= 0 || t.ChannelId <= 0 || t.Status == TaskStatusSuccess || t.Status == TaskStatusFailure {
		return false
	}
	p := &t.PrivateData
	return p.AsyncImage && p.BillingContext != nil && strings.TrimSpace(p.UpstreamTaskID) != "" && !p.SubmissionPending &&
		p.PendingImageSettlement == nil && !t.ImageQuotaSettled() &&
		(p.BillingSource == BillingSourceWallet || p.BillingSource == BillingSourceSubscription)
}

func imageHoldKey(id int64) string { return "image-hold-" + strconv.FormatInt(id, 10) }

func HasImageHoldCheck(ctx context.Context, id int64) (bool, error) {
	var count int64
	err := DB.WithContext(ctx).Model(&SystemTask{}).Where("task_id = ? AND type = ?", imageHoldKey(id), imageHoldCheckType).Count(&count).Error
	return count != 0, err
}

// The task and the initial debit receipt are published in one transaction.
// charge_settled here means ownership passed to the task, NOT final payment.
func imageHoldProof(db *gorm.DB, t *Task) (string, error) {
	p := &t.PrivateData
	if p.BillingSource == BillingSourceSubscription {
		h := p.SubscriptionHold
		if h == nil || h.Quota <= 0 || h.Quota > t.Quota || h.ReceiptID <= 0 || h.ReceiptAt <= 0 || p.SubscriptionId <= 0 {
			return "", nil
		}
		var row SubscriptionPreConsumeRecord
		err := db.Where("id = ? AND created_at = ? AND user_id = ? AND user_subscription_id = ? AND status IN ? AND pre_consumed > 0",
			h.ReceiptID, h.ReceiptAt, t.UserId, p.SubscriptionId, []string{"consumed", subscriptionExtended}).Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		return "subscription-" + strconv.Itoa(h.ReceiptID), nil
	}
	var digest string
	if p.ImageQuotaReceipts != nil {
		for _, id := range *p.ImageQuotaReceipts {
			if strings.HasPrefix(id, imageHoldReceiptPrefix) {
				digest = strings.TrimPrefix(id, imageHoldReceiptPrefix)
				break
			}
		}
	}
	q := submissionRows(db).Where("status = ?", TaskChargeSettled)
	if digest != "" {
		q = q.Where("task_id = ?", digest)
	} else {
		// 4d0c91366 stored no reverse reference. Its handoff writes the row ID
		// first in the payload, immediately after task creation. Never infer a
		// debit from proximity in time. Check the decoded receipt below.
		q = q.Where("((created_at BETWEEN ? AND ?) OR (created_at BETWEEN ? AND ?)) AND payload LIKE ?",
			t.SubmitTime-1, t.SubmitTime+300, t.CreatedAt-1, t.CreatedAt+300, fmt.Sprintf(`{"image_task_row_id":%d,%%`, t.ID))
	}
	var row SystemTask
	if err := q.Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		return "", err
	}
	r, err := ReadTaskSubmissionRow(db, &row)
	if err != nil {
		return "", err
	}
	if r.ImageTaskRowID != t.ID || r.FundingSource != BillingSourceWallet || r.PublicTaskID != t.TaskID ||
		r.UserID != t.UserId || r.TokenID != t.TokenId || r.ChannelID != t.ChannelId || r.ReservedQuota <= 0 ||
		r.ReservedQuota > t.Quota || (r.TokenQuota != 0 && r.TokenQuota != r.ReservedQuota) ||
		(r.ModelName != "" && (p.BillingContext == nil || r.ModelName != p.BillingContext.OriginModelName)) ||
		(r.UpstreamTaskID != "" && (r.UpstreamTaskID != p.UpstreamTaskID || r.ReservedQuota != t.Quota)) {
		return "", nil
	}
	// Only the local worker can grow the hold, before binding its remote ID.
	// ReserveImageTaskQuota commits this higher task quota and debit atomically.
	return row.TaskID, nil
}

// Keep a small version-bound observation separate from the task. Never advance
// its CAS revision or update the clock used for recovery on an unknown result.
func RecordImageHoldCheck(ctx context.Context, t *Task, at int64, reason string) error {
	db := DB.WithContext(ctx)
	key := imageHoldKey(t.ID)
	if reason == "" {
		return db.Where("task_id = ? AND type = ? AND state = ? AND updated_at <= ?", key, imageHoldCheckType, strconv.FormatInt(t.ImageBase64Version, 10), at).Delete(&SystemTask{}).Error
	}
	queried := at > 0
	if !queried {
		at = common.GetTimestamp()
	}
	if !IsImageHoldCandidate(t, at) {
		return nil
	}
	version := strconv.FormatInt(t.ImageBase64Version, 10)
	// Hot path for persistent outages. A different revision requires
	// revalidation. Older concurrent queries cannot replace newer evidence.
	changes := map[string]any{"error": reason}
	status := SystemTaskStatus("unqueried")
	if queried {
		status = "unresolved"
		changes["updated_at"], changes["status"] = at, status
	}
	sameVersion := func() *gorm.DB {
		return db.Model(&SystemTask{}).Where("type = ? AND task_id = ? AND state = ? AND updated_at <= ?", imageHoldCheckType, key, version, at)
	}
	update := sameVersion().Where("status IN ?", verifiedHoldStates).UpdateColumns(changes)
	if update.Error != nil || update.RowsAffected > 0 {
		return update.Error
	}
	proof, proofErr := imageHoldProof(db, t)
	if proof == "" || proofErr != nil {
		// Keep the same bounded observation key, but never assert a debit.
		// The next poll must retry proof lookup even at the same revision.
		status, proof = imageHoldUnverifiedIdle, ""
		if queried {
			status = imageHoldUnverified
			changes["status"] = status
		}
		update = sameVersion().Where("status NOT IN ?", verifiedHoldStates).UpdateColumns(changes)
		if update.Error != nil || update.RowsAffected > 0 {
			return errors.Join(proofErr, update.Error)
		}
	}
	row := SystemTask{Type: imageHoldCheckType, TaskID: key, Status: status, LockedBy: strconv.FormatInt(t.ID, 10),
		State: version, Payload: proof, Result: t.PrivateData.UpstreamTaskID, Error: reason, UpdatedAt: at, CreatedAt: at}
	if err := db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "task_id"}}, DoNothing: true}).Create(&row).Error; err != nil {
		return errors.Join(proofErr, err)
	}
	// Late observations must not demote verified evidence. When the receipt
	// reappears without another GET, keep the last real query time.
	q := db.Model(&SystemTask{}).Where("type = ? AND task_id = ? AND updated_at <= ?", imageHoldCheckType, key, at)
	newer := db.Where("LENGTH(state) < ? OR (LENGTH(state) = ? AND state < ?)", len(version), len(version), version)
	fields := map[string]any{"state": version, "status": status, "payload": proof, "result": row.Result, "updated_at": at, "error": reason}
	if proof != "" {
		if !queried {
			recovered := sameVersion().Where("status = ?", imageHoldUnverified).UpdateColumns(map[string]any{
				"status": "unresolved", "payload": proof, "error": reason,
			})
			if recovered.Error != nil || recovered.RowsAffected > 0 {
				return recovered.Error
			}
		}
		newer = newer.Or("state = ? AND status = ?", version, imageHoldUnverifiedIdle)
		if queried {
			newer = newer.Or("state = ? AND status = ?", version, imageHoldUnverified)
		}
	}
	err := q.Where(newer).UpdateColumns(fields).Error
	return errors.Join(proofErr, err)
}

// Load only live observations. A concurrent terminal CAS, pending settlement
// or any other task change invalidates the old observation even after a crash.
func imageHoldQuery(db *gorm.DB, f ImageHoldFilter) *gorm.DB {
	cast := "BIGINT"
	if db.Dialector.Name() == common.DatabaseTypeMySQL {
		cast = "SIGNED"
	}
	// PostgreSQL may reorder predicates before filtering unrelated job types.
	number := func(col string) string {
		return "CASE WHEN h.type = 'image_hold_check' THEN CAST(h." + col + " AS " + cast + ") END"
	}
	q := db.Table("system_tasks AS h").Joins("JOIN tasks AS t ON t.id = "+number("locked_by")).
		Where("h.type = ? AND t.image_base64_version = "+number("state"), imageHoldCheckType).
		Where("t.status NOT IN ? AND t.quota > 0 AND t.submit_time > 0 AND t.submit_time < ?", []TaskStatus{TaskStatusSuccess, TaskStatusFailure}, common.GetTimestamp()-ImageHoldAgeSeconds)
	if f.UserID > 0 {
		q = q.Where("t.user_id = ?", f.UserID)
	}
	if f.ChannelID > 0 {
		q = q.Where("t.channel_id = ?", f.ChannelID)
	}
	if f.TaskID != "" {
		q = q.Where("t.task_id = ?", f.TaskID)
	}
	return q
}

func ListImageHolds(ctx context.Context, f ImageHoldFilter) (ImageHoldPage, error) {
	f.PageSize = min(100, max(1, f.PageSize))
	f.Page = max(1, f.Page)
	page := ImageHoldPage{Items: []ImageHold{}}
	db := DB.WithContext(ctx)
	if err := imageHoldQuery(db, f).Select(`COUNT(CASE WHEN h.status IN ? THEN 1 END) AS total,
        COUNT(CASE WHEN h.status NOT IN ? THEN 1 END) AS unverified_total,
        COALESCE(SUM(CASE WHEN h.status IN ? THEN t.quota END),0) AS total_quota,
        COALESCE(MIN(CASE WHEN h.status IN ? THEN t.submit_time END),0) AS oldest_submit_time`,
		verifiedHoldStates, verifiedHoldStates, verifiedHoldStates, verifiedHoldStates).Scan(&page).Error; err != nil {
		return page, err
	}
	if int64(f.Page-1) > page.Total/int64(f.PageSize) || page.Total == 0 {
		return page, nil
	}
	err := imageHoldQuery(db, f).Where("h.status IN ?", verifiedHoldStates).Select(`t.id,t.task_id,t.user_id,t.channel_id,t.quota,t.status,t.submit_time,
        h.result AS upstream_task_id,CASE WHEN h.status = 'unqueried' THEN 0 ELSE h.updated_at END AS last_checked_at,h.error AS reason,
        CASE WHEN h.payload LIKE 'subscription-%' THEN 'subscription' ELSE 'wallet' END AS funding_source`).
		Order("h.id").Limit(f.PageSize).Offset((f.Page - 1) * f.PageSize).Scan(&page.Items).Error
	return page, err
}

var ErrImageHoldChanged = errors.New("未决任务已变化或无法核实预扣归属")

// Re-read both sides of the handoff before querying and again before the CAS.
func LoadImageHold(ctx context.Context, id int64, taskID string) (*Task, error) {
	db := DB.WithContext(ctx)
	var t Task
	if err := db.Where("id = ?", id).Take(&t).Error; err != nil {
		return nil, err
	}
	p := &t.PrivateData
	if !IsImageHoldCandidate(&t, common.GetTimestamp()) || taskID != t.TaskID || t.TokenId != p.TokenId ||
		p.BillingContext == nil || p.BillingContext.OriginModelName == "" || p.BillingContext.OriginModelName != t.Properties.OriginModelName ||
		(p.BillingSource == BillingSourceWallet && (p.SubscriptionId != 0 || p.SubscriptionHold != nil)) {
		return nil, ErrImageHoldChanged
	}
	var marker SystemTask
	if err := db.Where("type = ? AND task_id = ? AND state = ? AND status IN ?", imageHoldCheckType, imageHoldKey(id), strconv.FormatInt(t.ImageBase64Version, 10), verifiedHoldStates).Take(&marker).Error; err != nil {
		return nil, err
	}
	proof, err := imageHoldProof(db, &t)
	if err != nil {
		return nil, err
	}
	if proof == "" || proof != marker.Payload || marker.Result != p.UpstreamTaskID {
		return nil, ErrImageHoldChanged
	}
	var owner User
	if err := db.Select("id").Where("id = ?", t.UserId).Take(&owner).Error; err != nil {
		return nil, err
	}
	if t.TokenId > 0 {
		var tok Token
		if err := db.Select("id").Where("id = ? AND user_id = ?", t.TokenId, t.UserId).Take(&tok).Error; err != nil {
			return nil, err
		}
	}
	if p.BillingSource == BillingSourceSubscription {
		var sub UserSubscription
		if err := db.Select("id").Where("id = ? AND user_id = ?", p.SubscriptionId, t.UserId).Take(&sub).Error; err != nil {
			return nil, err
		}
	}
	return &t, nil
}
