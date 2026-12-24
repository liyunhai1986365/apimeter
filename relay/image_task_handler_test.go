package relay

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

const imageTaskTestPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

type imageAsyncBillingStub struct {
	settleCalls int
	refundCalls int
	quota       int
}

func (s *imageAsyncBillingStub) Settle(int) error {
	s.settleCalls++
	return nil
}

func (s *imageAsyncBillingStub) Refund(*gin.Context) { s.refundCalls++ }

func (s *imageAsyncBillingStub) RefundImageTask(c *gin.Context, _ int) { s.Refund(c) }
func (s *imageAsyncBillingStub) RefundNow(c *gin.Context) error        { s.Refund(c); return nil }

func (s *imageAsyncBillingStub) NeedsRefund() bool { return s.refundCalls == 0 }

func (s *imageAsyncBillingStub) GetPreConsumedQuota() int { return s.quota }

func (s *imageAsyncBillingStub) Reserve(int) error { return nil }

func (s *imageAsyncBillingStub) ReserveWithCommit(_ int, commit func(*gorm.DB, int) error) error {
	return model.DB.Transaction(func(tx *gorm.DB) error { return commit(tx, s.quota) })
}

func waitForRelayTaskTestWorkers(t *testing.T) {
	t.Helper()
	// Refunds may enqueue further cache updates after the DB balance already
	// matches the assertion. Wait for those workers before restoring globals.
	require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, time.Millisecond, "relay task background workers did not finish")
}

func setupImageTaskTestDB(t *testing.T) {
	t.Helper()
	waitForRelayTaskTestWorkers(t)

	originalDB := model.DB
	originalLogDB := model.LOG_DB
	originalRedisEnabled := common.RedisEnabled
	originalLogConsumeEnabled := common.LogConsumeEnabled
	db := testdb.AssetOpener(t, "file:"+t.Name()+"?mode=memory&cache=shared")()
	require.NoError(t, db.AutoMigrate(&model.Task{}, &model.SystemTask{}, &model.Channel{}, &model.BillingUsageItem{}))
	model.DB = db
	model.LOG_DB = db
	common.RedisEnabled = false
	common.LogConsumeEnabled = false

	t.Cleanup(func() {
		waitForRelayTaskTestWorkers(t)
		model.DB = originalDB
		model.LOG_DB = originalLogDB
		common.RedisEnabled = originalRedisEnabled
		common.LogConsumeEnabled = originalLogConsumeEnabled
	})
	if addr := os.Getenv("TASK_TEST_REDIS_ADDR"); addr != "" {
		useImageTaskTestRedis(t, addr)
	}
}

func useImageTaskTestRedis(t *testing.T, addr string) {
	t.Helper()
	// This database is reserved for relay's isolated integration-test Redis.
	client := redis.NewClient(&redis.Options{Addr: addr, DB: 14})
	t.Cleanup(func() { _ = client.Close() })
	size, err := client.DBSize(t.Context()).Result()
	require.NoError(t, err)
	require.Zero(t, size, "the integration-test Redis database must be empty")
	previous, enabled := common.RDB, common.RedisEnabled
	common.RDB, common.RedisEnabled = client, true
	t.Cleanup(func() {
		waitForRelayTaskTestWorkers(t)
		common.RDB, common.RedisEnabled = previous, enabled
		assertErr := client.FlushDB(context.Background()).Err()
		require.NoError(t, assertErr)
	})
}

func gjsonGetString(t *testing.T, body []byte, path string) string {
	t.Helper()
	return gjson.GetBytes(body, path).String()
}

func TestLocalImageWorkerSettlesNormalizedUsage(t *testing.T) {
	const native = `,"usage":{"input_tokens":10,"output_tokens":20,"input_tokens_details":{"text_tokens":3,"image_tokens":7},"output_tokens_details":{"image_tokens":20}}`
	const alias = `,"usage":{"prompt_tokens":10,"completion_tokens":20,"prompt_tokens_details":{"text_tokens":3,"image_tokens":7},"completion_tokens_details":{"image_tokens":20}}`
	const details = `,"usage":{"input_tokens_details":{"text_tokens":3,"image_tokens":7,"cached_tokens":2},"output_tokens_details":{"image_tokens":20}}`
	const total = `,"usage":{"total_tokens":30}`
	const conflict = `,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":30}`
	for _, tc := range []struct {
		name, report, invalidImage string
		split, sse, estimated      bool
		earlyUsage                 bool
		storageFailure             bool
		want                       int
	}{
		{name: "storage failure", report: native, storageFailure: true, want: 30},
		{name: "storage failure explicit zeros", report: conflict, storageFailure: true},
		{name: "split storage failure", report: native, split: true, storageFailure: true, want: 60},
		{name: "mixed split", report: alias, split: true, want: 60},
		{name: "estimated split", split: true, estimated: true, want: 800},
		{name: "native split", report: native, split: true, want: 60},
		{name: "details split", report: details, split: true, want: 60},
		{name: "SSE split", report: details, split: true, sse: true, want: 60},
		{name: "SSE early input split", split: true, sse: true, earlyUsage: true, want: 60},
		{name: "SSE early input", sse: true, earlyUsage: true, want: 30},
		{name: "stale input details", report: `,"usage":{"input_tokens":0,"output_tokens":20,"input_tokens_details":{"text_tokens":10,"cached_tokens":7}}`, want: 20},
		{name: "SSE", report: details, sse: true, want: 30},
		{name: "SSE invalid", report: native, sse: true, invalidImage: "%%%bad%%%"},
		{name: "reported", report: native, want: 30},
		{name: "details only", report: details, want: 30},
		{name: "total only", report: total, estimated: true, want: 30},
		{name: "explicit zeros", report: conflict},
		{name: "SSE explicit zeros", report: conflict, sse: true},
		{name: "split explicit zeros", report: conflict, split: true, want: 30},
		{name: "missing", estimated: true, want: 770},
		{name: "null", report: `,"usage":null`, estimated: true, want: 770},
		{name: "empty", report: `,"usage":{}`, estimated: true, want: 770},
		{name: "zero", report: `,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}`, estimated: true, want: 770},
		{name: "invalid data URI", report: native, invalidImage: "data:image/png;base64,%%%bad%%%"},
		{name: "truncated PNG", report: native, invalidImage: "data:image/png;base64," + imageTaskTestPNGBase64[:44]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := setupImageReservationSession(t, false, false)
			if tc.storageFailure {
				failImageStorage(t)
				info.TokenImageSettings = model.TokenImageSettings{Format: "url", Store: dto.TokenImageStoreForceStoreURLAndBase64}
			}
			common.LogConsumeEnabled = true
			info.PriceData.UsePrice = false
			info.PriceData.ModelPrice = -1
			info.PriceData.OtherRatios = nil
			info.PriceData.ModelRatio, info.PriceData.ImageRatio, info.PriceData.CompletionRatio = 1, 1, 1
			info.PriceData.CacheRatio = 1
			info.OriginModelName = "gpt-image-2"
			info.RelayMode = relayconstant.RelayModeImagesGenerations
			info.ChannelType = constant.ChannelTypeOpenAI
			info.RequestURLPath = "/v1/images/generations?async=true"
			info.IsAsyncImageRequest = true
			info.SetEstimatePromptTokens(5)
			info.Request = &dto.ImageRequest{
				Model: info.OriginModelName, Prompt: "test", N: common.GetPointer(uint(2)),
				ResponseFormat: "b64_json", Size: "1024x1024", Quality: "low",
			}
			raw, err := common.Marshal(info.Request)
			require.NoError(t, err)
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyChannelType, info.ChannelType)
			common.SetContextKey(c, constant.ContextKeyChannelId, info.ChannelId)
			common.SetContextKey(c, constant.ContextKeyChannelKey, "key")
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://example.test")
			task, apiErr := insertLocalImageAsyncTask(info, raw)
			require.Nil(t, apiErr)
			worker := cloneImageAsyncGinContext(c, raw)
			service.InitHttpClient()
			client := service.GetHttpClient()
			prior := client.Transport
			t.Cleanup(func() { client.Transport = prior })
			var calls atomic.Int32
			client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
				call := calls.Add(1)
				report := tc.report
				if call == 3 {
					report = native
				}
				code := http.StatusOK
				image := imageTaskTestPNGBase64
				if tc.invalidImage != "" {
					image = tc.invalidImage
				}
				body := `{"data":[{"b64_json":"` + image + `"}]` + report + `}`
				contentType := "application/json"
				if tc.split && call == 1 {
					code = http.StatusBadRequest
					body = `{"error":{"param":"n","type":"invalid_value","message":"n must be 1"}}`
				} else if tc.sse {
					contentType = "Text/Event-Stream; charset=utf-8"
					body = `data: {"id":"event-1","type":"image_generation.completed","b64_json":"` + image + `"}` + "\n\n" +
						`data: {"type":"usage"` + report + "}\n\ndata: [DONE]\n\n"
					if tc.earlyUsage {
						body = `data: {"type":"usage","usage":{"input_tokens":10,"input_tokens_details":{"text_tokens":3,"image_tokens":7}}}` + "\n\n" +
							`data: {"type":"image_generation.completed","b64_json":"` + image + `","usage":{"output_tokens":20,"output_tokens_details":{"image_tokens":20}}}` + "\n\ndata: [DONE]\n\n"
					}
				}
				return &http.Response{StatusCode: code, Request: r, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			runLocalImageAsyncTask(worker, info, task)
			var saved model.Task
			require.NoError(t, model.DB.First(&saved, task.ID).Error)
			if tc.storageFailure {
				require.Equal(t, model.TaskStatus(model.TaskStatusFailure), saved.Status)
				require.NotContains(t, string(saved.Data), imageTaskTestPNGBase64)
				require.Equal(t, tc.want, saved.Quota)
				require.Nil(t, saved.PrivateData.PendingImageSettlement)
				won, err := service.RetryImageSettlement(t.Context(), &saved)
				require.NoError(t, err)
				require.False(t, won)
				var logs []model.Log
				require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
				require.Len(t, logs, 1)
				require.Equal(t, tc.want, logs[0].Quota)
				require.Equal(t, tc.want, logs[0].PromptTokens+logs[0].CompletionTokens)
			} else if tc.invalidImage != "" {
				require.Equal(t, model.TaskStatus(model.TaskStatusFailure), saved.Status)
				require.NotContains(t, string(saved.Data), tc.invalidImage)
				waitForRelayTaskTestWorkers(t)
			} else {
				require.Equal(t, model.TaskStatus(model.TaskStatusSuccess), saved.Status, saved.FailReason)
				require.Equal(t, tc.want, saved.Quota)
				total := tc.want
				if tc.report == conflict {
					total += 30 // Preserve the reported total for auditing.
				}
				require.EqualValues(t, total, gjson.GetBytes(saved.Data, "usage.total_tokens").Int())
				require.Equal(t, tc.estimated, gjson.GetBytes(saved.Data, "usage.usage_source").String() == "estimated")
				var log model.Log
				require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).First(&log).Error)
				require.Equal(t, tc.estimated, gjson.Get(log.Other, "usage_source").String() == "estimated")
				require.Equal(t, tc.estimated, gjson.Get(log.Other, "admin_info.local_count_tokens").Bool())
				require.LessOrEqual(t, gjson.GetBytes(saved.Data, "usage.input_tokens_details.cached_tokens").Int(), int64(log.PromptTokens))
				require.LessOrEqual(t, gjson.GetBytes(saved.Data, "usage.input_tokens_details.text_tokens").Int(), int64(log.PromptTokens))
			}
			if tc.split && !tc.estimated && !tc.storageFailure && tc.report != conflict {
				require.EqualValues(t, 3, calls.Load())
				require.EqualValues(t, 6, gjson.GetBytes(saved.Data, "usage.input_tokens_details.text_tokens").Int())
				require.EqualValues(t, 14, gjson.GetBytes(saved.Data, "usage.input_tokens_details.image_tokens").Int())
				require.EqualValues(t, 40, gjson.GetBytes(saved.Data, "usage.output_tokens_details.image_tokens").Int())
			}
			var user model.User
			var token model.Token
			require.NoError(t, model.DB.First(&user, info.UserId).Error)
			require.NoError(t, model.DB.First(&token, info.TokenId).Error)
			require.Equal(t, 100000-tc.want, user.Quota)
			require.Equal(t, 100000-tc.want, token.RemainQuota)
			require.Equal(t, tc.want, user.UsedQuota)
		})
	}
}

