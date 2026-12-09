package controller

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"golang.org/x/net/http/httpguts"
)

func useTaskTestRedis(t *testing.T, database int) {
	t.Helper()
	addr := os.Getenv("TASK_TEST_REDIS_ADDR")
	if addr == "" {
		addr = miniredis.RunT(t).Addr()
	}
	client := redis.NewClient(&redis.Options{Addr: addr, DB: database})
	savedRedis, savedRDB := common.RedisEnabled, common.RDB
	common.RedisEnabled, common.RDB = true, client
	t.Cleanup(func() { common.RedisEnabled, common.RDB = savedRedis, savedRDB; _ = client.Close() })
}

func TestTaskLifecycleLowerQuoteSettlement(t *testing.T) {
	const name = "alias"
	posts := 0
	r := tokenStackTestRouter(t, name, "doubao-seedance-2-5-260628", func(req *http.Request) (*http.Response, error) {
		posts++
		if posts == 1 {
			res := tokenStackTestResponse(`{"error":{"code":"model_not_found"}}`)
			res.StatusCode = 429
			return res, nil
		}
		return tokenStackTestResponse(`{"id":"job-accepted"}`), nil
	})
	oldLog := common.LogConsumeEnabled
	common.LogConsumeEnabled = true
	t.Cleanup(func() { common.LogConsumeEnabled = oldLog })
	common.RetryTimes = 1
	tokenStackTestPrice(t, name, `param("tokenstack.duration")==nil ? 20 : 400000`)
	db := model.DB
	backup, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	backup.Id = 21
	backup.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "doubao-seedance-2"}})
	require.NoError(t, db.Create(backup).Error)
	createConfigurableResourceAbility(t, db, 21, name, true, 0)
	useTaskTestRedis(t, 0)
	var original model.Token
	require.NoError(t, db.First(&original, 1).Error)
	checkCache := func(balance int) {
		t.Helper()
		wallet, err := model.GetUserCache(1)
		require.NoError(t, err)
		require.Equal(t, balance, wallet.Quota)
		key, err := model.GetTokenByKey(original.Key, false)
		require.NoError(t, err)
		require.Equal(t, balance, key.RemainQuota)
	}
	checkCache(10000000)
	failTokenRefundUpdates(t)
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"alias","prompt":"scene"}`, 1)
	require.Equal(t, 200, res.Code, res.Body.String())
	require.Equal(t, 2, posts)
	var task model.Task
	require.NoError(t, db.First(&task).Error)
	require.EqualValues(t, model.TaskStatusInProgress, task.Status)
	require.True(t, task.PrivateData.SubmissionPending)
	w, k, rows, logs, _ := submissionTestBalances(t)
	require.Equal(t, 9800000, w)
	checkCache(w)
	require.Equal(t, w, k)
	require.EqualValues(t, 1, rows)
	require.Zero(t, logs)
	issue := submissionByRequest(t, db, res.Header().Get(common.RequestIdKey))
	require.Equal(t, model.TaskChargePending, issue.Status)
	require.Equal(t, task.TaskID, issue.PublicTaskID)
	require.NoError(t, db.Exec("DROP TRIGGER review_fail_token_refund").Error)
	require.NoError(t, submissionTestRows(db).Where("locked_by = ?", issue.RequestID).UpdateColumn("updated_at", 0).Error)
	for range 2 {
		require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
	}
	require.NoError(t, db.First(&task, task.ID).Error)
	require.EqualValues(t, model.TaskStatusNotStart, task.Status)
	require.Equal(t, 10, task.Quota)
	issue = submissionByRequest(t, db, issue.RequestID)
	require.Equal(t, model.TaskChargeSettled, issue.Status)
	w, k, rows, logs, _ = submissionTestBalances(t)
	require.Equal(t, 9999990, w)
	checkCache(w)
	require.Equal(t, w, k)
	require.EqualValues(t, 1, rows)
	require.EqualValues(t, 1, logs)
	var log model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).First(&log).Error)
	require.Equal(t, 10, log.Quota)
	require.Equal(t, task.TaskID, gjson.Get(log.Other, "task_id").Str)
	var user model.User
	require.NoError(t, db.First(&user, 1).Error)
	require.Equal(t, 1, user.RequestCount)
	require.Equal(t, 10, user.UsedQuota)
}

const klingLifecyclePath = "/kling/text-to-video/kling-3.0-turbo"

func klingLifecycleRouter(t *testing.T, response string) *gin.Engine {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, response)
	}))
	t.Cleanup(server.Close)
	r := seedanceTestRouter(t, server.URL, "unit-key", "kling-3.0-turbo")
	db := model.DB
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	ch.Type = constant.ChannelTypeConfigurable
	ch.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "kling-video"}})
	require.NoError(t, db.Save(ch).Error)
	r.POST(klingLifecyclePath, middleware.ConfigurableResource("", ""), middleware.TokenAuth(), RelayConfigurableResource)
	old := common.LogConsumeEnabled
	common.LogConsumeEnabled = true
	t.Cleanup(func() { common.LogConsumeEnabled = old })
	return r
}

func TestTaskLifecycleKlingResourcePersistence(t *testing.T) {
	r := klingLifecycleRouter(t, `{"code":0,"message":"SUCCEED","data":{"id":"80001","status":"submitted"}}`)
	db := model.DB
	sql := "CREATE TRIGGER audit_task_insert BEFORE INSERT ON tasks FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'test insert failure'"
	if db.Dialector.Name() == "sqlite" {
		sql = "CREATE TRIGGER audit_task_insert BEFORE INSERT ON tasks BEGIN SELECT RAISE(ABORT,'test insert failure'); END"
	}
	require.NoError(t, db.Exec(sql).Error)
	res := seedanceCall(r, "POST", klingLifecyclePath, `{"prompt":"movie","settings":{"duration":3}}`, 1)
	w, k, n, c, _ := submissionTestBalances(t)
	require.Equal(t, 500, res.Code, res.Body.String())
	require.Empty(t, gjson.GetBytes(res.Body.Bytes(), "data.id").Str)
	require.Zero(t, n)
	require.Zero(t, c)
	require.Equal(t, 9999500, w)
	require.Equal(t, w, k)
	issue := submissionByRequest(t, db, res.Header().Get(common.RequestIdKey))
	require.Equal(t, model.TaskPersistenceFailed, issue.Status)
	require.Equal(t, "80001", issue.UpstreamTaskID)
	require.NotEmpty(t, issue.PublicTaskID)
}

func TestTaskLifecycleKlingNativeReceipts(t *testing.T) {
	for _, tc := range []struct {
		name, body          string
		status, held, tasks int
	}{
		{"rejection with null ID", `{"code":1201,"message":"invalid","data":{"id":null}}`, 200, 0, 0},
		{"rejection with blank ID", `{"code":1201,"message":"invalid","data":{"id":" "}}`, 200, 0, 0},
		{"object ID with unrelated outer ID", `{"code":0,"id":"outer-request","data":{"id":{}}}`, 502, 500, 0},
		{"fractional ID", `{"code":0,"data":{"id":0.5}}`, 502, 500, 0},
		{"exact numeric ID", `{"code":0,"data":{"id":901349125802336344,"status":"submitted"}}`, 200, 500, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := klingLifecycleRouter(t, tc.body)
			res := seedanceCall(r, "POST", klingLifecyclePath, `{"prompt":"movie"}`, 1)
			require.Equal(t, tc.status, res.Code, res.Body.String())
			wallet, token, tasks, consumes, _ := submissionTestBalances(t)
			require.Equal(t, 10000000-tc.held, wallet)
			require.Equal(t, wallet, token)
			require.EqualValues(t, tc.tasks, tasks)
			require.EqualValues(t, tc.tasks, consumes)
			if tc.status == http.StatusOK {
				require.JSONEq(t, tc.body, res.Body.String())
			}
			if tasks == 1 {
				var task model.Task
				require.NoError(t, model.DB.First(&task).Error)
				require.Equal(t, "901349125802336344", task.GetUpstreamTaskID())
			}
		})
	}
}

func TestTaskLifecycleKlingInlineRefundRecovery(t *testing.T) {
	const raw = `{"code":0,"data":{"id":901349125802336344,"status":"failed","result_url":"https://media.invalid/output"}}`
	r := klingLifecycleRouter(t, raw)
	seedancePollingFixture(t, true, 0)
	failTokenRefundUpdates(t)
	res := seedanceCall(r, "POST", klingLifecyclePath, `{"prompt":"movie"}`, 1)
	require.Equal(t, http.StatusAccepted, res.Code, res.Body.String())
	require.NotContains(t, res.Body.String(), "media.invalid")
	require.Equal(t, "901349125802336344", gjson.GetBytes(res.Body.Bytes(), "data.id").Raw)
	require.Equal(t, "submitted", gjson.GetBytes(res.Body.Bytes(), "data.status").Str)
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	require.Equal(t, "/v1/videos/"+task.TaskID, res.Header().Get("Location"))
	require.EqualValues(t, model.TaskStatusInProgress, task.Status)
	require.NotNil(t, task.PrivateData.PendingVideoSettlement)
	require.Empty(t, task.Data)
	require.Equal(t, 500, task.Quota)
	wallet, token, tasks, consumes, _ := submissionTestBalances(t)
	require.Equal(t, 9999500, wallet)
	require.Equal(t, wallet, token)
	require.EqualValues(t, 1, tasks)
	require.EqualValues(t, 1, consumes)
	require.NoError(t, model.DB.Exec("DROP TRIGGER review_fail_token_refund").Error)
	require.NoError(t, model.DB.Model(&task).UpdateColumn("updated_at", 1).Error)
	service.RunTaskPollingOnce(t.Context(), nil)
	service.RunTaskPollingOnce(t.Context(), nil)
	task = model.Task{}
	require.NoError(t, model.DB.First(&task).Error)
	require.EqualValues(t, model.TaskStatusFailure, task.Status)
	require.Nil(t, task.PrivateData.PendingVideoSettlement)
	require.Zero(t, task.Quota)
	wallet, token, _, _, _ = submissionTestBalances(t)
	require.Equal(t, 10000000, wallet)
	require.Equal(t, wallet, token)
	var refunds int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("type = ?", model.LogTypeRefund).Count(&refunds).Error)
	require.EqualValues(t, 1, refunds)
}

func TestTaskLifecycleNativeRetrySharesSubscription(t *testing.T) {
	const name = "kling-3.0-turbo"
	preserveSmartRetryTestConfiguration(t)
	r := klingLifecycleRouter(t, "")
	db := model.DB
	require.NoError(t, db.AutoMigrate(&model.RoutingStrategySnapshot{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
	strategy := model.RoutingStrategies()[0]
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"default","backup":"backup"}`))
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["default","backup"]`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"backup":3}`))
	require.NoError(t, model.UpsertRoutingStrategySnapshot(&model.RoutingStrategySnapshot{Strategy: strategy, UserGroup: "default", Groups: `["default","backup"]`, Scores: "{}", Config: "{}"}))
	plan := model.SubscriptionPlan{Title: "Video", Enabled: true}
	require.NoError(t, db.Create(&plan).Error)
	sub := model.UserSubscription{UserId: 1, PlanId: plan.Id, AmountTotal: 10000, AmountUsed: 100, Status: "active", EndTime: common.GetTimestamp() + 3600}
	require.NoError(t, db.Create(&sub).Error)
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 1).Updates(map[string]any{
		"group": "auto", "group_policy": `{"type":"routing_strategy","strategy":"` + strategy + `"}`,
		"billing_source": service.BillingSourceSubscription, "subscription_plan_id": plan.Id, "user_subscription_id": sub.Id,
	}).Error)
	backup, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	backup.Id, backup.Group, backup.Key = 21, "backup", "backup-unit-key"
	require.NoError(t, db.Create(backup).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "backup", Model: name, ChannelId: 21, Enabled: true}).Error)
	common.RetryTimes = 1
	var holds []int
	useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
		require.NoError(t, db.First(&sub, sub.Id).Error)
		var token model.Token
		require.NoError(t, db.First(&token, 1).Error)
		require.EqualValues(t, sub.AmountUsed-100, 10000000-token.RemainQuota)
		holds = append(holds, token.UsedQuota)
		if len(holds) == 1 {
			res := tokenStackTestResponse(`{"error":{"message":"busy"}}`)
			res.StatusCode = http.StatusTooManyRequests
			return res, nil
		}
		return tokenStackTestResponse(`{"code":0,"data":{"id":"backup-accepted","status":"submitted"}}`), nil
	})
	res := seedanceCall(r, "POST", klingLifecyclePath, `{"prompt":"movie"}`, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.Equal(t, []int{500, 1500}, holds)
	var records []model.SubscriptionPreConsumeRecord
	require.NoError(t, db.Find(&records).Error)
	require.Len(t, records, 1)
	require.Equal(t, "consumed", records[0].Status)
	wallet, token, tasks, consumes, _ := submissionTestBalances(t)
	require.Equal(t, 10000000, wallet)
	require.Equal(t, 9998500, token)
	require.EqualValues(t, 1, tasks)
	require.EqualValues(t, 1, consumes)
	require.NoError(t, db.First(&sub, sub.Id).Error)
	require.EqualValues(t, 1600, sub.AmountUsed)
}

