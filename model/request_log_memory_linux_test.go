package model

import (
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

// Exercise the real OpenObserve serializer without an external endpoint.
type measureLogPayload struct {
	writes         int
	total, largest int64
}

func (m *measureLogPayload) RoundTrip(r *http.Request) (*http.Response, error) {
	n, err := io.Copy(io.Discard, r.Body)
	_ = r.Body.Close()
	m.writes++
	m.total += n
	m.largest = max(m.largest, n)
	return &http.Response{StatusCode: 200, Body: http.NoBody, Request: r}, err
}

func TestRequestLogMemoryLoad(t *testing.T) {
	mode := os.Getenv("REQUEST_LOG_MEMORY_LOAD")
	if mode == "" {
		t.Skip("opt-in: count or bytes")
	}
	require.Contains(t, []string{"count", "bytes"}, mode)
	prev := common.RequestLogRedactEnabled
	common.RequestLogRedactEnabled = false
	t.Cleanup(func() { common.RequestLogRedactEnabled = prev })
	transport := &measureLogPayload{}
	store := newOpenObserveRequestLogStore(openObserveRequestLogConfig{Endpoint: "https://example.invalid"})
	store.client.Transport = transport
	batch := newRequestLogBatch(store, 100, 8<<20)
	queue := make(chan RequestLogRecord, 100)
	for i := range cap(queue) {
		queue <- RequestLogRecord{LogId: i + 1, RequestBody: strings.Repeat("a", 256<<10), ResponseBody: strings.Repeat("b", 512<<10)}
	}
	close(queue)
	var before, after runtime.MemStats
	var usage syscall.Rusage
	runtime.GC()
	runtime.ReadMemStats(&before)
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))
	setup := usage.Maxrss
	start := time.Now()
	if mode == "count" {
		// Reproduce the previous worker's count-only flush in this binary.
		var records []RequestLogRecord
		for record := range queue {
			records = append(records, record)
		}
		for i := range records {
			prepareRequestLogRecord(&records[i])
		}
		require.NoError(t, store.WriteBatch(records))
		require.Equal(t, 1, transport.writes)
	} else {
		for record := range queue {
			batch.add(record)
		}
		batch.flush()
		require.Equal(t, 10, transport.writes)
	}
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))
	require.Greater(t, transport.total, int64(75<<20))
	t.Logf("mode=%s rows=100 setupMiB=%.2f peakMiB=%.2f allocMiB=%.2f elapsedMs=%.2f posts=%d payloadBytes=%d largestBytes=%d", mode, float64(setup)/1024, float64(usage.Maxrss)/1024, float64(after.TotalAlloc-before.TotalAlloc)/(1<<20), float64(elapsed.Microseconds())/1e3, transport.writes, transport.total, transport.largest)
}
