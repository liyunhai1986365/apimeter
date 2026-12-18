package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	"github.com/QuantumNous/new-api/relay/conversion"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type disconnectOnImageWriter struct {
	gin.ResponseWriter
	cancel context.CancelFunc
}

func (w disconnectOnImageWriter) Write(data []byte) (int, error) {
	if bytes.Contains(data, []byte("image_generation.completed")) {
		w.cancel()
	}
	return w.ResponseWriter.Write(data)
}

func (w disconnectOnImageWriter) WriteString(data string) (int, error) {
	return w.Write([]byte(data))
}

func TestImageSSEDisconnectUsesClientStreamMode(t *testing.T) {
	for _, tc := range []struct {
		stream bool
		count  int
	}{{false, 1}, {true, 3}} {
		t.Run(fmt.Sprintf("stream=%t", tc.stream), func(t *testing.T) {
			req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "test", Stream: &tc.stream,
				N: common.GetPointer(uint(3)), Size: "1024x1024", Quality: "low", ResponseFormat: "b64_json"}
			c, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://example.test", req)
			require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
			common.LogConsumeEnabled = true
			info.SetEstimatePromptTokens(5)
			info.PriceData.UsePrice, info.PriceData.ModelPrice = true, 0.01
			info.BillingRequestInput = &billingexpr.RequestInput{Body: []byte(`{"n":3}`)}
			ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
			c.Writer = disconnectOnImageWriter{c.Writer, cancel}
			client := service.GetHttpClient()
			previous := client.Transport
			t.Cleanup(func() { client.Transport = previous })
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				reader, writer := io.Pipe()
				go func() {
					defer writer.Close()
					fmt.Fprintf(writer, "data: {\"type\":\"image_generation.completed\",\"b64_json\":%q}\n\n", imageTaskTestPNGBase64)
					if !tc.stream {
						// The scanner has read the completed frame, possibly still queued.
						cancel()
					}
					<-ctx.Done()
				}()
				return &http.Response{StatusCode: http.StatusOK, Request: r, Body: reader,
					Header: http.Header{"Content-Type": {"text/event-stream"}}}, nil
			})
			require.Nil(t, ImageHelper(c, info))
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			if !tc.stream {
				require.Empty(t, recorder.Body.String())
			}
			var row model.Log
			require.NoError(t, model.LOG_DB.First(&row).Error)
			require.Equal(t, !tc.stream, gjson.Get(row.Other, "admin_info.client_canceled").Bool())
			require.Equal(t, tc.count, *info.BillingImageCount)
			require.EqualValues(t, tc.count, gjson.GetBytes(info.BillingRequestInput.Body, "n").Int())
			require.Equal(t, tc.count*int(0.01*common.QuotaPerUnit), row.Quota)
			require.Equal(t, tc.count*765, row.CompletionTokens)
		})
	}
}

func TestStreamingImageSettlementRejectsSpoofedMedia(t *testing.T) {
	const invalid = `"size":"4096x4096","b64_json":"data:image/png;base64,aGVsbG8="`
	const valid = `"size":"1024x1024","b64_json":"` + imageTaskTestPNGBase64 + `"`
	const preview = "data: " + `{"type":"image_generation.partial_image","b64_json":"preview"}` + "\n\n"
	event := func(fields string) string {
		return `data: {"type":"image_generation.completed",` + fields + "}\n\n"
	}
	for _, tc := range []struct {
		name, contentType, body string
		valid                   bool
	}{
		{"JSON invalid", "application/json", `{"data":[{` + invalid + `}],"usage":{"input_tokens":99}}`, false},
		{"JSON mixed", "application/json", `{"data":[{` + invalid + `},{` + valid + `}]}`, true},
		{"JSON object", "application/json", `{"data":{` + valid + `}}`, true},
		{"SSE invalid", "text/event-stream", preview + event(invalid) + "data: [DONE]\n\n", false},
		{"SSE mixed", "text/event-stream", preview + event(invalid) + event(valid) + "data: [DONE]\n\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "test", N: common.GetPointer(uint(2)),
				ResponseFormat: "b64_json", Stream: common.GetPointer(true)}
			c, w, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://example.test", req)
			info.SetEstimatePromptTokens(5)
			info.BillingRequestInput = &billingexpr.RequestInput{Body: []byte(`{"n":2}`)}
			info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{
				BillingMode: "tiered_expr", ExprString: `tier("images", param("n") * (response("data.0.size") == "1024x1024" ? 10000 : 30000))`,
				GroupRatio: 1, QuotaPerUnit: common.QuotaPerUnit,
			}
			client := service.GetHttpClient()
			prior := client.Transport
			t.Cleanup(func() { client.Transport = prior })
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Request: r, Body: io.NopCloser(strings.NewReader(tc.body)),
					Header: http.Header{"Content-Type": {tc.contentType}}}, nil
			})
			failure := ImageHelper(c, info)
			if failure != nil {
				service.SettleInterruptedStream(c, info, failure)
			}
			var user model.User
			require.NoError(t, model.DB.First(&user, info.UserId).Error)
			require.NotContains(t, w.Body.String(), "aGVsbG8=")
			if tc.contentType == "text/event-stream" {
				require.Contains(t, w.Body.String(), `"b64_json":"preview"`)
			}
			if !tc.valid {
				require.NotNil(t, failure)
				require.Nil(t, info.BillingImageCount)
				require.Empty(t, info.BillingRequestInput.ResponseBody)
				require.NotContains(t, w.Body.String(), "event: image_generation.completed")
				require.NotContains(t, w.Body.String(), "[DONE]")
				require.Zero(t, user.UsedQuota)
				require.Zero(t, info.Billing.(*imageAsyncBillingStub).settleCalls)
				return
			}
			require.Nil(t, failure)
			require.Equal(t, 1, strings.Count(w.Body.String(), "event: image_generation.completed"))
			require.Contains(t, w.Body.String(), imageTaskTestPNGBase64)
			require.Contains(t, w.Body.String(), "[DONE]")
			require.Equal(t, 1, *info.BillingImageCount)
			require.EqualValues(t, 1, gjson.GetBytes(info.BillingRequestInput.Body, "n").Int())
			require.EqualValues(t, 1, gjson.GetBytes(info.BillingRequestInput.ResponseBody, "data.#").Int())
			require.Equal(t, "1024x1024", gjson.GetBytes(info.BillingRequestInput.ResponseBody, "data.0.size").String())
			require.Equal(t, common.QuotaRound(0.01*common.QuotaPerUnit), user.UsedQuota)
			require.Equal(t, 1, info.Billing.(*imageAsyncBillingStub).settleCalls)
		})
	}
}