func submitLifecycleXAI(t *testing.T, multi bool, handler arkLiveTransport) {
	t.Helper()
	const name = "grok-imagine-video"
	r := submissionTestRouter(t, name, constant.ChannelTypeXai, "one", false)
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	addr := "https://api.x.ai"
	ch.BaseURL = &addr
	if multi {
		ch.Key = "unit-a\nunit-b"
		ch.ChannelInfo.IsMultiKey = true
		ch.ChannelInfo.MultiKeyMode = constant.MultiKeyModeRandom
		ch.ChannelInfo.MultiKeySize = 2
	}
	require.NoError(t, model.DB.Save(ch).Error)
	oa, ol, ot := service.GetTaskAdaptorFunc, constant.TaskQueryLimit, constant.TaskTimeoutMinutes
	service.GetTaskAdaptorFunc = func(p constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(p) }
	constant.TaskQueryLimit, constant.TaskTimeoutMinutes = 10, 0
	t.Cleanup(func() { service.GetTaskAdaptorFunc, constant.TaskQueryLimit, constant.TaskTimeoutMinutes = oa, ol, ot })
	useSubmissionTransport(t, handler)
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"grok-imagine-video","prompt":"scene"}`, 1)
	require.Equal(t, 200, res.Code, res.Body.String())
}

func TestTaskLifecycleTemporaryVideoQueryError(t *testing.T) {
	queries := 0
	submitLifecycleXAI(t, false, func(req *http.Request) (*http.Response, error) {
		if req.Method == "POST" {
			return tokenStackTestResponse(`{"request_id":"submitted"}`), nil
		}
		queries++
		if queries == 1 {
			res := tokenStackTestResponse(`{"error":{"message":"temporary unavailable","code":"unavailable"}}`)
			res.StatusCode = 503
			return res, nil
		}
		return tokenStackTestResponse(`{"status":"done","video":{"url":"https://media.invalid/complete","duration":8}}`), nil
	})
	w0, _, _, _, _ := submissionTestBalances(t)
	service.RunTaskPollingOnce(t.Context(), nil)
	var waiting model.Task
	require.NoError(t, model.DB.First(&waiting).Error)
	require.NotEqualValues(t, model.TaskStatusFailure, waiting.Status)
	service.RunTaskPollingOnce(t.Context(), nil)
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	w, k, _, _, _ := submissionTestBalances(t)
	require.Equal(t, 2, queries)
	require.EqualValues(t, model.TaskStatusSuccess, task.Status)
	require.Equal(t, w0, w)
	require.Equal(t, w, k)
	require.Equal(t, 10000000-w, task.Quota)
	require.Equal(t, "https://media.invalid/complete", task.PrivateData.ResultURL)
}

func TestTaskLifecycleMultiKeyVideo(t *testing.T) {
	var first, second string
	submitLifecycleXAI(t, true, func(req *http.Request) (*http.Response, error) {
		if req.Method == "POST" {
			first = req.Header.Get("Authorization")
			return tokenStackTestResponse(`{"request_id":"submitted"}`), nil
		}
		second = req.Header.Get("Authorization")
		return tokenStackTestResponse(`{"status":"pending"}`), nil
	})
	service.RunTaskPollingOnce(t.Context(), nil)
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	require.True(t, httpguts.ValidHeaderFieldValue(first))
	require.Contains(t, []string{"Bearer unit-a", "Bearer unit-b"}, first)
	require.Equal(t, first, second)
	require.Equal(t, first, "Bearer "+task.PrivateData.Key)
}

func TestTaskLifecycleMissingLegacyCredential(t *testing.T) {
	var queries int
	submitLifecycleXAI(t, true, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			return tokenStackTestResponse(`{"request_id":"legacy"}`), nil
		}
		queries++
		return tokenStackTestResponse(`{"status":"pending"}`), nil
	})
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	task.PrivateData.Key = ""
	require.NoError(t, model.DB.Model(&task).UpdateColumn("private_data", task.PrivateData).Error)
	initialWallet, _, _, _, _ := submissionTestBalances(t)
	service.RunTaskPollingOnce(t.Context(), nil)
	require.Zero(t, queries)
	require.NoError(t, model.DB.First(&task, task.ID).Error)
	require.NotEqualValues(t, model.TaskStatusFailure, task.Status)
	wallet, token, _, _, _ := submissionTestBalances(t)
	require.Equal(t, initialWallet, wallet)
	require.Equal(t, wallet, token)
}

func TestTaskLifecycleImageReceiptsAcrossAccounts(t *testing.T) {
	const sharedID = "image-123"
	seedanceTestRouter(t, "https://rotated.invalid", "current-key", "gpt-image-2")
	seedancePollingFixture(t, true, 0)
	previous := service.ConfigurableImageTaskFetcher
	service.ConfigurableImageTaskFetcher = relay.FetchConfigurableImageTaskForPolling
	t.Cleanup(func() { service.ConfigurableImageTaskFetcher = previous })
	db := model.DB
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	ch.Type = constant.ChannelTypeConfigurable
	ch.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "apixo-gpt-image-2"}})
	require.NoError(t, db.Save(ch).Error)
	ch.Id = 21
	require.NoError(t, db.Create(ch).Error)
	calls := make(map[string]int)
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		account := strings.TrimSuffix(req.URL.Host, ".invalid")
		require.Contains(t, []string{"a", "b", "c"}, account)
		require.Equal(t, "Bearer key-"+account, req.Header.Get("Authorization"))
		require.Equal(t, sharedID, req.URL.Query().Get("taskId"))
		calls[account]++
		body := fmt.Sprintf(`{"code":200,"data":{"taskId":"%s","state":"success","resultJson":"{\"resultUrls\":[\"https://media.invalid/%s.png\"]}"}}`, sharedID, account)
		return tokenStackTestResponse(body), nil
	})
	for i, account := range []string{"a", "b", "c"} {
		task := model.Task{TaskID: "local-" + account, UserId: 1 + i%2, ChannelId: 20 + i/2,
			Status: model.TaskStatusQueued, Action: constant.TaskActionGenerate, Platform: "999",
			PrivateData: model.TaskPrivateData{AsyncImage: true, UpstreamTaskID: sharedID, Key: "key-" + account,
				SubmissionBaseURL: "https://" + account + ".invalid"},
		}
		require.NoError(t, db.Create(&task).Error)
	}
	service.RunTaskPollingOnce(t.Context(), nil)
	require.Equal(t, map[string]int{"a": 1, "b": 1, "c": 1}, calls)
	for _, account := range []string{"a", "b", "c"} {
		var task model.Task
		require.NoError(t, db.Where("task_id = ?", "local-"+account).First(&task).Error)
		require.EqualValues(t, model.TaskStatusSuccess, task.Status)
		require.Equal(t, "https://media.invalid/"+account+".png", task.PrivateData.ResultURL)
	}
}

func TestTaskLifecycleQueueRotation(t *testing.T) {
	r := seedanceTestRouter(t, "https://unit.invalid", "one", "doubao-seedance-2-0-260128")
	seedancePollingFixture(t, false, 0)
	constant.TaskQueryLimit = 1
	posts := 0
	var queries []string
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.Method == "POST" {
			posts++
			return tokenStackTestResponse(fmt.Sprintf(`{"id":"cgt-%d"}`, posts)), nil
		}
		id := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
		queries = append(queries, id)
		if id == "cgt-1" {
			res := tokenStackTestResponse(`{"error":{"message":"temporarily unavailable"}}`)
			res.StatusCode = 503
			return res, nil
		}
		return tokenStackTestResponse(`{"id":"cgt-2","status":"succeeded","content":{"video_url":"https://media.invalid/complete"}}`), nil
	})
	submit := func() {
		res := seedanceCall(r, "POST", "/api/v3/contents/generations/tasks", `{"model":"doubao-seedance-2-0-260128","content":[{"type":"text","text":"scene"}]}`, 1)
		require.Equal(t, 200, res.Code, res.Body.String())
	}
	submit()
	service.RunTaskPollingOnce(t.Context(), nil)
	submit()
	for i := 0; i < 3; i++ {
		service.RunTaskPollingOnce(t.Context(), nil)
	}
	var tasks []model.Task
	require.NoError(t, model.DB.Order("id").Find(&tasks).Error)
	require.Len(t, tasks, 2)
	require.Contains(t, queries, "cgt-2")
	require.NotEqualValues(t, model.TaskStatusFailure, tasks[0].Status)
	require.EqualValues(t, model.TaskStatusSuccess, tasks[1].Status)
}

func TestTaskLifecycleLegacySoraReceipt(t *testing.T) {
	r := submissionTestRouter(t, "sora-2", constant.ChannelTypeSora, "unit", true)
	posts := 0
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		posts++
		if posts == 1 {
			return tokenStackTestResponse(`{"id":`), nil
		}
		return tokenStackTestResponse(`{"id":"paid-second","status":"queued"}`), nil
	})
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"sora-2","prompt":"scene","seconds":"4"}`, 1)
	_, _, n, _, _ := submissionTestBalances(t)
	var issues int64
	require.NoError(t, submissionTestRows(model.DB).Count(&issues).Error)
	require.Equal(t, 1, posts)
	require.Equal(t, 502, res.Code)
	require.Equal(t, model.TaskSubmissionUnconfirmed, gjson.GetBytes(res.Body.Bytes(), "code").Str)
	require.Zero(t, n)
	require.EqualValues(t, 1, issues)
}

