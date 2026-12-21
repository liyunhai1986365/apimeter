package model

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/stretchr/testify/require"
)

// Run against SQLite and optionally the isolated MySQL/PostgreSQL fixtures.
func TestImagePollPageReceiptsAndTimeout(t *testing.T) {
	oldDB, oldLimits := DB, taskPollBatchLimits
	DB = testdb.AssetOpener(t, filepath.Join(t.TempDir(), "tasks.db"))()
	taskPollBatchLimits = func() (int, int64) { return 2, 512 }
	t.Cleanup(func() { DB, taskPollBatchLimits = oldDB, oldLimits })
	require.NoError(t, DB.AutoMigrate(&Task{}))
	pool, err := DB.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	payload := []byte(`{"state":"succeeded","data":"` + strings.Repeat("图", 300) + `"}`)
	records := []Task{
		{TaskID: "local", PrivateData: TaskPrivateData{AsyncImage: true}, Data: payload},
		{TaskID: "upstream", PrivateData: TaskPrivateData{AsyncImage: true, UpstreamTaskID: "provider"}},
		{TaskID: "staged", PrivateData: TaskPrivateData{AsyncImage: true, PendingImageSettlement: &ImageSettlement{Quota: 123, Data: payload}}},
		{TaskID: "declined", PrivateData: TaskPrivateData{AsyncImage: true, PendingImageSettlement: &ImageSettlement{Quota: 45, DeliveryFailure: "failed", Data: payload}}},
		{TaskID: "unpublished", PrivateData: TaskPrivateData{SubmissionPending: true}},
		{TaskID: "legacy"},
		{TaskID: "changed"},
		{TaskID: "large", Data: payload},
		{TaskID: "video", PrivateData: TaskPrivateData{PendingVideoSettlement: &VideoSettlement{Quota: 5, Data: payload}}},
		{TaskID: "sand", Platform: SandBatchPlatform, PrivateData: TaskPrivateData{AsyncImage: true}},
	}
	for i := range records {
		task := &records[i]
		task.Status = TaskStatusInProgress
		task.SubmitTime = 1
		task.UpdatedAt = 1
		require.NoError(t, DB.Create(task).Error)
	}
	page, err := new(TaskPollCursor).NextPage(ctx, 100)
	require.NoError(t, err)
	require.Len(t, page, len(records)-1)
	require.Equal(t, records[0].ID, page[0].ID)
	require.True(t, page[0].LocalOnly)
	for _, candidate := range page[1:] {
		require.False(t, candidate.LocalOnly)
	}
	require.GreaterOrEqual(t, page[2].PayloadBytes, int64(len(payload)))
	var prioritized []string
	require.NoError(t, page.WalkSettlementsFirst(ctx, func(batch []*Task) {
		require.LessOrEqual(t, len(batch), 2)
		for _, row := range batch {
			prioritized = append(prioritized, row.TaskID)
		}
	}))
	require.Equal(t, []string{"staged", "declined", "video", "upstream", "legacy", "changed", "large", "sand"}, prioritized)
	require.NoError(t, DB.Model(&records[6]).UpdateColumn("status", TaskStatusSuccess).Error)
	var got []string
	require.NoError(t, page.Walk(ctx, func(tasks []*Task) {
		require.LessOrEqual(t, len(tasks), 2)
		// A streaming implementation that leaves a DB cursor open would stall here.
		require.NoError(t, pool.PingContext(ctx))
		for _, task := range tasks {
			got = append(got, task.TaskID)
			switch task.TaskID {
			case "staged", "declined":
				require.Len(t, tasks, 1)
				receipt := task.PrivateData.PendingImageSettlement
				require.NotNil(t, receipt)
				require.JSONEq(t, string(payload), string(receipt.Data))
				if task.TaskID == "declined" {
					require.Equal(t, "failed", receipt.DeliveryFailure)
					require.Equal(t, 45, receipt.Quota)
				} else {
					require.Equal(t, 123, receipt.Quota)
				}
			case "large":
				require.Len(t, tasks, 1)
				require.JSONEq(t, string(payload), string(task.Data))
			case "video":
				require.NotNil(t, task.PrivateData.PendingVideoSettlement)
			}
		}
	}))
	require.Equal(t, []string{"upstream", "staged", "declined", "legacy", "large", "video", "sand"}, got)
	var expired []string
	require.NoError(t, WalkTimedOutTasks(ctx, 2, 100, func(tasks []*Task) {
		for _, task := range tasks {
			expired = append(expired, task.TaskID)
		}
	}))
	require.Equal(t, []string{"local", "upstream", "legacy", "large"}, expired)
	stopCtx, stop := context.WithCancel(ctx)
	defer stop()
	calls := 0
	require.ErrorIs(t, page.Walk(stopCtx, func([]*Task) { calls++; stop() }), context.Canceled)
	require.Equal(t, 1, calls)
}

func TestImagePollPageCursorAndBatchBoundaries(t *testing.T) {
	oldDB, oldLimits := DB, taskPollBatchLimits
	DB = testdb.AssetOpener(t, filepath.Join(t.TempDir(), "page.db"))()
	taskPollBatchLimits = func() (int, int64) { return 3, 10000 }
	t.Cleanup(func() { DB, taskPollBatchLimits = oldDB, oldLimits })
	require.NoError(t, DB.AutoMigrate(&Task{}))
	insert := func(i int) {
		require.NoError(t, DB.Create(&Task{TaskID: fmt.Sprint(i), Status: TaskStatusSubmitted}).Error)
	}
	for i := range 11 {
		insert(i)
	}
	cursor := new(TaskPollCursor)
	var batches []int
	var seen []string
	for i := range 2 {
		page, err := cursor.NextPage(t.Context(), 7)
		require.NoError(t, err)
		if i == 0 {
			insert(11)
		}
		require.NoError(t, page.Walk(t.Context(), func(tasks []*Task) {
			batches = append(batches, len(tasks))
			for _, task := range tasks {
				seen = append(seen, task.TaskID)
			}
		}))
	}
	require.Equal(t, []int{3, 3, 1, 3, 1}, batches)
	require.Equal(t, []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10"}, seen)
	next, err := cursor.NextPage(t.Context(), 20)
	require.NoError(t, err)
	require.Len(t, next, 12)
}
