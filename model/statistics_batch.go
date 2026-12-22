package model

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// This queue has no way to change a spendable balance. Keep immutable
// statistics batches separate from the dashboard's retry payloads.
type usageDelta struct {
	Kind  int
	ID    int
	Value int
}

var statisticsFlush sync.Mutex

// Protected by statisticsFlush. If both stores fail, keep only the one
// attempted SQL batch immutable. Later, unattempted counters can coalesce.
type usageBatch struct {
	id   string
	rows []usageDelta
}

var unstoredUsage *usageBatch

func applyUsageStatistics(db *gorm.DB, path, id string, rows []usageDelta) error {
	return applyQuotaBatchOnce(db, path, id, func(tx *gorm.DB) error {
		for _, r := range rows {
			var entity any = &User{}
			column := "used_quota"
			switch r.Kind {
			case BatchUpdateTypeRequestCount:
				column = "request_count"
			case BatchUpdateTypeChannelUsedQuota:
				entity = &Channel{}
			case BatchUpdateTypeUsedQuota:
			default:
				return errors.New("invalid statistics counter")
			}
			if err := tx.Model(entity).Where("id = ?", r.ID).UpdateColumn(column, gorm.Expr(column+" + ?", r.Value)).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func batchUpdate() { FlushUsageStatistics() }

// The timer and shutdown may race. Keep database and disk IO outside the
// per-counter locks. An ambiguous commit always reuses the same batch ID.
func FlushUsageStatistics() {
	statisticsFlush.Lock()
	defer statisticsFlush.Unlock()
	dir := filepath.Join(quotaRetryDir(), "statistics")
	fallback, stop := context.WithTimeout(context.Background(), imageQuotaTransactionTimeout)
	defer stop()
	stage := func(batch *usageBatch) {
		if err := storeQuotaRetryFile(dir, batch.id, batch.rows); err == nil {
			return
		} else {
			common.SysError("stage usage statistics: " + err.Error())
		}
		if unstoredUsage != nil {
			// This batch has never been attempted on either durable store.
			for _, r := range batch.rows {
				addNewRecord(r.Kind, r.ID, r.Value)
			}
			return
		}
		db := DB.WithContext(fallback)
		if err := applyUsageStatistics(db, "", batch.id, batch.rows); err != nil {
			unstoredUsage = batch
			common.SysError(fmt.Sprintf("usage statistics pending in memory batch=%s: %v", batch.id, err))
			return
		}
		// No retry file was published. Only this process could replay it.
		if err := db.Delete(&QuotaFlushReceipt{}, "batch_id = ?", batch.id).Error; err != nil {
			common.SysError("retire usage statistics receipt: " + err.Error())
		}
	}
	if pending := unstoredUsage; pending != nil {
		unstoredUsage = nil
		stage(pending)
	}
	for kind := 0; kind < BatchUpdateTypeCount; kind++ {
		batchUpdateLocks[kind].Lock()
		store := batchUpdateStores[kind]
		batchUpdateStores[kind] = make(map[int]int)
		batchUpdateLocks[kind].Unlock()
		keys := make([]int, 0, len(store))
		for id := range store {
			keys = append(keys, id)
		}
		sort.Ints(keys)
		for len(keys) > 0 {
			n := min(quotaBatchSize, len(keys))
			rows := make([]usageDelta, 0, n)
			for _, id := range keys[:n] {
				rows = append(rows, usageDelta{kind, id, store[id]})
			}
			keys = keys[n:]
			stage(&usageBatch{id: common.GetUUID(), rows: rows})
		}
	}
	if err := syncQuotaDirectory(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		common.SysError("sync usage statistics directory: " + err.Error())
	}
	ctx, cancel := context.WithTimeout(context.Background(), imageQuotaTransactionTimeout)
	defer cancel()
	db := DB.WithContext(ctx)
	if err := walkQuotaFiles(dir, func(path, id string) (bool, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return false, err
		}
		var rows []usageDelta
		if err := common.Unmarshal(raw, &rows); err != nil {
			return false, err
		}
		if len(rows) == 0 || len(rows) > quotaBatchSize {
			return false, fmt.Errorf("invalid statistics batch %s", id)
		}
		err = applyUsageStatistics(db, path, id, rows)
		if err != nil {
			common.SysError(fmt.Sprintf("usage statistics pending batch=%s: %v", id, err))
			return false, nil
		}
		if err := os.Remove(path); err != nil {
			return false, err
		}
		if err := syncQuotaDirectory(dir); err != nil {
			return false, err
		}
		// If a concurrent process still has the file open it must recheck
		// its existence after acquiring the unique receipt.
		return true, db.Delete(&QuotaFlushReceipt{}, "batch_id = ?", id).Error
	}); err != nil {
		common.SysError("usage statistics recovery: " + err.Error())
	}
}
