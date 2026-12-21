package model

import (
	"context"
	"errors"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Keep only IDs and byte estimates across network calls. Both data and
// private_data may contain a full image, including private settlement receipts.
type TaskPollCandidate struct {
	LocalOnly    bool
	Settlement   bool
	ID           int64
	SubmitTime   int64
	PayloadBytes int64
}

type TaskPollPage []TaskPollCandidate

var taskPollBatchLimits = sync.OnceValues(func() (int, int64) {
	rows := common.GetEnvOrDefault("TASK_POLL_BATCH_SIZE", 32)
	if rows < 1 || rows > 500 {
		rows = 32
	}
	mb := common.GetEnvOrDefault("TASK_POLL_BATCH_MB", 8)
	if mb < 1 || mb > 1024 {
		mb = 8
	}
	return rows, int64(mb) << 20
})

func taskPollPage(db, ids *gorm.DB, order string, skipLocal bool) (TaskPollPage, error) {
	length := func(column string) string {
		switch db.Dialector.Name() {
		case "postgres":
			return "COALESCE(octet_length(tasks." + column + "::text),0)"
		case "mysql":
			return "COALESCE(OCTET_LENGTH(tasks." + column + "),0)"
		default:
			return "COALESCE(length(CAST(tasks." + column + " AS BLOB)),0)"
		}
	}
	var page TaskPollPage
	columns := "tasks.id, tasks.submit_time, " + length("data") + " + " + length("private_data") + " + " + length("properties") + " AS payload_bytes"
	var args []any
	if skipLocal {
		// The local worker owns these jobs. They count towards cursor progress
		// but have no upstream to poll. Recovery receipts always take priority.
		flag := taskJSONText(db, "private_data", "async_image")
		truth := "'true'"
		if db.Dialector.Name() == "sqlite" {
			truth = "1"
		}
		local := flag + " = " + truth + " AND COALESCE(" + taskJSONText(db, "private_data", "upstream_task_id") + ", '') = '' AND (platform IS NULL OR platform <> ?)"
		pending := pendingTaskField(db, "pending_image_settlement") + " OR " + pendingTaskField(db, "pending_image_failure") + " OR " + pendingTaskField(db, "pending_video_settlement")
		columns += ", CASE WHEN " + pending + " THEN 1 ELSE 0 END AS settlement"
		columns += ", CASE WHEN " + local + " THEN 1 ELSE 0 END AS local_only"
		args = append(args, SandBatchPlatform)
	}
	err := db.Model(&Task{}).Select(columns, args...).Joins("JOIN (?) AS page ON page.id = tasks.id", ids).Order(order).Scan(&page).Error
	for i := range page {
		if page[i].Settlement {
			page[i].LocalOnly = false
		}
	}
	return page, err
}

func (page TaskPollPage) Walk(ctx context.Context, visit func([]*Task)) error {
	return page.walk(ctx, unfinishedSyncTasks, "id", visit)
}

// WalkSettlementsFirst partitions only metadata. Keep the two walks separate:
// ordering full rows by ID in a mixed batch could dispatch a slow request
// before the last batch of receipts. Each ID is loaded at most once.
func (page TaskPollPage) WalkSettlementsFirst(ctx context.Context, visit func([]*Task)) error {
	var receipts, ordinary TaskPollPage
	for _, ref := range page {
		if ref.Settlement {
			receipts = append(receipts, ref)
		} else {
			ordinary = append(ordinary, ref)
		}
	}
	return errors.Join(receipts.Walk(ctx, visit), ordinary.Walk(ctx, visit))
}

func WalkTimedOutTasks(ctx context.Context, cutoff int64, limit int, visit func([]*Task)) error {
	db := DB.WithContext(ctx)
	expired := func(tx *gorm.DB) *gorm.DB { return timedOutTasks(tx, cutoff) }
	ids := expired(db).Select("id").Order("submit_time, id").Limit(limit)
	page, err := taskPollPage(db, ids, "tasks.submit_time, tasks.id", false)
	if err != nil {
		return err
	}
	return page.walk(ctx, expired, "submit_time, id", visit)
}

// WalkCheckedTimeouts only revisits this poller's own candidates. A different
// worker, a restart or a failed page cannot authorize a blind global refund.
func (page TaskPollPage) WalkCheckedTimeouts(ctx context.Context, cutoff int64, visit func([]*Task)) error {
	return page.walk(ctx, func(db *gorm.DB) *gorm.DB { return timedOutTasks(db, cutoff) }, "submit_time, id", visit)
}

func (page TaskPollPage) walk(ctx context.Context, eligible func(*gorm.DB) *gorm.DB, order string, visit func([]*Task)) error {
	rows, byteLimit := taskPollBatchLimits()
	var readErr error
	for len(page) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		ids := make([]int64, 0, min(len(page), rows))
		var size int64
		consumed := 0
		for _, ref := range page {
			if ref.LocalOnly {
				consumed++
				continue
			}
			// One large receipt must be read intact even if larger than the target.
			if len(ids) > 0 && (len(ids) == rows || ref.PayloadBytes > byteLimit-size) {
				break
			}
			consumed++
			ids = append(ids, ref.ID)
			size += ref.PayloadBytes
		}
		page = page[consumed:]
		if len(ids) == 0 {
			visit(nil)
			continue
		}
		// Recheck eligibility after the initial scan and close all DB rows
		// before any downstream HTTP call or settlement transaction.
		var tasks []*Task
		if err := eligible(DB.WithContext(ctx)).Where("id IN ?", ids).Order(order).Find(&tasks).Error; err != nil {
			// Never use partially scanned records. Continue with independent
			// batches, retaining only the first error even during an outage.
			if readErr == nil {
				readErr = err
			}
			continue
		}
		visit(tasks)
	}
	return errors.Join(readErr, ctx.Err())
}
