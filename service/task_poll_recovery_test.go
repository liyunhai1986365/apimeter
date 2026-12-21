package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func pollRecoveryFixture(t *testing.T) func() {
	t.Helper()
	prev, prevLog, logType := model.DB, model.LOG_DB, common.LogSqlType
	fetch, limit, timeout, cache := ConfigurableImageTaskFetcher, constant.TaskQueryLimit, constant.TaskTimeoutMinutes, common.MemoryCacheEnabled
	t.Cleanup(func() {
		ConfigurableImageTaskFetcher, constant.TaskQueryLimit, constant.TaskTimeoutMinutes, common.MemoryCacheEnabled = fetch, limit, timeout, cache
		model.DB, model.LOG_DB = prev, prevLog
		common.SetLogDatabaseType(logType)
		model.InitColForTest()
	})
	open := testdb.AssetOpener(t, filepath.Join(t.TempDir(), "poll.db"))
	reopen := func() {
		db := open()
		if db.Dialector.Name() == "sqlite" {
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
		}
		model.DB, model.LOG_DB = db, db
		common.SetLogDatabaseType(db.Dialector.Name())
		model.InitColForTest()
	}
	reopen()
	constant.TaskQueryLimit, constant.TaskTimeoutMinutes, common.MemoryCacheEnabled = 33, 1440, false
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.User{}, &model.Token{}, &model.Task{}, &model.SystemTask{}, &model.SystemTaskLock{}, &model.Log{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
	seedChannel(t, 35)
	seedUser(t, 12, 9900)
	seedToken(t, 42, 12, "none", 9900)
	seedChargedAccounting(t, 12, 35, 42, 100, 1)
	return reopen
}

func seedPollBatch(t *testing.T) *model.Task {
	t.Helper()
	now := time.Now().Unix()
	for i := range 32 {
		id := fmt.Sprintf("pending-%d", i)
		require.NoError(t, model.DB.Create(&model.Task{TaskID: id, Platform: "1", Status: model.TaskStatusQueued, SubmitTime: now, ChannelId: 35, PrivateData: model.TaskPrivateData{AsyncImage: true, UpstreamTaskID: id}}).Error)
	}
	task := makeTask(12, 35, 100, 42, BillingSourceWallet, 0)
	task.TaskID = "late"
	task.PrivateData.AsyncImage = true
	task.PrivateData.UpstreamTaskID = "already-done"
	task.PrivateData.BillingContext = nil
	task.SubmitTime = now - 86401
	return task
}

func TestPollReadFailurePreservesUnverifiedTask(t *testing.T) {
	reopen := pollRecoveryFixture(t)
	task := seedPollBatch(t)
	require.NoError(t, model.DB.Create(task).Error)
	later := &model.Task{TaskID: "later", Status: model.TaskStatusQueued, SubmitTime: task.SubmitTime, ChannelId: 35, PrivateData: model.TaskPrivateData{AsyncImage: true, UpstreamTaskID: "later"}}
	require.NoError(t, model.DB.Create(later).Error)
	var visits, loads atomic.Int32
	ConfigurableImageTaskFetcher = func(_ context.Context, _ *model.Channel, _ *model.Task, id, _, _ string) ([]byte, int, bool, error) {
		if id != "already-done" {
			return []byte(`{"state":"running"}`), 200, true, nil
		}
		visits.Add(1)
		return []byte(`{"state":"succeeded","data":{"images":[{"url":"https://example.org/success.png"}]}}`), 200, true, nil
	}
	fault := errors.New("second full batch unavailable")
	require.NoError(t, model.DB.Callback().Query().Before("gorm:query").Register("test:fail_second_query", func(q *gorm.DB) {
		if _, ok := q.Statement.Dest.(*[]*model.Task); ok && q.Statement.Table == "tasks" {
			if _, ok := q.Statement.Clauses["ORDER BY"]; ok {
				n := loads.Add(1)
				if n == 2 || n == 4 {
					q.AddError(fault)
				}
			}
		}
	}))
	cursor := new(model.TaskPollCursor)
	for range 2 {
		summary, err := runTaskPollPage(t.Context(), cursor, nil)
		require.ErrorIs(t, err, fault)
		require.Equal(t, 32, summary["processed"])
		var got model.Task
		require.NoError(t, model.DB.First(&got, task.ID).Error)
		require.EqualValues(t, model.TaskStatusInProgress, got.Status)
		require.Zero(t, visits.Load())
		require.Equal(t, 9900, getUserQuota(t, 12))
		require.Equal(t, 9900, getTokenRemainQuota(t, 42))
	}
	// Even a persistently bad first page cannot strand a later timeout.
	_, err := runTaskPollPage(t.Context(), cursor, nil)
	require.NoError(t, err)
	var expired model.Task
	require.NoError(t, model.DB.First(&expired, later.ID).Error)
	require.EqualValues(t, model.TaskStatusFailure, expired.Status)
	// Reopen the same data with a fresh connection pool and cursor.
	pool, err := model.DB.DB()
	require.NoError(t, err)
	require.NoError(t, pool.Close())
	reopen()
	_, err = runTaskPollPage(t.Context(), new(model.TaskPollCursor), nil)
	require.NoError(t, err)
	var saved model.Task
	require.NoError(t, model.DB.First(&saved, task.ID).Error)
	require.EqualValues(t, model.TaskStatusSuccess, saved.Status)
	require.EqualValues(t, 1, visits.Load())
	require.Equal(t, 100, saved.Quota)
	require.Equal(t, 9900, getUserQuota(t, 12))
	require.Equal(t, 9900, getTokenRemainQuota(t, 42))
}

func TestPollTimeoutIndependentWorkers(t *testing.T) {
	pollRecoveryFixture(t)
	task := makeTask(12, 35, 100, 42, BillingSourceWallet, 0)
	task.PrivateData.AsyncImage = true
	task.PrivateData.UpstreamTaskID = "pending"
	task.SubmitTime = time.Now().Unix() - 86401
	require.NoError(t, model.DB.Create(task).Error)
	ConfigurableImageTaskFetcher = func(context.Context, *model.Channel, *model.Task, string, string, string) ([]byte, int, bool, error) {
		return nil, 503, true, errors.New("unverified")
	}
	for range 2 {
		_, err := runTaskPollPage(t.Context(), new(model.TaskPollCursor), nil)
		require.NoError(t, err)
		require.Equal(t, 9900, getUserQuota(t, 12))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ready, release, done := make(chan struct{}, 2), make(chan struct{}), make(chan error, 2)
	ConfigurableImageTaskFetcher = func(context.Context, *model.Channel, *model.Task, string, string, string) ([]byte, int, bool, error) {
		ready <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, 0, true, ctx.Err()
		}
		return []byte(`{"state":"running"}`), 200, true, nil
	}
	for range 2 {
		go func() { _, err := runTaskPollPage(ctx, new(model.TaskPollCursor), nil); done <- err }()
	}
	for range 2 {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(release)
	for range 2 {
		require.NoError(t, <-done)
	}
	_, err := runTaskPollPage(ctx, new(model.TaskPollCursor), nil)
	require.NoError(t, err)
	require.Equal(t, 10000, getUserQuota(t, 12))
	require.Equal(t, 10000, getTokenRemainQuota(t, 42))
	require.EqualValues(t, 1, countLogs(t))
}

func TestPollPendingReceiptPriority(t *testing.T) {
	for _, withUsage := range []bool{false, true} {
		t.Run(fmt.Sprintf("usage=%t", withUsage), func(t *testing.T) {
			pollRecoveryFixture(t)
			task := seedPollBatch(t)
			task.SubmitTime = time.Now().Unix()
			task.PrivateData.PendingImageSettlement = &model.ImageSettlement{Quota: 60, Data: []byte(`{"state":"succeeded","receipt":"preserve"}`)}
			if withUsage {
				task.PrivateData.PendingImageSettlement.Usage = &dto.Usage{InputTokens: 20, OutputTokens: 40, TotalTokens: 60}
			}
			require.NoError(t, model.DB.Create(task).Error)
			observed, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			ConfigurableImageTaskFetcher = func(_ context.Context, _ *model.Channel, _ *model.Task, id, _, _ string) ([]byte, int, bool, error) {
				if id == "pending-0" {
					close(observed)
					select {
					case <-release:
					case <-ctx.Done():
						return nil, 0, true, ctx.Err()
					}
				}
				return []byte(`{"state":"running"}`), 200, true, nil
			}
			go func() { _, err := runTaskPollPage(ctx, new(model.TaskPollCursor), nil); done <- err }()
			select {
			case <-observed:
			case err := <-done:
				t.Fatalf("no upstream call: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var got model.Task
			err := model.DB.First(&got, task.ID).Error
			before := getUserQuota(t, 12)
			close(release)
			require.NoError(t, <-done)
			require.NoError(t, err)
			require.EqualValues(t, model.TaskStatusSuccess, got.Status)
			require.Nil(t, got.PrivateData.PendingImageSettlement)
			require.JSONEq(t, string(task.PrivateData.PendingImageSettlement.Data), string(got.Data))
			require.Equal(t, 9940, before)
			require.Equal(t, 9940, getUserQuota(t, 12))
			require.Equal(t, 9940, getTokenRemainQuota(t, 42))
			if withUsage {
				require.EqualValues(t, 1, countLogs(t))
			} else {
				require.Zero(t, countLogs(t))
			}
		})
	}
}
