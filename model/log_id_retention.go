package model

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SQLite ROWID and MySQL 5.7 InnoDB after a restart can both allocate
// MAX(id)+1. A retained billing item or receipt still refers to its original ID.
const logIDMarkerType = -1

// Intermediate releases kept a high-water mark under this reserved event ID.
const taskBillingProjectionMigration = -259

func withoutLogIDMarker(db *gorm.DB) *gorm.DB {
	return db.Where("logs.type IS NULL OR logs.type <> ?", logIDMarkerType)
}

func keepArchivedLogID(tx *gorm.DB, highest int) error {
	if tx.Dialector.Name() == "postgres" || highest == 0 {
		return nil // PostgreSQL sequences persist independently of table rows.
	}
	var stored int
	if err := tx.Model(&Log{}).Select("COALESCE(MAX(id), 0)").Scan(&stored).Error; err != nil || stored >= highest {
		return err
	}
	if highest == math.MaxInt {
		return fmt.Errorf("log ID space exhausted at %d", highest)
	}

	// Use a new ID so an archived log can still be restored at its original
	// ID. NULL created_at keeps this internal row out of older cleanup jobs.
	marker := &Log{Id: highest + 1, Type: logIDMarkerType}
	if err := tx.Omit("CreatedAt").Clauses(clause.OnConflict{DoNothing: true}).Create(marker).Error; err != nil {
		return err
	}
	return tx.Where("created_at IS NULL AND type = ? AND id < ?", logIDMarkerType, marker.Id).Delete(&Log{}).Error
}

func restoreArchivedLogID() error {
	if LOG_DB.Dialector.Name() == "postgres" {
		return nil
	}
	return LOG_DB.Transaction(func(tx *gorm.DB) error {
		var usageID, ledgerID int
		if err := tx.Model(&BillingUsageItem{}).Select("COALESCE(MAX(log_id), 0)").Scan(&usageID).Error; err != nil {
			return err
		}
		if err := tx.Model(&AccountLedgerEntry{}).Select("COALESCE(MAX(log_id), 0)").Scan(&ledgerID).Error; err != nil {
			return err
		}
		var event BillingStatementEvent
		if err := tx.Select("detail").Where("id = ?", taskBillingProjectionMigration).Find(&event).Error; err != nil {
			return err
		}
		_, value, _ := strings.Cut(event.Detail, ":")
		cursor, _ := strconv.Atoi(value) // Older releases may have installed a marker without a cursor.
		return keepArchivedLogID(tx, max(usageID, ledgerID, cursor))
	})
}