func TestSyncImageSettlementUsesValidatedCount(t *testing.T) {
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())
	const valid = `{"b64_json":"` + imageTaskTestPNGBase64 + `"}`
	const invalid = `{"b64_json":"data:image/png;base64,%%%bad%%%","usage":{"input_tokens":999}}`
	const alternative = `{"b64_json":"%%%bad%%%","url":"data:image/png;base64,` + imageTaskTestPNGBase64 + `"}`
	event := func(image string) string {
		return `data: {"type":"image_generation.completed",` + image[1:] + "\n\n"
	}
	for _, tc := range []struct {
		name, contentType, body, format string
		count                           int
	}{
		{"JSON partial", "application/json", `{"data":[` + invalid + "," + valid + `]}`, "b64_json", 1},
		{"JSON fallback to inline URL", "application/json", `{"data":[` + alternative + `]}`, "b64_json", 1},
		{"SSE fallback to inline URL", "text/event-stream", event(alternative), "b64_json", 1},
		{"JSON fallback to base64", "application/json", `{"data":[{"url":"https://",` + valid[1:] + `]}`, "url", 1},
		{"SSE partial", "text/event-stream", event(valid) + event(invalid), "b64_json", 1},
		{"SSE valid last", "text/event-stream", event(invalid) + event(valid), "b64_json", 1},
		{"SSE error after completion", "text/event-stream", event(valid) + `data: {"type":"error","error":{"message":"busy"},"usage":{"input_tokens":999}}` + "\n\n", "b64_json", 1},
		{"SSE invalid inline", "text/event-stream", event(invalid), "b64_json", 0},
		{"SSE invalid URL", "text/event-stream", event(`{"url":"https://"}`), "url", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "test", N: common.GetPointer(uint(3)), ResponseFormat: tc.format}
			c, w, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://example.test", req)
			info.SetEstimatePromptTokens(5)
			info.BillingRequestInput = &billingexpr.RequestInput{Body: []byte(`{"n":3,"seed":9007199254740993}`)}
			info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{
				BillingMode: "tiered_expr", ExprString: `tier("images", param("n") * 10000)`,
				GroupRatio: 1, QuotaPerUnit: common.QuotaPerUnit,
			}
			client := service.GetHttpClient()
			previous := client.Transport
			t.Cleanup(func() { client.Transport = previous })
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Request: r, Body: io.NopCloser(strings.NewReader(tc.body)),
					Header: http.Header{"Content-Type": {tc.contentType}}}, nil
			})
			failure := ImageHelper(c, info)
			var user model.User
			require.NoError(t, model.DB.First(&user, info.UserId).Error)
			require.Equal(t, tc.count*int(0.01*common.QuotaPerUnit), user.UsedQuota)
			require.NotContains(t, w.Body.String(), "%%%bad%%%")
			if tc.count == 0 {
				require.NotNil(t, failure)
				require.Nil(t, info.BillingImageCount)
				return
			}
			require.Nil(t, failure)
			require.Contains(t, w.Header().Get("Content-Type"), "application/json")
			require.EqualValues(t, tc.count, gjson.GetBytes(w.Body.Bytes(), "data.#").Int())
			require.NotContains(t, w.Body.String(), "image_generation.completed")
			require.NotContains(t, w.Body.String(), "999")
			require.Equal(t, tc.count, *info.BillingImageCount)
			require.EqualValues(t, tc.count, gjson.GetBytes(info.BillingRequestInput.Body, "n").Int())
			require.Equal(t, "9007199254740993", gjson.GetBytes(info.BillingRequestInput.Body, "seed").Raw)
			require.Equal(t, uint(3), *req.N)
			if tc.format == "url" {
				require.NotEmpty(t, gjson.GetBytes(w.Body.Bytes(), "data.0.url").String())
				require.NotEqual(t, "https://", gjson.GetBytes(w.Body.Bytes(), "data.0.url").String())
				require.NotContains(t, w.Body.String(), imageTaskTestPNGBase64)
			} else {
				require.Contains(t, w.Body.String(), imageTaskTestPNGBase64)
			}
		})
	}
}

func TestStreamImageSettlementUsesBilledCount(t *testing.T) {
	const image = `"b64_json":"` + imageTaskTestPNGBase64 + `"`
	const completed = `data: {"type":"image_generation.completed",` + image + "}\n\n"
	for _, tc := range []struct {
		name, contentType, body string
		count                   int
	}{
		{"one JSON result", "application/json", `{"data":[{` + image + `}]}`, 1},
		{"conversion drops one", "application/json", `{"data":[{"url":"https://","b64_json":"%%%bad%%%"},{` + image + `}]}`, 1},
		{"one SSE result", "text/event-stream", completed + "data: [DONE]\n\n", 1},
		{"upstream stopped", "text/event-stream", completed + `data: {"type":"error","error":{"message":"busy"}}` + "\n\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "test", N: common.GetPointer(uint(3)), Stream: common.GetPointer(true), ResponseFormat: "b64_json"}
			c, w, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://example.test", req)
			info.SetEstimatePromptTokens(5)
			info.BillingRequestInput = &billingexpr.RequestInput{Body: []byte(`{"n":3,"seed":9007199254740993}`)}
			info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{
				BillingMode: "tiered_expr", ExprString: `tier("images", param("n") * 10000)`,
				GroupRatio: 1, QuotaPerUnit: common.QuotaPerUnit,
			}
			client := service.GetHttpClient()
			previous := client.Transport
			t.Cleanup(func() { client.Transport = previous })
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Request: r, Body: io.NopCloser(strings.NewReader(tc.body)),
					Header: http.Header{"Content-Type": {tc.contentType}}}, nil
			})
			require.Nil(t, ImageHelper(c, info))
			require.Equal(t, tc.count, strings.Count(w.Body.String(), "event: image_generation.completed"))
			require.NotContains(t, w.Body.String(), "%%%bad%%%")
			require.Equal(t, tc.count, *info.BillingImageCount)
			var user model.User
			require.NoError(t, model.DB.First(&user, info.UserId).Error)
			require.Equal(t, tc.count*int(0.01*common.QuotaPerUnit), user.UsedQuota)
			require.EqualValues(t, tc.count, gjson.GetBytes(info.BillingRequestInput.Body, "n").Int())
			require.Equal(t, "9007199254740993", gjson.GetBytes(info.BillingRequestInput.Body, "seed").Raw)
			require.EqualValues(t, 3, *req.N)
		})
	}
}

func TestSyncImageCancellationExcludesStreamsAndAsyncTasks(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil).WithContext(ctx)
	cancel()
	info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeImagesGenerations, IsAsyncImageRequest: true}
	info.TrackSyncImageClient(c)
	require.Nil(t, info.SyncImageCancellation(c))
	info.IsAsyncImageRequest = false
	info.IsStream = true
	info.TrackSyncImageClient(c)
	require.Nil(t, info.SyncImageCancellation(c))
	info.IsStream = false
	info.Request = &dto.ImageRequest{Stream: common.GetPointer(true)}
	info.TrackSyncImageClient(c)
	require.Nil(t, info.SyncImageCancellation(c), "streaming request with a JSON upstream response")
	require.False(t, relaycommon.SyncImageClientCanceled(c))
}

func TestImageUsageLogBreakdown(t *testing.T) {
	const detail = `"input_tokens_details":{"text_tokens":4,"image_tokens":6},"output_tokens_details":{"image_tokens":20}`
	for _, tc := range []struct {
		name, usage   string
		input, output int
	}{
		{"complete", `"input_tokens":10,"output_tokens":20,"total_tokens":30,` + detail, 10, 20},
		{"details only", detail, 10, 20},
		{"total only", `"total_tokens":30`, 30, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "test", ResponseFormat: "b64_json"}
			c, _, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://example.test", req)
			require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
			common.LogConsumeEnabled = true
			info.PriceData.ImageRatio = 1
			client := service.GetHttpClient()
			previous := client.Transport
			t.Cleanup(func() { client.Transport = previous })
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				body := `{"data":[{"b64_json":"` + imageTaskTestPNGBase64 + `"}],"usage":{` + tc.usage + `}}`
				return &http.Response{StatusCode: http.StatusOK, Request: r, Body: io.NopCloser(strings.NewReader(body)),
					Header: http.Header{"Content-Type": {"application/json"}}}, nil
			})
			require.Nil(t, ImageHelper(c, info))
			var row model.Log
			require.NoError(t, model.LOG_DB.First(&row).Error)
			require.Equal(t, tc.input, row.PromptTokens)
			require.Equal(t, tc.output, row.CompletionTokens)
			require.Equal(t, 30, row.Quota)
			if tc.output == 0 {
				require.True(t, gjson.Get(row.Other, "admin_info.local_count_tokens").Bool())
				return
			}
			require.EqualValues(t, 4, gjson.Get(row.Other, "text_input").Int())
			require.EqualValues(t, 6, gjson.Get(row.Other, "image_input_tokens").Int())
			require.EqualValues(t, 6, gjson.Get(row.Other, "image_output").Int())
			require.EqualValues(t, 20, gjson.Get(row.Other, "image_output_tokens").Int())
		})
	}
}

