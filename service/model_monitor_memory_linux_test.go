package service

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Run in a fresh process for a meaningful RSS comparison. Use unique rolling
// windows with independent error payloads to measure retained data after GC.
func TestModelMonitorCacheLoad(t *testing.T) {
	if os.Getenv("MONITOR_STRESS") != "1" {
		t.Skip("opt-in model monitor cache load test")
	}
	ClearModelMonitorCache()
	defer ClearModelMonitorCache()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	began := time.Now()
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10000; i++ {
				key := fmt.Sprintf("latency-v2:%d:%d:%d:", worker, i, i+600)
				setModelMonitorCache(key, &ModelMonitorResult{ModelID: worker, RecentErrors: []ModelMonitorErrorItem{{Content: strings.Repeat("x", 4096)}}})
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(began)
	runtime.GC()
	runtime.ReadMemStats(&after)
	var usage syscall.Rusage
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &usage))
	t.Logf("writes=80000 retainedHeapDelta=%.2fMiB peakRSS=%.2fMiB elapsed=%dms", (float64(after.HeapAlloc)-float64(before.HeapAlloc))/(1<<20), float64(usage.Maxrss)/1024, elapsed.Milliseconds())
}
