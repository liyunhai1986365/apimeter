package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

// Run one workload per process for RSS. The same file also runs on the
// pre-batching revision. Only use MySQL global counters on a dedicated server.
func TestImagePollLoad(t *testing.T) {
	mode := os.Getenv("IMAGE_POLL_LOAD")
	if mode == "" {
		t.Skip("opt-in, set IMAGE_POLL_LOAD=local, stored or delivery")
	}
	require.Contains(t, []string{"local", "stored", "delivery"}, mode)
	n := common.GetEnvOrDefault("IMAGE_POLL_ROWS", 128)
	require.Positive(t, n)
	db := testdb.AssetOpener(t, filepath.Join(t.TempDir(), "poll.db"))()
	old, oldLog := model.DB, model.LOG_DB
	limit, timeout := constant.TaskQueryLimit, constant.TaskTimeoutMinutes
	model.DB, model.LOG_DB = db, db
	constant.TaskQueryLimit, constant.TaskTimeoutMinutes = n, 0
	model.InitColForTest()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = old, oldLog
		constant.TaskQueryLimit, constant.TaskTimeoutMinutes = limit, timeout
		model.InitColForTest()
	})
	require.NoError(t, db.AutoMigrate(&model.Task{}, &model.SystemTask{}, &model.Channel{}, &model.Log{}, &model.User{}, &model.Token{}))
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	const resultURL = "https://example.org/result.png"
	padding := strings.Repeat("a", 1<<20)
	body := []byte(`{"state":"succeeded","progress":100,"data":{"images":[{"url":"` + resultURL + `"}]},"padding":"` + padding + `"}`)
	stored := []byte(`{"padding":"` + padding + `"}`)
	if mode == "delivery" {
		stored = []byte(`{}`)
	} else {
		body = []byte(`{"state":"processing","progress":42}`)
	}
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		_, _ = w.Write(body)
	}))
	defer server.Close()
	require.NoError(t, db.Create(&model.Channel{Id: 11, Type: constant.ChannelTypeOpenAI, Key: "test", BaseURL: &server.URL, Status: common.ChannelStatusEnabled, Name: "memory"}).Error)
	for i := range n {
		task := &model.Task{TaskID: fmt.Sprintf("image-%d", i), UserId: 7, ChannelId: 11, Status: model.TaskStatusSubmitted, SubmitTime: time.Now().Unix(), Action: constant.TaskActionGenerate, Platform: "1", Data: stored, PrivateData: model.TaskPrivateData{AsyncImage: true}}
		if mode != "local" {
			task.PrivateData.UpstreamTaskID = task.TaskID
		}
		require.NoError(t, db.Create(task).Error)
	}
	var reads, writes atomic.Int64
	record := func(tx *gorm.DB) {
		if !tx.DryRun && tx.Statement.Table == "tasks" {
			reads.Add(1)
		}
	}
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:poll_queries", record))
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:poll_rows", record))
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:poll_writes", func(tx *gorm.DB) {
		if !tx.DryRun && tx.Statement.Table == "tasks" {
			writes.Add(1)
		}
	}))
	counters := func() (int64, int64) {
		if db.Dialector.Name() != "mysql" {
			return 0, 0
		}
		var name string
		var read, sent int64
		require.NoError(t, db.Raw("SHOW GLOBAL STATUS LIKE 'Innodb_rows_read'").Row().Scan(&name, &read))
		require.NoError(t, db.Raw("SHOW GLOBAL STATUS LIKE 'Bytes_sent'").Row().Scan(&name, &sent))
		return read, sent
	}
	read0, sent0 := counters()
	var rss syscall.Rusage
	var m0, m1 runtime.MemStats
	runtime.GC()
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &rss))
	setup := rss.Maxrss
	runtime.ReadMemStats(&m0)
	start := time.Now()
	result := RunTaskPollingOnce(t.Context(), nil)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&m1)
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &rss))
	read1, sent1 := counters()
	queries, updates := reads.Load(), writes.Load()
	require.Equal(t, n, result["total_tasks"])
	expected := model.TaskStatus(model.TaskStatusSubmitted)
	if mode != "local" {
		require.EqualValues(t, n, calls.Load())
		require.Equal(t, 1, result["processed_channels"])
		expected = model.TaskStatusInProgress
		if mode == "delivery" {
			expected = model.TaskStatusSuccess
		}
	} else {
		require.Zero(t, calls.Load())
	}
	for i := range n {
		var task model.Task
		require.NoError(t, db.Where("task_id = ?", fmt.Sprintf("image-%d", i)).First(&task).Error)
		require.Equal(t, expected, task.Status)
		if mode != "stored" {
			require.True(t, padding == gjson.GetBytes(task.Data, "padding").String())
		}
		if mode == "delivery" {
			require.Equal(t, resultURL, task.PrivateData.ResultURL)
		}
	}
	t.Logf("mode=%s rows=%d setupMiB=%.2f peakMiB=%.2f allocMiB=%.2f elapsedMs=%.2f taskReads=%d taskUpdates=%d innodbRows=%d bytesSent=%d", mode, n, float64(setup)/1024, float64(rss.Maxrss)/1024, float64(m1.TotalAlloc-m0.TotalAlloc)/(1<<20), float64(elapsed.Microseconds())/1000, queries, updates, read1-read0, sent1-sent0)
}
