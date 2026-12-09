package controller

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestPendingVideoSettlementFetch(t *testing.T) {
	const modelName = "doubao-seedance-2-5-260628"
	const resultURL = "https://supplier.invalid/private-video.mp4"
	router := seedanceTestRouter(t, "https://mock.invalid", "test", modelName)
	router.GET("/v1/videos/:task_id", middleware.TokenAuth(), middleware.DistributeVideoTaskFetch(), RelayTaskFetch)
	router.GET("/v1/videos/:task_id/content", middleware.TokenOrUserAuth(), VideoProxy)
	task := &model.Task{
		TaskID: "task_pending", Platform: constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeVolcEngine)),
		UserId: 1, TokenId: 1, ChannelId: 20, Status: model.TaskStatusInProgress,
		Quota: 1000, UpdatedAt: common.GetTimestamp(), Properties: model.Properties{OriginModelName: modelName},
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: "cgt-pending", BillingSource: service.BillingSourceSubscription, SubscriptionId: 4,
			PendingVideoSettlement: &model.VideoSettlement{Quota: 1500, ResultURL: resultURL},
		},
	}
	require.NoError(t, model.DB.Create(task).Error)
	client := service.GetHttpClient()
	old := client.Transport
	t.Cleanup(func() { client.Transport = old })
	client.Transport = arkLiveTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("pending video queried upstream")
		return nil, nil
	})
	for _, tc := range []struct{ path, codeField string }{
		{"/v1/videos/task_pending", "code"},
		{"/api/v3/contents/generations/tasks/cgt-pending", "code"},
		{"/v1/videos/task_pending/content", "error.type"},
	} {
		response := seedanceCall(router, http.MethodGet, tc.path, "", 1)
		require.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
		require.Equal(t, "task_settlement_pending", gjson.Get(response.Body.String(), tc.codeField).Str)
		require.Equal(t, "60", response.Header().Get("Retry-After"))
		require.NotContains(t, response.Body.String(), resultURL)
	}
}

func TestKlingAndViduSubmissionReceipts(t *testing.T) {
	for _, tc := range []struct {
		name, model, upstream, code, seconds   string
		channel, status, wantHTTP, posts, held int
	}{
		{"Kling truncated", "kling-4.0", `{"code":0,"data":`, "task_submission_unconfirmed", "", constant.ChannelTypeKling, 200, 502, 1, 500},
		{"Kling rejected", "kling-4.0", `{"code":1201,"message":"invalid parameters"}`, "task_failed", "", constant.ChannelTypeKling, 202, 400, 1, 0},
		{"Kling invalid duration", "kling-4.0", "", "invalid_request", "2", constant.ChannelTypeKling, 0, 400, 0, 0},
		{"Vidu missing ID", "viduq3-pro", `{"state":"created"}`, "task_submission_unconfirmed", "", constant.ChannelTypeVidu, 202, 502, 1, 500},
		{"Vidu blank ID", "viduq3-pro", `{"task_id":"  ","state":"created"}`, "task_submission_unconfirmed", "", constant.ChannelTypeVidu, 200, 502, 1, 500},
		{"Vidu rejected", "viduq3-pro", `{"state":"failed"}`, "task_failed", "", constant.ChannelTypeVidu, 202, 400, 1, 0},
		{"Vidu accepted", "viduq3-pro", `{"task_id":"provider-job","state":"created"}`, "", "", constant.ChannelTypeVidu, 202, 200, 1, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := seedanceTestRouter(t, "https://mock.invalid", "test", tc.model)
			router.POST("/v1/videos", middleware.TokenAuth(), middleware.Distribute(), RelayTask)
			ch, err := model.GetChannelById(20, true)
			require.NoError(t, err)
			ch.Type = tc.channel
			require.NoError(t, model.DB.Save(ch).Error)
			ch.Id = 21
			require.NoError(t, model.DB.Create(ch).Error)
			createConfigurableResourceAbility(t, model.DB, ch.Id, tc.model, true, 0)
			common.RetryTimes = 1
			logErrors, logConsume := constant.ErrorLogEnabled, common.LogConsumeEnabled
			constant.ErrorLogEnabled, common.LogConsumeEnabled = true, true
			t.Cleanup(func() { constant.ErrorLogEnabled, common.LogConsumeEnabled = logErrors, logConsume })
			client := service.GetHttpClient()
			old := client.Transport
			t.Cleanup(func() { client.Transport = old })
			posts := 0
			client.Transport = arkLiveTransport(func(req *http.Request) (*http.Response, error) {
				posts++
				resp := tokenStackTestResponse(tc.upstream)
				resp.StatusCode = tc.status
				return resp, nil
			})
			body := fmt.Sprintf(`{"model":%q,"prompt":"scene","seconds":%q}`, tc.model, tc.seconds)
			res := seedanceCall(router, "POST", "/v1/videos", body, 1)
			require.Equal(t, tc.wantHTTP, res.Code, res.Body.String())
			require.Equal(t, tc.code, gjson.Get(res.Body.String(), "code").Str)
			require.Equal(t, tc.posts, posts)
			var tasks []model.Task
			require.NoError(t, model.DB.Find(&tasks).Error)
			var charges int64
			require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("type = ? AND model_name = ?", model.LogTypeConsume, tc.model).Count(&charges).Error)
			if tc.code == "" {
				require.Len(t, tasks, 1)
				require.Equal(t, "provider-job", tasks[0].PrivateData.UpstreamTaskID)
				require.EqualValues(t, 1, charges)
			} else {
				require.Empty(t, tasks)
				require.Zero(t, charges)
				require.False(t, gjson.Get(res.Body.String(), "id").Exists())
			}
			if tc.code == "invalid_request" {
				var failures int64
				require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("type = ?", model.LogTypeError).Count(&failures).Error)
				require.Zero(t, failures)
			}
			var user model.User
			var token model.Token
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.NoError(t, model.DB.First(&token, 1).Error)
			require.Equal(t, 10000000-tc.held, user.Quota)
			require.Equal(t, 10000000-tc.held, token.RemainQuota)
		})
	}
}

