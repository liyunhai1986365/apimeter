package relay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSplitImageWorkerPanicStopsRetry(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	// Simulate a worker panic while looking up an adaptor without channel metadata.
	info := &relaycommon.RelayInfo{}
	request := &dto.ImageRequest{N: common.GetPointer(uint(2))}
	capture, usage, apiErr := submitSplitImageRequests(c, info, request, c.Writer, "")
	require.Nil(t, capture)
	require.Nil(t, usage)
	require.NotNil(t, apiErr)
	require.ErrorContains(t, apiErr, "image split worker panicked")
	require.True(t, types.IsSkipRetryError(apiErr))
}

func TestShouldSplitImageNAfterError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	n := uint(2)
	request := &dto.ImageRequest{Model: "gpt-image-2", N: &n}
	info := &relaycommon.RelayInfo{}
	currentError := types.WithOpenAIError(types.OpenAIError{
		Message: "请求参数无法处理, 请检查提示词/尺寸/参考图",
		Type:    "invalid_value",
	}, http.StatusBadRequest)

	require.True(t, shouldSplitImageNAfterError(nil, relayconstant.RelayModeImagesGenerations, info, request, currentError))

	tests := []struct {
		name      string
		mutate    func(*relaycommon.RelayInfo, *dto.ImageRequest)
		relayMode int
		apiErr    *types.NewAPIError
	}{
		{
			name: "single image",
			mutate: func(_ *relaycommon.RelayInfo, req *dto.ImageRequest) {
				req.N = common.GetPointer(uint(1))
			},
			relayMode: relayconstant.RelayModeImagesGenerations,
			apiErr:    currentError,
		},
		{
			name: "above official maximum",
			mutate: func(_ *relaycommon.RelayInfo, req *dto.ImageRequest) {
				req.N = common.GetPointer(uint(11))
			},
			relayMode: relayconstant.RelayModeImagesGenerations,
			apiErr:    currentError,
		},
		{
			name: "async request",
			mutate: func(info *relaycommon.RelayInfo, _ *dto.ImageRequest) {
				info.IsAsyncImageRequest = true
			},
			relayMode: relayconstant.RelayModeImagesGenerations,
			apiErr:    currentError,
		},
		{
			name:      "image edit",
			mutate:    func(_ *relaycommon.RelayInfo, _ *dto.ImageRequest) {},
			relayMode: relayconstant.RelayModeImagesEdits,
			apiErr:    currentError,
		},
		{
			name:      "unrelated invalid value",
			mutate:    func(_ *relaycommon.RelayInfo, _ *dto.ImageRequest) {},
			relayMode: relayconstant.RelayModeImagesGenerations,
			apiErr: types.WithOpenAIError(types.OpenAIError{
				Message: "unsupported image size",
				Type:    "invalid_value",
			}, http.StatusBadRequest),
		},
		{
			name:      "non-400 response",
			mutate:    func(_ *relaycommon.RelayInfo, _ *dto.ImageRequest) {},
			relayMode: relayconstant.RelayModeImagesGenerations,
			apiErr: types.WithOpenAIError(types.OpenAIError{
				Message: "请求参数无法处理, 请检查提示词/尺寸/参考图",
				Type:    "invalid_value",
			}, http.StatusUnprocessableEntity),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfo := *info
			testRequest := *request
			tt.mutate(&testInfo, &testRequest)
			require.False(t, shouldSplitImageNAfterError(nil, tt.relayMode, &testInfo, &testRequest, tt.apiErr))
		})
	}

	workerRecorder := httptest.NewRecorder()
	workerContext, _ := gin.CreateTestContext(workerRecorder)
	workerContext.Set(localImageAsyncWorkerKey, true)
	workerInfo := *info
	workerInfo.IsAsyncImageRequest = true
	require.True(t, shouldSplitImageNAfterError(workerContext, relayconstant.RelayModeImagesGenerations, &workerInfo, request, currentError))
}