func TestImageSettlementWithPartialUsage(t *testing.T) {
	const full = `{"input_tokens":10,"output_tokens":20,"total_tokens":30,"input_tokens_details":{"text_tokens":3,"image_tokens":7},"output_tokens_details":{"image_tokens":20}}`
	const total = `{"total_tokens":30}`
	const image = `"b64_json":"` + imageTaskTestPNGBase64 + `"`
	for _, tc := range []struct {
		name, report, trailer string
		stream, fixed         bool
		input, output, quota  int
	}{
		{"fixed total only", total, "", false, true, 0, 0, int(common.QuotaPerUnit * 0.01)},
		{"explicit zeros override total", `{"input_tokens":0,"output_tokens":0,"total_tokens":100}`, "", false, false, 0, 0, 0},
		{"stream explicit zeros override total", `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":100}`, total, true, false, 0, 0, 0},
		{"missing output", `{"input_tokens":20,"total_tokens":100}`, "", false, false, 20, 80, 180},
		{"stream fixed total only", total, total, true, true, 0, 0, int(common.QuotaPerUnit * 0.01)},
		{"total trailer", full, total, false, false, 10, 20, 64},
		{"alias trailer", full, `{"completion_tokens":20,"prompt_tokens_details":{"text_tokens":3}}`, false, false, 10, 20, 64},
		{"stream partial", full, `{"input_tokens":10}`, true, false, 10, 20, 64},
		{"revised output", full, `{"output_tokens":22}`, false, false, 10, 22, 68},
		{"input zero", `{"input_tokens":0,"output_tokens":20,"total_tokens":20,"input_tokens_details":{"image_tokens":7}}`, "", false, false, 0, 20, 40},
		{"input zero with cache hint", `{"input_tokens":0,"output_tokens":20,"prompt_cache_hit_tokens":7,"input_tokens_details":{"cached_tokens":0}}`, "", false, false, 0, 20, 40},
		{"cache reset", `{"input_tokens":10,"output_tokens":20,"input_tokens_details":{"text_tokens":10,"cached_tokens":7}}`, `{"input_tokens":0,"output_tokens":20}`, false, false, 0, 20, 40},
		{"stream cache reset", `{"input_tokens":10,"output_tokens":20,"input_tokens_details":{"text_tokens":10,"cached_tokens":7}}`, `{"input_tokens":0}`, true, false, 0, 20, 40},
		{"excess cache", `{"input_tokens":10,"output_tokens":20,"input_tokens_details":{"text_tokens":13,"cached_tokens":17}}`, "", false, false, 10, 20, 50},
		{"oversized detail", `{"total_tokens":10,"output_tokens_details":{"image_tokens":20}}`, "", false, false, 0, 10, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "test", Stream: &tc.stream, ResponseFormat: "b64_json"}
			c, w, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://example.test", req)
			require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
			common.LogConsumeEnabled = true
			info.PriceData.UsePrice, info.PriceData.ModelPrice = tc.fixed, 0.01
			info.PriceData.ImageRatio, info.PriceData.CompletionRatio = 3, 2
			info.PriceData.CacheRatio = 1
			client := service.GetHttpClient()
			previous := client.Transport
			t.Cleanup(func() { client.Transport = previous })
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				contentType := "application/json"
				body := `{"data":[{` + image + `}],"usage":` + tc.report + `}`
				if tc.trailer != "" {
					contentType = "text/event-stream"
					body = `data: {"type":"image_generation.completed",` + image + `,"usage":` + tc.report + "}\n\n" +
						`data: {"usage":` + tc.trailer + "}\n\ndata: [DONE]\n\n"
				}
				return &http.Response{StatusCode: http.StatusOK, Request: r, Body: io.NopCloser(strings.NewReader(body)),
					Header: http.Header{"Content-Type": {contentType}}}, nil
			})
			require.Nil(t, ImageHelper(c, info))
			var row model.Log
			require.NoError(t, model.LOG_DB.First(&row).Error)
			require.Equal(t, tc.quota, row.Quota)
			require.Equal(t, tc.input, row.PromptTokens)
			require.Equal(t, tc.output, row.CompletionTokens)
			require.LessOrEqual(t, int(gjson.Get(row.Other, "image_input_tokens").Int()), tc.input)
			require.LessOrEqual(t, int(gjson.Get(row.Other, "image_output_tokens").Int()), tc.output)
			require.LessOrEqual(t, int(gjson.Get(row.Other, "text_input").Int()), tc.input)
			require.LessOrEqual(t, int(gjson.Get(row.Other, "cache_tokens").Int()), tc.input)
			if !tc.stream {
				details := gjson.GetBytes(w.Body.Bytes(), "usage.input_tokens_details")
				require.LessOrEqual(t, details.Get("text_tokens").Int(), int64(tc.input))
				require.LessOrEqual(t, details.Get("cached_tokens").Int(), int64(tc.input))
				require.LessOrEqual(t, gjson.GetBytes(w.Body.Bytes(), "usage.prompt_cache_hit_tokens").Int(), int64(tc.input))
			}
			if tc.trailer != "" && !tc.stream {
				require.EqualValues(t, tc.input+tc.output, gjson.GetBytes(w.Body.Bytes(), "usage.total_tokens").Int())
				require.EqualValues(t, min(7, tc.input), gjson.GetBytes(w.Body.Bytes(), "usage.input_tokens_details.image_tokens").Int())
			}
		})
	}
}

func TestImageUsageBeforeFirstCompletion(t *testing.T) {
	const input = `data: {"type":"usage","usage":{"input_tokens":10,"input_tokens_details":{"text_tokens":3,"image_tokens":7}}}` + "\n\n"
	const preview = `data: {"type":"image_generation.partial_image","usage":{"input_tokens":999}}` + "\n\n"
	const output = `data: {"type":"image_generation.completed","b64_json":"` + imageTaskTestPNGBase64 + `","usage":{"output_tokens":20}}` + "\n\n"
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "test", Stream: &stream, ResponseFormat: "b64_json"}
			c, w, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://example.test", req)
			require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
			common.LogConsumeEnabled = true
			info.PriceData.ImageRatio, info.PriceData.CompletionRatio = 1, 2
			client := service.GetHttpClient()
			previous := client.Transport
			t.Cleanup(func() { client.Transport = previous })
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				body := input + preview + output + "data: [DONE]\n\n"
				return &http.Response{StatusCode: http.StatusOK, Request: r, Body: io.NopCloser(strings.NewReader(body)),
					Header: http.Header{"Content-Type": {"text/event-stream"}}}, nil
			})
			require.Nil(t, ImageHelper(c, info))
			var row model.Log
			require.NoError(t, model.LOG_DB.First(&row).Error)
			require.Equal(t, 50, row.Quota)
			require.Equal(t, 10, row.PromptTokens)
			require.Equal(t, 20, row.CompletionTokens)
			require.EqualValues(t, 7, gjson.Get(row.Other, "image_input_tokens").Int())
			if stream {
				require.Contains(t, w.Body.String(), "image_generation.partial_image")
			} else {
				require.EqualValues(t, 30, gjson.GetBytes(w.Body.Bytes(), "usage.total_tokens").Int())
			}
		})
	}
}