func TestRejectedVideoRefundsSubscription(t *testing.T) {
	const name = "kling-4.0"
	router := seedanceTestRouter(t, "https://mock.invalid", "test", name)
	router.POST("/v1/videos", middleware.TokenAuth(), middleware.Distribute(), RelayTask)
	db := model.DB
	require.NoError(t, db.AutoMigrate(&model.UserSubscription{}, &model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 20).Update("type", constant.ChannelTypeKling).Error)
	plan := model.SubscriptionPlan{Title: "Video", Enabled: true}
	require.NoError(t, db.Create(&plan).Error)
	sub := model.UserSubscription{UserId: 1, PlanId: plan.Id, AmountTotal: 10000, AmountUsed: 300, Status: "active", EndTime: common.GetTimestamp() + 3600}
	require.NoError(t, db.Create(&sub).Error)
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 1).Updates(map[string]any{
		"billing_source": service.BillingSourceSubscription, "subscription_plan_id": plan.Id, "user_subscription_id": sub.Id,
	}).Error)
	client := service.GetHttpClient()
	old := client.Transport
	t.Cleanup(func() { client.Transport = old })
	client.Transport = arkLiveTransport(func(*http.Request) (*http.Response, error) {
		require.NoError(t, db.First(&sub, sub.Id).Error)
		require.EqualValues(t, 800, sub.AmountUsed)
		resp := tokenStackTestResponse(`{"code":1201,"message":"invalid parameters"}`)
		resp.StatusCode = http.StatusAccepted
		return resp, nil
	})
	res := seedanceCall(router, http.MethodPost, "/v1/videos", `{"model":"kling-4.0","prompt":"scene"}`, 1)
	require.Equal(t, http.StatusBadRequest, res.Code, res.Body.String())
	require.Equal(t, "task_failed", gjson.Get(res.Body.String(), "code").Str)
	require.NoError(t, db.First(&sub, sub.Id).Error)
	require.EqualValues(t, 300, sub.AmountUsed)
	var reservation model.SubscriptionPreConsumeRecord
	require.NoError(t, db.Where("user_subscription_id = ?", sub.Id).First(&reservation).Error)
	require.Equal(t, "refunded", reservation.Status)
	var token model.Token
	require.NoError(t, db.First(&token, 1).Error)
	require.Equal(t, 10000000, token.RemainQuota)
}