func TestRecordImageAsyncSubmitResponseStoresTaskAndKeepsPublicID(t *testing.T) {
	setupImageTaskTestDB(t)

	info := &relaycommon.RelayInfo{
		UserId:              7,
		UsingGroup:          "default",
		OriginModelName:     "gpt-image-2",
		IsAsyncImageRequest: true,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeOpenAI,
			ChannelId:   11,
		},
		PriceData: types.PriceData{
			QuotaToPreConsume: 123,
		},
	}

	apiErr := recordImageAsyncSubmitResponse(info, []byte(`{"id":"7154f43c-7765-4e77-d51e-0db4eee107b0"}`))
	require.Nil(t, apiErr)

	task, exists, err := model.GetByTaskId(7, "7154f43c-7765-4e77-d51e-0db4eee107b0")
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, "7154f43c-7765-4e77-d51e-0db4eee107b0", task.TaskID)
	require.Equal(t, "7154f43c-7765-4e77-d51e-0db4eee107b0", task.GetUpstreamTaskID())
	require.Equal(t, constant.TaskActionGenerate, task.Action)
	require.Equal(t, model.TaskStatus(model.TaskStatusSubmitted), task.Status)
	require.True(t, task.PrivateData.AsyncImage)
	require.JSONEq(t, `{"id":"7154f43c-7765-4e77-d51e-0db4eee107b0"}`, string(task.Data))
}

func TestRecordImageAsyncSubmitResponseSkipsTaskWhenClientDidNotRequestAsync(t *testing.T) {
	setupImageTaskTestDB(t)

	info := &relaycommon.RelayInfo{
		UserId:          7,
		UsingGroup:      "default",
		OriginModelName: "gpt-image-2",
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeOpenAI,
			ChannelId:   11,
		},
		PriceData: types.PriceData{
			QuotaToPreConsume: 123,
		},
	}

	apiErr := recordImageAsyncSubmitResponse(info, []byte(`{"id":"7154f43c-7765-4e77-d51e-0db4eee107b0"}`))
	require.Nil(t, apiErr)

	_, exists, err := model.GetByTaskId(7, "7154f43c-7765-4e77-d51e-0db4eee107b0")
	require.NoError(t, err)
	require.False(t, exists)
}