func TestSubmitSplitImageRequestsPreservesAllReturnedImages(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	for _, partialFailure := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial_failure=%t", partialFailure), func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				if partialFailure && call == 2 {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"error":{"message":"generation failed","type":"server_error"}}`))
					return
				}
				data := make([]map[string]any, 4)
				for i := range data {
					data[i] = map[string]any{"b64_json": imageTaskTestPNGBase64, "revised_prompt": fmt.Sprintf("%d-%d", call, i)}
				}
				body, err := common.Marshal(map[string]any{
					"data":  data,
					"usage": map[string]any{"input_tokens": 2, "output_tokens": 8, "total_tokens": 10},
				})
				require.NoError(t, err)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(body)
			}))
			defer upstream.Close()
			request := &dto.ImageRequest{Model: "gpt-image-2", N: common.GetPointer(uint(2))}
			info := &relaycommon.RelayInfo{
				RelayMode:      relayconstant.RelayModeImagesGenerations,
				RequestURLPath: "/v1/images/generations",
				ChannelMeta: &relaycommon.ChannelMeta{
					ApiType: constant.APITypeOpenAI, ChannelType: constant.ChannelTypeOpenAI,
					ChannelBaseUrl: upstream.URL, ApiKey: "sk-test", UpstreamModelName: request.Model,
				},
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
			capture, usage, apiErr := submitSplitImageRequests(c, info, request, c.Writer, "")
			require.Nil(t, apiErr)
			require.NoError(t, capture.WriteCaptured())
			successfulCalls := 2
			if partialFailure {
				successfulCalls = 1
			}
			images := gjson.GetBytes(recorder.Body.Bytes(), "data").Array()
			require.Len(t, images, successfulCalls*4)
			require.Equal(t, uint(successfulCalls*4), *request.N)
			require.Equal(t, successfulCalls*10, usage.TotalTokens)
			var actual, expected []string
			for _, item := range images {
				actual = append(actual, item.Get("revised_prompt").String())
				require.Equal(t, imageTaskTestPNGBase64, item.Get("b64_json").String())
			}
			for call := 1; call <= successfulCalls; call++ {
				for i := 0; i < 4; i++ {
					expected = append(expected, fmt.Sprintf("%d-%d", call, i))
				}
			}
			require.ElementsMatch(t, expected, actual)
		})
	}
}

