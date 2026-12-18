package relay

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newImageResponsePolicyTestContext(t *testing.T, channelType int, upstream string, request *dto.ImageRequest) (*gin.Context, *httptest.ResponseRecorder, *relaycommon.RelayInfo) {
	t.Helper()
	setupImageTaskTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.User{}))
	require.NoError(t, model.DB.Create(&model.User{Id: 7, Username: "image-policy-test", Quota: 900000}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 11, Type: channelType, Name: "image-policy-test"}).Error)
	previousBatch, previousTimeout := common.BatchUpdateEnabled, constant.StreamingTimeout
	common.BatchUpdateEnabled, constant.StreamingTimeout = false, 30
	t.Cleanup(func() { common.BatchUpdateEnabled, constant.StreamingTimeout = previousBatch, previousTimeout })
	service.InitHttpClient()
	body, err := common.Marshal(request)
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader(body))
	ctx.Request.Header.Set("Content-Type", "application/json")
	common.SetContextKey(ctx, constant.ContextKeyChannelType, channelType)
	common.SetContextKey(ctx, constant.ContextKeyChannelId, 11)
	common.SetContextKey(ctx, constant.ContextKeyChannelKey, "local-test-key")
	common.SetContextKey(ctx, constant.ContextKeyChannelBaseUrl, upstream)
	t.Cleanup(func() { common.CleanupBodyStorage(ctx) })
	return ctx, recorder, &relaycommon.RelayInfo{
		UserId: 7, OriginModelName: request.Model, StartTime: time.Now(), IsStream: request.IsStream(nil), DisablePing: true,
		RelayMode: relayconstant.RelayModeImagesGenerations, RequestURLPath: "/v1/images/generations",
		Request: request, Billing: &imageAsyncBillingStub{},
		PriceData: types.PriceData{UsePrice: false, ModelRatio: 1, CompletionRatio: 1, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}},
	}
}

func TestGeminiImageRequestWithStreamUsesJSONUpstream(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				payload := `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + imageTaskTestPNGBase64 + `"}}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":20,"totalTokenCount":30}}`
				if strings.Contains(r.URL.Path, "streamGenerateContent") {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "data: "+payload+"\n\n")
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, payload)
				}
			}))
			defer upstream.Close()
			request := &dto.ImageRequest{Model: "gemini-3-pro-image-preview", Prompt: "cat", Stream: common.GetPointer(stream)}
			ctx, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeGemini, upstream.URL, request)
			require.Nil(t, ImageHelper(ctx, info), "valid upstream image must not be rejected")
			require.Contains(t, recorder.Body.String(), imageTaskTestPNGBase64)
		})
	}
}

// The same upstream result must keep its final pricing and storage behavior
// across JSON, a JSON fallback for a stream request, and native SSE.
var imageResponsePolicyModes = []struct {
	name        string
	stream, sse bool
}{
	{"JSON", false, false},
	{"JSON as SSE", true, false},
	{"SSE", true, true},
}

func imagePolicyTestUpstream(w http.ResponseWriter, sse bool, image, suffix string) {
	const usage = `{"input_tokens":10,"output_tokens":20,"total_tokens":30}`
	if sse {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: image_generation.partial_image\ndata: {\"type\":\"image_generation.partial_image\",\"b64_json\":\"preview\"}\n\n")
		_, _ = fmt.Fprintf(w, "event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",%s}\n\n", strings.TrimSuffix(strings.TrimPrefix(image, "{"), "}"))
		_, _ = fmt.Fprint(w, "data: {\"usage\":"+usage+"}\n\n"+suffix)
	} else {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"data":[`+image+`],"usage":`+usage+`}`)
	}
}