func TestImageSubmitUncertainErrorSkipsRetry(t *testing.T) {
	apiErr := newImageSubmitUncertainError(fmt.Errorf("unexpected EOF"), types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	require.NotNil(t, apiErr)
	require.True(t, types.IsSkipRetryError(apiErr))
	require.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
}

func TestWaitImageAsyncSubmitResponseConvertsSucceededTaskToOpenAIImageResponse(t *testing.T) {
	setupImageTaskTestDB(t)
	gin.SetMode(gin.TestMode)

	var polls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		polls.Add(1)
		require.Equal(t, "/v1/tasks/7154f43c-7765-4e77-d51e-0db4eee107b0", r.URL.Path)
		require.Equal(t, "Bearer sk-upstream", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"7154f43c-7765-4e77-d51e-0db4eee107b0","state":"succeeded","progress":0,"create_time":1779125744,"update_time":1779125807,"action":"generate","data":{"images":[{"url":"https://cdn3.dmiapi.com/20260519/6a0b4e2e6925c.png?e=1779557807&token=abc","file_name":"output.png"}]}}`))
	}))
	defer upstream.Close()

	info := &relaycommon.RelayInfo{
		StartTime:       time.Unix(1779125700, 0),
		OriginModelName: "gpt-image-2",
		Request:         &dto.ImageRequest{ResponseFormat: "url"},
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:    constant.ChannelTypeOpenAI,
			ChannelId:      11,
			ChannelBaseUrl: upstream.URL,
			ApiKey:         "sk-upstream",
		},
	}

	router := gin.New()
	info.ChannelSetting.UserOwned = true
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	_, denied := waitImageAsyncSubmitResponse(c, info, []byte(`{"id":"7154f43c-7765-4e77-d51e-0db4eee107b0"}`))
	require.NotNil(t, denied)
	require.True(t, types.IsSkipRetryError(denied))
	require.Zero(t, polls.Load())
	info.ChannelSetting.UserOwned = false
	router.POST("/v1/images/generations", func(c *gin.Context) {
		body, apiErr := waitImageAsyncSubmitResponse(c, info, []byte(`{"id":"7154f43c-7765-4e77-d51e-0db4eee107b0"}`))
		require.Nil(t, apiErr)
		c.Data(http.StatusOK, "application/json", body)
	})

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	router.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.EqualValues(t, 1, polls.Load())
	require.JSONEq(t, `{
		"created": 1779125744,
		"data": [{"url":"https://cdn3.dmiapi.com/20260519/6a0b4e2e6925c.png?e=1779557807&token=abc","b64_json":"","revised_prompt":""}]
	}`, recorder.Body.String())
}

func normalizedTaskResultForTest(c *gin.Context, info *relaycommon.RelayInfo, body []byte) ([]byte, error) {
	raw, err := imageTaskCompletionJSON(info, body)
	if err != nil {
		return nil, err
	}
	result, _, err := normalizeOpenAIImageResponseByFormat(c, info, raw)
	return result, err
}

func TestConvertImageAsyncResultPreservesReportedUsage(t *testing.T) {
	body := []byte(`{"state":"succeeded","data":{"images":[{"b64_json":"` + imageTaskTestPNGBase64 + `"}]},"usage":{"prompt_tokens":10,"completion_tokens":20,"prompt_tokens_details":{"image_tokens":7},"provider_detail":9007199254740993}}`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeImagesGenerations}
	converted, err := normalizedTaskResultForTest(c, info, body)
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(converted, "usage.input_tokens").Exists())
	require.Equal(t, "9007199254740993", gjson.GetBytes(converted, "usage.provider_detail").Raw)
	result, err := localImageTaskResponseFromOpenAIImageBody("converted", "", time.Now(), converted, false)
	require.NoError(t, err)
	saved, err := common.Marshal(result)
	require.NoError(t, err)
	require.EqualValues(t, 30, gjson.GetBytes(saved, "usage.total_tokens").Int())
	require.EqualValues(t, 7, gjson.GetBytes(saved, "usage.input_tokens_details.image_tokens").Int())
}

func TestConvertImageAsyncResultReturnsBase64ByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, err := normalizedTaskResultForTest(c, &relaycommon.RelayInfo{}, []byte(`{
		"id":"task-1",
		"state":"succeeded",
		"data":{"images":[{"b64_json":"data:image/png;base64,ZmFrZS1pbWFnZQ=="}]}
	}`))
	require.NoError(t, err)
	require.Equal(t, "ZmFrZS1pbWFnZQ==", gjsonGetString(t, body, "data.0.b64_json"))
	require.Empty(t, gjsonGetString(t, body, "data.0.url"))
}

func TestConvertImageAsyncResultReturnsBase64WhenRequested(t *testing.T) {
	gin.SetMode(gin.TestMode)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, err := normalizedTaskResultForTest(c, &relaycommon.RelayInfo{
		Request: &dto.ImageRequest{ResponseFormat: "b64_json"},
	}, []byte(`{
		"id":"task-1",
		"state":"succeeded",
		"data":{"images":[{"b64_json":"data:image/png;base64,ZmFrZS1pbWFnZQ=="}]}
	}`))
	require.NoError(t, err)
	require.Equal(t, "ZmFrZS1pbWFnZQ==", gjsonGetString(t, body, "data.0.b64_json"))
	require.Empty(t, gjsonGetString(t, body, "data.0.url"))
}

func TestNormalizeOpenAIImageResponseReturnsBase64ByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{}, []byte(`{
		"created": 1779125744,
		"data": [{"b64_json":"data:image/png;base64,ZmFrZS1pbWFnZQ=="}],
		"usage": {"total_tokens": 3}
	}`))

	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "ZmFrZS1pbWFnZQ==", gjsonGetString(t, body, "data.0.b64_json"))
	require.Empty(t, gjsonGetString(t, body, "data.0.url"))
	require.Equal(t, int64(3), gjson.GetBytes(body, "usage.total_tokens").Int())
}

func TestNormalizeOpenAIImageResponseStoresBase64AsURLWhenURLRequested(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://cdn.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		Request: &dto.ImageRequest{ResponseFormat: "url"},
	}, []byte(`{
		"created": 1779125744,
		"data": [{"b64_json":"data:image/png;base64,ZmFrZS1pbWFnZQ=="}],
		"usage": {"total_tokens": 3}
	}`))

	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, gjsonGetString(t, body, "data.0.url"), "https://cdn.example.com/api/relay-temp-images/")
	require.Empty(t, gjsonGetString(t, body, "data.0.b64_json"))
	require.Equal(t, int64(3), gjson.GetBytes(body, "usage.total_tokens").Int())
}

func TestNormalizeOpenAIImageResponseStoresDataURLFieldAsURLWhenURLRequested(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://cdn.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		Request: &dto.ImageRequest{ResponseFormat: "url"},
	}, []byte(`{
		"created": 1779125744,
		"data": [{"url":"data:image/png;base64,ZmFrZS1pbWFnZQ=="}],
		"usage": {"total_tokens": 3}
	}`))

	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, gjsonGetString(t, body, "data.0.url"), "https://cdn.example.com/api/relay-temp-images/")
	require.Empty(t, gjsonGetString(t, body, "data.0.b64_json"))
	require.Equal(t, int64(3), gjson.GetBytes(body, "usage.total_tokens").Int())
}

func TestNormalizeOpenAIImageResponseForcesBase64FromEndpointURLWhenTokenRequestsBase64(t *testing.T) {
	gin.SetMode(gin.TestMode)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		TokenImageSettings: model.TokenImageSettings{
			Format: "b64_json",
		},
	}, []byte(fmt.Sprintf(`{
		"created": 1779125744,
		"data": [{"url":%q,"b64_json":""}],
		"usage": {"total_tokens": 3}
	}`, "data:image/png;base64,ZmFrZSBpbWFnZQ==")))

	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "ZmFrZSBpbWFnZQ==", gjsonGetString(t, body, "data.0.b64_json"))
	require.Empty(t, gjsonGetString(t, body, "data.0.url"))
}

func TestNormalizeOpenAIImageResponseTokenURLOverridesChannelBase64(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://cdn.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		TokenImageSettings: model.TokenImageSettings{
			Format: "url",
			Store:  "default",
		},
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelSetting: dto.ChannelSettings{
				OpenAIImageResponseFormat: "b64_json",
			},
		},
	}, []byte(`{
		"created": 1779125744,
		"data": [{"b64_json":"data:image/png;base64,ZmFrZS1pbWFnZQ=="}],
		"usage": {"total_tokens": 3}
	}`))

	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, gjsonGetString(t, body, "data.0.url"), "https://cdn.example.com/api/relay-temp-images/")
	require.True(t, gjson.GetBytes(body, "data.0.b64_json").Exists())
	require.Empty(t, gjsonGetString(t, body, "data.0.b64_json"))
}

func TestNormalizeOpenAIImageResponseTokenURLAfterGenerationImageInputConvertsToEdit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://cdn.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	imageReq := &dto.ImageRequest{
		Model:  "gpt-image-2",
		Prompt: "修改这个 logo，设计一套 vi",
		Size:   "1024x1024",
		Image:  []byte(`["data:image/png;base64,ZmFrZS1sb2dv"]`),
	}
	info := &relaycommon.RelayInfo{
		RelayMode:          relayconstant.RelayModeImagesGenerations,
		RequestURLPath:     "/v1/images/generations",
		Request:            imageReq,
		TokenImageSettings: model.TokenImageSettings{Format: "url", Store: "default"},
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeOpenAI,
			ApiType:     constant.APITypeOpenAI,
		},
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	c.Request.Header.Set("Content-Type", "application/json")

	adaptor := GetAdaptor(constant.APITypeOpenAI)
	require.NotNil(t, adaptor)
	adaptor.Init(info)
	converted, err := adaptor.ConvertImageRequest(c, info, *imageReq)
	require.NoError(t, err)
	require.NotNil(t, converted)
	require.Equal(t, relayconstant.RelayModeImagesEdits, info.RelayMode)
	require.Equal(t, "/v1/images/edits", info.RequestURLPath)

	body, changed, err := normalizeOpenAIImageResponseByFormat(c, info, []byte(`{
		"created": 1779125744,
		"data": [{"b64_json":"data:image/png;base64,`+imageTaskTestPNGBase64+`"}],
		"usage": {"total_tokens": 3}
	}`))
	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, gjsonGetString(t, body, "data.0.url"), "https://cdn.example.com/api/relay-temp-images/")
	require.True(t, gjson.GetBytes(body, "data.0.b64_json").Exists())
	require.Empty(t, gjsonGetString(t, body, "data.0.b64_json"))
}

func TestNormalizeOpenAIImageResponseTokenURLAfterEditConversionHandlesBase64Alias(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://cdn.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	imageReq := &dto.ImageRequest{
		Model:  "gpt-image-2",
		Prompt: "修改这个 logo，设计一套 vi",
		Size:   "1024x1024",
		Image:  []byte(`["data:image/png;base64,ZmFrZS1sb2dv"]`),
	}
	info := &relaycommon.RelayInfo{
		RelayMode:          relayconstant.RelayModeImagesGenerations,
		RequestURLPath:     "/v1/images/generations",
		Request:            imageReq,
		TokenImageSettings: model.TokenImageSettings{Format: "url", Store: "default"},
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeOpenAI,
			ApiType:     constant.APITypeOpenAI,
		},
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	c.Request.Header.Set("Content-Type", "application/json")

	adaptor := GetAdaptor(constant.APITypeOpenAI)
	require.NotNil(t, adaptor)
	adaptor.Init(info)
	converted, err := adaptor.ConvertImageRequest(c, info, *imageReq)
	require.NoError(t, err)
	require.NotNil(t, converted)
	require.Equal(t, relayconstant.RelayModeImagesEdits, info.RelayMode)

	body, changed, err := normalizeOpenAIImageResponseByFormat(c, info, []byte(`{
		"created": 1779125744,
		"data": [{"image_base64":"data:image/png;base64,`+imageTaskTestPNGBase64+`"}],
		"usage": {"total_tokens": 3}
	}`))
	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, gjsonGetString(t, body, "data.0.url"), "https://cdn.example.com/api/relay-temp-images/")
	require.True(t, gjson.GetBytes(body, "data.0.b64_json").Exists())
	require.Empty(t, gjsonGetString(t, body, "data.0.b64_json"))
	require.Empty(t, gjsonGetString(t, body, "data.0.image_base64"))
}

func TestNormalizeOpenAIImageEditResponseTokenURLStoresBase64AsURL(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://cdn.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		RelayMode:          relayconstant.RelayModeImagesEdits,
		RequestURLPath:     "/v1/images/edits",
		TokenImageSettings: model.TokenImageSettings{Format: "url", Store: "default"},
		Request: &dto.ImageRequest{
			Model:          "gpt-image-2",
			Prompt:         "修改这个 logo，设计一套 vi",
			ResponseFormat: "b64_json",
		},
	}, []byte(`{
		"created": 1779125744,
		"data": [{"b64_json":"data:image/png;base64,`+imageTaskTestPNGBase64+`"}],
		"usage": {"total_tokens": 3}
	}`))

	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, gjsonGetString(t, body, "data.0.url"), "https://cdn.example.com/api/relay-temp-images/")
	require.True(t, gjson.GetBytes(body, "data.0.b64_json").Exists())
	require.Empty(t, gjsonGetString(t, body, "data.0.b64_json"))
	require.Equal(t, int64(3), gjson.GetBytes(body, "usage.total_tokens").Int())
}

func TestNormalizeOpenAIImageResponseTokenURLConvertsBase64Alias(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://cdn.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		TokenImageSettings: model.TokenImageSettings{
			Format: "url",
			Store:  "default",
		},
	}, []byte(`{
		"created": 1779125744,
		"data": [{"base64":"data:image/png;base64,ZmFrZS1pbWFnZQ=="}],
		"usage": {"total_tokens": 3}
	}`))

	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, gjsonGetString(t, body, "data.0.url"), "https://cdn.example.com/api/relay-temp-images/")
	require.Empty(t, gjsonGetString(t, body, "data.0.base64"))
	require.True(t, gjson.GetBytes(body, "data.0.b64_json").Exists())
	require.Empty(t, gjsonGetString(t, body, "data.0.b64_json"))
}

func TestNormalizeOpenAIImageResponseTokenURLRejectsPrivateUserStorage(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var uploadedBody string
	ossServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPut, r.Method)
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		uploadedBody = string(body)
		w.WriteHeader(http.StatusOK)
	}))
	defer ossServer.Close()

	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://site.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		TokenImageSettings: model.TokenImageSettings{
			Format: "url",
			Store:  "default",
		},
		UserSetting: dto.UserSetting{
			ImageStorage: dto.UserImageStorageSetting{
				Enabled:         true,
				Type:            dto.UserImageStorageTypeAliyunOSS,
				Endpoint:        ossServer.URL,
				Bucket:          "user-bucket",
				AccessKeyID:     "access-key",
				AccessKeySecret: "access-secret",
				ObjectPrefix:    "user-prefix",
				PublicBaseURL:   "https://user-cdn.example.com",
			},
		},
	}, []byte(`{
		"created": 1779125744,
		"data": [{"b64_json":"data:image/png;base64,ZmFrZS1pbWFnZQ=="}],
		"usage": {"total_tokens": 3}
	}`))

	require.ErrorContains(t, err, "public HTTPS")
	require.False(t, changed)
	require.Empty(t, body)
	require.Empty(t, uploadedBody)
}

func TestNormalizeOpenAIImageResponseUserURLKeepsEndpointURLByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		Request: &dto.ImageRequest{ResponseFormat: "url"},
	}, []byte(fmt.Sprintf(`{
		"created": 1779125744,
		"data": [{"url":%q}],
		"usage": {"total_tokens": 3}
	}`, "https://upstream.example.com/image.png")))

	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "https://upstream.example.com/image.png", gjsonGetString(t, body, "data.0.url"))
	require.True(t, gjson.GetBytes(body, "data.0.b64_json").Exists())
	require.Empty(t, gjsonGetString(t, body, "data.0.b64_json"))
}

func TestNormalizeOpenAIImageResponseChannelURLKeepsEndpointURLWhenUserStorageDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelSetting: dto.ChannelSettings{
				OpenAIImageResponseFormat: "url",
			},
		},
		UserSetting: dto.UserSetting{
			ImageStorage: dto.UserImageStorageSetting{
				Enabled: false,
				Type:    dto.UserImageStorageTypeAliyunOSS,
			},
		},
	}, []byte(fmt.Sprintf(`{
		"created": 1779125744,
		"data": [{"url":%q}],
		"usage": {"total_tokens": 3}
	}`, "https://upstream.example.com/image.png")))

	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "https://upstream.example.com/image.png", gjsonGetString(t, body, "data.0.url"))
	require.True(t, gjson.GetBytes(body, "data.0.b64_json").Exists())
	require.Empty(t, gjsonGetString(t, body, "data.0.b64_json"))
}

func TestNormalizeOpenAIImageResponseForceStoreRejectsPrivateUserStorage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	disableSSRFProtectionForImageTaskTest(t)

	sourceImageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte{
			0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
			0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
			0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
			0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
			0xde, 0x00, 0x00, 0x00, 0x0c, 0x49, 0x44, 0x41,
			0x54, 0x08, 0xd7, 0x63, 0xf8, 0xff, 0xff, 0x3f,
			0x00, 0x05, 0xfe, 0x02, 0xfe, 0xdc, 0xcc, 0x59,
			0xe7, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
			0x44, 0xae, 0x42, 0x60, 0x82,
		})
	}))
	defer sourceImageServer.Close()

	var uploadedBody string
	ossServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPut, r.Method)
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		uploadedBody = string(body)
		w.WriteHeader(http.StatusOK)
	}))
	defer ossServer.Close()

	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://site.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		TokenImageSettings: model.TokenImageSettings{
			Format: "url",
			Store:  "force_store_url_and_base64",
		},
		UserSetting: dto.UserSetting{
			ImageStorage: dto.UserImageStorageSetting{
				Enabled:         true,
				Type:            dto.UserImageStorageTypeAliyunOSS,
				Endpoint:        ossServer.URL,
				Bucket:          "user-bucket",
				AccessKeyID:     "access-key",
				AccessKeySecret: "access-secret",
				ObjectPrefix:    "user-prefix",
				PublicBaseURL:   "https://user-cdn.example.com",
			},
		},
	}, []byte(fmt.Sprintf(`{
		"created": 1779125744,
		"data": [{"url":%q}],
		"usage": {"total_tokens": 3}
	}`, siteImageFixtureURL(t, sourceImageServer.URL))))

	require.ErrorContains(t, err, "public HTTPS")
	require.False(t, changed)
	require.Empty(t, body)
	require.Empty(t, uploadedBody)
}

func disableSSRFProtectionForImageTaskTest(t *testing.T) {
	t.Helper()
	service.InitHttpClient()
	originalMaxFileDownloadMB := constant.MaxFileDownloadMB
	constant.MaxFileDownloadMB = 64
	fetchSetting := system_setting.GetFetchSetting()
	originalSSRF := fetchSetting.EnableSSRFProtection
	fetchSetting.EnableSSRFProtection = false
	t.Cleanup(func() {
		constant.MaxFileDownloadMB = originalMaxFileDownloadMB
		fetchSetting.EnableSSRFProtection = originalSSRF
	})
}

func TestCapturedOpenAIImageResponseTokenURLWritesURLToClient(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://cdn.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	capture := newImageResponseCapture(c.Writer)
	capture.Header().Set("Content-Type", "application/json")
	capture.WriteHeader(http.StatusOK)
	_, err := capture.Write([]byte(`{
		"created": 1779125744,
		"data": [{"b64_json":"data:image/png;base64,ZmFrZS1pbWFnZQ=="}]
	}`))
	require.NoError(t, err)

	body, normalized, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		TokenImageSettings: model.TokenImageSettings{
			Format: "url",
			Store:  "default",
		},
	}, capture.BodyBytes())
	require.NoError(t, err)
	require.True(t, normalized)
	capture.ReplaceBody(capture.Status(), body)
	require.NoError(t, capture.WriteCaptured())

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, gjson.Get(recorder.Body.String(), "data.0.url").String(), "https://cdn.example.com/api/relay-temp-images/")
	require.Empty(t, gjson.Get(recorder.Body.String(), "data.0.b64_json").String())
}

func TestNormalizeOpenAIImageResponseTokenBase64OverridesChannelURL(t *testing.T) {
	gin.SetMode(gin.TestMode)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		TokenImageSettings: model.TokenImageSettings{
			Format: "b64_json",
			Store:  "default",
		},
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelSetting: dto.ChannelSettings{
				OpenAIImageResponseFormat: "url",
			},
		},
	}, []byte(`{
		"created": 1779125744,
		"data": [{"url":"data:image/png;base64,ZmFrZSBpbWFnZQ=="}],
		"usage": {"total_tokens": 3}
	}`))

	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "ZmFrZSBpbWFnZQ==", gjsonGetString(t, body, "data.0.b64_json"))
	require.Empty(t, gjsonGetString(t, body, "data.0.url"))
}

func TestNormalizeOpenAIImageResponseForceStoresURLAndBase64(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://cdn.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		TokenImageSettings: model.TokenImageSettings{
			Format: "follow_request",
			Store:  "force_store_url_and_base64",
		},
		Request: &dto.ImageRequest{ResponseFormat: "url"},
	}, []byte(fmt.Sprintf(`{
		"created": 1779125744,
		"data": [{"url":%q,"b64_json":""}],
		"usage": {"total_tokens": 3}
	}`, "data:image/png;base64,ZmFrZSBpbWFnZQ==")))

	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, gjsonGetString(t, body, "data.0.url"), "https://cdn.example.com/api/relay-temp-images/")
	require.True(t, gjson.GetBytes(body, "data.0.b64_json").Exists())
	require.Empty(t, gjsonGetString(t, body, "data.0.b64_json"))
}

func TestNormalizeOpenAIImageResponseForceStoresEndpointURLWithoutReturningBase64(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://cdn.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body, changed, err := normalizeOpenAIImageResponseByFormat(c, &relaycommon.RelayInfo{
		TokenImageSettings: model.TokenImageSettings{
			Format: "url",
			Store:  "force_store_url_and_base64",
		},
	}, []byte(fmt.Sprintf(`{
		"created": 1779125744,
		"data": [{"url":%q,"b64_json":""}],
		"usage": {"total_tokens": 3}
	}`, "data:image/png;base64,ZmFrZS1pbWFnZS1mcm9tLXVybA==")))

	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, gjsonGetString(t, body, "data.0.url"), "https://cdn.example.com/api/relay-temp-images/")
	require.NotContains(t, gjsonGetString(t, body, "data.0.url"), "base64")
	require.True(t, gjson.GetBytes(body, "data.0.b64_json").Exists())
	require.Empty(t, gjsonGetString(t, body, "data.0.b64_json"))
}

func TestImageTaskResponseWithURLImagesStoresBase64(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://cdn.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/task-1", nil)
	body, err := imageTaskResponseWithURLImages(c, []byte(`{
		"id":"task-1",
		"state":"success",
		"data":{"images":[{"b64_json":"data:image/png;base64,ZmFrZS1pbWFnZQ=="}]}
	}`))
	require.NoError(t, err)
	require.Contains(t, gjsonGetString(t, body, "data.images.0.url"), "https://cdn.example.com/api/relay-temp-images/")
	require.Empty(t, gjsonGetString(t, body, "data.images.0.b64_json"))
}

func TestShouldWrapSyncImageProviderForAsyncRequest(t *testing.T) {
	info := &relaycommon.RelayInfo{
		IsAsyncImageRequest: true,
		RelayMode:           relayconstant.RelayModeImagesGenerations,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeOpenAI,
		},
	}

	require.True(t, shouldWrapLocalImageAsync(info))
}

func TestAsyncStreamRequestSkipsLocalWrappingAfterJSONRetry(t *testing.T) {
	info := &relaycommon.RelayInfo{
		IsAsyncImageRequest: true,
		RelayMode:           relayconstant.RelayModeImagesGenerations,
		Request:             &dto.ImageRequest{Stream: common.GetPointer(true)},
		// A previous channel can return JSON and reset the observed mode.
		IsStream: false,
	}
	require.False(t, shouldWrapLocalImageAsync(info))
}

func TestShouldKeepNativeAsyncImageProfile(t *testing.T) {
	info := &relaycommon.RelayInfo{
		IsAsyncImageRequest: true,
		RelayMode:           relayconstant.RelayModeImagesGenerations,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeConfigurable,
			ChannelSetting: dto.ChannelSettings{
				Protocol: &dto.ChannelProtocolSettings{ProfileID: "apixo-gpt-image-2"},
			},
		},
	}

	require.False(t, shouldWrapLocalImageAsync(info))
}

func TestShouldKeepKnownOpenAICompatibleNativeAsyncUpstream(t *testing.T) {
	info := &relaycommon.RelayInfo{
		IsAsyncImageRequest: true,
		RelayMode:           relayconstant.RelayModeImagesGenerations,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:    constant.ChannelTypeOpenAI,
			ChannelBaseUrl: "https://duomiapi.com",
		},
	}

	require.False(t, shouldWrapLocalImageAsync(info))
}

func TestShouldWrapSyncProviderEvenWhenAsyncWaitTimeoutIsConfigured(t *testing.T) {
	info := &relaycommon.RelayInfo{
		IsAsyncImageRequest: true,
		RelayMode:           relayconstant.RelayModeImagesGenerations,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeOpenAI,
			ChannelSetting: dto.ChannelSettings{
				Protocol: &dto.ChannelProtocolSettings{ImageAsyncWaitTimeoutSeconds: common.GetPointer(30)},
			},
		},
	}

	require.True(t, shouldWrapLocalImageAsync(info))
}

func TestImageResponseWithIDIsNotAsyncSubmitBody(t *testing.T) {
	body := []byte(`{"id":"image-response-id","created":1779125744,"data":[{"url":"https://cdn.example.com/output.png"}]}`)

	require.False(t, isImageAsyncSubmitBody(body))
}

func TestImageAsyncSubmitResponseOmitsUsage(t *testing.T) {
	body, err := imageAsyncSubmitResponseWithoutUsage([]byte(`{
		"id":"task-native",
		"object":"image.task",
		"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}
	}`))

	require.NoError(t, err)
	require.Equal(t, "task-native", gjson.GetBytes(body, "id").String())
	require.False(t, gjson.GetBytes(body, "usage").Exists())
}

func TestNativeAsyncImageSubmitDefersBillingAndOmitsUsage(t *testing.T) {
	setupImageTaskTestDB(t)
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"native-image-task",
			"object":"image.task",
			"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}
		}`))
	}))
	defer upstream.Close()

	body := []byte(`{"model":"gpt-image-2","prompt":"cat"}`)
	billing := &imageAsyncBillingStub{quota: 1000}
	info := &relaycommon.RelayInfo{
		UserId: 7, UsingGroup: "default", OriginModelName: "gpt-image-2",
		RelayMode: relayconstant.RelayModeImagesGenerations, RequestURLPath: "/v1/images/generations?async=true",
		Request: &dto.ImageRequest{Model: "gpt-image-2", Prompt: "cat"}, IsAsyncImageRequest: true,
		Billing: billing,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeOpenAI, ChannelId: 11,
			ChannelBaseUrl: "https://duomiapi.com", ApiKey: "sk-upstream",
		},
	}
	// Route the known-native URL to the local test server after capability detection.
	info.ChannelMeta.ChannelBaseUrl = upstream.URL + "/duomiapi.com"

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations?async=true", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(constant.ContextKeyChannelType), constant.ChannelTypeOpenAI)
	c.Set(string(constant.ContextKeyChannelId), 11)
	c.Set(string(constant.ContextKeyChannelKey), "sk-upstream")
	c.Set(string(constant.ContextKeyChannelBaseUrl), info.ChannelMeta.ChannelBaseUrl)
	storage, err := common.CreateBodyStorage(body)
	require.NoError(t, err)
	c.Set(common.KeyBodyStorage, storage)

	require.Nil(t, ImageHelper(c, info))
	require.Equal(t, "native-image-task", gjson.GetBytes(recorder.Body.Bytes(), "id").String())
	require.False(t, gjson.GetBytes(recorder.Body.Bytes(), "usage").Exists())
	require.Zero(t, billing.settleCalls)
	require.Zero(t, billing.refundCalls)
}

