package relay

import (
	"bytes"
	"context"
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
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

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

func TestImageJSONSettlementUsesClientStreamModeAndCompletedResults(t *testing.T) {
	const flux = "black-forest-labs/flux-1.1-pro"
	const prediction = `{"status":"succeeded","output":["https://example.test/image.png"]}`
	const partial = `{"output":{"results":[{"url":"https://example.test/1"},{"url":" "},{"code":"failed"}]}}`
	for _, tc := range []struct {
		name      string
		channel   int
		model     string
		stream    bool
		cancel    bool
		body      string
		wantCount int
	}{
		{"no images", constant.ChannelTypeAli, "qwen-image-3.0-pro", false, true, `{"output":{"choices":[]},"usage":{"output_image_count":0}}`, 0},
		{"failed entry", constant.ChannelTypeAli, "qwen-image", false, true, `{"output":{"results":[{"code":"DataInspectionFailed","message":"blocked"}]}}`, 0},
		{"text only", constant.ChannelTypeAli, "qwen-image", false, true, `{"output":{"choices":[{"message":{"content":[{"text":"no image"}]}}]}}`, 0},
		{"partial after cancellation", constant.ChannelTypeAli, "qwen-image", false, true, partial, 1},
		{"partial delivered", constant.ChannelTypeAli, "qwen-image", false, false, partial, 1},
		{"empty converted response", constant.ChannelTypeMiniMax, "image-01", false, true, `{"data":{"image_urls":[]},"base_resp":{"status_code":0}}`, 0},
		{"partial converted response", constant.ChannelTypeMiniMax, "image-01", false, true, `{"data":{"image_urls":["https://example.test/1",""]},"base_resp":{"status_code":0}}`, 1},
		{"sync prediction", constant.ChannelTypeReplicate, flux, false, true, prediction, 1},
		{"stream prediction", constant.ChannelTypeReplicate, flux, true, false, prediction, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.ImageRequest{
				Model: tc.model, Prompt: "test", N: common.GetPointer(uint(3)),
				Stream: &tc.stream, ResponseFormat: "url",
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
			require.Nil(t, apiErr)
			require.Equal(t, 1, billing.settleCalls)
			require.EqualValues(t, tc.wantCount, info.PriceData.OtherRatios["n"])
		})
	}
}

func TestSyncImageDisconnectDuringResultDownload(t *testing.T) {
	for _, tc := range []struct {
		channel int
		model   string
		body    string
	}{
		{constant.ChannelTypeOpenAI, "gpt-image-2", `{"data":[{"url":%q}],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}`},
		{constant.ChannelTypeReplicate, "black-forest-labs/flux-1.1-pro", `{"status":"succeeded","output":[%q]}`},
	} {
		t.Run(tc.model, func(t *testing.T) {
			testSyncImageDownloadCancellation(t, tc.channel, tc.model, tc.body)
		})
	}
}

func testSyncImageDownloadCancellation(t *testing.T, channel int, modelName, body string) {
	t.Helper()
	fetch := system_setting.GetFetchSetting()
	previous := fetch.EnableSSRFProtection
	fetch.EnableSSRFProtection = false
	t.Cleanup(func() { fetch.EnableSSRFProtection = previous })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	downloadCanceled := make(chan struct{})
	images := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	c, recorder, info := newImageResponsePolicyTestContext(t, channel, upstream.URL, req)
	c.Request = c.Request.WithContext(ctx)
	require.Nil(t, ImageHelper(c, info))
	select {
	case <-downloadCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("image download was not canceled")
	}
	require.Empty(t, recorder.Body.String())
	require.Equal(t, 1, info.Billing.(*imageAsyncBillingStub).settleCalls)
	require.EqualValues(t, 1, *info.BillingImageCount)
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