func TestSyncImageCanceledBeforeSubmission(t *testing.T) {
	req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "test"}
	c, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://image.example.test", req)
	ctx, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(ctx)
	cancel()
	client := service.GetHttpClient()
	previous := client.Transport
	t.Cleanup(func() { client.Transport = previous })
	client.Transport = imageReservationTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("canceled image request was sent upstream")
		return nil, context.Canceled
	})
	err := ImageHelper(c, info)
	require.NotNil(t, err)
	require.True(t, types.IsSkipRetryError(err))
	require.True(t, relaycommon.SyncImageClientCanceled(c))
	require.Zero(t, info.Billing.(*imageAsyncBillingStub).settleCalls)
	require.Empty(t, recorder.Body.String())
}

func TestSyncImageDeadlineIsNotClientCancellation(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil).WithContext(ctx)
	info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeImagesGenerations}
	info.TrackSyncImageClient(c)
	require.ErrorIs(t, info.SyncImageContext(c).Err(), context.DeadlineExceeded)
	require.NotNil(t, info.SyncImageCancellation(c))
	require.False(t, relaycommon.SyncImageClientCanceled(c))
}

func TestSyncImageCanceledWithBufferedResponse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"completed", http.StatusOK, `{"data":[{"b64_json":"` + imageTaskTestPNGBase64 + `"}]}`},
		{"split rejected", http.StatusBadRequest, `{"error":{"param":"n","type":"invalid_value","message":"n must be 1"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "test", N: common.GetPointer(uint(2)), ResponseFormat: "b64_json"}
			c, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://image.example.test", req)
			info.SetEstimatePromptTokens(1)
			ctx, cancel := context.WithCancel(c.Request.Context())
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
			client := service.GetHttpClient()
			previous := client.Transport
			t.Cleanup(func() { client.Transport = previous })
			var calls atomic.Int32
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				cancel()
				return &http.Response{
					StatusCode: tc.status, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(tc.body)), Request: r,
				}, nil
			})
			apiErr := ImageHelper(c, info)
			require.EqualValues(t, 1, calls.Load())
			require.True(t, relaycommon.SyncImageClientCanceled(c))
			require.ErrorIs(t, c.Request.Context().Err(), context.Canceled)
			billing := info.Billing.(*imageAsyncBillingStub)
			if tc.status == http.StatusOK {
				require.Nil(t, apiErr)
				require.Equal(t, 1, billing.settleCalls)
				require.EqualValues(t, 1, *info.BillingImageCount)
			} else {
				require.NotNil(t, apiErr)
				require.Zero(t, billing.settleCalls)
			}
			require.Empty(t, recorder.Body.String())
		})
	}
}

func TestSyncImageSplitCanceledWithBufferedResults(t *testing.T) {
	req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "test", N: common.GetPointer(uint(3)), ResponseFormat: "url"}
	c, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://example.test", req)
	info.PriceData.UsePrice, info.PriceData.ModelPrice = true, 0.01
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	c.Request = c.Request.WithContext(ctx)
	client := service.GetHttpClient()
	previous := client.Transport
	t.Cleanup(func() { client.Transport = previous })
	var calls atomic.Int32
	client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
		status := http.StatusOK
		var body string
		switch calls.Add(1) {
		case 1:
			status = http.StatusBadRequest
			body = `{"error":{"param":"n","type":"invalid_value","message":"n must be 1"}}`
		case 2:
			body = `{"data":{"url":"https://example.test/1"},"usage":{"input_tokens":10,"output_tokens":2}}`
			<-ctx.Done()
		case 3:
			body = `{"data":[{},{"b64_json":"bad"},{"imageBase64":"` + imageTaskTestPNGBase64 + `"}],"usage":{"input_tokens":20,"output_tokens":3}}`
			<-ctx.Done()
		case 4:
			cancel()
			body = `{"data":[{"imageBase64":"abc"}],"usage":{"input_tokens":999}}`
		}
		return &http.Response{
			StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: r,
		}, nil
	})
	require.Nil(t, ImageHelper(c, info))
	require.EqualValues(t, 4, calls.Load())
	require.True(t, relaycommon.SyncImageClientCanceled(c))
	require.Empty(t, recorder.Body.String())
	require.Equal(t, 1, info.Billing.(*imageAsyncBillingStub).settleCalls)
	require.EqualValues(t, 2, info.PriceData.OtherRatios["n"])
	require.EqualValues(t, 2, *info.BillingImageCount)
	var result struct {
		Usage dto.Usage `json:"usage"`
	}
	require.NoError(t, common.Unmarshal(info.BillingRequestInput.ResponseBody, &result))
	require.Equal(t, 30, result.Usage.InputTokens)
	require.Equal(t, 5, result.Usage.OutputTokens)
}

func TestSyncImageValidationAndPartialSettlement(t *testing.T) {
	raw, err := base64.StdEncoding.DecodeString(imageTaskTestPNGBase64)
	require.NoError(t, err)
	// A PNG signature and IHDR pass DecodeConfig but contain no image data.
	truncated := base64.StdEncoding.EncodeToString(raw[:33])
	const valid = `{"b64_json":"` + imageTaskTestPNGBase64 + `","size":"1024x1024"}`
	bad := `{"image_base64":"data:image/png;base64,` + truncated + `"}`
	for _, tc := range []struct {
		name, data string
		count      int
	}{
		{"header only", bad, 0},
		{"valid first", valid + "," + bad, 1},
		{"valid last", `{"b64_json":"%%%bad%%%"},` + valid, 1},
		{"empty and invalid", `{},{"url":"https://"},` + valid, 1},
	} {
		for _, canceled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/canceled=%t", tc.name, canceled), func(t *testing.T) {
				req := &dto.ImageRequest{Model: "gpt-image-2", Prompt: "scene", N: common.GetPointer(uint(3)), ResponseFormat: "b64_json"}
				c, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://example.test", req)
				info.SetEstimatePromptTokens(1)
				info.PriceData.UsePrice, info.PriceData.ModelPrice = true, 0.01
				info.PriceData.AddOtherRatio("n", 3)
				ctx, cancel := context.WithCancel(c.Request.Context())
				defer cancel()
				c.Request = c.Request.WithContext(ctx)
				client := service.GetHttpClient()
				previous := client.Transport
				t.Cleanup(func() { client.Transport = previous })
				client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
					if canceled {
						cancel()
					}
					return &http.Response{StatusCode: http.StatusOK, Request: r, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{"data":[` + tc.data + `]}`))}, nil
				})
				failure := ImageHelper(c, info)
				var user model.User
				require.NoError(t, model.DB.First(&user, info.UserId).Error)
				require.Equal(t, common.QuotaRound(0.01*common.QuotaPerUnit*float64(tc.count)), user.UsedQuota)
				require.Equal(t, tc.count, info.Billing.(*imageAsyncBillingStub).settleCalls)
				if tc.count == 0 {
					require.NotNil(t, failure)
					require.True(t, types.IsSkipRetryError(failure))
					require.Empty(t, recorder.Body.String())
					return
				}
				require.Nil(t, failure)
				require.Equal(t, tc.count, *info.BillingImageCount)
				var result struct {
					Data []struct {
						B64  string `json:"b64_json"`
						Size string `json:"size"`
					} `json:"data"`
					Usage dto.Usage `json:"usage"`
				}
				require.NoError(t, common.Unmarshal(info.BillingRequestInput.ResponseBody, &result))
				require.Len(t, result.Data, 1)
				require.Equal(t, imageTaskTestPNGBase64, result.Data[0].B64)
				require.Equal(t, "1024x1024", result.Data[0].Size)
				one := *req
				one.N = common.GetPointer(uint(1))
				require.Equal(t, dto.EstimateGPTImage2OutputTokens(&one), result.Usage.OutputTokens)
				if canceled {
					require.Empty(t, recorder.Body.String())
				} else {
					require.JSONEq(t, string(info.BillingRequestInput.ResponseBody), recorder.Body.String())
				}
			})
		}
	}
}

