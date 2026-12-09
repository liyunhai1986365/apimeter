package controller

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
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
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func submissionTestRouter(t *testing.T, name string, kind int, key string, second bool) *gin.Engine {
	t.Helper()
	r := seedanceTestRouter(t, "https://provider.invalid", key, name)
	r.POST("/v1/videos", middleware.TokenAuth(), middleware.Distribute(), RelayTask)
	r.GET("/v1/videos/:task_id", middleware.TokenAuth(), middleware.DistributeVideoTaskFetch(), RelayTaskFetch)
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	ch.Type = kind
	require.NoError(t, model.DB.Save(ch).Error)
	if second {
		ch.Id = 21
		require.NoError(t, model.DB.Create(ch).Error)
		createConfigurableResourceAbility(t, model.DB, 21, name, true, 0)
		common.RetryTimes = 1
	}
	oldE, oldC := constant.ErrorLogEnabled, common.LogConsumeEnabled
	constant.ErrorLogEnabled, common.LogConsumeEnabled = true, true
	t.Cleanup(func() { constant.ErrorLogEnabled, common.LogConsumeEnabled = oldE, oldC })
	return r
}

func useSubmissionTransport(t *testing.T, f arkLiveTransport) {
	t.Helper()
	client := service.GetHttpClient()
	old := client.Transport
	t.Cleanup(func() { client.Transport = old })
	client.Transport = f
}

func submissionTestBalances(t *testing.T) (w, k int, tasks, consumes, failures int64) {
	t.Helper()
	var u model.User
	var token model.Token
	require.NoError(t, model.DB.First(&u, 1).Error)
	require.NoError(t, model.DB.First(&token, 1).Error)
	require.NoError(t, model.DB.Model(&model.Task{}).Count(&tasks).Error)
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("type = ?", model.LogTypeConsume).Count(&consumes).Error)
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("type = ?", model.LogTypeError).Count(&failures).Error)
	return u.Quota, token.RemainQuota, tasks, consumes, failures
}

func TestVideoSubmissionPersistenceFailure(t *testing.T) {
	r := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "demo", false)
	var posts int
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		posts++
		return tokenStackTestResponse(`{"task_id":"provider-job","state":"created"}`), nil
	})
	trigger := "CREATE TRIGGER review_fail_insert BEFORE INSERT ON tasks FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'test insert failure'"
	if model.DB.Dialector.Name() == "sqlite" {
		trigger = "CREATE TRIGGER review_fail_insert BEFORE INSERT ON tasks BEGIN SELECT RAISE(ABORT, 'test insert failure'); END"
	}
	require.NoError(t, model.DB.Exec(trigger).Error)
	constant.ErrorLogEnabled = false
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"viduq3-pro","prompt":"scene"}`, 1)
	id := gjson.Get(res.Body.String(), "id").String()
	require.Empty(t, id)
	require.Equal(t, 500, res.Code)
	require.Equal(t, model.TaskPersistenceFailed, gjson.Get(res.Body.String(), "code").Str)
	require.Equal(t, 1, posts)
	w, k, n, c, _ := submissionTestBalances(t)
	require.Equal(t, 9999500, w)
	require.Equal(t, w, k)
	require.Zero(t, n)
	require.Zero(t, c)
	issue := submissionByRequest(t, model.DB, res.Header().Get(common.RequestIdKey))
	require.Equal(t, model.TaskPersistenceFailed, issue.Status)
	require.Equal(t, "provider-job", issue.UpstreamTaskID)
	require.Equal(t, 500, issue.ReservedQuota)
	require.Equal(t, 20, issue.ChannelID)
	require.Equal(t, 1, issue.UserID)
	require.Equal(t, 1, issue.TokenID)
}

func failTokenRefundUpdates(t *testing.T) {
	t.Helper()
	trigger := "CREATE TRIGGER review_fail_token_refund BEFORE UPDATE ON tokens FOR EACH ROW BEGIN IF NEW.remain_quota > OLD.remain_quota THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'refund failure'; END IF; END"
	if model.DB.Dialector.Name() == "sqlite" {
		trigger = "CREATE TRIGGER review_fail_token_refund BEFORE UPDATE OF remain_quota ON tokens WHEN NEW.remain_quota > OLD.remain_quota BEGIN SELECT RAISE(ABORT, 'refund failure'); END"
	}
	require.NoError(t, model.DB.Exec(trigger).Error)
}

func TestVideoSubmissionRefundRecovery(t *testing.T) {
	r := submissionTestRouter(t, "kling-4.0", constant.ChannelTypeKling, "demo", false)
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		resp := tokenStackTestResponse(`{"code":1201,"message":"invalid parameters"}`)
		resp.StatusCode = http.StatusAccepted
		return resp, nil
	})
	failTokenRefundUpdates(t)
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"kling-4.0","prompt":"scene"}`, 1)
	require.NoError(t, model.DB.Exec("DROP TRIGGER review_fail_token_refund").Error)
	requestID := res.Header().Get(common.RequestIdKey)
	w, k, n, c, _ := submissionTestBalances(t)
	require.Equal(t, 500, res.Code)
	require.Equal(t, "task_billing_failed", gjson.Get(res.Body.String(), "code").Str)
	require.Equal(t, 9999500, w)
	require.Equal(t, w, k)
	require.Zero(t, n)
	require.Zero(t, c)
	issue := submissionByRequest(t, model.DB, requestID)
	require.Equal(t, model.TaskRefundPending, issue.Status)
	require.NoError(t, submissionTestRows(model.DB).Where("locked_by = ?", issue.RequestID).UpdateColumn("updated_at", 0).Error)
	require.True(t, model.HasPendingTaskRefunds())
	service.RunTaskPollingOnce(t.Context(), nil)
	require.NoError(t, model.RefundTaskSubmission(t.Context(), requestID))
	w, k, _, _, _ = submissionTestBalances(t)
	require.Equal(t, 10000000, w)
	require.Equal(t, w, k)
	issue = submissionByRequest(t, model.DB, issue.RequestID)
	require.Equal(t, model.TaskRefunded, issue.Status)
}