func TestBindLocalImageAsyncTaskIgnoresCompletedImageResponseWithID(t *testing.T) {
	setupImageTaskTestDB(t)
	gin.SetMode(gin.TestMode)

	info := &relaycommon.RelayInfo{
		UserId:          7,
		UsingGroup:      "default",
		OriginModelName: "gpt-image-2",
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeOpenAI,
			ChannelId:   11,
		},
	}
	task, apiErr := insertLocalImageAsyncTask(info, []byte(`{"model":"gpt-image-2","prompt":"cat"}`))
	require.Nil(t, apiErr)
	task.Status = model.TaskStatusInProgress
	require.NoError(t, task.Update())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(localImageAsyncWorkerKey, true)
	c.Set(localImageAsyncTaskKey, task)
	body := []byte(`{"id":"image-response-id","created":1779125744,"data":[{"url":"https://cdn.example.com/output.png"}]}`)

	require.Nil(t, bindLocalImageAsyncTaskToUpstream(c, info, body))

	var reloaded model.Task
	require.NoError(t, model.DB.Where("task_id = ?", task.TaskID).First(&reloaded).Error)
	require.Empty(t, reloaded.PrivateData.UpstreamTaskID)
	require.Equal(t, model.TaskStatus(model.TaskStatusInProgress), reloaded.Status)
}

func TestFinishLocalImageAsyncTaskRefundsFailureOnlyOnce(t *testing.T) {
	setupImageTaskTestDB(t)
	gin.SetMode(gin.TestMode)

	info := &relaycommon.RelayInfo{
		UserId:          7,
		UsingGroup:      "default",
		OriginModelName: "gpt-image-2",
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeOpenAI,
			ChannelId:   11,
		},
	}
	task, apiErr := insertLocalImageAsyncTask(info, []byte(`{"model":"gpt-image-2","prompt":"cat"}`))
	require.Nil(t, apiErr)
	task.Status = model.TaskStatusInProgress
	require.NoError(t, task.Update())

	billing := &imageAsyncBillingStub{quota: 123}
	info.Billing = billing
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations?async=true", nil)
	failure := newImageSubmitUncertainError(fmt.Errorf("upstream failed"), types.ErrorCodeBadResponse, http.StatusBadGateway)

	finishLocalImageAsyncTask(c, info, task, nil, failure)
	finishLocalImageAsyncTask(c, info, task, nil, failure)

	require.Equal(t, 1, billing.refundCalls)
	require.Zero(t, billing.settleCalls)
	var reloaded model.Task
	require.NoError(t, model.DB.Where("task_id = ?", task.TaskID).First(&reloaded).Error)
	require.Equal(t, model.TaskStatus(model.TaskStatusFailure), reloaded.Status)
	require.Equal(t, "100%", reloaded.Progress)
	require.Contains(t, reloaded.FailReason, "upstream failed")
}

func TestImageTaskFetchReturnsStoredLocalAsyncImageTask(t *testing.T) {
	setupImageTaskTestDB(t)
	gin.SetMode(gin.TestMode)

	now := time.Now().Unix()
	require.NoError(t, model.DB.Create(&model.Task{
		TaskID:     "task_local",
		UserId:     7,
		ChannelId:  11,
		Action:     constant.TaskActionGenerate,
		Status:     model.TaskStatusSuccess,
		Progress:   "100%",
		CreatedAt:  now,
		UpdatedAt:  now,
		SubmitTime: now,
		FinishTime: now,
		Platform:   constant.TaskPlatform("1"),
		Data: []byte(`{
			"id":"task_local",
			"state":"succeeded",
			"progress":100,
			"create_time":1779125744,
			"update_time":1779125807,
			"action":"generate",
			"data":{"images":[{"url":"https://cdn.example.com/output.png"}]}
		}`),
		PrivateData: model.TaskPrivateData{AsyncImage: true},
	}).Error)

	router := gin.New()
	router.GET("/v1/tasks/:id", func(c *gin.Context) {
		c.Set("id", 7)
		if taskErr := ImageTaskFetch(c); taskErr != nil {
			c.JSON(taskErr.StatusCode, taskErr)
		}
	})

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/tasks/task_local", nil))

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, "task_local", gjson.GetBytes(recorder.Body.Bytes(), "id").String())
	require.Equal(t, "succeeded", gjson.GetBytes(recorder.Body.Bytes(), "state").String())
	require.Equal(t, "https://cdn.example.com/output.png", gjson.GetBytes(recorder.Body.Bytes(), "data.images.0.url").String())
}

func TestConvertLocalImageTaskResponseDoesNotExposeStoredRequestWithID(t *testing.T) {
	task := &model.Task{
		TaskID:   "task_local",
		Status:   model.TaskStatusSubmitted,
		Progress: "0%",
		Action:   constant.TaskActionGenerate,
		Data:     []byte(`{"id":"client-supplied-id","model":"gpt-image-2","prompt":"cat"}`),
		PrivateData: model.TaskPrivateData{
			AsyncImage: true,
		},
	}

	body, err := convertLocalImageTaskResponse(task)
	require.NoError(t, err)
	require.Equal(t, "task_local", gjson.GetBytes(body, "id").String())
	require.Equal(t, "queued", gjson.GetBytes(body, "state").String())
	require.False(t, gjson.GetBytes(body, "prompt").Exists())
}

