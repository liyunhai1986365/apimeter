package model

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Synthetic projection load only. The service tests separately prove that
// acquiring a marker requires a real reservation and an unresolved poll.
func TestImageHoldAlertBoundedQueries(t *testing.T) {
	db := singleConnectionBillingDB(t, &Task{}, &SystemTask{}, &SystemTaskLock{})
	const n = 250
	now := common.GetTimestamp()
	payload := []byte(`{"image":"` + strings.Repeat("x", 4096) + `"}`)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		for start := 0; start < n; start += 50 {
			var tasks []Task
			var markers []SystemTask
			for i := start; i < start+50; i++ {
				id := int64(i + 1)
				remoteID := fmt.Sprintf("upstream-%d", id)
				tasks = append(tasks, Task{
					ID: id, TaskID: fmt.Sprintf("paid-%d", id), UserId: 7, ChannelId: 9, Quota: 5210,
					SubmitTime: now - 8000 - id, Status: TaskStatusSubmitted, Data: payload,
					PrivateData: TaskPrivateData{AsyncImage: true, UpstreamTaskID: remoteID, BillingSource: BillingSourceWallet},
				})
				markers = append(markers, SystemTask{
					Type: imageHoldCheckType, TaskID: imageHoldKey(id), LockedBy: strconv.FormatInt(id, 10),
					Status: "unresolved", State: "0", Result: remoteID, Error: "HTTP 503", UpdatedAt: now,
				})
			}
			if err := tx.Create(&tasks).Error; err != nil {
				return err
			}
			if err := tx.Create(&markers).Error; err != nil {
				return err
			}
		}
		return nil
	}))
	var reads int
	count := func(*gorm.DB) { reads++ }
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:alert_reads", count))
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:alert_rows", count))
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	started := time.Now()
	page, err := ClaimImageHoldAlert(t.Context(), now)
	elapsed := time.Since(started)
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	require.EqualValues(t, n, page.Total)
	require.EqualValues(t, n*5210, page.TotalQuota)
	require.EqualValues(t, now-8000-n, page.OldestSubmitTime)
	require.Len(t, page.Items, 3)
	require.Equal(t, 3, reads, "lease check, aggregate and 3 examples")
	t.Logf("db=%s held=%d quota=%d returned=%d reads=%d elapsed=%s go_alloc_bytes=%d", db.Dialector.Name(), page.Total, page.TotalQuota, len(page.Items), reads, elapsed, after.TotalAlloc-before.TotalAlloc)
	reads = 0
	page, err = ClaimImageHoldAlert(t.Context(), now+1)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	require.Equal(t, 1, reads, "a live lease suppresses even the aggregate query")
	reads = 0
	page, err = ListImageHolds(t.Context(), ImageHoldFilter{Page: 3, PageSize: 10000})
	require.NoError(t, err)
	require.Equal(t, 2, reads)
	require.Len(t, page.Items, 50)
	require.EqualValues(t, n, page.Items[49].ID)
}

// Startup also sweeps expired system_task_locks. Reproduce the deletion
// between the lease helper's INSERT conflict and its subsequent SELECT.
func TestImageHoldAlertStaleLeaseSweep(t *testing.T) {
	db := singleConnectionBillingDB(t, &Task{}, &SystemTask{}, &SystemTaskLock{})
	now := common.GetTimestamp()
	task := Task{TaskID: "expired-lease", UserId: 11, ChannelId: 15, Quota: 100, Status: TaskStatusSubmitted, SubmitTime: now - 8000}
	require.NoError(t, db.Create(&task).Error)
	require.NoError(t, db.Create(&SystemTask{Type: imageHoldCheckType, TaskID: imageHoldKey(task.ID), LockedBy: strconv.FormatInt(task.ID, 10), State: "0", Status: "unresolved"}).Error)
	require.NoError(t, db.Create(&SystemTaskLock{Type: ImageHoldAlertType, TaskID: ImageHoldAlertType, LockedBy: "old", LockedUntil: now - 1}).Error)
	removed := false
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:f04_sweep", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*SystemTaskLock); ok && !removed {
			removed = true
			require.NoError(t, db.Where("type = ? AND locked_until < ?", ImageHoldAlertType, now).Delete(&SystemTaskLock{}).Error)
		}
	}))
	page, err := ClaimImageHoldAlert(t.Context(), now)
	require.True(t, removed)
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Total)
	page, err = ClaimImageHoldAlert(t.Context(), now)
	require.NoError(t, err)
	require.Zero(t, page.Total)
}
