package controller

import (
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Run one case per process, e.g. go test ./controller -run '^$' -bench
// '^BenchmarkLogStatConcurrent$/^50000$/^ByID$' -benchtime=1x -count=1.
// ru_maxrss is a process high-water mark, not cumulative allocations/op.
func BenchmarkLogStatConcurrent(b *testing.B) {
	for _, n := range []int{10000, 50000, 100000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for _, mode := range []string{"ByID", "All"} {
				b.Run(mode, func(b *testing.B) {
					benchmarkLogStatPair(b, n, mode == "ByID")
				})
			}
		})
	}
}

func benchmarkLogStatPair(b *testing.B, n int, byID bool) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(filepath.Join(b.TempDir(), "logs.db")), &gorm.Config{})
	require.NoError(b, err)
	pool, err := db.DB()
	require.NoError(b, err)
	defer pool.Close()
	pool.SetMaxOpenConns(2)
	old := model.LOG_DB
	model.LOG_DB = db
	defer func() { model.LOG_DB = old }()
	// Populate the file in SQLite so seed objects do not inflate the Go heap.
	require.NoError(b, db.Exec(`CREATE TABLE logs (created_at INTEGER, type INTEGER,
		request_id TEXT, quota INTEGER, other TEXT, prompt_tokens INTEGER, completion_tokens INTEGER)`).Error)
	prefix := `{"cost_quota":5,"profit_quota":5,"padding":"`
	other := prefix + strings.Repeat("x", 4096-len(prefix)-2) + `"}`
	require.NoError(b, db.Exec(`WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i < ?)
		INSERT INTO logs SELECT 1789833600 + (i-1)*(1797774960-1789833600)/(?-1),
		CASE WHEN i%10=0 THEN 6 ELSE 2 END, 'req-'||i, 10, ?, 2, 3 FROM seq`, n, n, other).Error)
	require.NoError(b, db.Exec("CREATE INDEX idx_logs_request_id ON logs(request_id)").Error)
	require.NoError(b, db.Exec("CREATE INDEX idx_created_at_type ON logs(created_at, type)").Error)
	require.NoError(b, db.Exec("ANALYZE").Error)
	var usage syscall.Rusage
	require.NoError(b, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))
	before := usage.Maxrss
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := make(chan struct{})
		var wg sync.WaitGroup
		var out [2]*httptest.ResponseRecorder
		for j := range out {
			url := "/api/log/stat?p=1&page_size=1"
			if byID {
				url += fmt.Sprintf("&request_id=req-%d", j+1)
			}
			url += "&start_timestamp=1789833600&end_timestamp=1797774960"
			out[j] = httptest.NewRecorder()
			c, _ := gin.CreateTestContext(out[j])
			c.Request = httptest.NewRequest("GET", url, nil)
			c.Set("role", common.RoleRootUser)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				GetLogsStat(c)
			}()
		}
		close(start)
		wg.Wait()
		for _, rec := range out {
			var resp struct {
				Success bool
				Data    model.Stat
			}
			require.NoError(b, common.Unmarshal(rec.Body.Bytes(), &resp))
			require.True(b, resp.Success, rec.Body.String())
			b.ReportMetric(float64(resp.Data.Quota), "quota/query")
		}
	}
	b.StopTimer()
	require.NoError(b, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))
	b.ReportMetric(float64(before)/1024, "setupHWM-MiB")
	b.ReportMetric(float64(usage.Maxrss)/1024, "peakRSS-MiB")
}