func TestImageRelativeResultUsesChannelURL(t *testing.T) {
	for _, mode := range imageResponsePolicyModes {
		t.Run(mode.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				imagePolicyTestUpstream(w, mode.sse, `{"url":"/output/result.png?sig=a%2Fb"}`, "data: [DONE]\n\n")
			}))
			defer upstream.Close()
			request := &dto.ImageRequest{Model: "gpt-image-1", Prompt: "cat", ResponseFormat: "url", Stream: common.GetPointer(mode.stream)}
			ctx, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, upstream.URL, request)
			ctx.Request.Host = "client.invalid"
			require.Nil(t, ImageHelper(ctx, info))
			require.Contains(t, recorder.Body.String(), upstream.URL+"/output/result.png?sig=a%2Fb")
			var user model.User
			require.NoError(t, model.DB.First(&user, 7).Error)
			require.Equal(t, 30, user.UsedQuota)
		})
	}
}

func TestImageStreamUsesResponseBillingMetadata(t *testing.T) {
	for _, mode := range imageResponsePolicyModes {
		t.Run(mode.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				imagePolicyTestUpstream(w, mode.sse, `{"size":"4096x4096","b64_json":"`+imageTaskTestPNGBase64+`"}`, "data: [DONE]\n\n")
			}))
			defer upstream.Close()
			request := &dto.ImageRequest{Model: "gpt-image-1", Prompt: "cat", Size: "1024x1024", Stream: common.GetPointer(mode.stream)}
			ctx, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, upstream.URL, request)
			info.BillingRequestInput = &billingexpr.RequestInput{Body: []byte(`{"size":"1024x1024"}`)}
			info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{
				BillingMode: "tiered_expr", ModelName: request.Model, GroupRatio: 1, QuotaPerUnit: 500000, ExprVersion: 1,
				ExprString: `pixels(response("data.0.size") != nil ? response("data.0.size") : param("size")) > 2360000 ? tier("large", 600000.0) : tier("small", 300000.0)`,
			}
			require.Nil(t, ImageHelper(ctx, info))
			var user model.User
			require.NoError(t, model.DB.First(&user, 7).Error)
			require.Equal(t, 300000, user.UsedQuota, "stream flag must not change the response-size pricing tier")
			require.Equal(t, "4096x4096", gjson.GetBytes(info.BillingRequestInput.ResponseBody, "data.0.size").String())
			require.EqualValues(t, 1, gjson.GetBytes(info.BillingRequestInput.ResponseBody, "data.#").Int(), "previews must not enter data[]")
			require.EqualValues(t, 30, gjson.GetBytes(info.BillingRequestInput.ResponseBody, "usage.total_tokens").Int())
			require.JSONEq(t, `{"size":"1024x1024"}`, string(info.BillingRequestInput.Body))
			require.Contains(t, recorder.Body.String(), `"size":"4096x4096"`)
			if mode.sse {
				require.Equal(t, "4096x4096", gjson.GetBytes(info.BillingRequestInput.ResponseBody, "size").String())
			}
		})
	}
}

