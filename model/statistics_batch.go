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

func batchUpdate() { FlushUsageStatistics() }

// The timer and shutdown may race. Keep database and disk IO outside the
// per-counter locks. An ambiguous commit always reuses the same batch ID.
func FlushUsageStatistics() {
	statisticsFlush.Lock()
	defer statisticsFlush.Unlock()
	dir := filepath.Join(quotaRetryDir(), "statistics")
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
			if err := storeQuotaRetryFile(dir, common.GetUUID(), rows); err != nil {
				// Publication failed before any SQL attempt. Only these
				// deltas can safely be merged with newly arrived counters.
				for _, r := range rows {
					addNewRecord(r.Kind, r.ID, r.Value)
				}
				common.SysError("stage usage statistics: " + err.Error())
			}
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
		err = applyQuotaBatchOnce(db, path, id, func(tx *gorm.DB) error {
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