func TestSyncImageTaskPartialAndGeminiEstimate(t *testing.T) {
	req := &dto.ImageRequest{Model: "gemini-nano-banana-3", Prompt: "sky", N: common.GetPointer(uint(2)), ResponseFormat: "b64_json"}
	c, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeGemini, "https://example.test", req)
	info.SetEstimatePromptTokens(2)
	task, err := normalizedTaskResultForTest(c, info, []byte(`{"state":"succeeded","data":{"images":[{"b64_json":"bad"},{"b64_json":"`+imageTaskTestPNGBase64+`"}]},"usage":{"input_tokens":12,"output_tokens":25}}`))
	require.NoError(t, err)
	require.EqualValues(t, 1, relaycommon.ImageResponseCount(task))
	require.Contains(t, string(task), imageTaskTestPNGBase64)
	require.NotContains(t, string(task), `"bad"`)
	require.Contains(t, string(task), `"output_tokens":25`)

	client := service.GetHttpClient()
	previous := client.Transport
	t.Cleanup(func() { client.Transport = previous })
	client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"candidates":[{"content":{"parts":[
			{"inlineData":{"mimeType":"image/png","data":"bad"}},
			{"inlineData":{"mimeType":"image/png","data":"` + imageTaskTestPNGBase64 + `"}}
		]}}]}`
		return &http.Response{StatusCode: http.StatusOK, Request: r, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	require.Nil(t, ImageHelper(c, info))
	require.EqualValues(t, 1, relaycommon.ImageResponseCount(recorder.Body.Bytes()))
	require.Equal(t, 1, *info.BillingImageCount)
	var user model.User
	require.NoError(t, model.DB.First(&user, info.UserId).Error)
	require.Equal(t, 1122, user.UsedQuota, "two prompt tokens and one validated 1K image")
}

func TestReplicateWorkerKeepsValidImagesAndSettlesOnce(t *testing.T) {
	c, info := setupImageReservationAccounts(t, false, false)
	common.LogConsumeEnabled = true
	info.OriginModelName = "black-forest-labs/flux-schnell"
	info.RelayMode = relayconstant.RelayModeImagesGenerations
	info.ChannelType = constant.ChannelTypeReplicate
	info.IsAsyncImageRequest = true
	info.RequestURLPath = "/v1/images/generations?async=true"
	info.Request = &dto.ImageRequest{Model: info.OriginModelName, Prompt: "test", N: common.GetPointer(uint(2)), ResponseFormat: "b64_json"}
	info.PriceData.AddOtherRatio("n", 2)
	info.SetEstimatePromptTokens(5)
	raw, err := common.Marshal(info.Request)
	require.NoError(t, err)
	c.Request.Header.Set("Content-Type", "application/json")
	common.SetContextKey(c, constant.ContextKeyChannelType, info.ChannelType)
	common.SetContextKey(c, constant.ContextKeyChannelId, info.ChannelId)
	common.SetContextKey(c, constant.ContextKeyChannelKey, "key")
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://example.test")
	require.Nil(t, service.PreConsumeBilling(c, 20000, info))
	task, failure := insertLocalImageAsyncTask(info, raw)
	require.Nil(t, failure)
	require.Equal(t, 20000, task.Quota)

	png, err := base64.StdEncoding.DecodeString(imageTaskTestPNGBase64)
	require.NoError(t, err)
	service.InitHttpClient()
	client, download := service.GetHttpClient(), service.GetSSRFProtectedHTTPClient()
	transport, downloadTransport, limit := client.Transport, download.Transport, constant.MaxFileDownloadMB
	t.Cleanup(func() {
		client.Transport, download.Transport, constant.MaxFileDownloadMB = transport, downloadTransport, limit
	})
	constant.MaxFileDownloadMB = 1
	roundTrip := imageReservationTransport(func(r *http.Request) (*http.Response, error) {
		status, mime := http.StatusOK, "application/json"
		body := `{"status":"succeeded","output":["https://cdn.example.test/missing","https://cdn.example.test/valid"]}`
		switch r.URL.Path {
		case "/missing":
			status, body = http.StatusNotFound, "missing"
		case "/valid":
			mime, body = "image/png", string(png)
		}
		return &http.Response{StatusCode: status, Request: r, Header: http.Header{"Content-Type": {mime}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	client.Transport, download.Transport = roundTrip, roundTrip
	worker := cloneImageAsyncGinContext(c, raw)
	runLocalImageAsyncTask(worker, info, task)

	var saved model.Task
	require.NoError(t, model.DB.First(&saved, task.ID).Error)
	require.Equal(t, model.TaskStatus(model.TaskStatusSuccess), saved.Status, saved.FailReason)
	require.EqualValues(t, 1, gjson.GetBytes(saved.Data, "data.images.#").Int())
	require.Equal(t, imageTaskTestPNGBase64, gjson.GetBytes(saved.Data, "data.images.0.b64_json").String())
	require.Equal(t, 1, *info.BillingImageCount)
	require.Equal(t, 10000, saved.Quota)
	require.Nil(t, saved.PrivateData.PendingImageSettlement)
	var user model.User
	var token model.Token
	require.NoError(t, model.DB.First(&user, info.UserId).Error)
	require.NoError(t, model.DB.First(&token, info.TokenId).Error)
	require.Equal(t, 90000, user.Quota)
	require.Equal(t, 90000, token.RemainQuota)
	require.Equal(t, 10000, user.UsedQuota)
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Equal(t, 10000, logs[0].Quota)
}

func TestSyncImagePartialDeliveryAndSettlement(t *testing.T) {
	const failed = "https://cdn.example.test/missing.png"
	const valid = `{"b64_json":"` + imageTaskTestPNGBase64 + `"}`
	for _, tc := range []struct {
		name, model, body string
		channel           int
	}{
		{"download fails last", "gpt-image-2", `{"data":[` + valid + `,{"url":"` + failed + `"}]}`, constant.ChannelTypeOpenAI},
		{"download fails first", "gpt-image-2", `{"data":[{"url":"` + failed + `"},` + valid + `]}`, constant.ChannelTypeOpenAI},
		{"ali ratio", "qwen-image", `{"output":{"choices":[{"message":{"content":[{"image":"` + imageTaskTestPNGBase64 + `"},{"image":"bad"}]}}]}}`, constant.ChannelTypeAli},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.ImageRequest{Model: tc.model, Prompt: "scene", N: common.GetPointer(uint(2)), ResponseFormat: "b64_json"}
			if tc.channel == constant.ChannelTypeAli {
				require.NoError(t, common.UnmarshalJsonStr(`{"model":"qwen-image","prompt":"scene","n":2,"response_format":"b64_json","parameters":{"n":2}}`, req))
			}
			c, recorder, info := newImageResponsePolicyTestContext(t, tc.channel, "https://example.test", req)
			info.SetEstimatePromptTokens(5)
			wantQuota := 1
			if tc.channel == constant.ChannelTypeOpenAI {
				info.PriceData.UsePrice, info.PriceData.ModelPrice = true, 0.01
				wantQuota = common.QuotaRound(0.01 * common.QuotaPerUnit)
			}
			client, download := service.GetHttpClient(), service.GetSSRFProtectedHTTPClient()
			transport, downloadTransport := client.Transport, download.Transport
			t.Cleanup(func() { client.Transport, download.Transport = transport, downloadTransport })
			roundTrip := imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				code, body := http.StatusOK, tc.body
				if r.Method == http.MethodGet {
					code, body = http.StatusNotFound, "missing"
				}
				return &http.Response{StatusCode: code, Request: r, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			client.Transport, download.Transport = roundTrip, roundTrip
			require.Nil(t, ImageHelper(c, info))
			var response dto.ImageResponse
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			require.Len(t, response.Data, 1)
			require.Equal(t, imageTaskTestPNGBase64, response.Data[0].B64Json)
			require.Equal(t, 1, *info.BillingImageCount)
			require.EqualValues(t, 1, info.PriceData.OtherRatios["n"])
			require.Equal(t, 1, info.Billing.(*imageAsyncBillingStub).settleCalls)
			var user model.User
			require.NoError(t, model.DB.First(&user, info.UserId).Error)
			require.Equal(t, wantQuota, user.UsedQuota)
			if tc.channel == constant.ChannelTypeOpenAI {
				task, err := normalizedTaskResultForTest(c, info, []byte(`{"state":"succeeded","data":{"images":[{"url":"`+failed+`"},`+valid+`]}}`))
				require.NoError(t, err)
				require.EqualValues(t, 1, relaycommon.ImageResponseCount(task))
				require.Contains(t, string(task), imageTaskTestPNGBase64)
			}
		})
	}
}

func TestSyncImageRetryIsolatesChannelRatios(t *testing.T) {
	var req dto.ImageRequest
	require.NoError(t, common.UnmarshalJsonStr(`{"model":"z-image","prompt":"scene","n":2,"response_format":"b64_json","parameters":{"n":2,"prompt_extend":true}}`, &req))
	c, _, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeAli, "https://example.test", &req)
	client := service.GetHttpClient()
	previous := client.Transport
	t.Cleanup(func() { client.Transport = previous })
	const image = `{"b64_json":"` + imageTaskTestPNGBase64 + `"}`
	var calls atomic.Int32
	client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
		code, body := http.StatusTooManyRequests, `{"error":{"message":"retry later"}}`
		if calls.Add(1) == 2 {
			code, body = http.StatusOK, `{"data":[`+image+","+image+`],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}`
		}
		return &http.Response{StatusCode: code, Request: r, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	failure := ImageHelper(c, info)
	require.NotNil(t, failure)
	require.Equal(t, http.StatusTooManyRequests, failure.StatusCode)
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
	info.BeginAttempt()
	require.Nil(t, ImageHelper(c, info))
	require.Equal(t, 1, info.Billing.(*imageAsyncBillingStub).settleCalls)
	var user model.User
	require.NoError(t, model.DB.First(&user, info.UserId).Error)
	require.Equal(t, 30, user.UsedQuota)
	require.Empty(t, info.PriceData.OtherRatios)
}

func TestGeminiFailedImageSettlement(t *testing.T) {
	const banana = "gemini-nano-banana-3"
	const imagen = "imagen-4.0-generate-001"
	const partial = `,"usageMetadata":{"promptTokenCount":12}`
	const full = `,"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":8,"thoughtsTokenCount":3,"totalTokenCount":23}`
	unit := common.QuotaRound(0.01 * common.QuotaPerUnit)
	for _, tc := range []struct {
		name, model, metadata    string
		perImage, preview, split bool
		quota                    int
	}{
		{"no report", banana, "", false, false, false, 0},
		{"imagen no report", imagen, "", false, false, false, 0},
		{"input only", banana, partial, false, false, false, 12},
		{"complete report", banana, full, false, false, false, 23},
		{"per image", banana, "", true, false, false, unit},
		{"imagen per image", imagen, "", true, false, false, unit},
		{"orphan preview", banana, "", false, true, false, 0},
		{"preview per image", banana, full, true, true, false, 0},
		{"preview with report", banana, full, false, true, false, 23},
		{"split previews", banana, partial, false, true, true, 24},
		{"split storage failure", banana, partial, false, false, true, 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.ImageRequest{Model: tc.model, Prompt: "scene", ResponseFormat: "url"}
			if tc.preview {
				require.NoError(t, common.UnmarshalJsonStr(`{"model":"gemini-nano-banana-3","prompt":"scene","task":"SVG_LAYERING","response_format":"b64_json"}`, req))
			} else {
				failImageStorage(t)
			}
			if tc.split {
				req.N = common.GetPointer(uint(2))
			}
			c, w, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeGemini, "https://example.test", req)
			info.SetEstimatePromptTokens(5)
			info.PriceData.UsePrice, info.PriceData.ModelPrice = tc.perImage, 0.01
			if !tc.preview {
				info.TokenImageSettings = model.TokenImageSettings{Format: "url", Store: dto.TokenImageStoreForceStoreURLAndBase64}
			}
			client := service.GetHttpClient()
			previous := client.Transport
			t.Cleanup(func() { client.Transport = previous })
			var calls atomic.Int32
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				status := http.StatusOK
				body := `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + imageTaskTestPNGBase64 + `"}}]}}]` + tc.metadata + `}`
				if tc.model == imagen {
					body = `{"predictions":[{"bytesBase64Encoded":"` + imageTaskTestPNGBase64 + `"}]}`
				}
				if calls.Add(1) == 1 && tc.split {
					status, body = http.StatusBadRequest, `{"error":{"param":"n","type":"invalid_value","message":"n must be 1"}}`
				}
				return &http.Response{StatusCode: status, Request: r, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			failure := ImageHelper(c, info)
			require.NotNil(t, failure)
			require.Empty(t, w.Body.String())
			if tc.split {
				require.EqualValues(t, 3, calls.Load())
			}
			if tc.preview {
				require.ErrorContains(t, failure, "no generated images")
			} else {
				require.ErrorIs(t, failure, relaycommon.ErrImageStorage)
			}
			service.SettleInterruptedStream(c, info, failure)
			service.SettleInterruptedStream(c, info, failure)
			var user model.User
			require.NoError(t, model.DB.First(&user, info.UserId).Error)
			require.Equal(t, tc.quota, user.UsedQuota)
			require.False(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
			if tc.quota == 0 {
				require.Zero(t, info.Billing.(*imageAsyncBillingStub).settleCalls)
			} else {
				require.Equal(t, 1, info.Billing.(*imageAsyncBillingStub).settleCalls)
			}
		})
	}
}