func TestStorageFailurePreservesImagePrice(t *testing.T) {
	for _, mode := range []struct {
		name                        string
		stream, sse, split, partial bool
	}{
		{name: "JSON"},
		{name: "JSON as SSE", stream: true},
		{name: "SSE", stream: true, sse: true},
		{name: "buffered SSE", sse: true},
		{name: "split", split: true},
		{name: "split partial", split: true, partial: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			failImageStorage(t)
			req := &dto.ImageRequest{Model: "gpt-image-1", Prompt: "cat", Size: "1024x1024", ResponseFormat: "url", Stream: common.GetPointer(mode.stream)}
			if mode.split {
				req.N = common.GetPointer(uint(2))
			}
			ctx, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, "https://example.test", req)
			raw, err := common.Marshal(req)
			require.NoError(t, err)
			info.BillingRequestInput = &billingexpr.RequestInput{Body: raw}
			info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{
				BillingMode: "tiered_expr", ModelName: req.Model, GroupRatio: 1, QuotaPerUnit: 500000, ExprVersion: 1,
				ExprString: `response("data.0.size") == "4096x4096" ? tier("large", 600000.0 * (param("n") ?? 1)) : tier("small", 300000.0)`,
			}
			client := service.GetHttpClient()
			prior := client.Transport
			t.Cleanup(func() { client.Transport = prior })
			var calls atomic.Int32
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				const fields = `"size":"4096x4096","b64_json":"` + imageTaskTestPNGBase64 + `"`
				body, contentType := `{"data":[{`+fields+`}]}`, "application/json"
				code, call := http.StatusOK, calls.Add(1)
				if mode.split && call == 1 {
					code, body = http.StatusBadRequest, `{"error":{"param":"n","type":"invalid_value","message":"n must be 1"}}`
				} else if mode.partial && call == 2 {
					body = `{"data":[{"size":"4096x4096","url":"https://example.test/ok.png"}]}`
				}
				if mode.sse {
					body, contentType = `data: {"type":"image_generation.completed",`+fields+"}\n\ndata: [DONE]\n\n", "text/event-stream"
				}
				return &http.Response{StatusCode: code, Request: r, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			failure := ImageHelper(ctx, info)
			if mode.partial {
				require.Nil(t, failure)
				require.EqualValues(t, 1, relaycommon.ImageResponseCount(recorder.Body.Bytes()))
			} else {
				require.NotNil(t, failure)
				service.SettleInterruptedStream(ctx, info, failure)
			}
			require.NotContains(t, recorder.Body.String(), imageTaskTestPNGBase64)
			var user model.User
			require.NoError(t, model.DB.First(&user, info.UserId).Error)
			count := 1
			if mode.split {
				count = 2
			}
			require.Len(t, gjson.GetBytes(info.BillingRequestInput.ResponseBody, "data").Array(), count)
			require.Equal(t, 300000*count, user.UsedQuota)
		})
	}
}

func TestImageStreamAppliesStoragePolicy(t *testing.T) {
	for _, mode := range imageResponsePolicyModes {
		for _, format := range []string{"url", "b64_json"} {
			for _, field := range []string{"b64_json", "base64", "image_base64", "imageBase64"} {
				t.Run(mode.name+"/"+format+"/"+field, func(t *testing.T) {
					imageDir := t.TempDir()
					t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
					t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://test-cdn.example.test")
					t.Setenv("API_TEMP_IMAGE_DIR", imageDir)
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						imagePolicyTestUpstream(w, mode.sse, `{"`+field+`":"`+imageTaskTestPNGBase64+`"}`, "data: [DONE]\n\n")
					}))
					defer upstream.Close()
					request := &dto.ImageRequest{Model: "gpt-image-1", Prompt: "cat", Stream: common.GetPointer(mode.stream)}
					ctx, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, upstream.URL, request)
					info.TokenImageSettings = model.TokenImageSettings{Format: format, Store: dto.TokenImageStoreForceStoreURLAndBase64}
					require.Nil(t, ImageHelper(ctx, info))
					files, err := os.ReadDir(imageDir)
					require.NoError(t, err)
					require.Len(t, files, 1, "store the completed image, not the preview")
					if format == "url" {
						require.Contains(t, recorder.Body.String(), "https://test-cdn.example.test/api/relay-temp-images/")
						require.NotContains(t, recorder.Body.String(), imageTaskTestPNGBase64)
					} else {
						require.Contains(t, recorder.Body.String(), `"b64_json":"`+imageTaskTestPNGBase64+`"`)
						require.NotContains(t, recorder.Body.String(), "https://test-cdn.example.test")
					}
					if mode.sse {
						require.Contains(t, recorder.Body.String(), `"b64_json":"preview"`, "preview frames remain unchanged")
					}
				})
			}
		}
	}
}

func failImageStorage(t *testing.T) {
	t.Helper()
	// A file as parent also makes the failure deterministic when running as root.
	parent := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(parent, []byte("file"), 0600))
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_DIR", filepath.Join(parent, "images"))
}