func vertexTestCredentials(t *testing.T) string {
	t.Helper()
	pk, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(pk)
	require.NoError(t, err)
	keyMaterial := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	key, err := common.Marshal(map[string]string{"private_key": string(keyMaterial), "client_email": "demo@example.invalid", "project_id": "demo"})
	require.NoError(t, err)
	return string(key)
}

func TestVideoSubmissionTruncatedOmniReceipt(t *testing.T) {
	const name = "gemini-omni-1.2-flash"
	r := submissionTestRouter(t, name, constant.ChannelTypeVertexAi, vertexTestCredentials(t), true)
	jobs := 0
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "www.googleapis.com" {
			return tokenStackTestResponse(`{"access_token":"demo","expires_in":3600}`), nil
		}
		require.True(t, strings.HasSuffix(req.URL.Path, "/interactions"), req.URL.Path)
		jobs++
		if jobs == 1 {
			return tokenStackTestResponse(`{"id":`), nil
		}
		return tokenStackTestResponse(`{"id":"job-second"}`), nil
	})
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"gemini-omni-1.2-flash","prompt":"scene","seconds":"8"}`, 1)
	w, k, n, c, e := submissionTestBalances(t)
	require.Equal(t, 502, res.Code)
	require.Equal(t, model.TaskSubmissionUnconfirmed, gjson.Get(res.Body.String(), "code").Str)
	require.Equal(t, 1, jobs)
	require.Equal(t, 9999500, w)
	require.Equal(t, w, k)
	require.Zero(t, n)
	require.Zero(t, c)
	require.EqualValues(t, 1, e)
}

func TestVideoSubmissionInvalidParameters(t *testing.T) {
	for _, tc := range []struct {
		name, seconds string
		channel       int
	}{
		{"gemini-omni-1.2-flash", "2", constant.ChannelTypeVertexAi},
		{"MiniMax-H3", "2", constant.ChannelTypeMiniMax},
		{"viduq3-pro", "60", constant.ChannelTypeVidu},
		{"grok-imagine-video", "16", constant.ChannelTypeXai},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := submissionTestRouter(t, tc.name, tc.channel, "{}", true)
			if tc.channel == constant.ChannelTypeXai {
				require.NoError(t, model.DB.Model(&model.Channel{}).Where("id IN ?", []int{20, 21}).Update("base_url", "https://api.x.ai").Error)
			}
			useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
				t.Fatal("invalid model parameters reached the upstream")
				return nil, nil
			})
			payload := fmt.Sprintf(`{"model":%q,"seconds":%q,"prompt":"scene"}`, tc.name, tc.seconds)
			res := seedanceCall(router, "POST", "/v1/videos", payload, 1)
			require.Equal(t, http.StatusBadRequest, res.Code, res.Body.String())
			require.Equal(t, "invalid_request", gjson.Get(res.Body.String(), "code").Str)
			wallet, token, tasks, charges, failures := submissionTestBalances(t)
			require.Equal(t, 10000000, wallet)
			require.Equal(t, wallet, token)
			require.Zero(t, tasks)
			require.Zero(t, charges)
			require.Zero(t, failures)
			var issues int64
			require.NoError(t, submissionTestRows(model.DB).Count(&issues).Error)
			require.Zero(t, issues)
		})
	}
}

func TestVideoSubmissionLostTransportReceipt(t *testing.T) {
	r := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "demo", true)
	jobs := 0
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.NotEmpty(t, raw)
		jobs++
		return nil, io.ErrUnexpectedEOF
	})
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"viduq3-pro","prompt":"scene"}`, 1)
	w, k, n, c, _ := submissionTestBalances(t)
	require.Equal(t, 502, res.Code)
	require.Equal(t, model.TaskSubmissionUnconfirmed, gjson.Get(res.Body.String(), "code").Str)
	require.Equal(t, 1, jobs)
	require.Equal(t, 9999500, w)
	require.Equal(t, w, k)
	require.Zero(t, n)
	require.Zero(t, c)
	issue := submissionByRequest(t, model.DB, res.Header().Get(common.RequestIdKey))
	require.Equal(t, model.TaskSubmissionUnconfirmed, issue.Status)
	require.Equal(t, 500, issue.ReservedQuota)
}