func TestTaskLifecycleFinalLocalErrorLog(t *testing.T) {
	r := tokenStackTestRouter(t, "alias", "doubao-seedance-2-5-260628", func(req *http.Request) (*http.Response, error) {
		res := tokenStackTestResponse(`{"error":{"code":"model_not_found"}}`)
		res.StatusCode = 429
		return res, nil
	})
	old := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = true
	t.Cleanup(func() { constant.ErrorLogEnabled = old })
	common.RetryTimes = 1
	tokenStackTestPrice(t, "alias", `param("tokenstack.duration")==nil ? 400000 : 20`)
	backup, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	backup.Id = 21
	backup.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "doubao-seedance-2"}})
	require.NoError(t, model.DB.Create(backup).Error)
	createConfigurableResourceAbility(t, model.DB, 21, "alias", true, 0)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 1).Update("quota", 199999).Error)
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"alias","prompt":"scene"}`, 1)
	rid := res.Header().Get(common.RequestIdKey)
	user, _, err := model.GetUserLogs(1, model.LogTypeError, 0, 0, "", "", 0, 10, "", rid, "", "", nil)
	require.NoError(t, err)
	admin, _, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 0, "", rid, "")
	require.NoError(t, err)
	require.Len(t, user, 1)
	require.Len(t, admin, 2)
	require.Equal(t, 403, res.Code)
	require.EqualValues(t, 403, gjson.Get(user[0].Other, "status_code").Int())
	require.True(t, gjson.Get(user[0].Other, "local_error").Bool())
	require.EqualValues(t, 403, gjson.Get(admin[0].Other, "status_code").Int())
	require.Zero(t, admin[0].ChannelId)
	require.Empty(t, admin[0].UpstreamRequestId)
	require.EqualValues(t, 429, gjson.Get(admin[1].Other, "status_code").Int())
	require.Equal(t, 20, admin[1].ChannelId)
}

func TestTaskLifecycleOmniReceiptType(t *testing.T) {
	pk, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(pk)
	require.NoError(t, err)
	credentials, err := common.Marshal(map[string]string{"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "client_email": "audit@example.invalid", "project_id": "audit"})
	require.NoError(t, err)
	r := submissionTestRouter(t, "gemini-omni-1.2-flash", constant.ChannelTypeVertexAi, string(credentials), false)
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "www.googleapis.com" {
			return tokenStackTestResponse(`{"access_token":"fake","expires_in":3600}`), nil
		}
		return tokenStackTestResponse(`{"id":{"unexpected":1}}`), nil
	})
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"gemini-omni-1.2-flash","prompt":"scene","seconds":"8"}`, 1)
	w, k, n, logs, _ := submissionTestBalances(t)
	require.Equal(t, 502, res.Code)
	require.Equal(t, model.TaskSubmissionUnconfirmed, gjson.GetBytes(res.Body.Bytes(), "code").Str)
	require.Zero(t, n)
	require.Zero(t, logs)
	require.Equal(t, 9999500, w)
	require.Equal(t, w, k)
	issue := submissionByRequest(t, model.DB, res.Header().Get(common.RequestIdKey))
	require.Equal(t, model.TaskSubmissionUnconfirmed, issue.Status)
	require.Empty(t, issue.UpstreamTaskID)
}