func TestSplitImageKeepsSVGAndPreview(t *testing.T) {
	req := &dto.ImageRequest{Model: "gemini-nano-banana-3", Prompt: "scene", N: common.GetPointer(uint(2)), ResponseFormat: "b64_json"}
	c, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeGemini, "https://example.test", req)
	info.PriceData.UsePrice, info.PriceData.ModelPrice = true, 0.01
	client := service.GetHttpClient()
	previous := client.Transport
	t.Cleanup(func() { client.Transport = previous })
	var calls atomic.Int32
	client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
		status := http.StatusOK
		body := `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + imageTaskTestPNGBase64 + `"}},{"inlineData":{"mimeType":"image/svg+xml","data":"PHN2Zy8+"}}]}}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":15}}`
		if calls.Add(1) == 1 {
			status, body = http.StatusBadRequest, `{"error":{"param":"n","type":"invalid_value","message":"n must be 1"}}`
		}
		return &http.Response{StatusCode: status, Request: r, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	require.Nil(t, ImageHelper(c, info))
	require.EqualValues(t, 3, calls.Load())
	require.Equal(t, 2, strings.Count(recorder.Body.String(), "PHN2Zy8+"))
	require.Equal(t, 2, strings.Count(recorder.Body.String(), imageTaskTestPNGBase64))
	require.Equal(t, 2, *info.BillingImageCount)
	require.EqualValues(t, 2, info.PriceData.OtherRatios["n"])
	var user model.User
	require.NoError(t, model.DB.First(&user, info.UserId).Error)
	require.Equal(t, common.QuotaRound(0.02*common.QuotaPerUnit), user.UsedQuota)
}

func TestImageJSONSettlementUsesClientStreamModeAndCompletedResults(t *testing.T) {
	const flux = "black-forest-labs/flux-1.1-pro"
	const prediction = `{"status":"succeeded","output":["https://example.test/image.png"]}`
	const partial = `{"output":{"results":[{"url":"https://example.test/1"},{"url":" "},{"code":"failed"}]}}`
	const png = `{"inlineData":{"mimeType":"image/png","data":"` + imageTaskTestPNGBase64 + `"}}`
	const svgCandidate = `{"content":{"parts":[` + png + `,{"inlineData":{"mimeType":"image/svg+xml","data":"PHN2Zy8+"}}]}}`
	const svgPreview = `{"candidates":[` + svgCandidate + `],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":30}}`
	const mixedImages = `{"candidates":[` + svgCandidate + `,{"content":{"parts":[` + png + `]}}]}`
	for _, tc := range []struct {
		name      string
		channel   int
		model     string
		stream    bool
		cancel    bool
		body      string
		wantCount int
	}{
		{"invalid inline online", constant.ChannelTypeOpenAI, "gpt-image-2", false, false, `{"data":[{"b64_json":"%%%badbase64%%%"}]}`, 0},
		{"invalid inline canceled", constant.ChannelTypeOpenAI, "gpt-image-2", false, true, `{"data":[{"b64_json":"%%%badbase64%%%"}]}`, 0},
		{"invalid data URI canceled", constant.ChannelTypeOpenAI, "gpt-image-2", false, true, `{"data":{"url":"data:image/png;base64,ZmFrZS1pbWFnZQ=="}}`, 0},
		{"invalid URL canceled", constant.ChannelTypeOpenAI, "gpt-image-2", false, true, `{"data":[{"url":"https://"}]}`, 0},
		{"duplicate representations", constant.ChannelTypeAli, "qwen-image", false, false, `{"output":{"results":[{"url":"https://example.test/1"}],"choices":[{"message":{"content":[{"image":"https://example.test/1"}]}}]}}`, 1},
		{"empty results fall back to choices", constant.ChannelTypeAli, "qwen-image", false, true, `{"output":{"results":[{"code":"failed"}],"choices":[{"message":{"content":[{"image":"https://example.test/1"}]}}]}}`, 1},
		{"no images", constant.ChannelTypeAli, "qwen-image-3.0-pro", false, true, `{"output":{"choices":[]},"usage":{"output_image_count":0}}`, 0},
		{"failed entry", constant.ChannelTypeAli, "qwen-image", false, true, `{"output":{"results":[{"code":"DataInspectionFailed","message":"blocked"}]}}`, 0},
		{"text only", constant.ChannelTypeAli, "qwen-image", false, true, `{"output":{"choices":[{"message":{"content":[{"text":"no image"}]}}]}}`, 0},
		{"partial after cancellation", constant.ChannelTypeAli, "qwen-image", false, true, partial, 1},
		{"partial delivered", constant.ChannelTypeAli, "qwen-image", false, false, partial, 1},
		{"reported count wins", constant.ChannelTypeAli, "qwen-image-3.0-pro", false, true, `{"output":{"results":[{"url":"https://example.test/1"},{"url":"https://example.test/2"}]},"usage":{"image_count":1,"output_image_count":2}}`, 1},
		{"reported output count", constant.ChannelTypeAli, "qwen-image", false, false, `{"output":{"results":[{"url":"https://example.test/1"}]},"usage":{"output_image_count":2}}`, 2},
		{"multiple image parts", constant.ChannelTypeAli, "qwen-image", false, false, `{"output":{"choices":[{"message":{"content":[{"image":"https://example.test/1"},{"text":"prompt"},{"image":"https://example.test/2"}]}}]}}`, 2},
		{"invalid zero", constant.ChannelTypeAli, "qwen-image", false, true, `{"output":{"results":[{"url":"https://example.test/1"}]},"usage":{"image_count":0,"output_image_count":1}}`, 0},
		{"oversized count", constant.ChannelTypeAli, "qwen-image-3.0-pro", false, true, `{"output":{"results":[{"url":"https://example.test/1"}]},"usage":{"image_count":7}}`, 0},
		{"empty converted response", constant.ChannelTypeMiniMax, "image-01", false, true, `{"data":{"image_urls":[]},"base_resp":{"status_code":0}}`, 0},
		{"partial converted response", constant.ChannelTypeMiniMax, "image-01", false, true, `{"data":{"image_urls":["https://example.test/1",""]},"base_resp":{"status_code":0}}`, 1},
		{"sync prediction", constant.ChannelTypeReplicate, flux, false, true, prediction, 1},
		{"stream prediction", constant.ChannelTypeReplicate, flux, true, false, prediction, 1},
		{"stream banana", constant.ChannelTypeGemini, "gemini-nano-banana-3", true, false, `{"candidates":[{"content":{"parts":[` + png + `]}}]}`, 1},
		{"svg with preview", constant.ChannelTypeGemini, "gemini-nano-banana-3", false, false, svgPreview, 1},
		{"svg with preview and separate png", constant.ChannelTypeGemini, "gemini-nano-banana-3", false, false, mixedImages, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.ImageRequest{
				Model: tc.model, Prompt: "test", N: common.GetPointer(uint(3)),
				Stream: &tc.stream, ResponseFormat: "url",
			}
			if tc.channel == constant.ChannelTypeGemini {
				req.ResponseFormat = "b64_json"
			}
			c, recorder, info := newImageResponsePolicyTestContext(t, tc.channel, "https://example.test", req)
			info.PriceData.UsePrice, info.PriceData.ModelPrice = true, 0.01
			info.PriceData.AddOtherRatio("n", 3)
			ctx, cancel := context.WithCancel(c.Request.Context())
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
			client := service.GetHttpClient()
			previous := client.Transport
			t.Cleanup(func() { client.Transport = previous })
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				if tc.cancel {
					cancel()
				}
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(tc.body)), Request: r,
				}, nil
			})
			apiErr := ImageHelper(c, info)
			require.Equal(t, tc.cancel, relaycommon.SyncImageClientCanceled(c))
			if tc.wantCount > 0 {
				require.Nil(t, apiErr)
			}
			var user model.User
			require.NoError(t, model.DB.First(&user, info.UserId).Error)
			require.Equal(t, common.QuotaRound(0.01*common.QuotaPerUnit*float64(tc.wantCount)), user.UsedQuota)
			billing := info.Billing.(*imageAsyncBillingStub)
			if tc.wantCount == 0 {
				require.NotNil(t, apiErr)
				require.True(t, types.IsSkipRetryError(apiErr))
				require.Zero(t, billing.settleCalls)
				require.Empty(t, recorder.Body.String())
				return
			}
			require.Equal(t, 1, billing.settleCalls)
			require.EqualValues(t, tc.wantCount, info.PriceData.OtherRatios["n"])
			if tc.channel == constant.ChannelTypeGemini && strings.Contains(tc.body, "image/svg+xml") {
				require.EqualValues(t, tc.wantCount+1, relaycommon.ImageResponseCount(recorder.Body.Bytes()))
			}
		})
	}
}