func TestImageHelperAsyncStreamingUsesUpstreamResponse(t *testing.T) {
	const usageJSON = `"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}`
	const completed = "event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"" + imageTaskTestPNGBase64 + "\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20,\"total_tokens\":30}}\n\ndata: [DONE]\n\n"
	for _, tt := range []struct {
		name, contentType, body string
		status, wantError       int
		wantStream, wantTask    bool
	}{
		{"SSE image", "text/event-stream", completed, http.StatusOK, 0, true, false},
		{"completed JSON with ID", "application/json", `{"id":"completed-image-id","data":[{"b64_json":"` + imageTaskTestPNGBase64 + `"}],` + usageJSON + `}`, http.StatusOK, 0, false, false},
		{"task JSON", "application/json", `{"id":"native-image-task","object":"image.task",` + usageJSON + `}`, http.StatusOK, 0, false, true},
		{"task without JSON content type", "text/plain", `{"id":"native-image-task","object":"image.task"}`, http.StatusOK, 0, false, true},
		{"upstream HTTP error", "application/json", `{"error":{"message":"upstream rejected parameters","type":"invalid_request_error"}}`, http.StatusBadRequest, http.StatusBadRequest, false, false},
		{"upstream JSON error", "application/json", `{"error":{"message":"generation failed","type":"server_error"}}`, http.StatusOK, http.StatusBadGateway, false, false},
		{"upstream SSE error", "text/event-stream", "event: error\ndata: {\"type\":\"error\",\"message\":\"generation failed\"}\n\n", http.StatusOK, http.StatusBadGateway, true, false},
	} {
		for _, usePrice := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/price=%t", tt.name, usePrice), func(t *testing.T) {
				setupImageTaskTestDB(t)
				require.NoError(t, model.DB.AutoMigrate(&model.User{}))
				require.NoError(t, model.DB.Create(&model.User{Id: 7, Username: "async-stream-user", Quota: 50000}).Error)
				require.NoError(t, model.DB.Create(&model.Channel{Id: 11, Type: constant.ChannelTypeOpenAI, Name: "async-stream-channel"}).Error)
				previousBatch, previousTimeout := common.BatchUpdateEnabled, constant.StreamingTimeout
				common.BatchUpdateEnabled, constant.StreamingTimeout = false, 30
				t.Cleanup(func() { common.BatchUpdateEnabled, constant.StreamingTimeout = previousBatch, previousTimeout })
				service.InitHttpClient()
				var upstreamCalls atomic.Int32
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					upstreamCalls.Add(1)
					require.Equal(t, "/v1/images/generations", r.URL.Path)
					require.Equal(t, "true", r.URL.Query().Get("async"))
					var sent dto.ImageRequest
					require.NoError(t, common.DecodeJson(r.Body, &sent))
					require.NotNil(t, sent.Stream)
					require.True(t, *sent.Stream)
					w.Header().Set("Content-Type", tt.contentType)
					w.WriteHeader(tt.status)
					_, _ = io.WriteString(w, tt.body)
				}))
				defer upstream.Close()
				body := []byte(`{"model":"gpt-image-1","prompt":"cat","stream":true}`)
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations?async=true", bytes.NewReader(body))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Set(string(constant.ContextKeyChannelType), constant.ChannelTypeOpenAI)
				c.Set(string(constant.ContextKeyChannelId), 11)
				c.Set(string(constant.ContextKeyChannelBaseUrl), upstream.URL)
				c.Set(string(constant.ContextKeyChannelKey), "local-test-key")
				t.Cleanup(func() { common.CleanupBodyStorage(c) })
				billing := &imageAsyncBillingStub{quota: 1000}
				info := &relaycommon.RelayInfo{
					UserId: 7, OriginModelName: "gpt-image-1", StartTime: time.Now(), DisablePing: true,
					Request:             &dto.ImageRequest{Model: "gpt-image-1", Prompt: "cat", Stream: common.GetPointer(true)},
					IsAsyncImageRequest: true, IsStream: true, Billing: billing,
					RelayMode: relayconstant.RelayModeImagesGenerations, RequestURLPath: c.Request.URL.String(),
					PriceData: types.PriceData{UsePrice: usePrice, ModelPrice: 0.01, ModelRatio: 1, CompletionRatio: 1, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}},
				}
				apiErr := ImageHelper(c, info)
				require.EqualValues(t, 1, upstreamCalls.Load(), "both flags must reach the upstream directly")
				require.Equal(t, tt.wantStream, info.IsStream)
				var tasks []model.Task
				require.NoError(t, model.DB.Find(&tasks).Error)
				var user model.User
				require.NoError(t, model.DB.First(&user, 7).Error)
				if tt.wantError != 0 {
					require.NotNil(t, apiErr)
					require.Equal(t, tt.wantError, apiErr.StatusCode)
					require.Zero(t, billing.settleCalls)
					require.Zero(t, user.UsedQuota)
					require.Empty(t, tasks)
					return
				}
				require.Nil(t, apiErr)
				require.Zero(t, billing.refundCalls)
				if tt.wantTask {
					require.Len(t, tasks, 1)
					require.Equal(t, "native-image-task", tasks[0].TaskID)
					require.Equal(t, "native-image-task", tasks[0].GetUpstreamTaskID())
					require.Equal(t, model.TaskStatus(model.TaskStatusSubmitted), tasks[0].Status)
					require.Equal(t, 1000, tasks[0].Quota)
					require.Equal(t, "native-image-task", gjson.GetBytes(recorder.Body.Bytes(), "id").String())
					require.False(t, gjson.GetBytes(recorder.Body.Bytes(), "usage").Exists())
					require.Zero(t, billing.settleCalls, "task submission must defer settlement")
					require.Zero(t, user.UsedQuota)
					require.Zero(t, user.RequestCount)
				} else {
					require.Empty(t, tasks, "completed images must not also create a billable task")
					require.Equal(t, 1, billing.settleCalls)
					wantQuota := 30
					if usePrice {
						wantQuota = 5000
					}
					require.Equal(t, wantQuota, user.UsedQuota)
					require.Equal(t, 1, user.RequestCount)
					if tt.wantStream {
						require.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
						require.Equal(t, tt.body, recorder.Body.String())
					} else {
						require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
						require.JSONEq(t, tt.body, recorder.Body.String())
					}
				}
			})
		}
	}
}

func TestImageHelperAsyncTrueReturnsLocalTaskForSyncProvider(t *testing.T) {
	setupImageTaskTestDB(t)
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	common.LogConsumeEnabled = true

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/images/generations", r.URL.Path)
		require.Empty(t, r.URL.Query().Get("async"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"created":1779125744,"data":[{"b64_json":%q}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, imageTaskTestPNGBase64)
	}))
	defer upstream.Close()

	const userID, tokenID, channelID = 7, 81, 11
	const initialQuota, reserved = 100000, 123
	const tokenKey = "async-image-token"
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Log{}))
	require.NoError(t, model.DB.Create(&model.User{Id: userID, Username: "async-image", Quota: initialQuota, Status: common.UserStatusEnabled}).Error)
	require.NoError(t, model.DB.Create(&model.Token{Id: tokenID, UserId: userID, Key: tokenKey, RemainQuota: initialQuota, Status: common.TokenStatusEnabled}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: channelID, Type: constant.ChannelTypeOpenAI, Name: "async-image", Key: "sk-upstream", BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled}).Error)
	checkBalances := func(want int) {
		t.Helper()
		var user model.User
		var token model.Token
		require.NoError(t, model.DB.First(&user, userID).Error)
		require.NoError(t, model.DB.First(&token, tokenID).Error)
		require.Equal(t, want, user.Quota)
		require.Equal(t, want, token.RemainQuota)
	}

	body := []byte(`{"model":"gpt-image-2","prompt":"cat"}`)
	info := &relaycommon.RelayInfo{
		UserId:              userID,
		TokenId:             tokenID,
		TokenKey:            tokenKey,
		ForcePreConsume:     true,
		UsingGroup:          "default",
		OriginModelName:     "gpt-image-2",
		RelayMode:           relayconstant.RelayModeImagesGenerations,
		RequestURLPath:      "/v1/images/generations?async=true",
		Request:             &dto.ImageRequest{Model: "gpt-image-2", Prompt: "cat"},
		IsAsyncImageRequest: true,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:    constant.ChannelTypeOpenAI,
			ChannelId:      channelID,
			ChannelBaseUrl: upstream.URL,
			ApiKey:         "sk-upstream",
		},
		PriceData: types.PriceData{QuotaToPreConsume: reserved, ModelRatio: 1, CompletionRatio: 1, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}},
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations?async=true", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(constant.ContextKeyChannelType), constant.ChannelTypeOpenAI)
	c.Set(string(constant.ContextKeyChannelId), channelID)
	c.Set(string(constant.ContextKeyChannelKey), "sk-upstream")
	c.Set(string(constant.ContextKeyChannelBaseUrl), upstream.URL)
	storage, err := common.CreateBodyStorage(body)
	require.NoError(t, err)
	c.Set(common.KeyBodyStorage, storage)

	require.Nil(t, service.PreConsumeBilling(c, reserved, info))
	checkBalances(initialQuota - reserved)
	require.Nil(t, ImageHelper(c, info))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "queued", gjson.GetBytes(recorder.Body.Bytes(), "state").String())
	taskID := gjson.GetBytes(recorder.Body.Bytes(), "id").String()
	require.NotEmpty(t, taskID)

	require.Eventually(t, func() bool {
		var task model.Task
		if err := model.DB.Where("task_id = ?", taskID).First(&task).Error; err != nil {
			return false
		}
		return task.Status == model.TaskStatusSuccess &&
			task.PrivateData.ResultURL == "" &&
			gjson.GetBytes(task.Data, "state").String() == "succeeded" &&
			gjson.GetBytes(task.Data, "data.images.0.b64_json").String() == imageTaskTestPNGBase64
	}, time.Second, 10*time.Millisecond)

	var task model.Task
	require.NoError(t, model.DB.Where("task_id = ?", taskID).First(&task).Error)
	require.Empty(t, task.PrivateData.UpstreamTaskID)
	require.Equal(t, strconv.Itoa(constant.ChannelTypeOpenAI), string(task.Platform))
	waitForRelayTaskTestWorkers(t)
	require.True(t, task.ImageQuotaSettled())
	require.Equal(t, 2, task.Quota)
	checkBalances(initialQuota - task.Quota)
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("user_id = ?", userID).Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Equal(t, model.LogTypeConsume, logs[0].Type)
	require.Equal(t, task.Quota, logs[0].Quota)
}

