package relay

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Isolate response capture and billing handoff. Synthetic Base64-shaped bytes
// never enter an image decoder or an external provider. One process per run.
func TestImageCaptureLoad(t *testing.T) {
	if os.Getenv("IMAGE_CAPTURE_CLIENTS") == "" {
		t.Skip("opt-in capture pressure test")
	}
	n := common.GetEnvOrDefault("IMAGE_CAPTURE_CLIENTS", 4)
	require.Positive(t, n)
	body := []byte(`{"data":[{"b64_json":"` + strings.Repeat("A", 8<<20) + `"}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)
	captures := make([]*imageResponseCapture, n)
	infos := make([]*relaycommon.RelayInfo, n)
	good := make([]bool, n)
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i := range n {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest("POST", "/v1/images/generations", nil)
		captures[i] = newImageResponseCapture(ctx.Writer)
		ctx.Writer = captures[i]
		infos[i] = &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: 1}}
		resp := &http.Response{Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}, ContentLength: int64(len(body)), StatusCode: 200}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			usage, err := openai.OpenaiImageHandler(ctx, infos[i], resp)
			good[i] = err == nil && usage != nil && usage.TotalTokens == 3
			attachImageBillingResponseBody(infos[i], captures[i].BodyBytes())
		}()
	}
	var rss syscall.Rusage
	var m0, m1 runtime.MemStats
	runtime.GC()
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &rss))
	setup := rss.Maxrss
	runtime.ReadMemStats(&m0)
	start := time.Now()
	close(gate)
	wg.Wait()
	elapsed := time.Since(start)
	runtime.ReadMemStats(&m1)
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &rss))
	for i := range n {
		require.True(t, good[i])
		require.True(t, bytes.Equal(body, captures[i].BodyBytes()))
		require.NotNil(t, infos[i].BillingRequestInput)
		require.True(t, bytes.Equal(body, infos[i].BillingRequestInput.ResponseBody))
	}
	t.Logf("mode=capture rows=%d setupMiB=%.2f peakMiB=%.2f allocMiB=%.2f elapsedMs=%.2f", n, float64(setup)/1024, float64(rss.Maxrss)/1024, float64(m1.TotalAlloc-m0.TotalAlloc)/(1<<20), float64(elapsed.Microseconds())/1000)
}