func TestConfirmedImageCostSurvivesDeliveryFailure(t *testing.T) {
	const png = `{"b64_json":"` + imageTaskTestPNGBase64 + `"}`
	const single = `{"data":[` + png + `],"usage":{"input_tokens":10,"output_tokens":20}}`
	const task = `{"state":"succeeded","data":{"images":[` + png + `]},"usage":{"input_tokens":10,"output_tokens":20}}`
	const prediction = `{"predictions":[{"bytesBase64Encoded":"` + imageTaskTestPNGBase64 + `"}]}`
	const banana = `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + imageTaskTestPNGBase64 + `"}}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":20,"totalTokenCount":30}}`
	unit := common.QuotaRound(0.01 * common.QuotaPerUnit)
	for _, tc := range []struct {
		name, body            string
		fixed, split, partial bool
		stream                bool
		want                  int
	}{
		{name: "fixed", body: `{"data":[` + png + `]}`, fixed: true, want: unit},
		{name: "fixed JSON to SSE", body: `{"data":[` + png + `]}`, fixed: true, stream: true, want: unit},
		{name: "banana", body: banana, want: 30},
		{name: "prediction", body: prediction, fixed: true, want: unit},
		{name: "task", body: task, want: 30},
		{name: "stream task", body: task, stream: true, want: 30},
		{name: "split task", body: task, split: true, want: 60},
		{name: "split", body: single, split: true, want: 60},
		{name: "split partial", body: single, split: true, partial: true, want: 60},
		{name: "fixed split partial", body: `{"data":[` + png + `]}`, fixed: true, split: true, partial: true, want: 2 * unit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failImageStorage(t)
			channel, name := constant.ChannelTypeOpenAI, "gpt-image-2"
			if tc.body == banana {
				channel, name = constant.ChannelTypeGemini, "gemini-nano-banana-3"
			} else if tc.body == prediction {
				channel, name = constant.ChannelTypeGemini, "imagen-4.0-generate-001"
			}
			req := &dto.ImageRequest{Model: name, Prompt: "test", N: common.GetPointer(uint(2)), ResponseFormat: "url", Stream: common.GetPointer(tc.stream)}
			c, recorder, info := newImageResponsePolicyTestContext(t, channel, "https://example.test", req)
			info.SetEstimatePromptTokens(5)
			info.PriceData.UsePrice, info.PriceData.ModelPrice = tc.fixed, 0.01
			if !tc.partial {
				info.TokenImageSettings = model.TokenImageSettings{Format: "url", Store: dto.TokenImageStoreForceStoreURLAndBase64}
			}
			client := service.GetHttpClient()
			prior := client.Transport
			t.Cleanup(func() { client.Transport = prior })
			var calls atomic.Int32
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				call := calls.Add(1)
				code, body := http.StatusOK, tc.body
				if tc.split && call == 1 {
					code, body = http.StatusBadRequest, `{"error":{"param":"n","type":"invalid_value","message":"n must be 1"}}`
				} else if tc.body == task && r.Method == http.MethodPost {
					body = `{"id":"image-task","usage":{"input_tokens":999}}`
				} else if tc.partial && call == 2 {
					body = strings.Replace(body, png, `{"url":"https://example.test/ok.png"}`, 1)
				}
				return &http.Response{StatusCode: code, Request: r, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			failure := ImageHelper(c, info)
			if tc.partial {
				require.Nil(t, failure)
				require.EqualValues(t, 1, relaycommon.ImageResponseCount(recorder.Body.Bytes()))
			} else {
				require.NotNil(t, failure)
				require.True(t, types.IsSkipRetryError(failure))
				require.NotContains(t, failure.Error(), os.Getenv("API_TEMP_IMAGE_DIR"))
				service.SettleInterruptedStream(c, info, failure)
				service.SettleInterruptedStream(c, info, failure)
				require.Empty(t, recorder.Body.String())
			}
			wantCalls := 1
			if tc.split {
				wantCalls = 3
			}
			if tc.body == task {
				wantCalls += (wantCalls + 1) / 2
			}
			require.EqualValues(t, wantCalls, calls.Load())
			var user model.User
			require.NoError(t, model.DB.First(&user, info.UserId).Error)
			require.Equal(t, tc.want, user.UsedQuota)
			require.Equal(t, 1, info.Billing.(*imageAsyncBillingStub).settleCalls)
		})
	}
}

func TestImageStorageFailureSettlesReportedUsageOnce(t *testing.T) {
	for _, mode := range imageResponsePolicyModes {
		t.Run(mode.name, func(t *testing.T) {
			failImageStorage(t)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				imagePolicyTestUpstream(w, mode.sse, `{"b64_json":"`+imageTaskTestPNGBase64+`"}`, "data: [DONE]\n\n")
			}))
			defer upstream.Close()
			request := &dto.ImageRequest{Model: "gpt-image-1", Prompt: "cat", Stream: common.GetPointer(mode.stream)}
			ctx, recorder, info := newImageResponsePolicyTestContext(t, constant.ChannelTypeOpenAI, upstream.URL, request)
			info.TokenImageSettings = model.TokenImageSettings{Format: "url", Store: dto.TokenImageStoreForceStoreURLAndBase64}
			failure := ImageHelper(ctx, info)
			require.NotNil(t, failure)
			require.True(t, types.IsSkipRetryError(failure))
			require.Zero(t, info.Billing.(*imageAsyncBillingStub).settleCalls)
			service.SettleInterruptedStream(ctx, info, failure)
			service.SettleInterruptedStream(ctx, info, failure)
			require.Equal(t, 1, info.Billing.(*imageAsyncBillingStub).settleCalls)
			var user model.User
			require.NoError(t, model.DB.First(&user, info.UserId).Error)
			require.Equal(t, 30, user.UsedQuota)
			require.NotContains(t, recorder.Body.String(), "event: image_generation.completed")
			if mode.sse {
				require.Contains(t, recorder.Body.String(), "event: error")
			} else {
				require.False(t, ctx.Writer.Written(), "JSON fallback must finish storage before starting SSE")
			}
		})
	}
}

func TestGoogleImageRoutesDoNotAffectChatStreaming(t *testing.T) {
	for _, apiType := range []int{constant.APITypeGemini, constant.APITypeVertexAi} {
		for _, mode := range []int{relayconstant.RelayModeImagesGenerations, relayconstant.RelayModeImagesEdits, relayconstant.RelayModeChatCompletions, relayconstant.RelayModeGemini} {
			t.Run(fmt.Sprintf("api=%d/mode=%d", apiType, mode), func(t *testing.T) {
				info := &relaycommon.RelayInfo{
					IsStream: true, RelayMode: mode, OriginModelName: "gemini-3-pro-image-preview",
					ChannelMeta: &relaycommon.ChannelMeta{
						UpstreamModelName: "gemini-3-pro-image-preview", ChannelBaseUrl: "https://upstream.example.test", ApiKey: "test-key",
						ChannelOtherSettings: dto.ChannelOtherSettings{VertexKeyType: dto.VertexKeyTypeAPIKey},
					},
				}
				adaptor := GetAdaptor(apiType)
				adaptor.Init(info)
				upstreamURL, err := adaptor.GetRequestURL(info)
				require.NoError(t, err)
				if mode == relayconstant.RelayModeImagesGenerations || mode == relayconstant.RelayModeImagesEdits {
					require.Contains(t, upstreamURL, ":generateContent")
					require.NotContains(t, upstreamURL, "streamGenerateContent")
				} else {
					require.Contains(t, upstreamURL, ":streamGenerateContent?alt=sse")
				}
			})
		}
	}
}