func TestLocalAsyncImageSettlesActualUsageAfterCompletion(t *testing.T) {
	setupImageTaskTestDB(t)
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	common.LogConsumeEnabled = true

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"created":1779125744,
			"data":[{"b64_json":%q}],
			"usage":{"input_tokens":100,"output_tokens":200,"total_tokens":300,
				"input_tokens_details":{"text_tokens":40,"image_tokens":60},
				"output_tokens_details":{"image_tokens":200}}
		}`, imageTaskTestPNGBase64)
	}))
	defer upstream.Close()

	const userID, tokenID, channelID = 721, 722, 723
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Log{}))
	require.NoError(t, model.DB.Create(&model.User{Id: userID, Username: "local-usage-user", Quota: 9000, Status: common.UserStatusEnabled}).Error)
	require.NoError(t, model.DB.Create(&model.Token{Id: tokenID, UserId: userID, Name: "local-usage-token", Key: "sk-token", Status: common.TokenStatusEnabled, RemainQuota: 4000}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: channelID, Type: constant.ChannelTypeOpenAI, Key: "sk-upstream", BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled, Name: "local-usage-image"}).Error)

	body := []byte(`{"model":"usage-image-model","prompt":"cat"}`)
	info := &relaycommon.RelayInfo{
		UserId: userID, TokenId: tokenID, TokenKey: "sk-token", UsingGroup: "default",
		OriginModelName: "usage-image-model", RelayMode: relayconstant.RelayModeImagesGenerations,
		RequestURLPath: "/v1/images/generations?async=true",
		Request:        &dto.ImageRequest{Model: "usage-image-model", Prompt: "cat"}, IsAsyncImageRequest: true,
		FinalPreConsumedQuota: 1000, BillingSource: service.BillingSourceWallet,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeOpenAI, ChannelId: channelID,
			ChannelBaseUrl: upstream.URL, ApiKey: "sk-upstream",
		},
		PriceData: types.PriceData{ModelRatio: 1, CompletionRatio: 1, ImageRatio: 1, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}},
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations?async=true", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(constant.ContextKeyChannelType), constant.ChannelTypeOpenAI)
	c.Set(string(constant.ContextKeyChannelId), channelID)
	c.Set(string(constant.ContextKeyChannelKey), "sk-upstream")
	c.Set(string(constant.ContextKeyChannelBaseUrl), upstream.URL)
	storage, err := common.CreateBodyStorage(body)
	require.NoError(t, err)
	c.Set(common.KeyBodyStorage, storage)

	require.Nil(t, ImageHelper(c, info))
	taskID := gjson.GetBytes(recorder.Body.Bytes(), "id").String()
	require.NotEmpty(t, taskID)
	require.False(t, gjson.GetBytes(recorder.Body.Bytes(), "usage").Exists())
	require.Eventually(t, func() bool {
		var task model.Task
		if err := model.DB.Where("task_id = ?", taskID).First(&task).Error; err != nil {
			return false
		}
		var channel model.Channel
		if err := model.DB.Where("id = ?", channelID).First(&channel).Error; err != nil {
			return false
		}
		var logCount int64
		if err := model.LOG_DB.Model(&model.Log{}).
			Where("user_id = ? AND type = ?", userID, model.LogTypeConsume).
			Count(&logCount).Error; err != nil {
			return false
		}
		return task.Status == model.TaskStatusSuccess && task.Quota == 300 &&
			channel.UsedQuota == 300 && logCount == 1
	}, time.Second, 10*time.Millisecond)

	var user model.User
	require.NoError(t, model.DB.Where("id = ?", userID).First(&user).Error)
	require.Equal(t, 9700, user.Quota)
	var token model.Token
	require.NoError(t, model.DB.Where("id = ?", tokenID).First(&token).Error)
	require.Equal(t, 4700, token.RemainQuota)
	var log model.Log
	require.NoError(t, model.LOG_DB.Where("user_id = ? AND type = ?", userID, model.LogTypeConsume).First(&log).Error)
	require.EqualValues(t, 40, gjson.Get(log.Other, "text_input").Int())
	require.EqualValues(t, 60, gjson.Get(log.Other, "image_input_tokens").Int())
	require.EqualValues(t, 200, gjson.Get(log.Other, "image_output_tokens").Int())
}

func TestLocalAsyncGeminiGenerateContentImageSettlesActualUsage(t *testing.T) {
	setupImageTaskTestDB(t)
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	common.LogConsumeEnabled = true
	t.Setenv("API_TEMP_IMAGE_STORAGE", "local")
	t.Setenv("API_TEMP_IMAGE_PUBLIC_BASE_URL", "https://cdn.example.com")
	t.Setenv("API_TEMP_IMAGE_DIR", t.TempDir())

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1beta/models/gemini-3-pro-image-preview:generateContent", r.URL.Path)
		require.Equal(t, "sk-gemini", r.Header.Get("x-goog-api-key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}}]}}],
			"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":200,"totalTokenCount":300}
		}`))
	}))
	defer upstream.Close()

	const userID, tokenID, channelID = 731, 732, 733
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Log{}))
	require.NoError(t, model.DB.Create(&model.User{Id: userID, Username: "gemini-image-user", Quota: 9000, Status: common.UserStatusEnabled}).Error)
	require.NoError(t, model.DB.Create(&model.Token{Id: tokenID, UserId: userID, Name: "gemini-image-token", Key: "sk-token", Status: common.TokenStatusEnabled, RemainQuota: 4000}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: channelID, Type: constant.ChannelTypeGemini, Key: "sk-gemini", BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled, Name: "gemini-image"}).Error)

	body := []byte(`{"model":"gemini-3-pro-image-preview","prompt":"cat"}`)
	info := &relaycommon.RelayInfo{
		UserId: userID, TokenId: tokenID, TokenKey: "sk-token", UsingGroup: "default",
		OriginModelName: "gemini-3-pro-image-preview", RelayMode: relayconstant.RelayModeImagesGenerations,
		RequestURLPath: "/v1/images/generations?async=true",
		Request:        &dto.ImageRequest{Model: "gemini-3-pro-image-preview", Prompt: "cat"}, IsAsyncImageRequest: true,
		FinalPreConsumedQuota: 1000, BillingSource: service.BillingSourceWallet,
		PriceData: types.PriceData{ModelRatio: 1, CompletionRatio: 1, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}},
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations?async=true", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(constant.ContextKeyChannelType), constant.ChannelTypeGemini)
	c.Set(string(constant.ContextKeyChannelId), channelID)
	c.Set(string(constant.ContextKeyChannelKey), "sk-gemini")
	c.Set(string(constant.ContextKeyChannelBaseUrl), upstream.URL)
	storage, err := common.CreateBodyStorage(body)
	require.NoError(t, err)
	c.Set(common.KeyBodyStorage, storage)

	require.Nil(t, ImageHelper(c, info))
	taskID := gjson.GetBytes(recorder.Body.Bytes(), "id").String()
	require.NotEmpty(t, taskID)
	require.False(t, gjson.GetBytes(recorder.Body.Bytes(), "usage").Exists())
	require.Eventually(t, func() bool {
		var task model.Task
		if err := model.DB.Where("task_id = ?", taskID).First(&task).Error; err != nil {
			return false
		}
		var channel model.Channel
		if err := model.DB.Where("id = ?", channelID).First(&channel).Error; err != nil {
			return false
		}
		var logCount int64
		if err := model.LOG_DB.Model(&model.Log{}).
			Where("user_id = ? AND type = ?", userID, model.LogTypeConsume).
			Count(&logCount).Error; err != nil {
			return false
		}
		return task.Status == model.TaskStatusSuccess && task.Quota == 300 &&
			channel.UsedQuota == 300 && logCount == 1
	}, time.Second, 10*time.Millisecond)
	var task model.Task
	require.NoError(t, model.DB.Where("task_id = ?", taskID).First(&task).Error)
	require.Equal(t, 300, task.Quota)
	require.Equal(t, int64(100), gjson.GetBytes(task.Data, "usage.input_tokens").Int())
	require.Equal(t, int64(200), gjson.GetBytes(task.Data, "usage.output_tokens").Int())

	var user model.User
	require.NoError(t, model.DB.Where("id = ?", userID).First(&user).Error)
	require.Equal(t, 9700, user.Quota)
	var token model.Token
	require.NoError(t, model.DB.Where("id = ?", tokenID).First(&token).Error)
	require.Equal(t, 4700, token.RemainQuota)
}

func TestImageHelperAsyncTrueEstimatesUsageWhenSyncProviderOmitsUsage(t *testing.T) {
	setupImageTaskTestDB(t)
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	service.InitTokenEncoders()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"created":1779125744,"data":[{"b64_json":%q}]}`, imageTaskTestPNGBase64)
	}))
	defer upstream.Close()

	body := []byte(`{"model":"gpt-image-2","prompt":"cat"}`)
	info := &relaycommon.RelayInfo{
		UserId:              7,
		UsingGroup:          "default",
		OriginModelName:     "gpt-image-2",
		RelayMode:           relayconstant.RelayModeImagesGenerations,
		RequestURLPath:      "/v1/images/generations?async=true",
		Request:             &dto.ImageRequest{Model: "gpt-image-2", Prompt: "cat"},
		IsAsyncImageRequest: true,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:    constant.ChannelTypeOpenAI,
			ChannelId:      11,
			ChannelBaseUrl: upstream.URL,
			ApiKey:         "sk-upstream",
		},
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations?async=true", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(constant.ContextKeyChannelType), constant.ChannelTypeOpenAI)
	c.Set(string(constant.ContextKeyChannelId), 11)
	c.Set(string(constant.ContextKeyChannelKey), "sk-upstream")
	c.Set(string(constant.ContextKeyChannelBaseUrl), upstream.URL)
	storage, err := common.CreateBodyStorage(body)
	require.NoError(t, err)
	c.Set(common.KeyBodyStorage, storage)

	require.Nil(t, ImageHelper(c, info))
	taskID := gjson.GetBytes(recorder.Body.Bytes(), "id").String()
	require.NotEmpty(t, taskID)
	require.Eventually(t, func() bool {
		var task model.Task
		if err := model.DB.Where("task_id = ?", taskID).First(&task).Error; err != nil {
			return false
		}
		return task.Status == model.TaskStatusSuccess
	}, time.Second, 10*time.Millisecond)
}

func TestWaitImageAsyncSubmitResponseUsesConfigurableDuomiGeminiProfile(t *testing.T) {
	setupImageTaskTestDB(t)
	gin.SetMode(gin.TestMode)

	upstreamTaskID := "f5044b53-4e32-2ee6-48b4-73bd60cd6754"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/gemini/nano-banana/"+upstreamTaskID, r.URL.Path)
		require.Equal(t, "duomi-key", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"msg":"success","data":{"task_id":"f5044b53-4e32-2ee6-48b4-73bd60cd6754","data":{"images":[{"url":"https://cdn3.dmiapi.com/output.jpeg","file_name":"output.jpeg"}],"description":"done"},"create_time":"1757061229","update_time":"1757061252","msg":"","status":"3","action":"generate"},"exec_time":0.05,"ip":"118.125.2.163"}`))
	}))
	defer upstream.Close()

	info := &relaycommon.RelayInfo{
		StartTime:       time.Unix(1779125700, 0),
		OriginModelName: "gemini-3-pro-image-preview",
		Request:         &dto.ImageRequest{ResponseFormat: "url"},
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:    constant.ChannelTypeConfigurable,
			ChannelId:      11,
			ChannelBaseUrl: upstream.URL,
			ApiKey:         "duomi-key",
			ChannelSetting: dto.ChannelSettings{
				Protocol: &dto.ChannelProtocolSettings{ProfileID: "duomi-gemini-image"},
			},
		},
	}

	router := gin.New()
	router.POST("/v1/images/generations", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 50*time.Millisecond)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)

		body, apiErr := waitImageAsyncSubmitResponse(c, info, []byte(`{"id":"f5044b53-4e32-2ee6-48b4-73bd60cd6754"}`))
		require.Nil(t, apiErr)
		c.Data(http.StatusOK, "application/json", body)
	})

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	router.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.JSONEq(t, `{
		"created": 1757061229,
		"data": [{"url":"https://cdn3.dmiapi.com/output.jpeg","b64_json":"","revised_prompt":""}]
	}`, recorder.Body.String())
}

func TestWaitImageAsyncSubmitResponseSkipsWhenClientRequestedAsync(t *testing.T) {
	info := &relaycommon.RelayInfo{
		IsAsyncImageRequest: true,
	}
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations?async=true", nil)

	body, apiErr := waitImageAsyncSubmitResponse(c, info, []byte(`{"id":"7154f43c-7765-4e77-d51e-0db4eee107b0"}`))
	require.Nil(t, apiErr)
	require.Nil(t, body)
}