func TestSubmitSplitImageRequestsAggregatesOfficialResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	var requestCount atomic.Int32
	var releaseOnce sync.Once
	var concurrencyTimeout atomic.Bool
	allRequestsStarted := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestNumber := int(requestCount.Add(1))
		var body map[string]any
		require.NoError(t, common.DecodeJson(r.Body, &body))
		require.Equal(t, float64(1), body["n"])
		require.Equal(t, "preserved", body["custom_option"])
		require.Equal(t, "gpt-image-2", body["model"])
		if requestNumber == 3 {
			releaseOnce.Do(func() { close(allRequestsStarted) })
		}
		select {
		case <-allRequestsStarted:
		case <-time.After(time.Second):
			concurrencyTimeout.Store(true)
		}
		if requestNumber == 2 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"generation failed","type":"server_error"}}`))
			return
		}

		response := fmt.Sprintf(`{
			"created":%d,
			"data":[{"b64_json":"%s","revised_prompt":"image-%d"}],
			"output_format":"png",
			"quality":"medium",
			"size":"1024x1024",
			"usage":{
				"input_tokens":%d,
				"output_tokens":%d,
				"total_tokens":%d,
				"input_tokens_details":{"text_tokens":%d,"image_tokens":0},
				"output_tokens_details":{"image_tokens":%d,"text_tokens":0}
			}
		}`, 100+requestNumber, imageTaskTestPNGBase64, requestNumber, requestNumber+2, requestNumber+4, requestNumber*2+6, requestNumber+2, requestNumber+4)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(response))
	}))
	defer upstream.Close()

	n := uint(3)
	request := &dto.ImageRequest{
		Model:  "gpt-image-2",
		Prompt: "draw a pond",
		N:      &n,
		Size:   "1024x1024",
		Extra: map[string]json.RawMessage{
			"custom_option": []byte(`"preserved"`),
		},
	}
	info := &relaycommon.RelayInfo{
		RelayMode:      relayconstant.RelayModeImagesGenerations,
		RequestURLPath: "/v1/images/generations",
		ChannelMeta: &relaycommon.ChannelMeta{
			ApiType:           constant.APITypeOpenAI,
			ChannelType:       constant.ChannelTypeOpenAI,
			ChannelBaseUrl:    upstream.URL,
			ApiKey:            "sk-upstream",
			UpstreamModelName: "gpt-image-2",
		},
		PriceData: types.PriceData{
			UsePrice:    true,
			OtherRatios: map[string]float64{"n": 3},
		},
		BillingRequestInput: &billingexpr.RequestInput{Body: []byte(`{"model":"gpt-image-2","n":3}`)},
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	c.Request.Header.Set("Content-Type", "application/json")

	capture, usage, apiErr := submitSplitImageRequests(c, info, request, c.Writer, "")
	require.Nil(t, apiErr)
	require.NotNil(t, capture)
	require.Equal(t, int32(3), requestCount.Load())
	require.False(t, concurrencyTimeout.Load(), "split image requests did not start concurrently")
	require.Equal(t, uint(2), *request.N)
	require.Equal(t, float64(2), info.PriceData.OtherRatios["n"])
	require.Equal(t, int64(2), gjson.GetBytes(info.BillingRequestInput.Body, "n").Int())
	require.Equal(t, 8, usage.InputTokens)
	require.Equal(t, 12, usage.OutputTokens)
	require.Equal(t, 20, usage.TotalTokens)
	require.Equal(t, 8, usage.PromptTokens)
	require.Equal(t, 12, usage.CompletionTokens)
	require.Equal(t, 8, usage.InputTokensDetails.TextTokens)
	require.Equal(t, 12, usage.OutputTokensDetails.ImageTokens)

	body := capture.BodyBytes()
	require.Contains(t, []int64{101, 103}, gjson.GetBytes(body, "created").Int())
	require.Equal(t, imageTaskTestPNGBase64, gjson.GetBytes(body, "data.0.b64_json").String())
	require.Equal(t, imageTaskTestPNGBase64, gjson.GetBytes(body, "data.1.b64_json").String())
	require.ElementsMatch(t, []string{"image-1", "image-3"}, []string{
		gjson.GetBytes(body, "data.0.revised_prompt").String(),
		gjson.GetBytes(body, "data.1.revised_prompt").String(),
	})
	require.Equal(t, int64(8), gjson.GetBytes(body, "usage.input_tokens").Int())
	require.Equal(t, int64(12), gjson.GetBytes(body, "usage.output_tokens").Int())
	require.Equal(t, int64(20), gjson.GetBytes(body, "usage.total_tokens").Int())
	require.Equal(t, "png", gjson.GetBytes(body, "output_format").String())
	require.Equal(t, "medium", gjson.GetBytes(body, "quality").String())
	require.Equal(t, "1024x1024", gjson.GetBytes(body, "size").String())
}

func TestSubmitSplitImageRequestsReturnsErrorWhenAllFail(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	var requestCount atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requestCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"generation failed","type":"invalid_value"}}`))
	}))
	defer upstream.Close()

	n := uint(2)
	request := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "draw a pond", N: &n}
	info := &relaycommon.RelayInfo{
		RelayMode:      relayconstant.RelayModeImagesGenerations,
		RequestURLPath: "/v1/images/generations",
		ChannelMeta: &relaycommon.ChannelMeta{
			ApiType:        constant.APITypeOpenAI,
			ChannelType:    constant.ChannelTypeOpenAI,
			ChannelBaseUrl: upstream.URL,
			ApiKey:         "sk-upstream",
		},
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	c.Request.Header.Set("Content-Type", "application/json")

	capture, usage, apiErr := submitSplitImageRequests(c, info, request, c.Writer, "")
	require.Nil(t, capture)
	require.Nil(t, usage)
	require.NotNil(t, apiErr)
	require.Equal(t, int32(2), requestCount.Load())
	require.Equal(t, uint(2), *request.N)
}

