package controller

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/conversion"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Hold all uploads at the upstream until every client has reached it. Small
// images let this regression test exercise real billing without a large heap.
func TestImageEditsForwardConcurrentRequests(t *testing.T) {
	runImageEdits(t, 40, 8, true)
}

// One isolated process per workload. A deterministic, incompressible PNG exercises
// multipart upload, real image validation, the upstream mock and SQLite billing.
func TestImageEditLoad(t *testing.T) {
	if os.Getenv("IMAGE_EDIT_CLIENTS") == "" {
		t.Skip("opt-in end-to-end image edit load test")
	}
	runImageEdits(t, common.GetEnvOrDefault("IMAGE_EDIT_CLIENTS", 4), 1024, false)
}

func runImageEdits(t *testing.T, clients, side int, hold bool) {
	t.Helper()
	require.Positive(t, clients)
	pixels := image.NewNRGBA(image.Rect(0, 0, side, side))
	_, err := rand.New(rand.NewSource(21)).Read(pixels.Pix)
	require.NoError(t, err)
	var file bytes.Buffer
	require.NoError(t, (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&file, pixels))
	encoded := base64.StdEncoding.EncodeToString(file.Bytes())
	payload := []byte(`{"data":[{"b64_json":"` + encoded + `"}],"usage":{"input_tokens":123,"output_tokens":456,"total_tokens":579}}`)
	const path = "/v1/images/edits"
	const name = "gpt-image-2"
	var calls atomic.Int64
	allArrived, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.ParseMultipartForm(16<<20) != nil || r.FormValue("model") != name {
			w.WriteHeader(400)
			return
		}
		if calls.Add(1) == int64(clients) {
			close(allArrived)
		}
		if hold {
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	router := seedanceTestRouter(t, server.URL, "key", name)
	router.POST(path, middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) { Relay(c, types.RelayFormatOpenAIImage) })
	db, err := model.DB.DB()
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	old := common.LogConsumeEnabled
	common.LogConsumeEnabled = true
	t.Cleanup(func() { common.LogConsumeEnabled = old })
	require.NoError(t, model.DB.AutoMigrate(&model.BillingStatementEvent{}))
	channel := model.Channel{Id: 20, Type: constant.ChannelTypeOpenAI}
	channel.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{NativeModes: []string{string(conversion.RequestModeOpenAIImageEdits)}}})
	require.NoError(t, model.DB.Model(&channel).Select("type", "setting").Updates(&channel).Error)
	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	require.NoError(t, form.WriteField("model", name))
	require.NoError(t, form.WriteField("prompt", "landscape"))
	part, err := form.CreateFormFile("image", "input.png")
	require.NoError(t, err)
	_, err = part.Write(file.Bytes())
	require.NoError(t, err)
	require.NoError(t, form.Close())
	var wg sync.WaitGroup
	gate := make(chan struct{})
	results := make([]*httptest.ResponseRecorder, clients)
	for i := range clients {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(upload.Bytes()))
		req.Header.Set("Content-Type", form.FormDataContentType())
		req.Header.Set("Authorization", "Bearer seedancetest1")
		results[i] = httptest.NewRecorder()
		wg.Add(1)
		go func() { defer wg.Done(); <-gate; router.ServeHTTP(results[i], req) }()
	}
	var rss syscall.Rusage
	var m0, m1 runtime.MemStats
	runtime.GC()
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &rss))
	setup := rss.Maxrss
	runtime.ReadMemStats(&m0)
	start := time.Now()
	close(gate)
	if hold {
		select {
		case <-allArrived:
		case <-time.After(10 * time.Second):
			t.Errorf("only %d/%d image requests reached upstream together", calls.Load(), clients)
		}
		close(release)
	}
	wg.Wait()
	elapsed := time.Since(start)
	runtime.ReadMemStats(&m1)
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &rss))
	require.EqualValues(t, clients, calls.Load())
	for _, result := range results {
		require.Equal(t, 200, result.Code, "%.250s", result.Body.Bytes())
		require.True(t, encoded == gjson.GetBytes(result.Body.Bytes(), "data.0.b64_json").String())
	}
	var logs []model.Log
	require.NoError(t, model.DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
	require.Len(t, logs, clients)
	sum := 0
	for _, entry := range logs {
		require.Equal(t, 123, entry.PromptTokens)
		require.Equal(t, 456, entry.CompletionTokens)
		require.Positive(t, entry.Quota)
		sum += entry.Quota
	}
	require.Eventually(t, func() bool {
		var user model.User
		var token model.Token
		return model.DB.First(&user, 1).Error == nil && model.DB.First(&token, 1).Error == nil && user.Quota == 10000000-sum && token.RemainQuota == user.Quota
	}, 3*time.Second, 10*time.Millisecond)
	t.Logf("mode=edit rows=%d setupMiB=%.2f peakMiB=%.2f allocMiB=%.2f elapsedMs=%.2f quota=%d", clients, float64(setup)/1024, float64(rss.Maxrss)/1024, float64(m1.TotalAlloc-m0.TotalAlloc)/(1<<20), float64(elapsed.Microseconds())/1000, sum)
}