func TestSyncImageDisconnectDuringResultDownload(t *testing.T) {
	for _, tc := range []struct {
		channel int
		model   string
		body    string
		gemini  bool
	}{
		{constant.ChannelTypeOpenAI, "gpt-image-2", `{"data":[{"url":%q}],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}`, false},
		{constant.ChannelTypeReplicate, "black-forest-labs/flux-1.1-pro", `{"status":"succeeded","output":[%q]}`, false},
		{constant.ChannelTypeOpenAI, "gpt-image-2", `{"data":[{"url":%[1]q},{"url":%[1]q}],"usage":{"input_tokens":7,"output_tokens":1}}`, true},
	} {
		t.Run(fmt.Sprintf("%s/gemini=%t", tc.model, tc.gemini), func(t *testing.T) {
			testSyncImageDownloadCancellation(t, tc.channel, tc.model, tc.body, tc.gemini)
		})
	}
}

func testSyncImageDownloadCancellation(t *testing.T, channel int, modelName, body string, gemini bool) {
	t.Helper()
	fetch := system_setting.GetFetchSetting()
	previous := fetch.EnableSSRFProtection
	fetch.EnableSSRFProtection = false
	t.Cleanup(func() { fetch.EnableSSRFProtection = previous })
	previousLimit := constant.MaxFileDownloadMB
	constant.MaxFileDownloadMB = 1
	t.Cleanup(func() { constant.MaxFileDownloadMB = previousLimit })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	downloadCanceled := make(chan struct{})
	var downloads atomic.Int32
	images := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if downloads.Add(1) > 1 {
			t.Error("started another image download after cancellation")
			return
		}
		cancel()
		select {
		case <-r.Context().Done():
			close(downloadCanceled)
		case <-time.After(2 * time.Second):
			t.Error("image download outlived the client")
		}
	}))
	defer images.Close()
	url := siteImageFixtureURL(t, images.URL)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, body, url)
	}))
	defer upstream.Close()
	req := &dto.ImageRequest{Model: modelName, Prompt: "test", ResponseFormat: "b64_json"}
	wantCount := 1
	if gemini {
		wantCount = 2
		req.N = common.GetPointer(uint(wantCount))
		req.ResponseFormat = "url"
	}
	c, recorder, info := newImageResponsePolicyTestContext(t, channel, upstream.URL, req)
	if gemini {
		info.ConversionID = string(conversion.ConversionGeminiGenerateContentToImageGenerations)
		info.PreserveResponseMode = true
	}
	c.Request = c.Request.WithContext(ctx)
	require.Nil(t, ImageHelper(c, info))
	select {
	case <-downloadCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("image download was not canceled")
	}
	require.Empty(t, recorder.Body.String())
	require.Equal(t, 1, info.Billing.(*imageAsyncBillingStub).settleCalls)
	require.Equal(t, wantCount, *info.BillingImageCount)
	require.True(t, relaycommon.SyncImageClientCanceled(c))
}