func TestApplySplitImageSuccessCountDoesNotDoubleCountRatioBilling(t *testing.T) {
	n := uint(3)
	request := &dto.ImageRequest{N: &n}
	info := &relaycommon.RelayInfo{
		PriceData: types.PriceData{
			OtherRatios: map[string]float64{"n": 3, "quality": 2},
		},
		BillingRequestInput: &billingexpr.RequestInput{Body: []byte(`{"n":3,"quality":"high"}`)},
	}

	applySplitImageSuccessCount(info, request, 2)

	require.Equal(t, uint(2), *request.N)
	_, hasN := info.PriceData.OtherRatios["n"]
	require.False(t, hasN)
	require.Equal(t, float64(2), info.PriceData.OtherRatios["quality"])
	require.Equal(t, int64(2), gjson.GetBytes(info.BillingRequestInput.Body, "n").Int())
}

func TestSplitImageFinalCount(t *testing.T) {
	for _, tc := range []struct {
		name, model, path string
		channel           int
	}{
		{"ali parameters", "qwen-image", "parameters.n", constant.ChannelTypeAli},
		{"override", "gpt-image-2", "n", constant.ChannelTypeOpenAI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.ImageRequest{Model: tc.model, Prompt: "test", N: common.GetPointer(uint(2)), ResponseFormat: "b64_json"}
			if tc.channel == constant.ChannelTypeAli {
				req.Extra = map[string]json.RawMessage{"parameters": []byte(`{"n":2,"size":"1024*1024"}`)}
			}
			c, w, info := newImageResponsePolicyTestContext(t, tc.channel, "https://example.test", req)
			info.PriceData.UsePrice, info.PriceData.ModelPrice = true, 0.01
			info.SetEstimatePromptTokens(5)
			if tc.channel == constant.ChannelTypeOpenAI {
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"n": 2})
			}
			client := service.GetHttpClient()
			previous := client.Transport
			t.Cleanup(func() { client.Transport = previous })
			var mu sync.Mutex
			var counts []int64
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				wire, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				mu.Lock()
				defer mu.Unlock()
				counts = append(counts, gjson.GetBytes(wire, tc.path).Int())
				status := http.StatusOK
				body := `{"data":[{"b64_json":"` + imageTaskTestPNGBase64 + `"}]}`
				if len(counts) == 1 {
					status = http.StatusBadRequest
					body = `{"error":{"param":"n","type":"invalid_value","message":"n must be 1"}}`
				} else if tc.channel == constant.ChannelTypeAli {
					body = `{"output":{"choices":[{"message":{"content":[{"image":"` + imageTaskTestPNGBase64 + `"}]}}]}}`
				}
				return &http.Response{StatusCode: status, Request: r, Body: io.NopCloser(strings.NewReader(body)),
					Header: http.Header{"Content-Type": {"application/json"}}}, nil
			})
			require.Nil(t, ImageHelper(c, info))
			require.Equal(t, []int64{2, 1, 1}, counts)
			require.EqualValues(t, 2, gjson.GetBytes(w.Body.Bytes(), "data.#").Int())
			require.EqualValues(t, 2, *info.BillingImageCount)
			var user model.User
			require.NoError(t, model.DB.First(&user, info.UserId).Error)
			require.Equal(t, int(common.QuotaPerUnit*0.02), user.UsedQuota)
		})
	}
}

