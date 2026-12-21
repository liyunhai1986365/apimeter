package relay

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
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

func TestLocalImageWorkerKeepsProviderReceiptOnFetchFailure(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = io.WriteString(w, `{"id":"provider-123"}`)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":"temporary upstream error"}`)
	}))
	defer upstream.Close()
	req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "cat", N: common.GetPointer(uint(2))}
	c, _, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, upstream.URL, req)
	info.IsAsyncImageRequest = true
	raw, err := common.Marshal(req)
	require.NoError(t, err)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations?async=true", bytes.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	require.Nil(t, ImageHelper(c, info))
	waitForRelayTaskTestWorkers(t)
	require.EqualValues(t, 1, calls.Load())
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	require.EqualValues(t, model.TaskStatusSubmitted, task.Status)
	require.Equal(t, "provider-123", task.PrivateData.UpstreamTaskID)
	require.Zero(t, info.Billing.(*imageAsyncBillingStub).refundCalls)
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
}