func TestTaskLifecycleSeparateLogDatabase(t *testing.T) {
	for _, scenario := range []string{"active", "soft_deleted", "purged", "active_after_rotation", "purged_after_rotation", "purged_after_rotation_legacy", "subscription_deleted"} {
		t.Run(scenario, func(t *testing.T) {
			scenario, legacy := strings.CutSuffix(scenario, "_legacy")
			account, rotated := strings.CutSuffix(scenario, "_after_rotation")
			remove := account != "active"
			router := submissionTestRouter(t, "sora-2", constant.ChannelTypeSora, "demo", false)
			useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
				return tokenStackTestResponse(`{"id":"split-log-job","status":"completed","video_url":"https://media.invalid/split-log-video"}`), nil
			})
			logDB := testdb.AssetOpener(t, "file:task_submission_split_log?mode=memory&cache=shared")()
			require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.BillingStatementEvent{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
			var sub *model.UserSubscription
			if account == "subscription_deleted" {
				sub = useTaskTestSubscription(t)
				sub.LastResetTime = common.GetTimestamp() - 300
				require.NoError(t, model.DB.Model(sub).UpdateColumn("last_reset_time", sub.LastResetTime).Error)
			}
			// Install fault-injection triggers with the fixture connection. On
			// MySQL with binary logging, the gateway's schema-only account cannot create them.
			fixtureDB := model.DB
			if sub != nil && model.DB.Dialector.Name() == "mysql" {
				configureMySQLFundingAccounts(t, model.DB, logDB, true)
			} else {
				model.LOG_DB = logDB
			}
			db := model.DB
			// The separate log transaction commits before this primary database failure.
			sql := "CREATE TRIGGER reject_task_stats BEFORE UPDATE ON users FOR EACH ROW BEGIN IF NEW.request_count > OLD.request_count THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'temporary failure'; END IF; END"
			if db.Dialector.Name() == "sqlite" {
				sql = "CREATE TRIGGER reject_task_stats BEFORE UPDATE OF request_count ON users BEGIN SELECT RAISE(ABORT,'temporary failure'); END"
			}
			require.NoError(t, fixtureDB.Exec(sql).Error)
			res := seedanceCall(router, "POST", "/v1/videos", `{"model":"sora-2","prompt":"scene","seconds":"4"}`, 1)
			require.Equal(t, 200, res.Code, res.Body.String())
			require.NotContains(t, res.Body.String(), "media.invalid")
			require.Equal(t, "queued", gjson.GetBytes(res.Body.Bytes(), "status").Str)
			var task model.Task
			require.NoError(t, db.First(&task).Error)
			require.EqualValues(t, model.TaskStatusInProgress, task.Status)
			require.True(t, task.PrivateData.SubmissionPending)
			require.Equal(t, task.TaskID, gjson.GetBytes(res.Body.Bytes(), "id").Str)
			fetch := seedanceCall(router, "GET", "/v1/videos/"+task.TaskID, "", 1)
			require.Equal(t, 503, fetch.Code)
			require.Equal(t, "task_settlement_pending", gjson.GetBytes(fetch.Body.Bytes(), "code").Str)
			issue := submissionByRequest(t, db, res.Header().Get(common.RequestIdKey))
			require.Equal(t, model.TaskChargePending, issue.Status)
			var first model.Log
			require.NoError(t, logDB.Where("type = ?", model.LogTypeConsume).Take(&first).Error)
			if rotated {
				if legacy {
					_, err := model.RecordBillingUsageConsumeLog(first.Id)
					require.NoError(t, err)
				}
				rows, err := model.DeleteOldLogBatch(t.Context(), first.CreatedAt+1, 100)
				require.NoError(t, err)
				require.EqualValues(t, 1, rows)
			}
			if remove {
				if sub != nil {
					var token model.Token
					require.NoError(t, db.First(&token, 1).Error)
					require.Equal(t, 10000000-first.Quota, token.RemainQuota)
					require.NoError(t, db.First(sub, sub.Id).Error)
					require.EqualValues(t, first.Quota, sub.AmountUsed)
					_, err := model.AdminDeleteUserSubscription(sub.Id)
					require.NoError(t, err)
				} else {
					require.NoError(t, db.Delete(&model.User{}, 1).Error)
				}
				if account == "purged" {
					useTaskTestRedis(t, 14)
					require.NoError(t, db.Unscoped().Delete(&model.Token{}, 1).Error)
					require.NoError(t, db.Unscoped().Delete(&model.User{}, 1).Error)
				}
				blockTaskLogKind(t, logDB, model.LogTypeRefund)
			}
			require.NoError(t, fixtureDB.Exec("DROP TRIGGER reject_task_stats").Error)
			require.NoError(t, submissionTestRows(db).Where("locked_by = ?", issue.RequestID).UpdateColumn("updated_at", 0).Error)
			require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
			var terminal model.TaskSubmissionIssue
			if remove {
				if legacy {
					// The prior version only saved the submit request ID for reversals.
					payload, err := common.Marshal(model.TaskSubmissionCharge{ReverseLogRequestID: issue.RequestID})
					require.NoError(t, err)
					require.NoError(t, updateSubmissionPayload(t, db, firstTestSubmission(t, db.Where("status = ?", model.TaskTerminalPending)).RequestID, string(payload)))
				}
				// The primary refund must survive even if the separate log server
				// still cannot write the reversal. Retry the same remote receipt.
				require.Error(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
				require.NoError(t, logDB.Exec("DROP TRIGGER block_task_log").Error)
				require.NoError(t, submissionTestRows(db).Where("status = ?", model.TaskTerminalPending).UpdateColumn("updated_at", 0).Error)
				terminal = firstTestSubmission(t, db.Where("status = ?", model.TaskTerminalPending))
			}
			for range 2 {
				require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
			}
			if rotated && !legacy {
				var restored model.Log
				require.NoError(t, logDB.First(&restored, first.Id).Error)
				require.Equal(t, first.RequestId, restored.RequestId)
				require.Equal(t, first.CreatedAt, restored.CreatedAt)
				require.Equal(t, first.UserId, restored.UserId)
				require.Equal(t, first.Quota, restored.Quota)
			}
			var user model.User
			accountRow := db.Unscoped().Where("id = ?", 1).Find(&user)
			require.NoError(t, accountRow.Error)
			if account == "purged" {
				require.Zero(t, accountRow.RowsAffected)
			} else if remove {
				require.Equal(t, sub == nil, user.DeletedAt.Valid)
				require.Equal(t, 10000000, user.Quota)
				require.Zero(t, user.UsedQuota)
				require.Zero(t, user.RequestCount)
				var token model.Token
				require.NoError(t, db.First(&token, 1).Error)
				require.Equal(t, user.Quota, token.RemainQuota)
				require.Zero(t, token.UsedQuota)
			}
			if remove {
				require.NoError(t, db.First(&task, task.ID).Error)
				require.EqualValues(t, model.TaskStatusFailure, task.Status)
				require.Empty(t, task.Data)
				require.Zero(t, task.Quota)
				var logs []model.Log
				require.NoError(t, logDB.Where("user_id = ?", first.UserId).Order("id").Find(&logs).Error)
				if legacy {
					require.Len(t, logs, 1)
					require.Equal(t, model.LogTypeRefund, logs[0].Type)
					require.Equal(t, first.Quota, logs[0].Quota)
					require.Equal(t, first.RequestId, logs[0].RequestId)
					require.Equal(t, task.TaskID, gjson.Get(logs[0].Other, "task_id").Str)
					return
				}
				require.Len(t, logs, 2)
				require.Equal(t, model.LogTypeConsume, logs[0].Type)
				require.Equal(t, model.LogTypeRefund, logs[1].Type)
				require.Equal(t, logs[0].Quota, logs[1].Quota)
				require.Equal(t, task.TaskID, gjson.Get(logs[1].Other, "task_id").Str)
				if sub != nil {
					issue = submissionByRequest(t, db, issue.RequestID)
					require.Equal(t, model.TaskRefunded, issue.Status)
					require.Equal(t, model.BillingSourceSubscription, gjson.Get(logs[1].Other, "billing_source").Str)
					require.EqualValues(t, sub.Id, gjson.Get(logs[1].Other, "subscription_id").Int())
					for field, want := range map[string]int64{
						"reservation_period": sub.LastResetTime, "subscription_period": 0,
						"subscription_refunded": 0, "token_refunded": int64(first.Quota),
					} {
						actual := gjson.Get(issue.ChargeData, field)
						require.True(t, actual.Exists(), field)
						require.Equal(t, want, actual.Int(), field)
						require.Equal(t, actual.Raw, gjson.Get(logs[1].Other, field).Raw, field)
					}
					require.Equal(t, "0", gjson.Get(logs[1].Other, "refund_quota").Raw)
				}
				if rotated {
					// Both remote entries have rotated before a worker repeats the
					// primary transaction after a lost commit acknowledgement.
					n, err := model.DeleteOldLogBatch(t.Context(), logs[1].CreatedAt+1, 100)
					require.NoError(t, err)
					require.EqualValues(t, 2, n)
					require.NoError(t, model.CreateTaskSubmissionTx(db, &terminal))
					require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
					require.NoError(t, logDB.Model(&model.Log{}).Where("user_id = ?", first.UserId).Count(&n).Error)
					require.Zero(t, n)
				}
				return
			}
			require.Equal(t, 1, user.RequestCount)
			w, k, n, consumes, _ := submissionTestBalances(t)
			require.Equal(t, w, k)
			require.Equal(t, task.Quota, 10000000-w)
			require.Equal(t, task.Quota, user.UsedQuota)
			require.EqualValues(t, 1, n)
			require.EqualValues(t, 1, consumes)
			require.NoError(t, db.First(&task, task.ID).Error)
			require.EqualValues(t, model.TaskStatusNotStart, task.Status)
			require.Equal(t, task.TaskID, gjson.Get(first.Other, "task_id").Str)
			fetch = seedanceCall(router, "GET", "/v1/videos/"+task.TaskID, "", 1)
			require.Equal(t, http.StatusOK, fetch.Code, fetch.Body.String())
			require.Equal(t, task.TaskID, gjson.GetBytes(fetch.Body.Bytes(), "id").Str)
		})
	}
}