func TestWaitImageAsyncSubmitResponseUsesConfiguredWaitTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)

	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"task_wait","state":"running","progress":0,"action":"generate","data":{"images":[]}}`))
	}))
	defer upstream.Close()

	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-image-2",
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:    constant.ChannelTypeOpenAI,
			ChannelId:      11,
			ChannelBaseUrl: upstream.URL,
			ApiKey:         "sk-upstream",
		},
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{
		Protocol: &dto.ChannelProtocolSettings{
			ImageAsyncWaitTimeoutSeconds: common.GetPointer(2),
		},
	})

	body, apiErr := waitImageAsyncSubmitResponse(c, info, []byte(`{"id":"task_wait"}`))
	require.NotNil(t, apiErr)
	require.Nil(t, body)
	require.Contains(t, apiErr.Error(), "image async task wait timeout")
	require.True(t, types.IsSkipRetryError(apiErr))
	require.Equal(t, 1, calls)
}

func TestWaitImageAsyncSubmitResponseCanDisableSyncWait(t *testing.T) {
	gin.SetMode(gin.TestMode)

	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-image-2",
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:    constant.ChannelTypeOpenAI,
			ChannelId:      11,
			ChannelBaseUrl: "https://upstream.example",
			ApiKey:         "sk-upstream",
		},
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{
		Protocol: &dto.ChannelProtocolSettings{
			ImageAsyncWaitTimeoutSeconds: common.GetPointer(0),
		},
	})

	body, apiErr := waitImageAsyncSubmitResponse(c, info, []byte(`{"id":"task_wait"}`))
	require.NotNil(t, apiErr)
	require.Nil(t, body)
	require.Contains(t, apiErr.Error(), "image async task wait disabled")
	require.True(t, types.IsSkipRetryError(apiErr))
}

func TestImageAsyncWaitStepsRoundsUp(t *testing.T) {
	require.Equal(t, 0, imageAsyncWaitSteps(0))
	require.Equal(t, 1, imageAsyncWaitSteps(1))
	require.Equal(t, 1, imageAsyncWaitSteps(2))
	require.Equal(t, 2, imageAsyncWaitSteps(3))
}

func TestImageAsyncWaitMaxStepDefaultsTo600Seconds(t *testing.T) {
	t.Setenv("IMAGE_ASYNC_WAIT_TIMEOUT_SECONDS", "")
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)

	require.Equal(t, 300, imageAsyncWaitMaxStep(c))
}

func TestShouldForceConvertImageRequestForConfigurableImageProfile(t *testing.T) {
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeConfigurable,
			ChannelSetting: dto.ChannelSettings{
				PassThroughBodyEnabled: true,
				Protocol: &dto.ChannelProtocolSettings{
					ProfileID: "apixo-gpt-image-2",
				},
			},
		},
	}

	require.True(t, shouldForceConvertImageRequest(info, &dto.ImageRequest{Model: "any-image-model"}))
}

func TestShouldForceConvertGeminiImageRequestForGeminiNativeAdaptor(t *testing.T) {
	tests := []struct {
		name    string
		apiType int
	}{
		{name: "Gemini", apiType: constant.APITypeGemini},
		{name: "Vertex", apiType: constant.APITypeVertexAi},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := &relaycommon.RelayInfo{
				RelayMode: relayconstant.RelayModeImagesGenerations,
				ChannelMeta: &relaycommon.ChannelMeta{
					ApiType:           tt.apiType,
					UpstreamModelName: "custom-provider-photo-v9",
					ChannelSetting: dto.ChannelSettings{
						PassThroughBodyEnabled: true,
					},
				},
			}

			require.True(t, shouldForceConvertImageRequest(info, &dto.ImageRequest{
				Model:  "custom-provider-photo-v9",
				Prompt: "cat",
			}))
		})
	}
}

func TestShouldNotForceConvertImageRequestWhenUserResponseFormatBeatsChannelFallback(t *testing.T) {
	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeImagesGenerations,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelSetting: dto.ChannelSettings{
				PassThroughBodyEnabled:    true,
				OpenAIImageResponseFormat: "url",
			},
		},
	}

	require.False(t, shouldForceConvertImageRequest(info, &dto.ImageRequest{
		Model:          "gpt-image-2",
		ResponseFormat: "b64_json",
	}))
}

func TestShouldForceConvertImageRequestWhenChannelResponseFormatConfiguredAndUserOmitted(t *testing.T) {
	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeImagesGenerations,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelSetting: dto.ChannelSettings{
				PassThroughBodyEnabled:    true,
				OpenAIImageResponseFormat: "url",
			},
		},
	}

	require.True(t, shouldForceConvertImageRequest(info, &dto.ImageRequest{
		Model: "gpt-image-2",
	}))
}

func TestShouldForceConvertImageRequestWhenTokenResponseFormatConfigured(t *testing.T) {
	info := &relaycommon.RelayInfo{
		RelayMode:          relayconstant.RelayModeImagesGenerations,
		TokenImageSettings: model.TokenImageSettings{Format: "url"},
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelSetting: dto.ChannelSettings{
				PassThroughBodyEnabled: true,
			},
		},
	}

	require.True(t, shouldForceConvertImageRequest(info, &dto.ImageRequest{
		Model:          "gpt-image-2",
		ResponseFormat: "b64_json",
	}))
}

func TestShouldForceConvertImageRequestWhenImageInputRequiresModeConversion(t *testing.T) {
	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeImagesGenerations,
	}

	require.True(t, shouldForceConvertImageRequest(info, &dto.ImageRequest{
		Model: "gpt-image-2",
		Image: []byte(`["https://cdn.example.com/cat.png"]`),
	}))
}

func TestShouldNotForceConvertImageRequestWhenGenerationAutoConvertDisabled(t *testing.T) {
	disabled := false
	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeImagesGenerations,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelSetting: dto.ChannelSettings{
				ImageAutoConvertGenerationWithImageToEdit: &disabled,
			},
		},
	}

	require.False(t, shouldForceConvertImageRequest(info, &dto.ImageRequest{
		Model: "gpt-image-2",
		Image: []byte(`["https://cdn.example.com/cat.png"]`),
	}))
}

func TestShouldForceConvertImageRequestForJSONImageEdits(t *testing.T) {
	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeImagesEdits,
	}

	require.True(t, shouldForceConvertImageRequest(info, &dto.ImageRequest{
		Model: "gpt-image-2",
		Image: []byte(`["https://cdn.example.com/cat.png"]`),
	}))
}

func TestShouldNotForceConvertImageRequestWhenJSONEditAutoConvertDisabled(t *testing.T) {
	disabled := false
	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeImagesEdits,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelSetting: dto.ChannelSettings{
				ImageAutoConvertJSONEditToMultipart: &disabled,
			},
		},
	}

	require.False(t, shouldForceConvertImageRequest(info, &dto.ImageRequest{
		Model: "gpt-image-2",
		Image: []byte(`["https://cdn.example.com/cat.png"]`),
	}))
}

func TestImageResponseCaptureDoesNotWriteBodyOnIntermediateFlush(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	capture := newImageResponseCapture(c.Writer)

	capture.Header().Set("Content-Type", "application/json")
	capture.WriteHeader(http.StatusOK)
	_, err := capture.Write([]byte(`{"id":"2c094bad-ecf3-c02f-90f7-cf0df7033c42"}`))
	require.NoError(t, err)
	capture.Flush()

	require.Empty(t, recorder.Body.String())

	capture.ReplaceBody(http.StatusOK, []byte(`{"created":1779125744,"data":[{"url":"https://cdn3.dmiapi.com/output.png","b64_json":"","revised_prompt":""}]}`))
	capture.WriteCaptured()

	require.JSONEq(t, `{
		"created":1779125744,
		"data":[{"url":"https://cdn3.dmiapi.com/output.png","b64_json":"","revised_prompt":""}]
	}`, recorder.Body.String())
	require.Equal(t, fmt.Sprintf("%d", recorder.Body.Len()), recorder.Header().Get("Content-Length"))
}

func TestImageResponseCaptureReportsWriteError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	capture := newImageResponseCapture(failingImageResponseWriter{ResponseWriter: c.Writer})

	capture.WriteHeader(http.StatusOK)
	_, err := capture.Write([]byte(`{"data":[{"url":"https://cdn.example.com/output.png"}]}`))
	require.NoError(t, err)

	err = capture.WriteCaptured()
	require.ErrorContains(t, err, "client disconnected")
}

type failingImageResponseWriter struct {
	gin.ResponseWriter
}

func (w failingImageResponseWriter) Write([]byte) (int, error) {
	return 0, fmt.Errorf("client disconnected")
}

func TestImageTaskFetchReturnsOpenAICompatibleTaskPayload(t *testing.T) {
	setupImageTaskTestDB(t)
	gin.SetMode(gin.TestMode)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/tasks/7154f43c-7765-4e77-d51e-0db4eee107b0", r.URL.Path)
		require.Equal(t, "Bearer sk-upstream", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"7154f43c-7765-4e77-d51e-0db4eee107b0","state":"succeeded","progress":0,"create_time":1779125744,"update_time":1779125807,"action":"generate","data":{"images":[{"url":"https://cdn3.dmiapi.com/20260519/6a0b4e2e6925c.png?e=1779557807&token=abc","file_name":"output.png"}]}}`))
	}))
	defer upstream.Close()

	baseURL := upstream.URL
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:      11,
		Type:    constant.ChannelTypeOpenAI,
		Key:     "sk-upstream",
		BaseURL: &baseURL,
		Status:  common.ChannelStatusEnabled,
		Name:    "async-image",
	}).Error)
	now := time.Now().Unix()
	require.NoError(t, model.DB.Create(&model.Task{
		TaskID:     "7154f43c-7765-4e77-d51e-0db4eee107b0",
		UserId:     7,
		Properties: model.Properties{OriginModelName: "gpt-image-2"},
		ChannelId:  11,
		Action:     constant.TaskActionGenerate,
		Status:     model.TaskStatusSubmitted,
		Progress:   "0%",
		CreatedAt:  now,
		UpdatedAt:  now,
		SubmitTime: now,
		Platform:   constant.TaskPlatform("1"),
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: "7154f43c-7765-4e77-d51e-0db4eee107b0",
		},
	}).Error)

	router := gin.New()
	router.GET("/v1/tasks/:id", func(c *gin.Context) {
		c.Set("id", 7)
		if taskErr := ImageTaskFetch(c); taskErr != nil {
			c.JSON(taskErr.StatusCode, taskErr)
		}
	})

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/7154f43c-7765-4e77-d51e-0db4eee107b0", nil)
	router.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.JSONEq(t, `{
		"id":"7154f43c-7765-4e77-d51e-0db4eee107b0",
		"state":"succeeded",
		"progress":0,
		"create_time":1779125744,
		"update_time":1779125807,
		"action":"generate",
		"data":{"images":[{"url":"https://cdn3.dmiapi.com/20260519/6a0b4e2e6925c.png?e=1779557807&token=abc","file_name":"output.png"}]}
	}`, recorder.Body.String())
}

func TestImageTaskFetchUsesBearerForStandardUpstreams(t *testing.T) {
	// Covered by the existing upstream server test; this placeholder keeps the
	// file focused on task payload behavior.
}

func TestConfigurableNativeFetchStoresFailureReason(t *testing.T) {
	setupImageTaskTestDB(t)
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/tasks/upstream-task", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"output":{"task_id":"upstream-task","task_status":"FAILED","code":"InvalidParameter","message":"The parameter is invalid."},"request_id":"req-1"}`))
	}))
	defer upstream.Close()

	channel := model.Channel{
		Id:       901,
		Type:     constant.ChannelTypeConfigurable,
		Key:      "sk-upstream",
		BaseURL:  common.GetPointer(upstream.URL),
		Status:   common.ChannelStatusEnabled,
		Name:     "happyhorse",
		Models:   "happyhorse-1.0-t2v",
		Group:    "default",
		Priority: common.GetPointer[int64](1),
	}
	channel.SetSetting(dto.ChannelSettings{
		Protocol: &dto.ChannelProtocolSettings{
			ProfileID: "happyhorse-video",
		},
	})
	require.NoError(t, model.DB.Create(&channel).Error)

	require.NoError(t, model.DB.Create(&model.Task{
		TaskID:    "task_public",
		UserId:    7,
		ChannelId: channel.Id,
		Platform:  constant.TaskPlatform(fmt.Sprintf("%d", constant.ChannelTypeConfigurable)),
		Status:    model.TaskStatusInProgress,
		Progress:  "30%",
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: "upstream-task",
		},
	}).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/tasks/task_public", nil)
	c.Set("configurable_native_profile_id", "happyhorse-video")

	// Production callers load the row, including its ID and result version.
	// A synthetic ID-less task would turn the old status-only UPDATE into a
	// bulk update; the versioned writer requires the actual persisted snapshot.
	persisted, found, err := model.GetByTaskId(7, "task_public")
	require.NoError(t, err)
	require.True(t, found)
	body := tryConfigurableNativeFetch(c, persisted)
	require.True(t, strings.Contains(string(body), `"message":"The parameter is invalid."`), string(body))

	reloaded, exists, err := model.GetByTaskId(7, "task_public")
	require.NoError(t, err)
	require.True(t, exists)
	require.EqualValues(t, model.TaskStatusFailure, reloaded.Status)
	require.Equal(t, "The parameter is invalid.", reloaded.FailReason)
}