func TestImageHelperDoesNotSettleUpstreamErrors(t *testing.T) {
	for _, statusCode := range []int{http.StatusOK, http.StatusBadRequest} {
		for _, usePrice := range []bool{false, true} {
			t.Run(fmt.Sprintf("HTTP_%d_price_%t", statusCode, usePrice), func(t *testing.T) {
				setupImageTaskTestDB(t)
				require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Log{}))
				require.NoError(t, model.DB.Create(&model.User{Id: 7, Username: "image-error-user", Quota: 50000}).Error)
				require.NoError(t, model.DB.Create(&model.Channel{Id: 11, Type: constant.ChannelTypeOpenAI, Name: "image-error-channel"}).Error)
				common.LogConsumeEnabled = true
				previousBatchUpdate := common.BatchUpdateEnabled
				common.BatchUpdateEnabled = false
				t.Cleanup(func() { common.BatchUpdateEnabled = previousBatchUpdate })
				gin.SetMode(gin.TestMode)
				service.InitHttpClient()
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(statusCode)
					_, _ = w.Write([]byte(`{"error":{"message":"image generation failed","type":"server_error","code":"generation_failed"}}`))
				}))
				defer upstream.Close()
				body := []byte(`{"model":"gpt-image-1","prompt":"cat","n":1}`)
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader(body))
				ctx.Request.Header.Set("Content-Type", "application/json")
				common.SetContextKey(ctx, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
				common.SetContextKey(ctx, constant.ContextKeyChannelId, 11)
				common.SetContextKey(ctx, constant.ContextKeyChannelKey, "local-upstream-key")
				common.SetContextKey(ctx, constant.ContextKeyChannelBaseUrl, upstream.URL)
				defer common.CleanupBodyStorage(ctx)
				billing := &imageAsyncBillingStub{}
				info := &relaycommon.RelayInfo{
					UserId: 7, OriginModelName: "gpt-image-1", StartTime: time.Now(),
					RelayMode: relayconstant.RelayModeImagesGenerations, RequestURLPath: "/v1/images/generations",
					Request:   &dto.ImageRequest{Model: "gpt-image-1", Prompt: "cat", N: common.GetPointer(uint(1))},
					Billing:   billing,
					PriceData: types.PriceData{UsePrice: usePrice, ModelPrice: 0.01, ModelRatio: 1, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}},
				}
				apiErr := ImageHelper(ctx, info)
				var logs []model.Log
				require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
				t.Logf("settlement_calls=%d consumption_logs=%d", billing.settleCalls, len(logs))
				if len(logs) > 0 {
					t.Logf("recorded_prompt_tokens=%d recorded_quota=%d", logs[0].PromptTokens, logs[0].Quota)
				}
				require.NotNil(t, apiErr)
				require.Contains(t, apiErr.Error(), "image generation failed")
				require.Zero(t, billing.settleCalls)
				require.Empty(t, logs, "failed image requests must not create consumption logs")
				require.Empty(t, recorder.Body.String(), "the controller must receive the error before any response is written")
				var user model.User
				require.NoError(t, model.DB.First(&user, 7).Error)
				require.Zero(t, user.UsedQuota)
				require.Zero(t, user.RequestCount)
			})
		}
	}
}

func TestImageHelperDoesNotSettleEmptyImages(t *testing.T) {
	for _, channelType := range []int{constant.ChannelTypeOpenAI, constant.ChannelTypeXai} {
		for _, stream := range []bool{false, true} {
			for _, usePrice := range []bool{false, true} {
				for _, body := range []string{`{"data":[]}`, `{"data":[{"url":"","b64_json":""}],"usage":{"input_tokens":99}}`} {
					t.Run(fmt.Sprintf("channel=%d/stream=%t/price=%t/%s", channelType, stream, usePrice, body), func(t *testing.T) {
						upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							w.Header().Set("Content-Type", "application/json")
							_, _ = fmt.Fprint(w, body)
						}))
						defer upstream.Close()
						request := &dto.ImageRequest{Model: "gpt-image-1", Prompt: "cat", Stream: common.GetPointer(stream)}
						ctx, recorder, info := newImageResponsePolicyTestContext(t, channelType, upstream.URL, request)
						require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
						common.LogConsumeEnabled = true
						info.PriceData.UsePrice, info.PriceData.ModelPrice = usePrice, 0.01
						apiErr := ImageHelper(ctx, info)
						require.NotNil(t, apiErr)
						require.Contains(t, apiErr.Error(), "image response contains no completed images")
						require.True(t, types.IsSkipRetryError(apiErr))
						require.Zero(t, info.Billing.(*imageAsyncBillingStub).settleCalls)
						require.False(t, ctx.Writer.Written())
						require.Empty(t, recorder.Body.String())
						var user model.User
						require.NoError(t, model.DB.First(&user, 7).Error)
						require.Zero(t, user.UsedQuota)
						var count int64
						require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("type = ?", model.LogTypeConsume).Count(&count).Error)
						require.Zero(t, count)
					})
				}
			}
		}
	}
}