func TestVideoSubmissionLostHTTPReceipt(t *testing.T) {
	var posts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		posts.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer upstream.Close()
	router := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "demo", false)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("base_url", upstream.URL).Error)
	body := `{"model":"viduq3-pro","prompt":"scene"}`
	res := seedanceCall(router, "POST", "/v1/videos", body, 1)
	require.Equal(t, 502, res.Code, res.Body.String())
	require.EqualValues(t, 1, posts.Load())
	w, k, _, _, _ := submissionTestBalances(t)
	require.Equal(t, 9999500, w)
	require.Equal(t, w, k)
	upstream.Close()
	res = seedanceCall(router, "POST", "/v1/videos", body, 1)
	require.Equal(t, "do_request_failed", gjson.Get(res.Body.String(), "code").Str)
	w, k, _, _, _ = submissionTestBalances(t)
	require.Equal(t, 9999500, w)
	require.Equal(t, w, k)
}

func TestVideoSubmissionScopedSandReceipt(t *testing.T) {
	r := sandTestRouter(t, "https://sand.invalid")
	db := model.DB
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 2).Update("user_id", 1).Error)
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	ch.Id = 21
	ch.Key = "demo-other-account"
	require.NoError(t, db.Create(ch).Error)
	createConfigurableResourceAbility(t, db, 21, relaycommon.MagiModel, true, 0)
	var submissions int
	var polledAccount string
	completed := false
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.Method == "POST" {
			submissions++
			resp := tokenStackTestResponse(`{"code":"service_unavailable","details":{"generation_id":"9753"}}`)
			resp.StatusCode = 503
			return resp, nil
		}
		polledAccount = req.Header.Get("Authorization")
		if completed {
			body := fmt.Sprintf(`{"id":"9753","status":"succeeded","output":{"videoUrl":"https://cdn.example.test/%s"}}`, strings.TrimPrefix(polledAccount, "Bearer "))
			return tokenStackTestResponse(body), nil
		}
		return tokenStackTestResponse(`{"id":"9753","status":"running"}`), nil
	})
	path := relaycommon.SandGenerationsPath
	a := seedanceCall(r, "POST", path, sandTestRequest, 1)
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", 20).Update("enabled", false).Error)
	b := seedanceCall(r, "POST", path, sandTestRequest, 2)
	var rows []model.Task
	require.NoError(t, db.Order("id").Find(&rows).Error)
	require.Equal(t, 503, a.Code)
	require.Equal(t, 503, b.Code)
	require.Equal(t, 2, submissions)
	require.Len(t, rows, 2)
	for _, tc := range []struct {
		token int
		key   string
	}{{1, "sand-test-key"}, {2, "demo-other-account"}} {
		for _, entry := range []string{path, relaycommon.SandArkTasksPath, "/v1/videos"} {
			polledAccount = ""
			read := seedanceCall(r, "GET", entry+"/9753", "", tc.token)
			require.Equal(t, 200, read.Code, read.Body.String())
			require.Equal(t, "Bearer "+tc.key, polledAccount)
		}
		task, exists, err := service.FindVideoTask(1, tc.token, "9753", true)
		require.NoError(t, err)
		require.True(t, exists)
		require.Equal(t, tc.token, task.TokenId)
	}
	completed = true
	require.NoError(t, db.Model(&model.Task{}).Where("task_id = ?", "9753").Update("status", model.TaskStatusSuccess).Error)
	cdn := service.GetSSRFProtectedHTTPClient()
	oldTransport := cdn.Transport
	t.Cleanup(func() { cdn.Transport = oldTransport })
	cdn.Transport = arkLiveTransport(func(req *http.Request) (*http.Response, error) {
		return tokenStackTestResponse(req.URL.Path), nil
	})
	for _, tc := range []struct {
		token    int
		expected string
	}{{1, "/sand-test-key"}, {2, "/demo-other-account"}} {
		res := seedanceCall(r, "GET", "/v1/videos/9753/content", "", tc.token)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		require.Equal(t, tc.expected, res.Body.String())
	}
	require.NoError(t, db.Model(&model.Task{}).Where("token_id = ?", 2).Update("token_id", 1).Error)
	_, _, err = service.FindVideoTask(1, 1, "9753", false)
	require.ErrorIs(t, err, model.ErrAmbiguousVideoTask)
	for _, path := range []string{path + "/9753", "/v1/videos/9753/content"} {
		res := seedanceCall(r, "GET", path, "", 1)
		require.Equal(t, http.StatusConflict, res.Code, res.Body.String())
	}
}