func TestVideoRetryReservesChannelQuote(t *testing.T) {
	const higher = `param("tokenstack.duration")==nil ? 400000 : 20`
	const lower = `param("tokenstack.duration")==nil ? 20 : 400000`
	for _, tc := range []struct {
		name, expr, code                   string
		wallet, token, finalCharge, status int
		atPost                             []int
	}{
		{"higher quote", higher, "", 2000000, 2000000, 200000, 200, []int{10, 200000}},
		{"wallet insufficient", higher, "insufficient_user_quota", 199999, 2000000, 0, 403, []int{10}},
		{"token insufficient", higher, "pre_consume_token_quota_failed", 2000000, 199999, 0, 403, []int{10}},
		{"lower quote", lower, "", 2000000, 2000000, 10, 200, []int{200000, 200000}},
		{"both rejected", higher, "fail_to_fetch_task", 2000000, 2000000, 0, 429, []int{10, 200000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reservations []int
			var user model.User
			var token model.Token
			readBalances := func() error {
				if err := model.DB.First(&user, 1).Error; err != nil {
					return err
				}
				return model.DB.First(&token, 1).Error
			}
			router := tokenStackTestRouter(t, "alias", "doubao-seedance-2-5-260628", func(req *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodPost, req.Method)
				require.NoError(t, readBalances())
				reserved := tc.wallet - user.Quota
				require.Equal(t, reserved, tc.token-token.RemainQuota)
				reservations = append(reservations, reserved)
				if len(reservations) == 1 || tc.status == 429 {
					resp := tokenStackTestResponse(`{"error":{"code":"model_not_found"}}`)
					resp.StatusCode = http.StatusTooManyRequests
					return resp, nil
				}
				return tokenStackTestResponse(`{"id":"retry-job"}`), nil
			})
			common.RetryTimes = 1
			tokenStackTestPrice(t, "alias", tc.expr)
			backup, err := model.GetChannelById(20, true)
			require.NoError(t, err)
			backup.Id = 21
			backup.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "doubao-seedance-2"}})
			require.NoError(t, model.DB.Create(backup).Error)
			createConfigurableResourceAbility(t, model.DB, 21, "alias", true, 0)
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 1).Update("quota", tc.wallet).Error)
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Update("remain_quota", tc.token).Error)
			res := seedanceCall(router, "POST", "/v1/videos", `{"model":"alias","prompt":"scene"}`, 1)
			require.Equal(t, tc.status, res.Code, res.Body.String())
			require.Equal(t, tc.atPost, reservations)
			var tasks []model.Task
			require.NoError(t, model.DB.Find(&tasks).Error)
			if tc.code == "" {
				require.Len(t, tasks, 1)
				require.Equal(t, tc.finalCharge, tasks[0].Quota)
			} else {
				require.Empty(t, tasks)
				require.Equal(t, tc.code, gjson.GetBytes(res.Body.Bytes(), "code").Str)
			}
			require.Eventually(t, func() bool {
				return readBalances() == nil && user.Quota == tc.wallet-tc.finalCharge &&
					token.RemainQuota == tc.token-tc.finalCharge && token.UsedQuota == tc.finalCharge
			}, 3*time.Second, 5*time.Millisecond)
		})
	}
}

func TestXAIVideoAliasAndReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, action, path, receipt string
		status                      int
	}{
		{"generation", "", "/v1/videos/generations", `{"request_id":"valid"}`, 200},
		{"edit", "video_edit", "/v1/videos/edits", `{"request_id":"valid"}`, 200},
		{"extension", "video_extension", "/v1/videos/extensions", `{"request_id":"valid"}`, 200},
		{"truncated receipt", "", "/v1/videos/generations", `{"request_id":`, 502},
		{"numeric receipt", "", "/v1/videos/generations", `{"request_id":123}`, 502},
		{"missing receipt", "", "/v1/videos/generations", `{}`, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := seedanceTestRouter(t, "https://api.x.ai", "mock", "alias")
			router.POST("/v1/videos", middleware.TokenAuth(), middleware.Distribute(), RelayTask)
			common.RetryTimes = 1
			ch, err := model.GetChannelById(20, true)
			require.NoError(t, err)
			ch.Type = constant.ChannelTypeXai
			mapping := `{"alias":"grok-imagine-video"}`
			ch.ModelMapping = &mapping
			require.NoError(t, model.DB.Save(ch).Error)
			ch.Id = 21
			require.NoError(t, model.DB.Create(ch).Error)
			createConfigurableResourceAbility(t, model.DB, 21, "alias", true, 0)
			client := service.GetHttpClient()
			original := client.Transport
			t.Cleanup(func() { client.Transport = original })
			posts := 0
			client.Transport = arkLiveTransport(func(req *http.Request) (*http.Response, error) {
				posts++
				require.Equal(t, tc.path, req.URL.Path)
				body, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.Equal(t, "grok-imagine-video", gjson.GetBytes(body, "model").Str)
				return tokenStackTestResponse(tc.receipt), nil
			})
			body := `{"model":"alias","prompt":"scene"}`
			if tc.action != "" {
				body = fmt.Sprintf(`{"model":"alias","prompt":"scene","metadata":{"action":%q,"video":{"url":"https://media.invalid/source.mp4"}}}`, tc.action)
			}
			res := seedanceCall(router, "POST", "/v1/videos", body, 1)
			require.Equal(t, tc.status, res.Code, res.Body.String())
			require.Equal(t, 1, posts)
			if tc.status == 502 {
				require.Equal(t, "task_submission_unconfirmed", gjson.GetBytes(res.Body.Bytes(), "code").Str)
			}
		})
	}
}
