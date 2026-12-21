package relay

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestImageResponseTransferAndPricingSnapshot(t *testing.T) {
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	capture := newImageResponseCapture(ctx.Writer)
	ctx.Writer = capture
	payload := []byte(`{"data":[{"url":"https://test/image"}]}`)
	service.WriteImageResponse(ctx, &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"Content-Type": {"application/json"}}}, payload)
	require.Equal(t, http.StatusCreated, capture.Status())
	require.Equal(t, "application/json", capture.Header().Get("Content-Type"))
	info := &relaycommon.RelayInfo{}
	attachImageBillingResponseBody(info, capture.BodyBytes())
	require.Same(t, &payload[0], &capture.BodyBytes()[0])
	require.Same(t, &payload[0], &info.BillingRequestInput.ResponseBody[0])
	capture.ReplaceBody(http.StatusOK, []byte("new"))
	attachImageBillingResponseBody(info, capture.BodyBytes())
	require.Equal(t, payload, info.BillingRequestInput.ResponseBody)
	input := []byte("-more")
	_, err := capture.Write(input)
	require.NoError(t, err)
	input[1] = 'x'
	require.Equal(t, "new-more", string(capture.BodyBytes()))
}

func TestImageWorkIntegration(t *testing.T) {
	// The real pool reads settings once at startup. Use a fresh process so tests
	// can run in any order without changing limits underneath other requests.
	if os.Getenv("TEST_IMAGE_WORK_CHILD") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestImageWorkIntegration$", "-test.timeout=45s", "-test.v")
		cmd.Env = append(os.Environ(), "TEST_IMAGE_WORK_CHILD=1", "IMAGE_MAX_RESPONSE_MB=1", "IMAGE_MAX_CONCURRENT=1", "IMAGE_INFLIGHT_MB=2")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}
	var calls atomic.Int64
	var mode atomic.Int32
	start, unblock := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch mode.Load() {
		case 1:
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		case 2:
			w.WriteHeader(http.StatusBadRequest)
			w.(http.Flusher).Flush()
		case 3:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"type":"invalid_value","message":"image count","param":"n"}}`)
			return
		case 5:
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, strings.Repeat(": heartbeat\n", 100000))
			_, _ = io.WriteString(w, "data: {\"type\":\"image_generation.completed\",\"b64_json\":\""+imageTaskTestPNGBase64+"\"}\n\n")
			return
		case 4:
			close(start)
			<-unblock
			_, _ = io.WriteString(w, `{"id":"provider-123"}`)
			return
		default:
			w.Header().Set("Content-Length", "1048577")
		}
		_, _ = io.WriteString(w, strings.Repeat("x", (1<<20)+1))
	}))
	defer upstream.Close()
	req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "cat", N: common.GetPointer(uint(2))}
	c, rec, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, upstream.URL, req)
	for i := range 4 {
		mode.Store(int32(i))
		err := ImageHelper(c, info)
		require.NotNil(t, err)
		require.True(t, types.IsSkipRetryError(err))
		if i == 3 {
			require.Equal(t, 503, err.StatusCode)
		} else {
			require.Equal(t, 502, err.StatusCode)
		}
		require.EqualValues(t, i+1, calls.Load())
		require.Empty(t, rec.Body.Bytes())
		require.Zero(t, info.Billing.(*imageAsyncBillingStub).settleCalls)
	}
	work, err := common.TryImageWork(0)
	require.NoError(t, err)
	busy := ImageHelper(c, info)
	work.Release()
	require.NotNil(t, busy)
	require.Equal(t, 503, busy.StatusCode)
	require.EqualValues(t, 4, calls.Load())
	mode.Store(5)
	streamErr := ImageHelper(c, info)
	require.NotNil(t, streamErr)
	require.True(t, types.IsSkipRetryError(streamErr))
	require.Empty(t, rec.Body.Bytes())
	require.Zero(t, info.Billing.(*imageAsyncBillingStub).settleCalls)
	// Hold the worker after its HTTP parent has returned. It must still own the
	// slot, and a native receipt must stay pollable without a premature refund.
	mode.Store(4)
	info.IsAsyncImageRequest = true
	raw, err := common.Marshal(req)
	require.NoError(t, err)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations?async=true", bytes.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	require.Nil(t, ImageHelper(c, info))
	select {
	case <-start:
	case <-time.After(5 * time.Second):
		close(unblock)
		t.Fatal("worker did not start")
	}
	another, busyErr := common.TryImageWork(0)
	close(unblock)
	if another != nil {
		another.Release()
	}
	waitForRelayTaskTestWorkers(t)
	require.ErrorIs(t, busyErr, common.ErrImageBusy)
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	require.EqualValues(t, model.TaskStatusSubmitted, task.Status)
	require.Equal(t, "provider-123", task.PrivateData.UpstreamTaskID)
	require.Zero(t, info.Billing.(*imageAsyncBillingStub).refundCalls)
	mode.Store(0)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 11).UpdateColumn("base_url", upstream.URL).Error)
	fetch := func(user int) int {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.TaskID, nil)
		ctx.Params = gin.Params{{Key: "id", Value: task.TaskID}}
		ctx.Set("id", user)
		e := ImageTaskFetch(ctx)
		require.NotNil(t, e)
		return e.StatusCode
	}
	before := calls.Load()
	require.Equal(t, http.StatusBadRequest, fetch(8))
	require.Equal(t, before, calls.Load())
	require.Equal(t, http.StatusBadGateway, fetch(7))
	require.Equal(t, before+1, calls.Load())
	var saved model.Task
	require.NoError(t, model.DB.First(&saved, task.ID).Error)
	require.Equal(t, task.Status, saved.Status)
	require.Equal(t, task.Data, saved.Data)
	require.Equal(t, task.PrivateData.UpstreamTaskID, saved.PrivateData.UpstreamTaskID)
	work, err = common.TryImageWork(0)
	require.NoError(t, err)
	work.Release()
}
