package controller

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Run a single cold-cache workload per process (RSS is a process high-water mark).
// RANKING_STRESS_ROWS=100000 go test ./controller -run '^TestRankingLoad$' -count=1 -v
// AssetOpener uses a temporary SQLite file or an isolated MySQL/Postgres schema.
func TestRankingLoad(t *testing.T) {
	if os.Getenv("RANKING_STRESS_ROWS") == "" {
		t.Skip("opt-in ranking load test")
	}
	n, err := strconv.Atoi(os.Getenv("RANKING_STRESS_ROWS"))
	require.NoError(t, err)
	require.Positive(t, n)
	require.Zero(t, n%2)
	clients := common.GetEnvOrDefault("RANKING_STRESS_CLIENTS", 2)
	require.Positive(t, clients)
	db := testdb.AssetOpener(t, filepath.Join(t.TempDir(), "rankings.db"))()
	oldDB, oldLogDB, oldType := model.DB, model.LOG_DB, common.LogSqlType
	model.DB, model.LOG_DB = db, db
	common.SetLogDatabaseType(db.Dialector.Name())
	model.InitColForTest()
	model.InvalidatePricingCache()
	common.OptionMapRWMutex.Lock()
	oldOptions := common.OptionMap
	common.OptionMap = map[string]string{"RankingsDataVisibility": "hidden_exact"}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		common.OptionMap = oldOptions
		common.OptionMapRWMutex.Unlock()
		model.InvalidatePricingCache()
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.SetLogDatabaseType(oldType)
		model.InitColForTest()
	})
	require.NoError(t, db.AutoMigrate(&model.Model{}, &model.Channel{}, &model.Vendor{}, &model.Ability{}))
	require.NoError(t, db.Create(&model.Model{ModelName: "main", AliasModels: "alias"}).Error)
	require.NoError(t, db.Create(&model.Channel{Id: 11, Name: "test", Type: 1, Status: 1, Models: "main", Group: "default"}).Error)
	require.NoError(t, db.Create(&model.Ability{Model: "main", ChannelId: 11, Enabled: true, Group: "default"}).Error)
	require.NoError(t, db.Exec("CREATE TABLE logs (created_at BIGINT, type INTEGER, model_name VARCHAR(80), prompt_tokens INTEGER, input_tokens INTEGER, completion_tokens INTEGER, other TEXT)").Error)
	prefix := `{"upstream_model_name":"alias","padding":"`
	other := prefix + strings.Repeat("x", 4096-len(prefix)-2) + `"}`
	// Seed both periods in the database, without constructing a log slice in Go.
	now := time.Now()
	require.NoError(t, db.Exec("INSERT INTO logs VALUES (?, ?, 'raw', 20, 7, 3, ?), (?, ?, 'raw', 2, 0, 3, ?)", now.Add(-24*time.Hour).Unix(), model.LogTypeConsume, other, now.Add(-8*24*time.Hour).Unix(), model.LogTypeConsume, other).Error)
	for rows := 2; rows < n; {
		add := min(n-rows, rows, 2048)
		require.NoError(t, db.Exec("INSERT INTO logs SELECT * FROM logs LIMIT ?", add).Error)
		rows += add
	}
	require.NoError(t, db.Exec("CREATE INDEX idx_created_at_type ON logs(created_at,type)").Error)
	var current int64
	require.NoError(t, db.Table("logs").Where("input_tokens = 7").Count(&current).Error)
	require.Positive(t, current)
	require.NotEmpty(t, model.GetPricing())
	var reads atomic.Int64
	record := func(tx *gorm.DB) {
		if tx.Statement.Table == "logs" {
			reads.Add(1)
		}
	}
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:log_reads", record))
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:log_rows", record))
	// Global counters are meaningful only on a dedicated, otherwise idle server.
	mysqlCounters := func() (int64, int64) {
		if db.Dialector.Name() != "mysql" {
			return 0, 0
		}
		var name string
		var read, sent int64
		require.NoError(t, db.Raw("SHOW GLOBAL STATUS LIKE 'Innodb_rows_read'").Row().Scan(&name, &read))
		require.NoError(t, db.Raw("SHOW GLOBAL STATUS LIKE 'Bytes_sent'").Row().Scan(&name, &sent))
		return read, sent
	}
	readBefore, sentBefore := mysqlCounters()
	var rss syscall.Rusage
	runtime.GC()
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &rss))
	before := rss.Maxrss
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	out := make([]*httptest.ResponseRecorder, clients)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range out {
		out[i] = httptest.NewRecorder()
		c, _ := gin.CreateTestContext(out[i])
		c.Request = httptest.NewRequest(http.MethodGet, "/api/rankings?period=week", nil)
		c.Set("role", common.RoleRootUser)
		wg.Add(1)
		go func() { defer wg.Done(); <-start; GetRankings(c) }()
	}
	began := time.Now()
	close(start)
	wg.Wait()
	elapsed := time.Since(began)
	runtime.ReadMemStats(&m1)
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &rss))
	if db.Dialector.Name() == "mysql" {
		readAfter, sentAfter := mysqlCounters()
		t.Logf("innodbRowsRead=%d bytesSent=%d", readAfter-readBefore, sentAfter-sentBefore)
	}
	for _, rec := range out {
		var response struct {
			Success bool
			Data    service.RankingsResponse
		}
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &response))
		require.True(t, response.Success && response.Data.ExactData)
		require.Len(t, response.Data.Models, 1)
		require.Equal(t, "main", response.Data.Models[0].ModelName)
		require.Equal(t, current*10, response.Data.Models[0].TotalTokens)
		require.NotNil(t, response.Data.Models[0].PreviousRank)
		require.Equal(t, out[0].Body.String(), rec.Body.String())
	}
	t.Logf("rows=%d clients=%d current=%d setupHWM=%.2fMiB peakRSS=%.2fMiB alloc=%.2fMiB elapsed=%dms logQueries=%d", n, clients, current, float64(before)/1024, float64(rss.Maxrss)/1024, float64(m1.TotalAlloc-m0.TotalAlloc)/(1<<20), elapsed.Milliseconds(), reads.Load())
}