func TestSplitImageUsageSettlement(t *testing.T) {
	for _, tc := range []struct {
		name          string
		reported      int32
		input, output int
		sse           bool
	}{
		{"all estimated", 0, 10, 1530, false},
		{"mixed", 1, 15, 785, false},
		{"all reported", 2, 20, 40, false},
		{"SSE reported", 2, 20, 40, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "test", N: common.GetPointer(uint(2)),
				Size: "1024x1024", Quality: "low", ResponseFormat: "b64_json"}
			c, w, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://example.test", req)
			info.SetEstimatePromptTokens(5)
			client := service.GetHttpClient()
			previous := client.Transport
			t.Cleanup(func() { client.Transport = previous })
			var calls atomic.Int32
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				call := calls.Add(1)
				status := http.StatusOK
				usage := `,"usage":{}`
				if call <= tc.reported+1 {
					usage = `,"usage":{"input_tokens":10,"output_tokens":20,"input_tokens_details":{"text_tokens":10},"output_tokens_details":{"image_tokens":20}}`
				}
				body := `{"data":[{"b64_json":"` + imageTaskTestPNGBase64 + `"}]` + usage + `}`
				contentType := "application/json"
				if call == 1 {
					status, body = http.StatusBadRequest, `{"error":{"param":"n","type":"invalid_value","message":"n must be 1"}}`
				} else if tc.sse {
					contentType = "text/event-stream"
					body = `data: {"type":"image_generation.completed","b64_json":"` + imageTaskTestPNGBase64 + `"` + usage + "}\n\n"
				}
				return &http.Response{StatusCode: status, Request: r, Body: io.NopCloser(strings.NewReader(body)),
					Header: http.Header{"Content-Type": {contentType}}}, nil
			})
			require.Nil(t, ImageHelper(c, info))
			require.EqualValues(t, 3, calls.Load())
			var user model.User
			require.NoError(t, model.DB.First(&user, info.UserId).Error)
			require.Equal(t, tc.input+tc.output, user.UsedQuota)
			for _, body := range [][]byte{w.Body.Bytes(), info.BillingRequestInput.ResponseBody} {
				require.EqualValues(t, 2, gjson.GetBytes(body, "data.#").Int())
				require.EqualValues(t, tc.input, gjson.GetBytes(body, "usage.input_tokens_details.text_tokens").Int())
				require.EqualValues(t, tc.output, gjson.GetBytes(body, "usage.output_tokens_details.image_tokens").Int())
				require.EqualValues(t, tc.input+tc.output, gjson.GetBytes(body, "usage.total_tokens").Int())
			}
		})
	}
}

func TestSingleImageRequestBodyProviderCounts(t *testing.T) {
	for _, tc := range []struct {
		apiType    int
		body, path string
	}{
		{constant.APITypeAli, `{"parameters":{"size":"1024*1024"}}`, "parameters.n"},
		{constant.APITypeGemini, `{"generationConfig":{"candidateCount":4}}`, "generationConfig.candidateCount"},
		{constant.APITypeVertexAi, `{"instances":[{}],"parameters":{"sampleCount":4}}`, "parameters.sampleCount"},
		{constant.APITypeReplicate, `{"input":{"num_outputs":4}}`, "input.num_outputs"},
		{constant.APITypeSiliconFlow, `{"batch_size":4}`, "batch_size"},
	} {
		body, err := singleImageRequestBody([]byte(tc.body), tc.apiType)
		require.NoError(t, err)
		require.EqualValues(t, 1, gjson.GetBytes(body, tc.path).Int(), tc.path)
		require.False(t, gjson.GetBytes(body, "n").Exists())
	}
}

