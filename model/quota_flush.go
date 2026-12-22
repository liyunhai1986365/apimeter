package model

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// The receipt and all increments commit together. A retry must reuse both
// the ID and the exact deltas, even when newer events share the same key.
type QuotaFlushReceipt struct {
	BatchID   string `gorm:"primaryKey;size:32"`
	CreatedAt int64
}

type quotaBatch struct {
	id   string
	rows []*QuotaData
}

const quotaBatchSize = 128

var quotaCacheKeys = sync.OnceValue(func() int {
	n := common.GetEnvOrDefault("DASHBOARD_CACHE_KEYS", 8192)
	if n < quotaBatchSize || n > 1<<20 {
		return 8192
	}
	return n
})

func quotaRetryDir() string {
	if dir := os.Getenv("DASHBOARD_RETRY_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(*common.LogDir, "quota-retry")
}

// Keep file IO outside CacheQuotaDataLock. Publish only complete files;
// their IDs survive an ambiguous commit, process exit and later replay.
func (batch quotaBatch) store(dir string) error {
	return storeQuotaRetryFile(dir, batch.id, batch.rows)
}

func storeQuotaRetryFile(dir, id string, rows any) error {
	data, err := common.Marshal(rows)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".writing-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, id+".json"))
}

// If another writer committed first, a duplicate-key error aborts this
// transaction on every dialect. Verify the receipt outside the transaction,
// including after a connection error from COMMIT itself.
func (batch quotaBatch) apply(db *gorm.DB, path string) error {
	return applyQuotaBatchOnce(db, path, batch.id, func(tx *gorm.DB) error {
		for _, delta := range batch.rows {
			if err := saveQuotaDelta(tx, delta); err != nil {
				return err
			}
		}
		return nil
	})
}

func applyQuotaBatchOnce(db *gorm.DB, path, id string, write func(*gorm.DB) error) error {
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&QuotaFlushReceipt{BatchID: id}).Error; err != nil {
			return err
		}
		if path != "" {
			// A competing flusher may have retired the file and receipt
			// before we acquired the unique key.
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
	if check := db.Model(&QuotaFlushReceipt{}).Where("batch_id = ?", id).Count(&count).Error; check == nil && count == 1 {
		return nil
	}
	return err
}

// A concurrent timer and shutdown share one flusher. Failed disk writes
// retain their immutable batches in memory until either store recovers.
var quotaRetry quotaRetryState

type quotaRetryState struct {
	memory []quotaBatch
	after  time.Time
	delay  time.Duration
}

func detachQuotaData() map[string]*QuotaData {
	CacheQuotaDataLock.Lock()
	defer CacheQuotaDataLock.Unlock()
	batch := CacheQuotaData
	CacheQuotaData = make(map[string]*QuotaData)
	return batch
}

func stageQuotaData(dir string, deltas map[string]*QuotaData, onFailure func(quotaBatch)) {
	// Consistent update order for concurrent nodes touching the same rows.
	keys := make([]string, 0, len(deltas))
	for key := range deltas {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for len(keys) > 0 {
		n := min(len(keys), quotaBatchSize)
		batch := quotaBatch{id: common.GetUUID(), rows: make([]*QuotaData, 0, n)}
		for _, key := range keys[:n] {
			batch.rows = append(batch.rows, deltas[key])
		}
		keys = keys[n:]
		if err := batch.store(dir); err != nil {
			common.SysError("stage dashboard usage: " + err.Error())
			onFailure(batch)
		}
	}
}

// No DB access on the request path, even when the periodic flusher is
// stalled. Only one producer at a time performs a high-water spill.
var quotaSpillLock sync.Mutex
var quotaSpillRetryAt time.Time

func spillQuotaData() {
	if !quotaSpillLock.TryLock() {
		return
	}
	defer quotaSpillLock.Unlock()
	if time.Now().Before(quotaSpillRetryAt) {
		return
	}
	stageQuotaData(quotaRetryDir(), detachQuotaData(), func(batch quotaBatch) {
		quotaSpillRetryAt = time.Now().Add(time.Minute)
		// Never attempted in SQL, so it is safe to coalesce these events.
		for _, delta := range batch.rows {
			mergeQuotaDelta(quotaDataKey(delta), delta)
		}
	})
}

func SaveQuotaDataCache() { saveQuotaDataCache(time.Now()) }

func saveQuotaDataCache(now time.Time) {
	quotaFlushLock.Lock()
	defer quotaFlushLock.Unlock()
	dir := quotaRetryDir()
	// Restore durable retry state after a previous local storage failure.
	unstored := quotaRetry.memory[:0]
	for _, batch := range quotaRetry.memory {
		if err := batch.store(dir); err != nil {
			unstored = append(unstored, batch)
		}
	}
	clear(quotaRetry.memory[len(unstored):])
	quotaRetry.memory = unstored
	// If an earlier batch has neither a file nor an SQL acknowledgement,
	// keep new events coalescing by key until that snapshot can be retired.
	// Do not merge new deltas into a possibly committed batch.
	stageNew := func() {
		quotaSpillLock.Lock()
		defer quotaSpillLock.Unlock()
		stageQuotaData(dir, detachQuotaData(), func(batch quotaBatch) {
			quotaRetry.memory = append(quotaRetry.memory, batch)
		})
	}
	waiting := len(unstored) > 0
	if !waiting {
		stageNew()
	}
	if now.Before(quotaRetry.after) {
		return
	}
	var saved, failed int
	var firstErr error
	apply := func(batch quotaBatch, path string) bool {
		err := batch.apply(DB, path)
		if err == nil && path != "" {
			err = os.Remove(path)
			if err == nil {
				// A power loss must not resurrect a file after its deduplication
				// key was retired. If the directory cannot be synced keep the key.
				if syncErr := syncQuotaDirectory(dir); syncErr != nil {
					common.SysError("retain dashboard receipt: " + syncErr.Error())
					saved += len(batch.rows)
					return true
				}
			}
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			failed += len(batch.rows)
			return false
		}
		saved += len(batch.rows)
		// Retire only acknowledged, no-longer-replayable receipts. An
		// interrupted cleanup leaves a harmless key, never a second delta.
		if err := DB.Delete(&QuotaFlushReceipt{}, "batch_id = ?", batch.id).Error; err != nil {
			common.SysError("retire dashboard receipt: " + err.Error())
		}
		return true
	}
	flushMemory := func() {
		kept := quotaRetry.memory[:0]
		for _, batch := range quotaRetry.memory {
			if !apply(batch, "") {
				kept = append(kept, batch)
			}
		}
		clear(quotaRetry.memory[len(kept):])
		quotaRetry.memory = kept
	}
	flushMemory()
	if waiting && len(quotaRetry.memory) == 0 {
		// SQL recovered first. Drain the newer counters in this same flush.
		stageNew()
		flushMemory()
	}
	if err := walkQuotaRetry(dir, apply); err != nil {
		common.SysError("read dashboard backlog: " + err.Error())
	}
	if firstErr != nil && saved == 0 {
		quotaRetry.delay = min(30*time.Minute, max(time.Minute, 2*quotaRetry.delay))
		quotaRetry.after = now.Add(quotaRetry.delay)
		common.SysError(fmt.Sprintf("dashboard flush: %v; deferred rows=%d; retry after %s", firstErr, failed, quotaRetry.delay))
	} else {
		quotaRetry.delay, quotaRetry.after = 0, time.Time{}
	}
	if firstErr != nil && saved > 0 {
		common.SysError(fmt.Sprintf("dashboard flush: %v; deferred rows=%d", firstErr, failed))
	}
	if saved > 0 {
		common.SysLog(fmt.Sprintf("数据看板已保存 %d 条", saved))
	}
}

func syncQuotaDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func readQuotaBatch(path, id string) (quotaBatch, error) {
	batch := quotaBatch{id: id}
	data, err := os.ReadFile(path)
	if err != nil {
		return batch, err
	}
	if err = common.Unmarshal(data, &batch.rows); err != nil {
		return batch, err
	}
	if len(batch.rows) == 0 || len(batch.rows) > quotaBatchSize {
		return batch, fmt.Errorf("invalid dashboard batch size in %s", path)
	}
	for _, row := range batch.rows {
		if row == nil || row.Count <= 0 || row.Id != 0 {
			return batch, fmt.Errorf("invalid dashboard row in %s", path)
		}
	}
	return batch, nil
}

func walkQuotaRetry(dir string, apply func(quotaBatch, string) bool) error {
	return walkQuotaFiles(dir, func(path, id string) (bool, error) {
		batch, err := readQuotaBatch(path, id)
		if err != nil {
			return false, err
		}
		return apply(batch, path), nil
	})
}

func walkQuotaFiles(dir string, visit func(path, id string) (bool, error)) error {
	d, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer d.Close()
	var firstErr error
	// Stream the directory and payloads. Do not build a list of the entire
	// backlog. Bound SQL attempts even if an outage spans several days.
	for failures := 0; failures < 8; {
		names, err := d.Readdirnames(32)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		for _, name := range names {
			id, ok := strings.CutSuffix(name, ".json")
			if !ok || len(id) != 32 {
				continue
			}
			if _, err := hex.DecodeString(id); err != nil {
				continue
			}
			path := filepath.Join(dir, name)
			ok, err = visit(path, id)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if ok {
				failures = 0
			} else {
				failures++
			}
			if failures >= 8 {
				break
			}
		}
	}
	return firstErr
}
