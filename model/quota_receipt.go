package model

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// These are internal transaction receipts, never scheduler jobs or funding
// recovery records. Both prefixes fit task_id (64) with the 32-hex batch ID.
const (
	systemTaskTypeQuotaReceipt                   = "quota_receipt"
	quotaReceiptApplied        SystemTaskStatus  = "applied"
	dashboardReceipts          quotaReceiptScope = "quota_dashboard_"
	usageReceipts              quotaReceiptScope = "quota_usage_"
)

type quotaReceiptScope string

func (scope quotaReceiptScope) receipt(db *gorm.DB, id string) *gorm.DB {
	return db.Model(&SystemTask{}).Where("task_id = ? AND type = ? AND status = ?",
		string(scope)+id, systemTaskTypeQuotaReceipt, quotaReceiptApplied)
}

// Claim the unique key before touching counters. A duplicate aborts the
// transaction (including on PostgreSQL). Verify outside the transaction,
// also after an ambiguous COMMIT. Never infer success from a SQL error.
func (scope quotaReceiptScope) applyOnce(db *gorm.DB, path, id string, write func(*gorm.DB) error) error {
	err := db.Transaction(func(tx *gorm.DB) error {
		receipt := SystemTask{TaskID: string(scope) + id, Type: systemTaskTypeQuotaReceipt, Status: quotaReceiptApplied}
		if err := tx.Select("TaskID", "Type", "Status", "CreatedAt", "UpdatedAt").Create(&receipt).Error; err != nil {
			return err
		}
		if path != "" {
			// A competitor may have finished and retired the receipt
			// while this worker was waiting for the unique key.
			if _, err := os.Stat(path); err != nil {
				return err
			}
		}
		return write(tx)
	})
	if err == nil {
		return nil
	}
	var count int64
	if check := scope.receipt(db, id).Count(&count).Error; check == nil && count == 1 {
		return nil
	}
	return err
}

// Never expire by age: a node may be offline with a replayable file for
// arbitrarily long. Rename only after commit. The durable .done file is a
// cleanup journal: on restart it can only trigger DELETE, never a new delta.
func (scope quotaReceiptScope) retireFile(db *gorm.DB, dir, id string, alreadyDone bool) error {
	path := filepath.Join(dir, id+".json")
	done := filepath.Join(dir, id+".done")
	if !alreadyDone {
		if err := os.Rename(path, done); err != nil {
			return err
		}
	} else if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("retry file still present: %s", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncQuotaDirectory(dir); err != nil {
		return err
	}
	if err := scope.receipt(db, id).Delete(&SystemTask{}).Error; err != nil {
		return err
	}
	// A crash here can only resurrect a harmless, idempotent cleanup.
	if err := os.Remove(done); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// If publishing the file failed, only this flusher owns the snapshot.
// Remember a failed DELETE separately from unacknowledged increments.
// Limit this fallback to one cleanup ID per flusher, under its existing lock.
func (scope quotaReceiptScope) retireMemory(db *gorm.DB, pending *string) {
	if *pending == "" {
		return
	}
	if err := scope.receipt(db, *pending).Delete(&SystemTask{}).Error; err != nil {
		common.SysError("retire statistics receipt: " + err.Error())
		return
	}
	*pending = ""
}