func TestImageHelperFallsBackFromRejectedBatchToSingleSubmissions(t *testing.T) {
	setupImageTaskTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.User{}))
	require.NoError(t, model.DB.Create(&model.User{Id: 1, Username: "image-n-user", Quota: 10000, Status: common.UserStatusEnabled}).Error)
	service.InitHttpClient()
	gin.SetMode(gin.TestMode)

	var requestCount atomic.Int32
	images := []string{
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestNumber := int(requestCount.Add(1))
		var requestBody map[string]any
		wire, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.NoError(t, common.Unmarshal(wire, &requestBody))
		require.Equal(t, "gpt-image-2-count", requestBody["model"])
		require.Equal(t, "high", requestBody["complexity"])
		require.Equal(t, float64(0), requestBody["frame_count"])
		require.Equal(t, float64(100), requestBody["frame_duration_ms"])
		require.Equal(t, "9007199254740993", gjson.GetBytes(wire, "svg.extension").Raw)
		require.NotContains(t, requestBody, "safety_identifier")
		n := int(requestBody["n"].(float64))
		w.Header().Set("Content-Type", "application/json")
		if n > 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"请求参数无法处理, 请检查提示词/尺寸/参考图","type":"invalid_value","param":"","code":null}}`))
			return
		}
		if requestNumber == 3 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"generation failed","type":"server_error"}}`))
			return
		}
		_, _ = w.Write([]byte(fmt.Sprintf(`{"created":123,"data":[{"b64_json":"%s"}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`, images[requestNumber-2])))
	}))
	defer upstream.Close()

	n := uint(3)
	imageRequest := &dto.ImageRequest{
		Model:          "gpt-image-2-count",
		Prompt:         "draw a pond",
		N:              &n,
		Size:           "1024x1024",
		ResponseFormat: "b64_json",
		Complexity:     common.GetPointer("high"), FrameCount: common.GetPointer(0), FrameDurationMS: common.GetPointer(100),
		SafetyIdentifier: common.GetPointer("filtered-user"), SVG: []byte(`{"extension":9007199254740993}`),
		Extra: map[string]json.RawMessage{"vendor_extension": []byte(`true`)},
	}
	info := &relaycommon.RelayInfo{
		UserId:           1,
		OriginModelName:  "gpt-image-2-count",
		CurrentModelName: "gpt-image-2-count",
		RelayMode:        relayconstant.RelayModeImagesGenerations,
		RequestURLPath:   "/v1/images/generations",
		Request:          imageRequest,
		Billing:          &imageAsyncBillingStub{},
		PriceData: types.PriceData{
			ModelRatio:      1,
			CompletionRatio: 1,
			GroupRatioInfo:  types.GroupRatioInfo{GroupRatio: 1},
			UsePrice:        true,
			OtherRatios:     map[string]float64{"n": 3},
		},
		BillingRequestInput: &billingexpr.RequestInput{Body: []byte(`{"model":"gpt-image-2-count","n":3}`)},
	}
	body := []byte(`{"model":"gpt-image-2-count","prompt":"draw a pond","n":3,"response_format":"b64_json","size":"1024x1024"}`)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
	common.SetContextKey(c, constant.ContextKeyChannelId, 11)
	common.SetContextKey(c, constant.ContextKeyChannelKey, "sk-upstream")
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
	storage, err := common.CreateBodyStorage(body)
	require.NoError(t, err)
	defer storage.Close()
	c.Set(common.KeyBodyStorage, storage)

	require.Nil(t, ImageHelper(c, info))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, int32(4), requestCount.Load())
	require.Equal(t, images[0], gjson.GetBytes(recorder.Body.Bytes(), "data.0.b64_json").String())
	require.Equal(t, images[2], gjson.GetBytes(recorder.Body.Bytes(), "data.1.b64_json").String())
	require.Equal(t, float64(2), info.PriceData.OtherRatios["n"])
	require.Equal(t, int64(2), gjson.GetBytes(info.BillingRequestInput.Body, "n").Int())
	require.Equal(t, int64(2), gjson.GetBytes(recorder.Body.Bytes(), "usage.input_tokens").Int())
	require.Equal(t, int64(4), gjson.GetBytes(recorder.Body.Bytes(), "usage.output_tokens").Int())
	require.Equal(t, int64(6), gjson.GetBytes(recorder.Body.Bytes(), "usage.total_tokens").Int())
}