func TestTaskLifecycleSubscriptionCharge(t *testing.T) {
	for _, tc := range []struct {
		actual int
		remove bool
	}{
		{50, false}, {1750, false}, {50, true}, {1500, true}, {1750, true},
	} {
		t.Run(fmt.Sprintf("actual_%d_removed_%t", tc.actual, tc.remove), func(t *testing.T) {
			actual := tc.actual
			db := openConfigurableResourceTestDB(t)
			require.NoError(t, db.AutoMigrate(&model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}, &model.SubscriptionPlan{}))
			require.NoError(t, db.Create(&model.User{Id: 1, Username: "subscriber", Quota: 7000}).Error)
			require.NoError(t, db.Create(&model.Channel{Id: 20, Key: "provider"}).Error)
			plan := model.SubscriptionPlan{Title: "Video", Enabled: true}
			require.NoError(t, db.Create(&plan).Error)
			sub := model.UserSubscription{UserId: 1, PlanId: plan.Id, AmountTotal: 5000, AmountUsed: 100, Status: "active", EndTime: common.GetTimestamp() + 3600}
			require.NoError(t, db.Create(&sub).Error)
			token := model.Token{UserId: 1, Key: "fixture-key", RemainQuota: 4000}
			require.NoError(t, db.Create(&token).Error)
			if tc.remove && actual == 1750 {
				useTaskTestRedis(t, 13)
				_, err := model.GetTokenByKey(token.Key, false)
				require.NoError(t, err)
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/videos", nil)
			rid := common.NewRequestId()
			c.Set(common.RequestIdKey, rid)
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 20}, TaskRelayInfo: &relaycommon.TaskRelayInfo{DurableSubmission: true}, UserId: 1, TokenId: token.Id, TokenKey: token.Key, RequestId: rid, ForcePreConsume: true, TokenUserSubscriptionId: sub.Id, BillingSource: service.BillingSourceSubscription}
			session, apiErr := service.NewBillingSession(c, info, 500)
			require.Nil(t, apiErr)
			info.Billing = session
			require.NoError(t, session.Reserve(1500))
			info.PriceData.Quota = actual
			task := model.InitTask(constant.TaskPlatform("video"), info)
			task.Quota, task.PrivateData.UpstreamTaskID = actual, "provider-id"
			trigger := "CREATE TRIGGER fail_task_token_charge BEFORE UPDATE ON tokens FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'unavailable'"
			if db.Dialector.Name() == "sqlite" {
				trigger = "CREATE TRIGGER fail_task_token_charge BEFORE UPDATE OF remain_quota ON tokens BEGIN SELECT RAISE(ABORT,'unavailable'); END"
			}
			if actual == 1500 {
				// With an unchanged reservation only the statistics write changes.
				trigger = "CREATE TRIGGER fail_task_token_charge BEFORE UPDATE ON users FOR EACH ROW BEGIN IF NEW.request_count > OLD.request_count THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'unavailable'; END IF; END"
				if db.Dialector.Name() == "sqlite" {
					trigger = "CREATE TRIGGER fail_task_token_charge BEFORE UPDATE OF request_count ON users BEGIN SELECT RAISE(ABORT,'unavailable'); END"
				}
			}
			require.NoError(t, db.Exec(trigger).Error)
			_, err := service.PersistTaskSubmission(c, info, task)
			require.NoError(t, err)
			require.EqualValues(t, model.TaskStatusInProgress, task.Status)
			require.True(t, task.PrivateData.SubmissionPending)
			require.NoError(t, db.First(&sub, sub.Id).Error)
			require.EqualValues(t, 1600, sub.AmountUsed)
			require.NoError(t, db.First(&token, token.Id).Error)
			require.Equal(t, 2500, token.RemainQuota)
			if tc.remove {
				_, err := model.AdminDeleteUserSubscription(sub.Id)
				require.NoError(t, err)
			}
			require.NoError(t, db.Exec("DROP TRIGGER fail_task_token_charge").Error)
			require.NoError(t, submissionTestRows(db).Where("locked_by = ?", rid).UpdateColumn("updated_at", 0).Error)
			for range 2 {
				require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
			}
			var record model.SubscriptionPreConsumeRecord
			require.NoError(t, db.Where("request_id = ?", rid).First(&record).Error)
			if tc.remove {
				require.Equal(t, "refunded", record.Status)
				var saved model.Task
				require.NoError(t, db.First(&saved, task.ID).Error)
				require.EqualValues(t, model.TaskStatusFailure, saved.Status)
				require.Zero(t, saved.Quota)
				require.Empty(t, saved.Data)
				require.NoError(t, db.First(&token, token.Id).Error)
				require.Equal(t, 4000, token.RemainQuota)
				require.Zero(t, token.UsedQuota)
				if common.RedisEnabled {
					cached, err := model.GetTokenByKey(token.Key, false)
					require.NoError(t, err)
					require.Equal(t, token.RemainQuota, cached.RemainQuota)
					require.Equal(t, token.UsedQuota, cached.UsedQuota)
				}
				issue := submissionByRequest(t, db, rid)
				require.Equal(t, model.TaskRefunded, issue.Status)
				var wallet model.User
				require.NoError(t, db.First(&wallet, 1).Error)
				require.Equal(t, 7000, wallet.Quota)
				require.Zero(t, wallet.RequestCount)
				return
			}
			require.NoError(t, db.First(&sub, sub.Id).Error)
			require.EqualValues(t, 100+actual, sub.AmountUsed)
			require.NoError(t, db.First(&token, token.Id).Error)
			require.Equal(t, 4000-actual, token.RemainQuota)
			require.Equal(t, actual, token.UsedQuota)
			require.Equal(t, "consumed", record.Status)
			require.False(t, session.NeedsRefund())
		})
	}
}