func TestBuildImageTaskFetchRequestUsesStandardEndpointAndBearerAuthorization(t *testing.T) {
	req, err := buildImageTaskFetchRequest("https://duomiapi.com", "duomi-key", "7154f43c-7765-4e77-d51e-0db4eee107b0")
	require.NoError(t, err)
	require.Equal(t, "https://duomiapi.com/v1/tasks/7154f43c-7765-4e77-d51e-0db4eee107b0", req.URL.String())
	require.Equal(t, "Bearer duomi-key", req.Header.Get("Authorization"))
	require.Equal(t, "application/json", req.Header.Get("Accept"))
}

func TestBuildConfigurableImageTaskFetchRequestUsesProfile(t *testing.T) {
	profile, ok := configurable.GetProfile("apixo-gpt-image-2")
	require.True(t, ok)
	req, err := buildConfigurableImageTaskFetchRequest("https://api.apixo.ai", "apixo-key", "dff8afd34c4e47719b85ad6651daa3f0", profile)
	require.NoError(t, err)
	require.Equal(t, "https://api.apixo.ai/api/v1/statusTask/gpt-image-2?taskId=dff8afd34c4e47719b85ad6651daa3f0", req.URL.String())
	require.Equal(t, "Bearer apixo-key", req.Header.Get("Authorization"))
}

func TestBuildConfigurableImageTaskFetchRequestUsesDuomiProfileHeaders(t *testing.T) {
	profile, ok := configurable.GetProfile("duomi-gemini-image")
	require.True(t, ok)
	req, err := buildConfigurableImageTaskFetchRequest("https://duomiapi.com", "duomi-key", "7154f43c-7765-4e77-d51e-0db4eee107b0", profile)
	require.NoError(t, err)
	require.Equal(t, "https://duomiapi.com/api/gemini/nano-banana/7154f43c-7765-4e77-d51e-0db4eee107b0", req.URL.String())
	require.Equal(t, "duomi-key", req.Header.Get("Authorization"))
}

func TestFetchConfigurableImageTaskForPollingUsesProfile(t *testing.T) {
	service.InitHttpClient()

	taskID := "dff8afd34c4e47719b85ad6651daa3f0"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/statusTask/gpt-image-2", r.URL.Path)
		require.Equal(t, taskID, r.URL.Query().Get("taskId"))
		require.Equal(t, "Bearer apixo-key", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"code": 200,
			"message": "success",
				"data": {
					"resultJson": "{\"resultUrls\":[\"https://file.apixo.ai/temp/out.png\"]}",
					"state": "success",
					"taskId": "dff8afd34c4e47719b85ad6651daa3f0",
					"createTime": 1780459451000,
					"completeTime": 1780459536000
				}
			}`))
	}))
	defer upstream.Close()

	channel := model.Channel{
		Id:      63,
		Type:    constant.ChannelTypeConfigurable,
		Key:     "apixo-key",
		BaseURL: common.GetPointer(upstream.URL),
	}
	channel.SetSetting(dto.ChannelSettings{
		Protocol: &dto.ChannelProtocolSettings{ProfileID: "apixo-gpt-image-2"},
	})
	task := &model.Task{
		TaskID:    taskID,
		ChannelId: channel.Id,
		Action:    constant.TaskActionGenerate,
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: taskID,
		},
	}

	body, statusCode, handled, err := FetchConfigurableImageTaskForPolling(t.Context(), &channel, task, taskID, "apixo-key", "")
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, http.StatusOK, statusCode)
	require.JSONEq(t, `{
		"id":"dff8afd34c4e47719b85ad6651daa3f0",
		"state":"success",
		"progress":0,
		"create_time":1780459451,
		"update_time":1780459536,
		"action":"generate",
		"data":{"images":[{"url":"https://file.apixo.ai/temp/out.png"}]}
	}`, string(body))
}

func TestFetchConfigurableImageTaskForPollingUsesDuomiProfile(t *testing.T) {
	service.InitHttpClient()

	taskID := "7154f43c-7765-4e77-d51e-0db4eee107b0"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/gemini/nano-banana/"+taskID, r.URL.Path)
		require.Equal(t, "duomi-key", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"code": 200,
			"msg": "success",
			"data": {
				"task_id": "7154f43c-7765-4e77-d51e-0db4eee107b0",
				"status": "3",
				"create_time": "1757061229",
				"update_time": "1757061252",
				"action": "generate",
				"data": {
					"images": [{"url":"https://cdn3.dmiapi.com/output.jpeg"}]
				}
			}
		}`))
	}))
	defer upstream.Close()

	channel := model.Channel{
		Id:      64,
		Type:    constant.ChannelTypeConfigurable,
		Key:     "duomi-key",
		BaseURL: common.GetPointer(upstream.URL),
	}
	channel.SetSetting(dto.ChannelSettings{
		Protocol: &dto.ChannelProtocolSettings{ProfileID: "duomi-gemini-image"},
	})
	task := &model.Task{
		TaskID:    taskID,
		ChannelId: channel.Id,
		Action:    constant.TaskActionGenerate,
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: taskID,
		},
	}

	body, statusCode, handled, err := FetchConfigurableImageTaskForPolling(t.Context(), &channel, task, taskID, "duomi-key", "")
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, http.StatusOK, statusCode)
	require.JSONEq(t, `{
		"id":"7154f43c-7765-4e77-d51e-0db4eee107b0",
		"state":"success",
		"progress":0,
		"create_time":1757061229,
		"update_time":1757061252,
		"action":"generate",
		"data":{"images":[{"url":"https://cdn3.dmiapi.com/output.jpeg"}]}
	}`, string(body))
}

func TestConvertImageTaskResponseUsesConfigurableImageProfile(t *testing.T) {
	setupImageTaskTestDB(t)
	channel := model.Channel{
		Id:      63,
		Type:    constant.ChannelTypeConfigurable,
		Key:     "apixo-key",
		BaseURL: common.GetPointer("https://api.apixo.ai"),
	}
	channel.SetSetting(dto.ChannelSettings{
		Protocol: &dto.ChannelProtocolSettings{ProfileID: "apixo-gpt-image-2"},
	})
	require.NoError(t, model.DB.Create(&channel).Error)

	task := &model.Task{
		TaskID:    "dff8afd34c4e47719b85ad6651daa3f0",
		ChannelId: 63,
		Action:    constant.TaskActionGenerate,
		Properties: model.Properties{
			OriginModelName: "gpt-image-2",
		},
	}
	output, err := convertImageTaskResponse(task, []byte(`{
		"code": 200,
		"message": "success",
			"data": {
				"resultJson": "{\"resultUrls\":[\"https://file.apixo.ai/temp/out.png\"]}",
				"state": "success",
				"taskId": "dff8afd34c4e47719b85ad6651daa3f0",
				"createTime": 1780459451000,
				"completeTime": 1780459536000
			}
		}`))
	require.NoError(t, err)
	require.JSONEq(t, `{
		"id":"dff8afd34c4e47719b85ad6651daa3f0",
		"state":"success",
		"progress":0,
		"create_time":1780459451,
		"update_time":1780459536,
		"action":"generate",
		"data":{"images":[{"url":"https://file.apixo.ai/temp/out.png"}]}
	}`, string(output))
}

func TestConvertImageTaskResponseUsesDuomiConfigurableImageProfile(t *testing.T) {
	setupImageTaskTestDB(t)
	channel := model.Channel{
		Id:      64,
		Type:    constant.ChannelTypeConfigurable,
		Key:     "duomi-key",
		BaseURL: common.GetPointer("https://duomiapi.com"),
	}
	channel.SetSetting(dto.ChannelSettings{
		Protocol: &dto.ChannelProtocolSettings{ProfileID: "duomi-gemini-image"},
	})
	require.NoError(t, model.DB.Create(&channel).Error)

	task := &model.Task{
		TaskID:    "7154f43c-7765-4e77-d51e-0db4eee107b0",
		ChannelId: 64,
		Action:    constant.TaskActionGenerate,
		CreatedAt: 1779125700,
		UpdatedAt: 1779125701,
		Properties: model.Properties{
			OriginModelName: "gemini-3-pro-image-preview",
		},
	}

	output, err := convertImageTaskResponse(task, []byte(`{
		"code":200,
		"msg":"success",
		"data":{
			"task_id":"7154f43c-7765-4e77-d51e-0db4eee107b0",
			"data":{"images":[{"url":"https://cdn3.dmiapi.com/output.jpeg","file_name":"output.jpeg"}],"description":"done"},
			"create_time":"1757061229",
			"update_time":"1757061252",
			"msg":"",
			"status":"3",
			"action":"generate"
		},
		"exec_time":0.05,
		"ip":"118.125.2.163"
	}`))
	require.NoError(t, err)
	require.JSONEq(t, `{
		"id":"7154f43c-7765-4e77-d51e-0db4eee107b0",
		"state":"success",
		"progress":0,
		"create_time":1757061229,
		"update_time":1757061252,
		"action":"generate",
		"data":{"images":[{"url":"https://cdn3.dmiapi.com/output.jpeg"}]}
	}`, string(output))
}

func TestImageHoldConfiguredResponseIdentity(t *testing.T) {
	service.InitHttpClient()
	client := service.GetHttpClient()
	previous := client.Transport
	t.Cleanup(func() { client.Transport = previous })
	for _, tc := range []struct{ profile, source, missing string }{
		{"apixo-gpt-image-2", `{"data":{"taskId":"up-1","state":"processing"}}`, `{"data":{"state":"failed"}}`},
		{"duomi-gemini-image", `{"data":{"task_id":"up-1","status":"processing"}}`, `{"data":{"status":"2"}}`},
		{"wavespeed-nano-banana-pro", `{"data":{"id":"up-1","status":"processing"}}`, `{"data":{"status":"failed"}}`},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			ch := &model.Channel{Id: 1, Type: constant.ChannelTypeConfigurable, BaseURL: common.GetPointer("https://vendor.invalid")}
			ch.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: tc.profile}})
			task := &model.Task{ID: 1, TaskID: "local", ChannelId: 1, UserId: 1, Quota: 100, SubmitTime: common.GetTimestamp() - 100,
				PrivateData: model.TaskPrivateData{AsyncImage: true, BillingSource: model.BillingSourceWallet, UpstreamTaskID: "up-1", BillingContext: &model.TaskBillingContext{}}}
			for _, wire := range []string{tc.source, tc.missing} {
				client.Transport = imageReservationTransport(func(r *http.Request) (*http.Response, error) {
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(wire))}, nil
				})
				body, code, handled, err := FetchConfigurableImageTaskForPolling(t.Context(), ch, task, "up-1", "mock", "")
				require.NoError(t, err)
				require.True(t, handled)
				require.Equal(t, 200, code)
				if wire == tc.source {
					require.Equal(t, "up-1", gjson.GetBytes(body, "id").String())
					require.Equal(t, "in_progress", gjson.GetBytes(body, "state").String())
				} else {
					// Even a response decoded shortly before the age boundary
					// must never supply the request ID as provider evidence.
					require.Empty(t, gjson.GetBytes(body, "id").String())
				}
			}
		})
	}
}