func TestVideoSubmissionFinalRejectionLogs(t *testing.T) {
	r := submissionTestRouter(t, "kling-4.0", constant.ChannelTypeKling, "demo", true)
	calls := 0
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			resp := tokenStackTestResponse(`{"error":"busy"}`)
			resp.StatusCode = 429
			return resp, nil
		}
		resp := tokenStackTestResponse(`{"code":1201,"message":"parameters rejected by supplier"}`)
		resp.StatusCode = http.StatusAccepted
		return resp, nil
	})
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"kling-4.0","prompt":"scene"}`, 1)
	admin, _, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 0, "", "", "")
	require.NoError(t, err)
	user, _, err := model.GetUserLogs(1, model.LogTypeError, 0, 0, "", "", 0, 10, "", "", "", "", nil)
	require.NoError(t, err)
	statuses := func(rows []*model.Log) []int64 {
		var codes []int64
		for _, l := range rows {
			codes = append(codes, gjson.Get(l.Other, "status_code").Int())
		}
		return codes
	}
	require.Equal(t, 400, res.Code)
	require.Equal(t, 2, calls)
	require.Equal(t, []int64{400, 429}, statuses(admin))
	require.Equal(t, []int64{400}, statuses(user))
}

func TestVideoSubmissionLegacySandReceipt(t *testing.T) {
	const endpoint = "https://sand.invalid"
	r := sandTestRouter(t, endpoint)
	n := 0
	useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
		n++
		if n == 1 {
			resp := tokenStackTestResponse(`{"id":"10001"}`)
			resp.StatusCode = 202
			return resp, nil
		}
		resp := tokenStackTestResponse(`{"code":"service_unavailable","details":{"generation_id":"9754"}}`)
		resp.StatusCode = 503
		return resp, nil
	})
	path := relaycommon.SandGenerationsPath
	require.Equal(t, 202, seedanceCall(r, "POST", path, sandTestRequest, 1).Code)
	// The first upgrade already processed the first receipt. A rolled-back
	// node then writes another task without the registry before upgrading again.
	require.NoError(t, model.BackfillSandTaskReceipts())
	legacy := &model.Task{ChannelId: 20, UserId: 1, TokenId: 1, TaskID: "task_legacy_second", PrivateData: model.TaskPrivateData{MagiProfileID: relaycommon.OfficialMagiProfileID, Key: "sand-test-key", UpstreamTaskID: "9754"}}
	require.NoError(t, legacy.Insert())
	require.NoError(t, model.BackfillSandTaskReceipts())
	w0, _, _, _, _ := submissionTestBalances(t)
	rr := seedanceCall(r, "POST", path, sandTestRequest, 1)
	var rows []model.Task
	require.NoError(t, model.DB.Find(&rows).Error)
	matches := 0
	for _, row := range rows {
		if row.GetUpstreamTaskID() == "9754" {
			matches++
		}
	}
	w1, _, _, _, _ := submissionTestBalances(t)
	require.Equal(t, 503, rr.Code)
	require.Equal(t, 1, matches)
	require.Equal(t, w0, w1)
}

func TestVideoSubmissionSandEndpointSnapshot(t *testing.T) {
	const base = "https://sand.invalid"
	r := sandTestRouter(t, base+"/old")
	chCalls := []string{}
	completed := false
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		chCalls = append(chCalls, req.URL.Path)
		if req.Method == "POST" {
			resp := tokenStackTestResponse(`{"id":"9855"}`)
			resp.StatusCode = 202
			return resp, nil
		}
		if completed && strings.HasPrefix(req.URL.Path, "/old/") {
			return tokenStackTestResponse(`{"id":"9855","status":"succeeded","output":{"videoUrl":"https://cdn.example.test/result"}}`), nil
		}
		if strings.HasPrefix(req.URL.Path, "/old/") {
			id := req.URL.Path[strings.LastIndexByte(req.URL.Path, '/')+1:]
			return tokenStackTestResponse(fmt.Sprintf(`{"id":%q,"status":"running"}`, id)), nil
		}
		resp := tokenStackTestResponse(`{"code":"generation_not_found"}`)
		resp.StatusCode = 404
		return resp, nil
	})
	path := relaycommon.SandGenerationsPath
	submitted := seedanceCall(r, "POST", path, sandTestRequest, 1)
	require.Equal(t, 202, submitted.Code, submitted.Body.String())
	uri := path + "/" + gjson.Get(submitted.Body.String(), "id").String()
	var current model.Task
	require.NoError(t, model.DB.First(&current).Error)
	legacy := current
	legacy.ID, legacy.TaskID, legacy.PrivateData.UpstreamTaskID, legacy.PrivateData.SandBaseURL = 0, "7654", "9854", ""
	require.NoError(t, model.DB.Create(&legacy).Error)
	require.NoError(t, model.BackfillSandTaskReceipts())
	first := seedanceCall(r, "GET", uri, "", 1)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("base_url", base+"/new").Error)
	after := seedanceCall(r, "GET", uri, "", 1)
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	require.Equal(t, 200, first.Code)
	require.Equal(t, 200, after.Code)
	require.Contains(t, chCalls[len(chCalls)-1], "/old/")
	legacyAfter := seedanceCall(r, "GET", path+"/9854", "", 1)
	require.Equal(t, http.StatusOK, legacyAfter.Code, legacyAfter.Body.String())
	require.Contains(t, chCalls[len(chCalls)-1], "/old/")
	require.True(t, strings.HasSuffix(chCalls[len(chCalls)-1], "/9854"))
	service.RunTaskPollingOnce(t.Context(), nil)
	require.Contains(t, chCalls[len(chCalls)-1], "/old/")
	completed = true
	channel, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	link, err := configurable.FetchSandVideoURL(t.Context(), channel, &task)
	require.NoError(t, err)
	require.Equal(t, "https://cdn.example.test/result", link)
	require.Contains(t, chCalls[len(chCalls)-1], "/old/")

}

func TestVideoSubmissionSubscriptionRefundWithExtraReservation(t *testing.T) {
	db := openConfigurableResourceTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.UserSubscription{}, &model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
	plan := model.SubscriptionPlan{Title: "Video plan", Enabled: true}
	require.NoError(t, db.Create(&plan).Error)
	sub := model.UserSubscription{UserId: 1, PlanId: plan.Id, AmountTotal: 5000, AmountUsed: 100, Status: "active", EndTime: common.GetTimestamp() + 3600}
	require.NoError(t, db.Create(&sub).Error)
	token := model.Token{UserId: 1, Key: "video-test-key", RemainQuota: 4000}
	require.NoError(t, db.Create(&token).Error)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 20},
		TaskRelayInfo: &relaycommon.TaskRelayInfo{DurableSubmission: true}, UserId: 1, TokenId: token.Id, TokenKey: token.Key,
		RequestId: common.NewRequestId(), ForcePreConsume: true, TokenUserSubscriptionId: sub.Id, BillingSource: service.BillingSourceSubscription}
	session, apiErr := service.NewBillingSession(c, info, 500)
	require.Nil(t, apiErr)
	require.NoError(t, session.Reserve(1500))
	failTokenRefundUpdates(t)
	require.Error(t, session.RefundNow(c))
	require.True(t, session.NeedsRefund())
	check := func(used int64, remain int, status string) {
		t.Helper()
		require.NoError(t, db.First(&sub, sub.Id).Error)
		require.Equal(t, used, sub.AmountUsed)
		require.NoError(t, db.First(&token, token.Id).Error)
		require.Equal(t, remain, token.RemainQuota)
		require.Equal(t, 4000-remain, token.UsedQuota)
		var record model.SubscriptionPreConsumeRecord
		require.NoError(t, db.Where("request_id = ?", info.RequestId).Take(&record).Error)
		require.Equal(t, status, record.Status)
	}
	check(1600, 2500, "consumed")
	require.NoError(t, db.Exec("DROP TRIGGER review_fail_token_refund").Error)
	require.NoError(t, session.RefundNow(c))
	require.False(t, session.NeedsRefund())
	const attempts = 6
	done := make(chan error, attempts)
	for range attempts {
		go func() { done <- model.RefundTaskSubmission(t.Context(), info.RequestId) }()
	}
	for range attempts {
		require.NoError(t, <-done)
	}
	check(100, 4000, "refunded")
}

func TestVideoSubmissionPollingEligibility(t *testing.T) {
	db := openConfigurableResourceTestDB(t)
	now := common.GetTimestamp()
	for _, row := range []model.Task{{TaskID: "recent", Status: model.TaskStatusInProgress, PrivateData: model.TaskPrivateData{PendingVideoSettlement: &model.VideoSettlement{}}, UpdatedAt: now}, {TaskID: "old", Status: model.TaskStatusInProgress, PrivateData: model.TaskPrivateData{PendingVideoSettlement: &model.VideoSettlement{}}, UpdatedAt: now - 90},
		{TaskID: "legacy", Status: "OLD_PENDING", UpdatedAt: now - 120}, {TaskID: "finished", Status: model.TaskStatusSuccess, UpdatedAt: now - 150},
		{TaskID: "tie", Status: model.TaskStatusQueued, UpdatedAt: now - 90}} {
		require.NoError(t, db.Create(&row).Error)
	}
	require.NoError(t, db.Exec("INSERT INTO tasks(task_id,status,updated_at) VALUES(?,NULL,?)", "legacy-null", now-180).Error)
	require.True(t, model.HasUnfinishedSyncTasks())
	var ids []string
	for _, task := range model.GetAllUnFinishSyncTasks(4) {
		ids = append(ids, task.TaskID)
	}
	require.Equal(t, []string{"legacy-null", "legacy", "old", "tie"}, ids)
}

func TestVideoSubmissionSandLegacyConcurrentCommit(t *testing.T) {
	db := openConfigurableResourceTestDB(t)
	if db.Dialector.Name() != "mysql" {
		t.Skip("requires concurrent InnoDB transactions")
	}
	newTask := func(public, upstream string) *model.Task {
		return &model.Task{TaskID: public, UserId: 1, ChannelId: 20, TokenId: 1, TokenName: "demo",
			PrivateData: model.TaskPrivateData{MagiProfileID: relaycommon.OfficialMagiProfileID, SandBaseURL: "https://sand.invalid", UpstreamTaskID: upstream, Key: "demo"}}
	}
	legacy := newTask("old-public", "95")
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	require.NoError(t, tx.Create(legacy).Error)
	// A higher auto-increment ID becomes visible while the first is uncommitted.
	require.NoError(t, db.Create(newTask("another", "96")).Error)
	done := make(chan error, 1)
	go func() { done <- model.BackfillSandTaskReceipts() }()
	select {
	case err := <-done:
		t.Fatalf("backfill passed an uncommitted legacy row: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	require.NoError(t, tx.Commit().Error)
	require.NoError(t, <-done)
	owner, err := model.InsertSandTask(newTask("new-public", "95"))
	require.NoError(t, err)
	require.NotNil(t, owner)
	require.Equal(t, legacy.ID, owner.ID)
	fetched, ok, err := model.GetNumericVideoTask(1, 1, "95", false)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, legacy.ID, fetched.ID)
}
