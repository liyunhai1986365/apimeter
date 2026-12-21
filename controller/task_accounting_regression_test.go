package controller

import (
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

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
	driver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func blockTaskLogKind(t *testing.T, db *gorm.DB, kind int) {
	t.Helper()
	sql := fmt.Sprintf("CREATE TRIGGER block_task_log BEFORE INSERT ON logs FOR EACH ROW BEGIN IF NEW.type = %d THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'temporary logging failure'; END IF; END", kind)
	if db.Dialector.Name() == "sqlite" {
		sql = fmt.Sprintf("CREATE TRIGGER block_task_log BEFORE INSERT ON logs WHEN NEW.type = %d BEGIN SELECT RAISE(ABORT,'temporary logging failure'); END", kind)
	}
	require.NoError(t, db.Exec(sql).Error)
}

func TestTaskAccountingSameDatabaseLogRecovery(t *testing.T) {
	t.Setenv("DASHBOARD_RETRY_DIR", t.TempDir())
	router := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "unit", false)
	posts := 0
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodPost, req.Method)
		posts++
		return tokenStackTestResponse(`{"task_id":"already-accepted","state":"created"}`), nil
	})
	db := model.DB
	previousExport := common.DataExportEnabled
	common.DataExportEnabled = true
	model.CacheQuotaDataLock.Lock()
	previousCache := model.CacheQuotaData
	model.CacheQuotaData = make(map[string]*model.QuotaData)
	model.CacheQuotaDataLock.Unlock()
	t.Cleanup(func() {
		common.DataExportEnabled = previousExport
		model.CacheQuotaDataLock.Lock()
		model.CacheQuotaData = previousCache
		model.CacheQuotaDataLock.Unlock()
	})
	require.NoError(t, db.AutoMigrate(&model.QuotaData{}, &model.QuotaFlushReceipt{}))
	blockTaskLogKind(t, db, model.LogTypeConsume)
	res := seedanceCall(router, "POST", "/v1/videos", `{"model":"viduq3-pro","prompt":"scene"}`, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	var task model.Task
	require.NoError(t, db.First(&task).Error)
	require.Equal(t, task.TaskID, gjson.GetBytes(res.Body.Bytes(), "id").Str)
	require.Equal(t, "already-accepted", task.GetUpstreamTaskID())
	require.EqualValues(t, model.TaskStatusInProgress, task.Status)
	require.True(t, task.PrivateData.SubmissionPending)
	fetch := seedanceCall(router, "GET", "/v1/videos/"+task.TaskID, "", 1)
	require.Equal(t, http.StatusServiceUnavailable, fetch.Code)
	require.Equal(t, "task_settlement_pending", gjson.GetBytes(fetch.Body.Bytes(), "code").Str)
	w, k, rows, logs, _ := submissionTestBalances(t)
	require.Equal(t, 9999500, w)
	require.Equal(t, w, k)
	require.EqualValues(t, 1, rows)
	require.Zero(t, logs)
	issue := submissionByRequest(t, db, res.Header().Get(common.RequestIdKey))
	require.Equal(t, model.TaskChargePending, issue.Status)
	require.Equal(t, task.TaskID, issue.PublicTaskID)
	var charge model.TaskSubmissionCharge
	require.NoError(t, common.UnmarshalJsonStr(issue.ChargeData, &charge))
	require.NotNil(t, charge.Log)
	yesterday := time.Now().UTC().Truncate(24 * time.Hour).Add(-time.Minute)
	charge.Log.CreatedAt = yesterday.Unix()
	// Simulate a pending accounting snapshot created before logs stored their funding source.
	legacyOther, err := common.StrToMap(charge.Log.Other)
	require.NoError(t, err)
	delete(legacyOther, "billing_source")
	charge.Log.Other = common.MapToJsonStr(legacyOther)
	encoded, err := common.Marshal(charge)
	require.NoError(t, err)
	require.NoError(t, updateSubmissionPayload(t, db, issue.RequestID, string(encoded)))
	require.NoError(t, db.Exec("DROP TRIGGER block_task_log").Error)
	require.NoError(t, submissionTestRows(db).Where("locked_by = ?", issue.RequestID).UpdateColumn("updated_at", 0).Error)
	for range 2 {
		require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
	}
	require.NoError(t, db.First(&task, task.ID).Error)
	require.EqualValues(t, model.TaskStatusNotStart, task.Status)
	issue = submissionByRequest(t, db, issue.RequestID)
	require.Equal(t, model.TaskChargeSettled, issue.Status)
	w, k, rows, logs, _ = submissionTestBalances(t)
	require.Equal(t, 9999500, w)
	require.Equal(t, w, k)
	require.EqualValues(t, 1, rows)
	require.EqualValues(t, 1, logs)
	var user model.User
	require.NoError(t, db.First(&user, task.UserId).Error)
	require.Equal(t, 1, user.RequestCount)
	require.Equal(t, task.Quota, user.UsedQuota)
	require.Equal(t, 1, posts)
	var consumption model.Log
	require.NoError(t, db.Where("request_id = ? AND type = ?", issue.RequestID, model.LogTypeConsume).Take(&consumption).Error)
	require.Equal(t, yesterday.Unix(), consumption.CreatedAt)
	require.Equal(t, model.BillingSourceWallet, gjson.Get(consumption.Other, "billing_source").String())
	require.Eventually(t, func() bool {
		model.CacheQuotaDataLock.Lock()
		defer model.CacheQuotaDataLock.Unlock()
		for _, row := range model.CacheQuotaData {
			if row.UserID == task.UserId && row.ModelName == consumption.ModelName {
				return true
			}
		}
		return false
	}, 3*time.Second, 10*time.Millisecond)
	model.SaveQuotaDataCache()
	var summary model.QuotaData
	require.NoError(t, db.Where("user_id = ? AND model_name = ?", task.UserId, consumption.ModelName).Take(&summary).Error)
	require.Equal(t, yesterday.Truncate(time.Hour).Unix(), summary.CreatedAt)
	require.Equal(t, 1, summary.Count)
	require.Equal(t, 500, summary.Quota)
}

func TestTaskAccountingKlingPolledIDAndLocalRead(t *testing.T) {
	const id = "900000000000000001"
	const modelName = "kling-3.0-turbo"
	r := klingLifecycleRouter(t, "")
	r.GET("/kling/tasks", middleware.ConfigurableResource("", ""), middleware.TokenAuth(), RelayConfigurableResource)
	seedancePollingFixture(t, true, 0)
	calls := 0
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method == http.MethodPost {
			return tokenStackTestResponse(`{"code":0,"data":{"id":900000000000000001,"status":"submitted"}}`), nil
		}
		require.Equal(t, id, req.URL.Query().Get("task_ids"))
		return tokenStackTestResponse(`{"code":0,"data":[{"id":900000000000000001,"status":"succeeded","outputs":[{"type":"video","url":"https://media.invalid/first"},{"type":"video","url":"https://media.invalid/second"}],"marker":"provider-original"}]}`), nil
	})
	res := seedanceCall(r, "POST", klingLifecyclePath, `{"prompt":"scene"}`, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	var task model.Task
	db := model.DB
	require.NoError(t, db.First(&task).Error)
	require.Equal(t, id, task.GetUpstreamTaskID())
	require.NoError(t, service.UpdateVideoTasks(t.Context(), task.Platform, map[int][]string{20: {id}}, map[string]*model.Task{id: &task}))
	require.NoError(t, db.First(&task, task.ID).Error)
	require.EqualValues(t, model.TaskStatusSuccess, task.Status)
	require.Equal(t, id, gjson.GetBytes(task.Data, "data.0.id").Raw)
	alternate, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	alternate.Id, alternate.Key, alternate.Priority = 21, "first\nsecond", common.GetPointer(int64(50))
	alternate.ChannelInfo = model.ChannelInfo{IsMultiKey: true, MultiKeyMode: constant.MultiKeyModePolling, MultiKeySize: 2}
	require.NoError(t, db.Create(alternate).Error)
	createConfigurableResourceAbility(t, db, 21, modelName, true, 50)
	// Fail a read attempting to select whole channels, count abilities per
	// channel or advance a credential cursor. The metadata query uses Scan.
	monitor := func(tx *gorm.DB) {
		sql := strings.ToLower(tx.Statement.SQL.String())
		if tx.Statement.Table == "channels" {
			require.NotContains(t, sql, "select *")
			require.NotContains(t, sql, "update ")
		}
		if tx.Statement.Table == "abilities" {
			require.NotContains(t, sql, "count(")
		}
	}
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:kling_local_read", monitor))
	require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:kling_local_read", monitor))
	require.NoError(t, db.Callback().Row().After("gorm:row").Register("test:kling_local_read", monitor))
	read := func() {
		t.Helper()
		public := seedanceCall(r, "GET", "/kling/tasks?task_ids="+id, "", 1)
		require.Equal(t, http.StatusOK, public.Code, public.Body.String())
		item := gjson.GetBytes(public.Body.Bytes(), "data.0")
		require.Equal(t, id, item.Get("id").Raw)
		require.Equal(t, "provider-original", item.Get("marker").Str)
		require.Len(t, item.Get("outputs").Array(), 2)
		require.Equal(t, "https://media.invalid/second", item.Get("outputs.1.url").Str)
	}
	read()
	// Administrators can disable every key on the preferred channel between reads.
	alternate.ChannelInfo.MultiKeyStatusList = map[int]int{0: common.ChannelStatusManuallyDisabled, 1: common.ChannelStatusManuallyDisabled}
	require.NoError(t, db.Exec("UPDATE channels SET channel_info = ? WHERE id = ?", alternate.ChannelInfo, alternate.Id).Error)
	read()
	require.Equal(t, 2, calls, "one submission and one background poll")
}

func TestTaskAccountingKlingBillableReadUsesAuthorizedGroup(t *testing.T) {
	const name = "kling_extend"
	r := klingLifecycleRouter(t, "")
	r.GET("/kling/v1/videos/video-extend/:id", middleware.ConfigurableResource("", ""), middleware.TokenAuth(), RelayConfigurableResource)
	r.GET("/kling/tasks", middleware.ConfigurableResource("", ""), middleware.TokenAuth(), RelayConfigurableResource)
	db := model.DB
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"default","video":"video"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"video":2}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"kling_extend":0.001}`))
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	ch.Group = "video"
	ch.ChannelInfo = model.ChannelInfo{IsMultiKey: true, MultiKeySize: 1, MultiKeyStatusList: map[int]int{0: common.ChannelStatusManuallyDisabled}}
	require.NoError(t, db.Save(ch).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "video", Model: name, ChannelId: 20, Enabled: true}).Error)
	task := model.Task{TaskID: "public-extend", Platform: constant.TaskPlatform(fmt.Sprint(constant.ChannelTypeConfigurable)), UserId: 1, ChannelId: 20,
		Action: "video-extend", Status: model.TaskStatusSuccess, Properties: model.Properties{OriginModelName: name},
		PrivateData: model.TaskPrivateData{UpstreamTaskID: "owned-extend"}, Data: []byte(`{"data":{"task_id":"owned-extend","task_status":"succeed"}}`)}
	require.NoError(t, db.Create(&task).Error)
	token := db.Model(&model.Token{}).Where("id = ?", 1)
	require.NoError(t, token.Update("group_policy", `{"type":"ordered","groups":["default","video"]}`).Error)
	// The channel moved to video. Its old default-group ability for Turbo
	// must not grant access through a different model's video-group ability.
	turbo := task
	turbo.ID, turbo.Action, turbo.TaskID, turbo.PrivateData.UpstreamTaskID = 0, "kling-turbo", "old-public", "old-turbo"
	turbo.Properties.OriginModelName = "kling-3.0-turbo"
	require.NoError(t, db.Create(&turbo).Error)
	read := seedanceCall(r, "GET", "/kling/tasks?task_ids=old-turbo", "", 1)
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	require.Empty(t, gjson.GetBytes(read.Body.Bytes(), "data").Array())
	fetch := func(id string) int {
		return seedanceCall(r, "GET", "/kling/v1/videos/video-extend/"+id, "", 1).Code
	}
	require.Equal(t, http.StatusOK, fetch("owned-extend"))
	w, k, _, _, _ := submissionTestBalances(t)
	require.Equal(t, 9999000, w)
	require.Equal(t, w, k)
	require.Equal(t, http.StatusNotFound, fetch("missing"))
	require.NoError(t, token.Update("group_policy", "").Error)
	require.Equal(t, http.StatusServiceUnavailable, fetch("owned-extend"))
	require.Eventually(t, func() bool {
		wallet, key, _, _, _ := submissionTestBalances(t)
		return w == wallet && k == key
	}, 3*time.Second, 5*time.Millisecond)
}

func TestTaskAccountingOlderExpressionReservation(t *testing.T) {
	for _, settling := range []bool{false, true} {
		t.Run(fmt.Sprintf("settling_%t", settling), func(t *testing.T) {
			const name = "kling-3.0-turbo"
			const initial, held, final = 10000000, 15000, 3000
			r := klingLifecycleRouter(t, `{"code":0,"data":{"id":"older-job","status":"submitted"}}`)
			tokenStackTestPrice(t, name, "6000")
			res := seedanceCall(r, "POST", klingLifecyclePath, `{"prompt":"movie"}`, 1)
			require.Equal(t, http.StatusOK, res.Code, res.Body.String())
			db := model.DB
			var task model.Task
			require.NoError(t, db.First(&task).Error)
			require.Equal(t, final, task.PrivateData.BillingContext.TieredBillingSnapshot.EstimatedQuotaAfterGroup)
			// Restore the outstanding pre-upgrade reservation and its matching ledger.
			task.Quota = held
			if settling {
				task.Status, task.Progress = model.TaskStatusInProgress, "90%"
				task.PrivateData.PendingVideoSettlement = &model.VideoSettlement{Quota: held, Reason: "任务完成，按预扣额度结算", ResultURL: "https://media.invalid/paid"}
			}
			require.NoError(t, db.Save(&task).Error)
			require.NoError(t, db.Model(&task).UpdateColumn("updated_at", 1).Error)
			task.UpdatedAt = 1
			require.NoError(t, db.Model(&model.User{}).Where("id = ?", 1).Updates(map[string]any{"quota": initial - held, "used_quota": held}).Error)
			require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 1).Updates(map[string]any{"remain_quota": initial - held, "used_quota": held}).Error)
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 20).UpdateColumn("used_quota", held).Error)
			require.NoError(t, db.Model(&model.Log{}).Where("type = ?", model.LogTypeConsume).UpdateColumn("quota", held).Error)
			tokenStackTestPrice(t, name, "999999")
			stale := task
			finish := func(row *model.Task) (bool, error) {
				if settling {
					return service.RetryPendingVideoSettlement(t.Context(), row)
				}
				from := row.Status
				row.Status, row.PrivateData.ResultURL = model.TaskStatusSuccess, "https://media.invalid/paid"
				return service.PersistVideoTaskResult(t.Context(), nil, row, from, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})
			}
			won, err := finish(&task)
			require.NoError(t, err)
			require.True(t, won)
			won, err = finish(&stale)
			require.NoError(t, err)
			require.False(t, won)
			require.NoError(t, db.First(&task, task.ID).Error)
			require.EqualValues(t, model.TaskStatusSuccess, task.Status)
			require.Equal(t, final, task.Quota)
			w, k, _, consumes, _ := submissionTestBalances(t)
			require.Equal(t, initial-final, w)
			require.Equal(t, w, k)
			require.EqualValues(t, 1, consumes)
			var refunds []model.Log
			require.NoError(t, db.Where("type = ?", model.LogTypeRefund).Find(&refunds).Error)
			require.Len(t, refunds, 1)
			require.Equal(t, held-final, refunds[0].Quota)
		})
	}
}

func TestTaskAccountingDelayedSandFinalError(t *testing.T) {
	router := sandTestRouter(t, "https://sand.invalid")
	beforeError, beforeLog := constant.ErrorLogEnabled, common.LogConsumeEnabled
	constant.ErrorLogEnabled, common.LogConsumeEnabled = true, true
	t.Cleanup(func() { constant.ErrorLogEnabled, common.LogConsumeEnabled = beforeError, beforeLog })
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		res := tokenStackTestResponse(`{"code":"service_unavailable","details":{"generation_id":"913008"}}`)
		res.StatusCode = 503
		return res, nil
	})
	logDB := testdb.AssetOpener(t, "file:december_sand_log?mode=memory&cache=shared")()
	require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.BillingStatementEvent{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
	model.LOG_DB = logDB
	blockTaskLogKind(t, logDB, model.LogTypeConsume)
	response := seedanceCall(router, "POST", relaycommon.SandGenerationsPath, sandTestRequest, 1)
	require.Equal(t, 503, response.Code, response.Body.String())
	requestID := response.Header().Get(common.RequestIdKey)
	visible := func() int {
		rows, _, err := model.GetUserLogs(1, model.LogTypeError, 0, 0, "", "", 0, 10, "", requestID, "", "", nil)
		require.NoError(t, err)
		return len(rows)
	}
	immediate := visible()
	require.Equal(t, 1, immediate)
	require.NoError(t, logDB.Exec("DROP TRIGGER block_task_log").Error)
	require.NoError(t, submissionTestRows(model.DB).Where("locked_by = ?", requestID).UpdateColumn("updated_at", 0).Error)
	require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
	admin, _, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 0, "", requestID, "")
	require.NoError(t, err)
	user := visible()
	require.Equal(t, 1, len(admin))
	require.Equal(t, 1, user)
}

func TestTaskAccountingRefundLedgerRecovery(t *testing.T) {
	router := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "demo", false)
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		return tokenStackTestResponse(`{"task_id":"job-refund","state":"created"}`), nil
	})
	res := seedanceCall(router, "POST", "/v1/videos", `{"model":"viduq3-pro","prompt":"scene"}`, 1)
	require.Equal(t, 200, res.Code, res.Body.String())
	db := model.DB
	var task model.Task
	require.NoError(t, db.First(&task).Error)
	require.Equal(t, 500, task.Quota)
	blockTaskLogKind(t, db, model.LogTypeRefund)
	from := task.Status
	task.Status, task.FailReason = model.TaskStatusFailure, "provider failure"
	won, err := service.PersistPolledTask(t.Context(), &task, from)
	require.NoError(t, err)
	require.True(t, won)
	require.NoError(t, db.Exec("DROP TRIGGER block_task_log").Error)
	pending := firstTestSubmission(t, db.Where("status = ?", model.TaskTerminalPending))
	require.NoError(t, submissionTestRows(db).Where("locked_by = ?", pending.RequestID).UpdateColumn("updated_at", 0).Error)
	require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
	service.RunTaskPollingOnce(t.Context(), nil)
	service.RunTaskPollingOnce(t.Context(), nil)
	require.NoError(t, db.First(&task, task.ID).Error)
	var refunds int64
	require.NoError(t, db.Model(&model.Log{}).Where("type = ?", model.LogTypeRefund).Count(&refunds).Error)
	w, k, _, consumes, _ := submissionTestBalances(t)
	require.Equal(t, model.TaskStatus(model.TaskStatusFailure), task.Status)
	require.Zero(t, task.Quota)
	require.Equal(t, 10000000, w)
	require.Equal(t, w, k)
	require.EqualValues(t, 1, consumes)
	require.EqualValues(t, 1, refunds)
	var user model.User
	var channel model.Channel
	require.NoError(t, db.First(&user, task.UserId).Error)
	require.NoError(t, db.First(&channel, task.ChannelId).Error)
	require.Zero(t, user.UsedQuota)
	require.Zero(t, channel.UsedQuota)
	require.Equal(t, 1, user.RequestCount)
}

func useTaskTestSubscription(t *testing.T) *model.UserSubscription {
	t.Helper()
	db := model.DB
	require.NoError(t, db.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}))
	plan := model.SubscriptionPlan{Title: "review", TotalAmount: 5000, Enabled: true}
	require.NoError(t, db.Create(&plan).Error)
	sub := model.UserSubscription{UserId: 1, PlanId: plan.Id, AmountTotal: 5000, Status: "active", EndTime: time.Now().Add(24 * time.Hour).Unix()}
	require.NoError(t, db.Create(&sub).Error)
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 1).Updates(map[string]any{"billing_source": "subscription", "user_subscription_id": sub.Id}).Error)
	return &sub
}

func TestTaskAccountingDeletedSubscription(t *testing.T) {
	for _, units := range []int{800, 1000, 3000} {
		t.Run(fmt.Sprint(units), func(t *testing.T) {
			router := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "unit", false)
			useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
				return tokenStackTestResponse(`{"task_id":"job-removed","state":"created"}`), nil
			})
			db := model.DB
			sub := useTaskTestSubscription(t)
			tokenStackTestPrice(t, "viduq3-pro", `response("units") ?? 1000`)
			res := seedanceCall(router, "POST", "/v1/videos", `{"model":"viduq3-pro","prompt":"scene"}`, 1)
			require.Equal(t, 200, res.Code, res.Body.String())
			var task model.Task
			require.NoError(t, db.First(&task).Error)
			require.Equal(t, 500, task.Quota)
			require.Equal(t, sub.Id, task.PrivateData.SubscriptionId)
			_, err := model.AdminDeleteUserSubscription(sub.Id)
			require.NoError(t, err)
			from := task.Status
			task.Status = model.TaskStatusSuccess
			ti := &relaycommon.TaskInfo{Status: model.TaskStatusSuccess, Url: "https://media.invalid/myvideo", BillingResponse: []byte(fmt.Sprintf(`{"units":%d}`, units))}
			task.PrivateData.ResultURL = ti.Url
			stale := task
			won, err := service.PersistVideoTaskResult(t.Context(), nil, &task, from, ti)
			require.NoError(t, err)
			require.True(t, won)
			require.NoError(t, db.First(&task, task.ID).Error)
			require.EqualValues(t, model.TaskStatusFailure, task.Status)
			require.Zero(t, task.Quota)
			require.Empty(t, task.PrivateData.ResultURL)
			require.Nil(t, task.PrivateData.PendingVideoSettlement)
			require.Empty(t, task.Data)
			won, err = service.PersistVideoTaskResult(t.Context(), nil, &stale, from, ti)
			require.NoError(t, err)
			require.False(t, won)
			for range 2 {
				require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
			}
			w, k, _, _, _ := submissionTestBalances(t)
			require.Equal(t, 10000000, w)
			require.Equal(t, w, k)
			fetch := seedanceCall(router, "GET", "/v1/videos/"+task.TaskID, "", 1)
			require.Equal(t, http.StatusOK, fetch.Code, fetch.Body.String())
			require.Equal(t, "failed", gjson.GetBytes(fetch.Body.Bytes(), "status").Str)
			require.Equal(t, task.FailReason, gjson.GetBytes(fetch.Body.Bytes(), "error.message").Str)
			require.NotContains(t, fetch.Body.String(), ti.Url)
			var refunds int64
			require.NoError(t, db.Model(&model.Log{}).Where("type = ?", model.LogTypeRefund).Count(&refunds).Error)
			require.EqualValues(t, 1, refunds)
			var entries []model.Log
			require.NoError(t, db.Where("type IN ?", []int{model.LogTypeConsume, model.LogTypeRefund}).Find(&entries).Error)
			require.Len(t, entries, 2)
			for _, entry := range entries {
				require.Equal(t, model.BillingSourceSubscription, gjson.Get(entry.Other, "billing_source").String())
				require.EqualValues(t, sub.Id, gjson.Get(entry.Other, "subscription_id").Int())
			}
		})
	}
}

func TestTaskAccountingHTTPTimeoutWithoutReceipt(t *testing.T) {
	const timeoutBody = `{"error":{"code":"gateway_timeout","message":"timed out waiting for the video worker"}}`
	t.Run("Vidu", func(t *testing.T) {
		router := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "unit", true)
		posts := 0
		useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
			_, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			posts++
			if posts == 1 {
				res := tokenStackTestResponse(timeoutBody)
				res.StatusCode = 502
				return res, nil
			}
			return tokenStackTestResponse(`{"task_id":"second-job","state":"created"}`), nil
		})
		res := seedanceCall(router, "POST", "/v1/videos", `{"model":"viduq3-pro","prompt":"scene"}`, 1)
		w, _, n, c, _ := submissionTestBalances(t)
		require.Equal(t, 1, posts)
		require.Zero(t, n)
		require.Zero(t, c)
		require.Equal(t, 9999500, w)
		require.Equal(t, 502, res.Code)
		issue := submissionByRequest(t, model.DB, res.Header().Get(common.RequestIdKey))
		require.Equal(t, model.TaskSubmissionUnconfirmed, issue.Status)
	})
	t.Run("TokenStack", func(t *testing.T) {
		posts := 0
		router := tokenStackTestRouter(t, "alias", "doubao-seedance-2-5-260628", func(req *http.Request) (*http.Response, error) {
			_, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			posts++
			res := tokenStackTestResponse(timeoutBody)
			res.StatusCode = 504
			return res, nil
		})
		res := seedanceCall(router, "POST", "/v1/videos", `{"model":"alias","prompt":"scene"}`, 1)
		w, k, n, _, _ := submissionTestBalances(t)
		issue := submissionByRequest(t, model.DB, res.Header().Get(common.RequestIdKey))
		require.Equal(t, 1, posts)
		require.Positive(t, issue.ReservedQuota)
		require.Zero(t, n)
		require.Equal(t, 504, res.Code)
		require.Equal(t, 10000000-issue.ReservedQuota, w)
		require.Equal(t, w, k)
		require.Equal(t, model.TaskSubmissionUnconfirmed, issue.Status)
	})
}

func TestTaskAccountingNativePrice(t *testing.T) {
	router := klingLifecycleRouter(t, `{"code":0,"data":{"id":"91910","status":"submitted"}}`)
	tokenStackTestPrice(t, "kling-3.0-turbo", `6000`)
	res := seedanceCall(router, "POST", klingLifecyclePath, `{"prompt":"movie"}`, 1)
	require.Equal(t, 200, res.Code, res.Body.String())
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	require.Equal(t, 3000, task.Quota)
	require.NotNil(t, task.PrivateData.BillingContext.TieredBillingSnapshot)
	require.False(t, task.PrivateData.BillingContext.PerCallBilling)
}

func TestTaskAccountingNativeRejectionLog(t *testing.T) {
	router := klingLifecycleRouter(t, `{"code":1201,"message":"invalid parameter","data":{"id":null}}`)
	old := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = true
	t.Cleanup(func() { constant.ErrorLogEnabled = old })
	res := seedanceCall(router, "POST", klingLifecyclePath, `{"prompt":"movie"}`, 1)
	require.Equal(t, 200, res.Code, res.Body.String())
	require.EqualValues(t, 1201, gjson.GetBytes(res.Body.Bytes(), "code").Int())
	logs, _, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 0, "", res.Header().Get(common.RequestIdKey), "")
	require.NoError(t, err)
	require.Len(t, logs, 1)
}

func TestTaskAccountingSoraRemix(t *testing.T) {
	router := submissionTestRouter(t, "sora-2", constant.ChannelTypeSora, "first-account", false)
	router.POST("/v1/videos/:video_id/remix", gin.Recovery(), middleware.TokenAuth(), middleware.Distribute(), RelayTask)
	var paths []string
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		require.Equal(t, "Bearer first-account", req.Header.Get("Authorization"))
		if req.URL.Path == "/v1/videos" {
			return tokenStackTestResponse(`{"id":"video-supplier-original","status":"queued"}`), nil
		}
		if req.URL.Path == "/v1/videos/video-supplier-original/remix" {
			require.NotEqual(t, "new-host.invalid", req.URL.Host)
			return tokenStackTestResponse(`{"id":"video-supplier-remix","status":"queued"}`), nil
		}
		response := tokenStackTestResponse(`{"error":{"code":"video_not_found"}}`)
		response.StatusCode = 404
		return response, nil
	})
	first := seedanceCall(router, "POST", "/v1/videos", `{"model":"sora-2","prompt":"scene","seconds":"4"}`, 1)
	require.Equal(t, 200, first.Code, first.Body.String())
	id := gjson.GetBytes(first.Body.Bytes(), "id").String()
	require.NotEmpty(t, id)
	channel, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	base := "https://new-host.invalid"
	channel.BaseURL = &base
	channel.Key = "different-account\nfirst-account"
	channel.ChannelInfo.IsMultiKey = true
	channel.ChannelInfo.MultiKeySize = 2
	require.NoError(t, model.DB.Save(channel).Error)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Updates(map[string]any{"model_limits_enabled": true, "model_limits": "sora-2"}).Error)
	second := seedanceCall(router, "POST", "/v1/videos/"+id+"/remix", `{"prompt":"new colors"}`, 1)
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	require.Equal(t, []string{"/v1/videos", "/v1/videos/video-supplier-original/remix"}, paths)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Update("model_limits", "unrelated-model").Error)
	attempt := seedanceCall(router, "POST", "/v1/videos/"+id+"/remix", `{"prompt":"colors"}`, 1)
	require.Equal(t, http.StatusForbidden, attempt.Code)
	require.Len(t, paths, 2)
}

func TestTaskAccountingPendingOwnerView(t *testing.T) {
	router := submissionTestRouter(t, "sora-2", constant.ChannelTypeSora, "demo", false)
	const sample = "https://media.invalid/local-fixture"
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		return tokenStackTestResponse(`{"id":"local-receipt","status":"completed","video_url":"` + sample + `"}`), nil
	})
	logDB := testdb.AssetOpener(t, "file:december_owner_log?mode=memory&cache=shared")()
	require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.BillingStatementEvent{}))
	model.LOG_DB = logDB
	blockTaskLogKind(t, logDB, model.LogTypeConsume)
	res := seedanceCall(router, "POST", "/v1/videos", `{"model":"sora-2","prompt":"scene","seconds":"4"}`, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.NotContains(t, res.Body.String(), sample)
	id := gjson.GetBytes(res.Body.Bytes(), "id").String()
	require.NotEmpty(t, id)
	ownedTask, err := model.GetTaskLogDetail(t.Context(), id, 1, nil)
	require.NoError(t, err)
	require.EqualValues(t, model.TaskStatusInProgress, ownedTask.Status)
	require.True(t, ownedTask.PrivateData.SubmissionPending)
	item := tasksToDto([]*model.Task{ownedTask}, false)[0]
	visible := gjson.GetBytes(item.Data, "video_url").String() == sample || item.ResultURL == sample
	require.False(t, visible)
	router.GET("/self/:task_id", func(c *gin.Context) {
		c.Set("workspace_access_scope", &service.WorkspaceAccessScope{OwnerUserId: 1})
		GetUserTaskDetail(c)
	})
	detail := seedanceCall(router, "GET", "/self/"+id, "", 1)
	require.Equal(t, http.StatusOK, detail.Code, detail.Body.String())
	require.True(t, gjson.GetBytes(detail.Body.Bytes(), "success").Bool())
	require.NotContains(t, detail.Body.String(), sample)
}

func TestTaskAccountingAssetFinalVisibility(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ResponseMetadata":{"Error":{"Code":"BackendBusy","Message":"try later"}}}`)
	}))
	t.Cleanup(upstream.Close)
	router := assetSecurityRouter(t, upstream.URL, "tgxmaas", "")
	original := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = true
	t.Cleanup(func() { constant.ErrorLogEnabled = original })
	seedAssetOwnershipForTest(t, 20, 1, "group", "local-group")
	res := assetSecurityAction(router, "GetAssetGroup", `{"Id":"local-group"}`, 1)
	require.Equal(t, "BackendBusy", gjson.GetBytes(res.Body.Bytes(), "ResponseMetadata.Error.Code").String())
	var entry model.Log
	require.NoError(t, model.LOG_DB.Where("user_id = ? AND type = ?", 1, model.LogTypeError).Take(&entry).Error)
	admin, _, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 20, "", entry.RequestId, "")
	require.NoError(t, err)
	user, _, err := model.GetUserLogs(1, model.LogTypeError, 0, 0, "", "", 0, 10, "", entry.RequestId, "", "", nil)
	require.NoError(t, err)
	recovered := gjson.Get(entry.Other, "retry_recovered").Bool()
	require.Len(t, admin, 1)
	require.Len(t, user, 1)
	require.False(t, recovered)
}

func TestTaskAccountingInFlightReservationRecovery(t *testing.T) {
	router := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "demo", false)
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		_, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
		var issues int64
		require.NoError(t, submissionTestRows(model.DB).Count(&issues).Error)
		wallet, key, tasks, consumes, _ := submissionTestBalances(t)
		require.Equal(t, 9999500, wallet)
		require.Equal(t, wallet, key)
		require.Zero(t, tasks)
		require.EqualValues(t, 1, issues)
		intent := firstTestSubmission(t, model.DB)
		require.Equal(t, model.TaskSubmissionUnconfirmed, intent.Status)
		require.Equal(t, 500, intent.ReservedQuota)
		require.Equal(t, 500, intent.TokenQuota)
		require.Zero(t, consumes)
		return tokenStackTestResponse(`{"task_id":"ordinary-video","state":"created"}`), nil
	})
	res := seedanceCall(router, "POST", "/v1/videos", `{"model":"viduq3-pro","prompt":"scene"}`, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
}

func TestTaskAccountingAbandonedBeforeDispatch(t *testing.T) {
	submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "test", false)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 20}, TaskRelayInfo: &relaycommon.TaskRelayInfo{DurableSubmission: true, PublicTaskID: "task-never-sent"},
		UserId: 1, TokenId: 1, TokenKey: "seedancetest1", BillingSource: service.BillingSourceWallet, RequestId: common.NewRequestId(), ForcePreConsume: true,
	}
	session, apiErr := service.NewBillingSession(c, info, 500)
	require.Nil(t, apiErr)
	require.NoError(t, session.Reserve(900))
	require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
	w, k, _, _, _ := submissionTestBalances(t)
	require.Equal(t, 9999100, w)
	require.Equal(t, w, k)
	require.NoError(t, submissionTestRows(model.DB).Where("locked_by = ?", info.RequestId).UpdateColumn("updated_at", 0).Error)
	for range 2 {
		require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
	}
	require.NoError(t, session.RefundNow(c))
	require.Error(t, model.SetTaskDispatch(info.RequestId, 20, "viduq3-pro", true))
	w, k, _, _, _ = submissionTestBalances(t)
	require.Equal(t, 10000000, w)
	require.Equal(t, w, k)
}

func TestTaskAccountingTerminalSeparateLogReplay(t *testing.T) {
	router := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "unit", false)
	useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
		return tokenStackTestResponse(`{"task_id":"job-remote-log","state":"created"}`), nil
	})
	db := model.DB
	logDB := testdb.AssetOpener(t, "file:terminal_separate_log?mode=memory&cache=shared")()
	require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.BillingStatementEvent{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
	model.LOG_DB = logDB
	res := seedanceCall(router, "POST", "/v1/videos", `{"model":"viduq3-pro","prompt":"scene"}`, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	var task model.Task
	require.NoError(t, db.First(&task).Error)
	trigger := "CREATE TRIGGER stop_task_stats BEFORE UPDATE ON users FOR EACH ROW BEGIN IF NEW.used_quota < OLD.used_quota THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'temporary stats outage'; END IF; END"
	if db.Dialector.Name() == "sqlite" {
		trigger = "CREATE TRIGGER stop_task_stats BEFORE UPDATE OF used_quota ON users WHEN NEW.used_quota < OLD.used_quota BEGIN SELECT RAISE(ABORT,'temporary stats outage'); END"
	}
	require.NoError(t, db.Exec(trigger).Error)
	from := task.Status
	task.Status, task.FailReason = model.TaskStatusFailure, "provider failed"
	won, err := service.PersistPolledTask(t.Context(), &task, from)
	require.NoError(t, err)
	require.True(t, won)
	var refunds int64
	countRefunds := func() {
		t.Helper()
		require.NoError(t, logDB.Model(&model.Log{}).Where("type = ?", model.LogTypeRefund).Count(&refunds).Error)
		require.EqualValues(t, 1, refunds)
	}
	countRefunds()
	require.NoError(t, db.Exec("DROP TRIGGER stop_task_stats").Error)
	require.NoError(t, submissionTestRows(db).Where("status = ?", model.TaskTerminalPending).UpdateColumn("updated_at", 0).Error)
	for range 2 {
		require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
	}
	countRefunds()
	var user model.User
	require.NoError(t, db.First(&user, 1).Error)
	require.Equal(t, 10000000, user.Quota)
	require.Zero(t, user.UsedQuota)
}

func TestTaskAccountingKlingNativeTaskReads(t *testing.T) {
	const name = "kling-3.0-turbo"
	r := klingLifecycleRouter(t, "")
	register := func(method, path string) {
		r.Handle(method, path, middleware.ConfigurableResource("", ""), middleware.TokenAuth(), RelayConfigurableResource)
	}
	register("GET", "/kling/tasks")
	register("POST", "/kling/tasks")
	register("GET", "/kling/v1/videos/text2video/:id")
	register("GET", "/kling/v1/videos/text2video")
	register("POST", "/kling/v1/videos/text2video")
	calls := 0
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method == "POST" && req.URL.Path == "/v1/videos/text2video" {
			return tokenStackTestResponse(`{"code":0,"data":{"task_id":"v1-own","task_status":"submitted"}}`), nil
		}
		t.Fatalf("unexpected upstream task query %s", req.URL.Path)
		return nil, nil
	})
	save := func(owner int, id, modelName string, status model.TaskStatus) {
		body := fmt.Sprintf(`{"code":0,"data":{"id":%q,"result_url":%q}}`, id, "media-"+id)
		task := model.Task{TaskID: "public-" + id, UserId: owner, ChannelId: 20, Platform: constant.TaskPlatform(fmt.Sprint(constant.ChannelTypeConfigurable)), Action: "kling-turbo", Status: status, Properties: model.Properties{OriginModelName: modelName}, PrivateData: model.TaskPrivateData{UpstreamTaskID: id, Key: "unit-key", KlingExternalID: "external-" + id, SubmissionPending: id == "held"}, Data: []byte(body)}
		require.NoError(t, model.DB.Create(&task).Error)
	}
	save(1, "paid", name, model.TaskStatusSuccess)
	save(1, "held", name, model.TaskStatusInProgress)
	save(2, "other", name, model.TaskStatusSuccess)
	save(1, "blocked", "unlisted", model.TaskStatusSuccess)
	createConfigurableResourceAbility(t, model.DB, 20, "unlisted", true, 1)
	create := seedanceCall(r, "POST", "/kling/v1/videos/text2video", `{"model_name":"kling-3.0-turbo","external_task_id":"client-v1","prompt":"scene"}`, 1)
	require.Equal(t, 200, create.Code, create.Body.String())
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Updates(map[string]any{"model_limits_enabled": true, "model_limits": name}).Error)
	own := seedanceCall(r, "GET", "/kling/v1/videos/text2video/client-v1", "", 1)
	require.Equal(t, 200, own.Code, own.Body.String())
	require.Equal(t, "v1-own", gjson.GetBytes(own.Body.Bytes(), "data.task_id").Str)
	foreign := seedanceCall(r, "GET", "/kling/v1/videos/text2video/v1-own", "", 2)
	require.Equal(t, 404, foreign.Code, foreign.Body.String())
	checkTurboItems := func(result gjson.Result) {
		t.Helper()
		require.True(t, result.IsArray())
		var ids []string
		for _, item := range result.Array() {
			id := item.Get("id").String()
			ids = append(ids, id)
			switch id {
			case "paid":
				require.Equal(t, "media-paid", item.Get("result_url").Str)
			case "held":
				require.Equal(t, "processing", item.Get("status").Str)
				require.NotContains(t, item.Raw, "media-held")
			}
		}
		require.ElementsMatch(t, []string{"paid", "held"}, ids)
	}
	bulk := seedanceCall(r, "GET", "/kling/tasks?task_ids=other,held,blocked,paid", "", 1)
	require.Equal(t, 200, bulk.Code, bulk.Body.String())
	checkTurboItems(gjson.GetBytes(bulk.Body.Bytes(), "data"))
	require.Equal(t, 1, calls, "ID lookups must be answered from owned local tasks")
	page := seedanceCall(r, "POST", "/kling/tasks", `{"limit":20}`, 1)
	require.Equal(t, 200, page.Code, page.Body.String())
	checkTurboItems(gjson.GetBytes(page.Body.Bytes(), "data.result"))
	require.True(t, gjson.GetBytes(page.Body.Bytes(), "data.next_cursor").Exists())
	external := seedanceCall(r, "GET", "/kling/tasks?external_task_ids=external-paid,external-other", "", 1)
	require.Equal(t, 200, external.Code, external.Body.String())
	require.Len(t, gjson.GetBytes(external.Body.Bytes(), "data").Array(), 1)
	require.Equal(t, "paid", gjson.GetBytes(external.Body.Bytes(), "data.0.id").Str)
	first := seedanceCall(r, "POST", "/kling/tasks", `{"limit":1}`, 1)
	require.True(t, gjson.GetBytes(first.Body.Bytes(), "data.has_more").Bool(), first.Body.String())
	cursor := gjson.GetBytes(first.Body.Bytes(), "data.next_cursor").Str
	require.NotEmpty(t, cursor)
	nextBody := fmt.Sprintf(`{"cursor":%q,"limit":1}`, cursor)
	next := seedanceCall(r, "POST", "/kling/tasks", nextBody, 1)
	require.Equal(t, 200, next.Code, next.Body.String())
	require.False(t, gjson.GetBytes(next.Body.Bytes(), "data.has_more").Bool())
	require.ElementsMatch(t, []string{"paid", "held"}, []string{
		gjson.GetBytes(first.Body.Bytes(), "data.result.0.id").Str,
		gjson.GetBytes(next.Body.Bytes(), "data.result.0.id").Str,
	})
	swapped := seedanceCall(r, "POST", "/kling/tasks", nextBody, 2)
	require.Equal(t, 400, swapped.Code)
	filter := seedanceCall(r, "POST", "/kling/tasks", `{"filters":[{"key":"status","values":["succeeded"]}]}`, 1)
	require.Equal(t, 200, filter.Code, filter.Body.String())
	require.Equal(t, "paid", gjson.GetBytes(filter.Body.Bytes(), "data.result.0.id").Str)
	require.EqualValues(t, 1, gjson.GetBytes(filter.Body.Bytes(), "data.count").Int())
	v1 := seedanceCall(r, "GET", "/kling/v1/videos/text2video?pageNum=1&pageSize=10", "", 1)
	require.Equal(t, 200, v1.Code, v1.Body.String())
	require.Len(t, gjson.GetBytes(v1.Body.Bytes(), "data").Array(), 1)
	require.Equal(t, "v1-own", gjson.GetBytes(v1.Body.Bytes(), "data.0.task_id").Str)
	require.NotContains(t, v1.Body.String(), "NOT_VISIBLE")
}

func TestTaskAccountingKlingUnifiedAndNativePrice(t *testing.T) {
	const name = "kling-3.0-turbo"
	for _, tc := range []struct {
		name, expr, responseFields string
		estimate, final            int
	}{
		{"no usage", "6000", "", 3000, 3000},
		{"explicit response", `response("units") ?? 1000`, `,"units":4000`, 500, 2000},
		{"zero actual", `response("units") ?? 1000`, `,"units":0`, 500, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := klingLifecycleRouter(t, "")
			router.POST("/v1/videos", middleware.TokenAuth(), middleware.Distribute(), RelayTask)
			tokenStackTestPrice(t, name, tc.expr)
			// Enough for the correct estimate and the first delivery; multiplying by
			// the default five seconds would reject the second request before dispatch.
			starting := tc.final + max(tc.final, tc.estimate)
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Update("remain_quota", starting).Error)
			posts := 0
			useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
				require.Equal(t, "/text-to-video/kling-3.0-turbo", req.URL.Path)
				posts++
				return tokenStackTestResponse(fmt.Sprintf(`{"code":0,"data":{"id":%d,"status":"succeeded","result_url":"https://media.invalid/owned"}%s}`, 900000000000000000+posts, tc.responseFields)), nil
			})
			native := seedanceCall(router, "POST", klingLifecyclePath, `{"prompt":"movie"}`, 1)
			require.Equal(t, http.StatusOK, native.Code, native.Body.String())
			unified := seedanceCall(router, "POST", "/v1/videos", `{"model":"kling-3.0-turbo","prompt":"movie","metadata":{"kling_capability":"turbo-text"}}`, 1)
			require.Equal(t, http.StatusOK, unified.Code, unified.Body.String())
			var tasks []model.Task
			require.NoError(t, model.DB.Order("id").Find(&tasks).Error)
			require.Len(t, tasks, 2)
			for i, task := range tasks {
				require.Equal(t, fmt.Sprint(900000000000000001+i), task.GetUpstreamTaskID())
				require.Equal(t, "kling-turbo", task.Action)
				require.EqualValues(t, model.TaskStatusSuccess, task.Status)
				require.Equal(t, tc.final, task.Quota)
				snapshot := task.PrivateData.BillingContext.TieredBillingSnapshot
				require.NotNil(t, snapshot)
				require.Equal(t, tc.estimate, snapshot.EstimatedQuotaAfterGroup)
			}
			w, k, _, _, _ := submissionTestBalances(t)
			require.Equal(t, 10000000-2*tc.final, w)
			require.Equal(t, starting-2*tc.final, k)
		})
	}
}

func expiredTaskReservation(t *testing.T) model.TaskSubmissionIssue {
	t.Helper()
	submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "unit", false)
	issue := model.TaskSubmissionIssue{RequestID: common.NewRequestId(), FundingSource: "wallet", UserID: 1, TokenID: 1, ReservedQuota: 500}
	_, err := model.ReserveTaskSubmission(&issue, -1, "seedancetest1", false, false)
	require.NoError(t, err)
	require.NoError(t, submissionTestRows(model.DB).Where("locked_by = ?", issue.RequestID).UpdateColumn("updated_at", 0).Error)
	return issue
}

func TestTaskAccountingDispatchRacesExpiredReservation(t *testing.T) {
	issue := expiredTaskReservation(t)
	dispatched, worker := make(chan error, 1), make(chan error, 1)
	go func() { dispatched <- model.SetTaskDispatch(issue.RequestID, 20, "viduq3-pro", true) }()
	go func() { worker <- service.RetryTaskSubmissionAccounting(t.Context(), 100) }()
	dispatchErr := <-dispatched
	require.NoError(t, <-worker)
	issue = submissionByRequest(t, model.DB, issue.RequestID)
	w, k, _, _, _ := submissionTestBalances(t)
	require.Equal(t, w, k)
	if dispatchErr == nil {
		require.Equal(t, model.TaskSubmissionUnconfirmed, issue.Status)
		require.Equal(t, 9999500, w)
	} else {
		require.EqualError(t, dispatchErr, "task reservation no longer in reserved")
		require.Equal(t, model.TaskRefunded, issue.Status)
		require.Equal(t, 10000000, w)
	}
}

func TestTaskAccountingTopUpRacesExpiredReservation(t *testing.T) {
	issue := expiredTaskReservation(t)
	topUp, worker := make(chan error, 1), make(chan error, 1)
	go func(extended model.TaskSubmissionIssue) {
		previous := extended.ReservedQuota
		extended.ReservedQuota = 900
		_, err := model.ReserveTaskSubmission(&extended, previous, "seedancetest1", false, false)
		topUp <- err
	}(issue)
	go func() { worker <- service.RetryTaskSubmissionAccounting(t.Context(), 100) }()
	topUpErr := <-topUp
	require.NoError(t, <-worker)
	issue = submissionByRequest(t, model.DB, issue.RequestID)
	w, k, _, _, _ := submissionTestBalances(t)
	require.Equal(t, w, k)
	if topUpErr == nil {
		require.Equal(t, model.TaskReserved, issue.Status)
		require.Equal(t, 900, issue.ReservedQuota)
		require.Equal(t, 10000000-900, w)
		require.NoError(t, submissionTestRows(model.DB).Where("locked_by = ?", issue.RequestID).UpdateColumn("updated_at", 0).Error)
	} else {
		require.EqualError(t, topUpErr, "task reservation already transferred")
		require.Equal(t, model.TaskRefunded, issue.Status)
		require.Equal(t, 10000000, w)
	}
	for range 2 {
		require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
	}
	w, k, _, _, _ = submissionTestBalances(t)
	require.Equal(t, 10000000, w)
	require.Equal(t, w, k)
}

func TestTaskAccountingUpgradeRetainsRedisAndOldRefund(t *testing.T) {
	router := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "fixture", false)
	db := model.DB
	const held = 80
	issue := model.TaskSubmissionIssue{RequestID: common.NewRequestId(), UserID: 1, TokenID: 1, Status: model.TaskRefundPending, ReservedQuota: held, TokenQuota: held, FundingSource: service.BillingSourceWallet}
	require.NoError(t, model.CreateTaskSubmissionTx(db, &issue))
	require.False(t, db.Migrator().HasTable("task_submission_issues"))
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 1).UpdateColumn("quota", 10000000-held).Error)
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 1).Updates(map[string]any{"remain_quota": 10000000 - held, "used_quota": held}).Error)
	addr := os.Getenv("TASK_TEST_REDIS_ADDR")
	if addr == "" {
		addr = miniredis.RunT(t).Addr()
	}
	client := redis.NewClient(&redis.Options{Addr: addr, DB: 11})
	oldEnabled, oldClient := common.RedisEnabled, common.RDB
	common.RedisEnabled, common.RDB = true, client
	t.Cleanup(func() { common.RedisEnabled, common.RDB = oldEnabled, oldClient; _ = client.Close() })
	check := func(expected int) {
		t.Helper()
		wallet, err := model.GetUserCache(1)
		require.NoError(t, err)
		key, err := model.GetTokenByKey("seedancetest1", false)
		require.NoError(t, err)
		require.Equal(t, expected, wallet.Quota)
		require.Equal(t, expected, key.RemainQuota)
		w, k, _, _, _ := submissionTestBalances(t)
		require.Equal(t, expected, w)
		require.Equal(t, expected, k)
	}
	check(10000000 - held)
	require.NoError(t, client.Set(t.Context(), "migration-test-sentinel", issue.RequestID, 0).Err())
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}))
	for range 2 {
		require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
	}
	check(10000000)
	issue = submissionByRequest(t, db, issue.RequestID)
	require.Equal(t, model.TaskRefunded, issue.Status)
	useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
		return tokenStackTestResponse(`{"task_id":"after-update","state":"created"}`), nil
	})
	res := seedanceCall(router, "POST", "/v1/videos", `{"model":"viduq3-pro","prompt":"scene"}`, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	check(9999500)
	require.Equal(t, issue.RequestID, client.Get(t.Context(), "migration-test-sentinel").Val())
}

func TestTaskAccountingArkDurationAcrossChannels(t *testing.T) {
	const name = "doubao-seedance-test"
	for _, channel := range []string{"direct", "configurable"} {
		t.Run(channel, func(t *testing.T) {
			r := submissionTestRouter(t, name, constant.ChannelTypeVolcEngine, "test", false)
			if channel == "configurable" {
				ch, err := model.GetChannelById(20, true)
				require.NoError(t, err)
				ch.Type = constant.ChannelTypeConfigurable
				ch.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "doubao-seedance-2"}})
				require.NoError(t, model.DB.Save(ch).Error)
			}
			tokenStackTestPrice(t, name, `100 * (response("duration") ?? 10)`)
			useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
				if req.Method == "POST" {
					return tokenStackTestResponse(`{"id":"cgt-test-duration"}`), nil
				}
				return tokenStackTestResponse(`{"id":"cgt-test-duration","status":"succeeded","duration":5,"usage":{"total_tokens":100,"completion_tokens":100},"content":{"video_url":"https://media.invalid/test"}}`), nil
			})
			s := seedanceCall(r, "POST", "/api/v3/contents/generations/tasks", `{"model":"doubao-seedance-test","content":[{"type":"text","text":"scene"}],"duration":5}`, 1)
			require.Equal(t, 200, s.Code, s.Body.String())
			f := seedanceCall(r, "GET", "/api/v3/contents/generations/tasks/cgt-test-duration", "", 1)
			require.Equal(t, 200, f.Code, f.Body.String())
			var task model.Task
			require.NoError(t, model.DB.First(&task).Error)
			w, k, _, _, _ := submissionTestBalances(t)
			require.EqualValues(t, model.TaskStatusSuccess, task.Status)
			require.Equal(t, 250, task.Quota)
			require.Equal(t, 9999750, w)
			require.Equal(t, w, k)
		})
	}
}

func TestTaskAccountingArkCancelledDelivery(t *testing.T) {
	for _, protocol := range []string{"ark", "sand", "sand_ark"} {
		t.Run(protocol, func(t *testing.T) {
			const url = "https://media.invalid/unfunded.mp4"
			const arkPath = "/api/v3/contents/generations/tasks"
			var r *gin.Engine
			modelName, path, input, id := "doubao-seedance-test", arkPath, `{"model":"doubao-seedance-test","content":[{"type":"text","text":"scene"}],"duration":5}`, "cgt-deleted"
			success := `{"id":"cgt-deleted","status":"succeeded","duration":5,"usage":{"total_tokens":100,"completion_tokens":100},"content":{"video_url":"` + url + `"}}`
			if protocol == "ark" {
				r = submissionTestRouter(t, modelName, constant.ChannelTypeVolcEngine, "unit", false)
			} else {
				modelName, id = relaycommon.MagiModel, "912379"
				if protocol == "sand" {
					path, input = relaycommon.SandGenerationsPath, sandTestRequest
					success = `{"id":"912379","status":"succeeded","duration":5,"output":{"videoUrl":"` + url + `"}}`
				} else {
					path, input = relaycommon.SandArkTasksPath, `{"model":"magi-2","content":[{"type":"text","text":"scene"}],"duration":5,"ratio":"16:9"}`
					success = `{"id":"912379","status":"succeeded","duration":5,"content":{"video_url":"` + url + `"}}`
				}
				r = sandTestRouter(t, "https://provider.invalid")
			}
			sub := useTaskTestSubscription(t)
			tokenStackTestPrice(t, modelName, `response("duration") ?? 1000`)
			useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost {
					return tokenStackTestResponse(fmt.Sprintf(`{"id":%q}`, id)), nil
				}
				return tokenStackTestResponse(success), nil
			})
			create := seedanceCall(r, http.MethodPost, path, input, 1)
			require.Less(t, create.Code, 300, create.Body.String())
			publicID := gjson.GetBytes(create.Body.Bytes(), "id").String()
			require.NotEmpty(t, publicID)
			_, err := model.AdminDeleteUserSubscription(sub.Id)
			require.NoError(t, err)
			for range 2 {
				res := seedanceCall(r, http.MethodGet, path+"/"+publicID, "", 1)
				require.Equal(t, http.StatusOK, res.Code, res.Body.String())
				require.Equal(t, "failed", gjson.GetBytes(res.Body.Bytes(), "status").Str, res.Body.String())
				require.Equal(t, publicID, gjson.GetBytes(res.Body.Bytes(), "id").String())
				require.Equal(t, "original billing account no longer exists", gjson.GetBytes(res.Body.Bytes(), "error.message").Str)
				require.NotContains(t, res.Body.String(), url)
			}
			w, k, _, _, _ := submissionTestBalances(t)
			require.Equal(t, 10000000, w)
			require.Equal(t, w, k)
			var refunds int64
			require.NoError(t, model.DB.Model(&model.Log{}).Where("type = ?", model.LogTypeRefund).Count(&refunds).Error)
			require.EqualValues(t, 1, refunds)
		})
	}
}

func TestTaskAccountingWanDuration(t *testing.T) {
	const name = "wan3.0-video"
	r := submissionTestRouter(t, name, constant.ChannelTypeAli, "unit", false)
	oldAdaptor, oldLimit, oldTimeout := service.GetTaskAdaptorFunc, constant.TaskQueryLimit, constant.TaskTimeoutMinutes
	service.GetTaskAdaptorFunc = func(p constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(p) }
	constant.TaskQueryLimit, constant.TaskTimeoutMinutes = 100, 0
	t.Cleanup(func() {
		service.GetTaskAdaptorFunc, constant.TaskQueryLimit, constant.TaskTimeoutMinutes = oldAdaptor, oldLimit, oldTimeout
	})
	tokenStackTestPrice(t, name, `100 * (response("usage.output_video_duration") ?? 10)`)
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.Method == "POST" {
			return tokenStackTestResponse(`{"output":{"task_id":"wan-review","task_status":"PENDING"}}`), nil
		}
		return tokenStackTestResponse(`{"output":{"task_status":"SUCCEEDED","task_id":"wan-review","video_url":"https://media.invalid/clip"},"usage":{"output_video_duration":5,"video_count":1}}`), nil
	})
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"wan3.0-video","prompt":"a cat","seconds":"5"}`, 1)
	require.Equal(t, 200, res.Code, res.Body.String())
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	require.Equal(t, 500, task.Quota)
	service.RunTaskPollingOnce(t.Context(), nil)
	require.NoError(t, model.DB.First(&task).Error)
	require.EqualValues(t, model.TaskStatusSuccess, task.Status)
	w, k, _, _, _ := submissionTestBalances(t)
	require.EqualValues(t, 5, gjson.GetBytes(task.Data, "usage.output_video_duration").Int())
	require.Equal(t, 250, task.Quota)
	require.Equal(t, 9999750, w)
	require.Equal(t, 9999750, k)
}

func TestTaskAccountingExpiredSubscriptionReceipt(t *testing.T) {
	r := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "unit", false)
	sub := useTaskTestSubscription(t)
	failTokenRefundUpdates(t)
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		resp := tokenStackTestResponse(`{"error":{"code":"invalid_request"}}`)
		resp.StatusCode = 400
		return resp, nil
	})
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"viduq3-pro","prompt":"cat"}`, 1)
	require.Equal(t, 500, res.Code, res.Body.String())
	db := model.DB
	issue := firstTestSubmission(t, db)
	require.Equal(t, model.TaskRefundPending, issue.Status)
	// A pre-upgrade cleanup could already have removed the receipt.
	removed := db.Where("request_id = ?", issue.RequestID).Delete(&model.SubscriptionPreConsumeRecord{})
	require.NoError(t, removed.Error)
	require.EqualValues(t, 1, removed.RowsAffected)
	require.NoError(t, db.Exec("DROP TRIGGER review_fail_token_refund").Error)
	require.NoError(t, submissionTestRows(db).Where("locked_by = ?", issue.RequestID).UpdateColumn("updated_at", 0).Error)
	const workers = 2
	done := make(chan error, workers)
	for range workers {
		go func() { done <- service.RetryTaskSubmissionAccounting(t.Context(), 10) }()
	}
	for range workers {
		require.NoError(t, <-done)
	}
	issue = submissionByRequest(t, db, issue.RequestID)
	require.NoError(t, db.First(sub, sub.Id).Error)
	_, k, _, _, _ := submissionTestBalances(t)

	require.Equal(t, model.TaskRefunded, issue.Status)
	require.Equal(t, 10000000, k)
	require.Zero(t, sub.AmountUsed)
}

func TestTaskAccountingInFlightResourceReservation(t *testing.T) {
	const name, path = "kling_image_recognize", "/kling/v1/videos/identify-face"
	r := seedanceTestRouter(t, "https://provider.invalid", "unit", name)
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	ch.Type = constant.ChannelTypeConfigurable
	ch.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "kling-video"}})
	db := model.DB
	require.NoError(t, db.Save(ch).Error)
	r.POST(path, middleware.ConfigurableResource("", ""), middleware.TokenAuth(), RelayConfigurableResource)
	useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
		issue := firstTestSubmission(t, db)
		require.Equal(t, model.ResourceInFlight, issue.Status)
		require.NoError(t, submissionTestRows(db).Where("locked_by = ?", issue.RequestID).UpdateColumn("updated_at", 0).Error)
		require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
		return tokenStackTestResponse(`{"code":0,"data":{"face_id":"found"}}`), nil
	})
	res := seedanceCall(r, "POST", path, `{"video_url":"https://media.invalid/cat"}`, 1)
	w, k, _, _, _ := submissionTestBalances(t)
	require.Equal(t, "found", gjson.GetBytes(res.Body.Bytes(), "data.face_id").Str, res.Body.String())
	require.Equal(t, 9999500, w)
	require.Equal(t, 9999500, k)
	require.Equal(t, 200, res.Code)
}

func TestTaskAccountingAbandonedResourceReservation(t *testing.T) {
	issue := expiredTaskReservation(t)
	stop, err := model.KeepResourceReservation(t.Context(), issue.RequestID)
	require.NoError(t, err)
	stop()
	// No gateway renews the dispatched request after restart.
	expired := common.GetTimestamp() - 3600
	require.NoError(t, submissionTestRows(model.DB).Where("locked_by = ?", issue.RequestID).UpdateColumns(map[string]any{"created_at": expired, "updated_at": expired}).Error)
	require.True(t, model.HasPendingTaskRefunds())
	for range 2 {
		require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
	}
	issue = submissionByRequest(t, model.DB, issue.RequestID)
	require.Equal(t, model.TaskRefunded, issue.Status)
	w, k, _, _, _ := submissionTestBalances(t)
	require.Equal(t, 10000000, w)
	require.Equal(t, w, k)
}

func TestTaskAccountingSubscriptionRefundAcrossReset(t *testing.T) {
	for _, keepReceipt := range []bool{false, true} {
		t.Run(fmt.Sprintf("base_receipt_%t", keepReceipt), func(t *testing.T) {
			submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "unit", false)
			sub := useTaskTestSubscription(t)
			issue := model.TaskSubmissionIssue{RequestID: common.NewRequestId(), FundingSource: "subscription", UserID: 1, TokenID: 1, SubscriptionID: sub.Id, ReservedQuota: 500}
			_, err := model.ReserveTaskSubmission(&issue, -1, "seedancetest1", false, false)
			require.NoError(t, err)
			db := model.DB
			now := common.GetTimestamp()
			beforeReset := now - 9*86400
			issue = submissionByRequest(t, db, issue.RequestID)
			issue.CreatedAt = beforeReset
			require.NoError(t, model.SaveTaskSubmissionTx(db, &issue))
			receipt := db.Model(&model.SubscriptionPreConsumeRecord{}).Where("request_id = ?", issue.RequestID)
			require.NoError(t, receipt.UpdateColumns(map[string]any{"created_at": beforeReset, "updated_at": beforeReset}).Error)
			// The old 500-unit hold was erased by a cycle reset. 300 units
			// have since been used for unrelated requests in the new period.
			require.NoError(t, db.Model(sub).UpdateColumns(map[string]any{"last_reset_time": now - 3600, "amount_used": 300}).Error)
			for _, next := range []int{750, 1000} {
				previous := issue.ReservedQuota
				issue.ReservedQuota = next
				_, err = model.ReserveTaskSubmission(&issue, previous, "seedancetest1", false, false)
				require.NoError(t, err)
			}
			if !keepReceipt {
				rows, err := model.CleanupSubscriptionPreConsumeRecords(7 * 86400)
				require.NoError(t, err)
				require.EqualValues(t, 1, rows)
			}
			refund := model.TaskSubmissionIssue{RequestID: issue.RequestID, UserID: 1, TokenID: 1, Status: model.TaskRefundPending}
			require.NoError(t, refund.Record())
			for range 2 {
				require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
			}
			require.NoError(t, db.First(sub, sub.Id).Error)
			require.EqualValues(t, 300, sub.AmountUsed)
			issue = submissionByRequest(t, db, issue.RequestID)
			require.Equal(t, model.TaskRefunded, issue.Status)
			wallet, token, _, _, _ := submissionTestBalances(t)
			require.Equal(t, 10000000, wallet)
			require.Equal(t, wallet, token)
		})
	}
}

func taskCycleSubscription(t *testing.T, dedicated bool) *model.UserSubscription {
	t.Helper()
	sub := useTaskTestSubscription(t)
	db := model.DB
	if dedicated {
		require.NoError(t, db.Model(sub).UpdateColumn("token_id", 1).Error)
		require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 1).UpdateColumn("remain_quota", sub.AmountTotal).Error)
	} else {
		require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 1).UpdateColumn("user_subscription_id", 0).Error)
	}
	require.NoError(t, db.Model(sub).UpdateColumn("last_reset_time", common.GetTimestamp()-86400).Error)
	return sub
}

// Use the production reset to replace the dedicated key's counters. The
// independent key's own quota survives the reset. In both cases 300 units in
// the new cycle have already been used by an unrelated request.
func advanceTaskSubscriptionCycle(t *testing.T, sub *model.UserSubscription) {
	t.Helper()
	db := model.DB
	var plan model.SubscriptionPlan
	require.NoError(t, db.First(&plan, sub.PlanId).Error)
	// The previous period began yesterday. The reset may happen in the same
	// second a task was accepted, so its reservation must remember that period.
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(sub).UpdateColumn("last_reset_time", common.GetTimestamp()).Error; err != nil {
			return err
		}
		return model.RefreshSubscriptionTokenQuotaTx(tx, sub, &plan)
	}))
	require.NoError(t, db.First(sub, sub.Id).Error)
	require.NoError(t, db.Model(sub).UpdateColumn("amount_used", 300).Error)
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", sub.TokenId).Updates(map[string]any{"remain_quota": sub.AmountTotal - 300, "used_quota": 300}).Error)
}

func checkTaskCycleBalances(t *testing.T, sub *model.UserSubscription, dedicated bool, cycleUsage, taskQuota int) {
	t.Helper()
	db := model.DB
	require.NoError(t, db.First(sub, sub.Id).Error)
	require.EqualValues(t, cycleUsage, sub.AmountUsed)
	wallet, key, _, _, _ := submissionTestBalances(t)
	require.Equal(t, 10000000, wallet)
	var token model.Token
	require.NoError(t, db.First(&token, 1).Error)
	if dedicated {
		require.Equal(t, 1, sub.TokenId)
		require.EqualValues(t, sub.AmountTotal-int64(cycleUsage), key)
		require.Equal(t, cycleUsage, token.UsedQuota)
	} else {
		require.NotEqual(t, 1, sub.TokenId)
		require.Equal(t, wallet-taskQuota, key)
		require.Equal(t, taskQuota, token.UsedQuota)
	}
}

func TestTaskAccountingAcceptedVideoAcrossSubscriptionReset(t *testing.T) {
	const name = "viduq3-pro"
	for _, dedicated := range []bool{false, true} {
		for _, tc := range []struct {
			name               string
			status             model.TaskStatus
			actual, cycleUsage int
		}{
			{"failure", model.TaskStatusFailure, 0, 300},
			{"failure_same_period", model.TaskStatusFailure, 0, 0},
			{"lower_quote", model.TaskStatusSuccess, 100, 300},
			{"extra_charge", model.TaskStatusSuccess, 700, 500},
		} {
			t.Run(fmt.Sprintf("%s/dedicated_%t", tc.name, dedicated), func(t *testing.T) {
				router := submissionTestRouter(t, name, constant.ChannelTypeVidu, "unit", false)
				sub := taskCycleSubscription(t, dedicated)
				tokenStackTestPrice(t, name, `response("units") ?? 1000`)
				useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
					return tokenStackTestResponse(`{"task_id":"accepted","state":"created"}`), nil
				})
				res := seedanceCall(router, http.MethodPost, "/v1/videos", `{"model":"viduq3-pro","prompt":"scene"}`, 1)
				require.Equal(t, http.StatusOK, res.Code, res.Body.String())
				var task model.Task
				require.NoError(t, model.DB.First(&task).Error)
				require.Equal(t, 500, task.Quota)
				require.NoError(t, model.DB.First(sub, sub.Id).Error)
				require.EqualValues(t, 500, sub.AmountUsed)
				samePeriod := tc.name == "failure_same_period"
				if !samePeriod {
					advanceTaskSubscriptionCycle(t, sub)
				}
				from := task.Status
				task.Status = tc.status
				result := &relaycommon.TaskInfo{Status: string(tc.status), BillingResponse: []byte(fmt.Sprintf(`{"units":%d}`, 2*tc.actual))}
				stale := task
				won, err := service.PersistVideoTaskResult(t.Context(), nil, &task, from, result)
				require.NoError(t, err)
				require.True(t, won)
				won, err = service.PersistVideoTaskResult(t.Context(), nil, &stale, from, result)
				require.NoError(t, err)
				require.False(t, won)
				require.NoError(t, model.DB.First(&task, task.ID).Error)
				require.Equal(t, tc.status, task.Status)
				require.Equal(t, tc.actual, task.Quota)
				checkTaskCycleBalances(t, sub, dedicated, tc.cycleUsage, tc.actual)
				if tc.actual < 500 {
					var refunds []model.Log
					require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeRefund).Find(&refunds).Error)
					require.Len(t, refunds, 1)
					want := 500 - tc.actual
					require.Equal(t, want, refunds[0].Quota)
					fundingCredit := 0
					if samePeriod {
						fundingCredit = want
					}
					tokenCredit := want
					if dedicated {
						tokenCredit = fundingCredit
					}
					fields := gjson.Parse(refunds[0].Other)
					require.Equal(t, fmt.Sprint(fundingCredit), fields.Get("subscription_refunded").Raw)
					require.Equal(t, fmt.Sprint(fundingCredit), fields.Get("refund_quota").Raw)
					require.Equal(t, fmt.Sprint(tokenCredit), fields.Get("token_refunded").Raw)
					require.Equal(t, sub.LastResetTime, fields.Get("subscription_period").Int())
					require.Equal(t, stale.SubscriptionReservation().Period, fields.Get("reservation_period").Int())
					require.Equal(t, task.TaskID, fields.Get("task_id").String())
				}
			})
		}
	}
}

func TestTaskAccountingRetryQuoteAcrossSubscriptionReset(t *testing.T) {
	const name = "alias"
	for _, dedicated := range []bool{false, true} {
		for _, topUp := range []bool{false, true} {
			t.Run(fmt.Sprintf("top_up_%t/dedicated_%t", topUp, dedicated), func(t *testing.T) {
				posts := 0
				var sub *model.UserSubscription
				router := tokenStackTestRouter(t, name, "doubao-seedance-2-5-260628", func(req *http.Request) (*http.Response, error) {
					posts++
					if posts == 1 {
						if topUp {
							advanceTaskSubscriptionCycle(t, sub)
						}
						res := tokenStackTestResponse(`{"error":{"code":"model_not_found"}}`)
						res.StatusCode = http.StatusTooManyRequests
						return res, nil
					}
					return tokenStackTestResponse(`{"id":"accepted"}`), nil
				})
				common.RetryTimes = 1
				sub = taskCycleSubscription(t, dedicated)
				backup, err := model.GetChannelById(20, true)
				require.NoError(t, err)
				backup.Id = 21
				backup.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "doubao-seedance-2"}})
				db := model.DB
				require.NoError(t, db.Create(backup).Error)
				createConfigurableResourceAbility(t, db, 21, name, true, 0)
				if topUp {
					tokenStackTestPrice(t, name, `response("units") ?? (param("tokenstack.duration")==nil ? 2000 : 1000)`)
				} else {
					tokenStackTestPrice(t, name, `param("tokenstack.duration")==nil ? 20 : 1000`)
					failTokenRefundUpdates(t)
				}
				res := seedanceCall(router, http.MethodPost, "/v1/videos", `{"model":"alias","prompt":"scene"}`, 1)
				require.Equal(t, http.StatusOK, res.Code, res.Body.String())
				require.Equal(t, 2, posts)
				var task model.Task
				require.NoError(t, db.First(&task).Error)
				if topUp {
					// The first 500 expired. The second 500 is still refundable
					// even though the total downward adjustment is 900.
					require.Equal(t, 1000, task.Quota)
					checkTaskCycleBalances(t, sub, dedicated, 800, 1000)
					from := task.Status
					task.Status = model.TaskStatusSuccess
					result := &relaycommon.TaskInfo{Status: model.TaskStatusSuccess, BillingResponse: []byte(`{"units":200}`)}
					stale := task
					won, err := service.PersistVideoTaskResult(t.Context(), nil, &task, from, result)
					require.NoError(t, err)
					require.True(t, won)
					won, err = service.PersistVideoTaskResult(t.Context(), nil, &stale, from, result)
					require.NoError(t, err)
					require.False(t, won)
					require.NoError(t, db.First(&task, task.ID).Error)
					require.EqualValues(t, model.TaskStatusSuccess, task.Status)
					require.Equal(t, 100, task.Quota)
					checkTaskCycleBalances(t, sub, dedicated, 300, 100)
					return
				}
				require.EqualValues(t, model.TaskStatusInProgress, task.Status)
				require.True(t, task.PrivateData.SubmissionPending)
				require.NoError(t, db.First(sub, sub.Id).Error)
				require.EqualValues(t, 500, sub.AmountUsed)
				require.NoError(t, db.Exec("DROP TRIGGER review_fail_token_refund").Error)
				advanceTaskSubscriptionCycle(t, sub)
				issue := submissionByRequest(t, db, res.Header().Get(common.RequestIdKey))
				require.NoError(t, submissionTestRows(db).Where("locked_by = ?", issue.RequestID).UpdateColumn("updated_at", 0).Error)
				for range 2 {
					require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
				}
				require.NoError(t, db.First(&task, task.ID).Error)
				require.EqualValues(t, model.TaskStatusNotStart, task.Status)
				require.Equal(t, 10, task.Quota)
				issue = submissionByRequest(t, db, issue.RequestID)
				require.Equal(t, model.TaskChargeSettled, issue.Status)
				checkTaskCycleBalances(t, sub, dedicated, 300, 10)
			})
		}
	}
}

func warmSubscriptionTaskFixture(t *testing.T) (*model.UserSubscription, string, func()) {
	t.Helper()
	const name = "viduq3-pro"
	router := submissionTestRouter(t, name, constant.ChannelTypeVidu, "unit", false)
	sub := taskCycleSubscription(t, true)
	key := "subscription" + strings.ReplaceAll(common.GetUUID(), "-", "")
	imageSettings := model.TokenImageSettings{Format: model.TokenImageFormatB64JSON, Store: model.TokenImageStoreOnlyStoreBase64}
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Updates(map[string]any{"key": key, "subscription_plan_id": sub.PlanId, "workspace_id": 72, "image_settings": imageSettings}).Error)
	useTaskTestRedis(t, 15)
	useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
		return tokenStackTestResponse(fmt.Sprintf(`{"task_id":%q,"state":"created"}`, common.GetUUID())), nil
	})
	submit := func() {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(`{"model":"viduq3-pro","prompt":"scene"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	}
	return sub, key, submit
}

func TestTaskAccountingWarmSubscriptionTokenUpgrade(t *testing.T) {
	sub, key, submit := warmSubscriptionTaskFixture(t)
	cacheKey := "token:" + common.GenerateHMAC(key)
	_, err := model.GetTokenByKey(key, false)
	require.NoError(t, err)
	// A previous release populated the routing fields but omitted the billing
	// identity. Preserve its extra 100 units of live usage during upgrade.
	require.NoError(t, common.RDB.HDel(t.Context(), cacheKey, "BillingSource", "SubscriptionPlanId", "UserSubscriptionId", "WorkspaceId", "ImageFormat", "ImageStore").Err())
	require.NoError(t, common.RDB.HSet(t.Context(), cacheKey, "RemainQuota", 4900, "UsedQuota", 100).Err())
	for range 2 {
		token, err := model.GetTokenByKey(key, false)
		require.NoError(t, err)
		require.Equal(t, "subscription", token.BillingSource)
		require.Equal(t, sub.Id, token.UserSubscriptionId)
		require.Equal(t, sub.PlanId, token.SubscriptionPlanId)
		require.Equal(t, 72, token.WorkspaceId)
		require.Equal(t, model.TokenImageSettings{Format: model.TokenImageFormatB64JSON, Store: model.TokenImageStoreOnlyStoreBase64}, token.ImageSettings)
		require.Equal(t, 4900, token.RemainQuota)
		require.Equal(t, 100, token.UsedQuota)
	}
	for range 2 {
		submit()
	}
	wallet, dbKey, tasks, _, _ := submissionTestBalances(t)
	require.Equal(t, 10000000, wallet)
	require.Equal(t, 4000, dbKey)
	require.EqualValues(t, 2, tasks)
	require.NoError(t, model.DB.First(sub, sub.Id).Error)
	require.EqualValues(t, 1000, sub.AmountUsed)
	token, err := model.GetTokenByKey(key, false)
	require.NoError(t, err)
	require.Equal(t, 3900, token.RemainQuota)
	require.Equal(t, 1100, token.UsedQuota)
}

func TestTaskAccountingWarmSubscriptionCycleReset(t *testing.T) {
	sub, key, submit := warmSubscriptionTaskFixture(t)
	submit()
	token, err := model.GetTokenByKey(key, false)
	require.NoError(t, err)
	require.Equal(t, 4500, token.RemainQuota)
	db := model.DB
	require.NoError(t, db.Model(&model.SubscriptionPlan{}).Where("id = ?", sub.PlanId).Updates(map[string]any{"quota_reset_period": model.SubscriptionResetCustom, "quota_reset_custom_seconds": 3600}).Error)
	model.InvalidateSubscriptionPlanCache(sub.PlanId)
	t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(sub.PlanId) })
	now := model.GetDBTimestamp()
	require.NoError(t, db.Model(sub).UpdateColumns(map[string]any{"last_reset_time": now - 3600, "next_reset_time": now}).Error)
	count, err := model.ResetDueSubscriptions(1)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	check := func(want int) {
		t.Helper()
		wallet, dbKey, _, _, _ := submissionTestBalances(t)
		require.Equal(t, 10000000, wallet)
		require.Equal(t, want, dbKey)
		token, err := model.GetTokenByKey(key, false)
		require.NoError(t, err)
		require.Equal(t, dbKey, token.RemainQuota)
		require.Equal(t, 5000-want, token.UsedQuota)
		require.NoError(t, db.First(sub, sub.Id).Error)
		require.EqualValues(t, token.UsedQuota, sub.AmountUsed)
	}
	check(5000)
	submit()
	check(4500)
}

func TestTaskAccountingManualSubscriptionReset(t *testing.T) {
	for _, dedicated := range []bool{false, true} {
		for _, advance := range []bool{false, true} {
			t.Run(fmt.Sprintf("dedicated_%t/advance_%t", dedicated, advance), func(t *testing.T) {
				router := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "unit", false)
				sub := taskCycleSubscription(t, dedicated)
				useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
					return tokenStackTestResponse(`{"task_id":"` + common.GetUUID() + `","state":"created"}`), nil
				})
				db := model.DB
				now := model.GetDBTimestamp()
				require.NoError(t, db.Model(&model.SubscriptionPlan{}).Where("id = ?", sub.PlanId).UpdateColumn("quota_reset_period", model.SubscriptionResetDaily).Error)
				require.NoError(t, db.Model(sub).UpdateColumns(map[string]any{"last_reset_time": now - 3600, "next_reset_time": now + 120}).Error)
				create := func() model.Task {
					t.Helper()
					res := seedanceCall(router, http.MethodPost, "/v1/videos", `{"model":"viduq3-pro","prompt":"cat"}`, 1)
					require.Equal(t, http.StatusOK, res.Code, res.Body.String())
					var task model.Task
					require.NoError(t, db.Where("task_id = ?", gjson.GetBytes(res.Body.Bytes(), "id").String()).Take(&task).Error)
					return task
				}
				fail := func(task model.Task) {
					t.Helper()
					from := task.Status
					task.Status = model.TaskStatusFailure
					copy := task
					result := &relaycommon.TaskInfo{Status: model.TaskStatusFailure}
					won, err := service.PersistVideoTaskResult(t.Context(), nil, &task, from, result)
					require.NoError(t, err)
					require.True(t, won)
					won, err = service.PersistVideoTaskResult(t.Context(), nil, &copy, from, result)
					require.NoError(t, err)
					require.False(t, won)
				}
				first := create()
				// Simulate a long-running task whose large receipt ID was deleted
				// by retention before a MySQL 5.7 restart reused a lower ID.
				first.PrivateData.SubscriptionHold.ReceiptID += 100000
				first.PrivateData.SubscriptionHold.ReceiptAt -= 9 * 86400
				require.NoError(t, db.Model(&first).UpdateColumn("private_data", first.PrivateData).Error)
				_, err := model.AdminResetUserSubscriptionsByPlan(1, sub.PlanId, advance)
				require.NoError(t, err)
				second := create()
				_, err = model.AdminResetUserSubscriptionsByPlan(1, sub.PlanId, advance)
				require.NoError(t, err)
				last := create()
				for _, old := range []model.Task{first, second} {
					fail(old)
				}
				require.NoError(t, db.First(sub, sub.Id).Error)
				require.EqualValues(t, 500, sub.AmountUsed)
				if !advance {
					require.Equal(t, now-3600, sub.LastResetTime)
					require.Equal(t, now+120, sub.NextResetTime)
				}
				wallet, key, _, _, _ := submissionTestBalances(t)
				require.Equal(t, 10000000, wallet)
				initial := wallet
				if dedicated {
					initial = 5000
				}
				require.Equal(t, initial-500, key)
				fail(last)
				require.NoError(t, db.First(sub, sub.Id).Error)
				require.Zero(t, sub.AmountUsed)
				_, key, _, _, _ = submissionTestBalances(t)
				require.Equal(t, initial, key)
			})
		}
	}
}

func submissionTestRows(db *gorm.DB) *gorm.DB {
	return db.Model(&model.SystemTask{}).Where("type = ?", model.SystemTaskTypeSubmissionRecovery)
}

func submissionByRequest(t *testing.T, db *gorm.DB, requestID string) model.TaskSubmissionIssue {
	t.Helper()
	issue, err := model.GetTaskSubmission(db, requestID)
	require.NoError(t, err)
	return *issue
}

func firstTestSubmission(t *testing.T, db *gorm.DB) model.TaskSubmissionIssue {
	t.Helper()
	var row model.SystemTask
	require.NoError(t, submissionTestRows(db).First(&row).Error)
	issue, err := model.ReadTaskSubmissionRow(model.DB, &row)
	require.NoError(t, err)
	return *issue
}

func updateSubmissionPayload(t *testing.T, db *gorm.DB, requestID, payload string) error {
	t.Helper()
	issue := submissionByRequest(t, db, requestID)
	issue.ChargeData, issue.NextRetryAt = payload, 0
	return model.SaveTaskSubmissionTx(db, &issue)
}

// Opens a second schema through the same LOG_SQL_DSN path as the gateway.
func setupMySQLFundingLogSchema(t *testing.T, separateAccounts bool) *gorm.DB {
	t.Helper()
	logs := testdb.AssetOpener(t, "")()
	require.NoError(t, logs.AutoMigrate(&model.Log{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}, &model.BillingStatementEvent{}))
	configureMySQLFundingAccounts(t, model.DB, logs, separateAccounts)
	return logs
}

func configureMySQLFundingAccounts(t *testing.T, primary, logs *gorm.DB, separateAccounts bool) {
	t.Helper()
	model.DB = primary
	logDSN := logs.Dialector.(*mysql.Dialector).DSN
	if separateAccounts {
		restricted := func(db *gorm.DB) string {
			cfg, err := driver.ParseDSN(db.Dialector.(*mysql.Dialector).DSN)
			require.NoError(t, err)
			cfg.User, cfg.Passwd = "review_"+rand.Text()[:16], rand.Text()
			require.Regexp(t, "^[a-zA-Z0-9_]+$", cfg.DBName)
			account := "'" + cfg.User + "'@'%'"
			require.NoError(t, db.Exec("CREATE USER "+account+" IDENTIFIED BY '"+cfg.Passwd+"'").Error)
			t.Cleanup(func() { require.NoError(t, db.Exec("DROP USER "+account).Error) })
			require.NoError(t, db.Exec("GRANT ALL ON "+cfg.DBName+".* TO "+account).Error)
			return cfg.FormatDSN()
		}
		mainDSN := restricted(primary)
		logDSN = restricted(logs)
		limited, err := gorm.Open(mysql.Open(mainDSN))
		require.NoError(t, err)
		model.DB = limited
		t.Cleanup(func() {
			model.DB = primary
			conn, err := limited.DB()
			require.NoError(t, err)
			require.NoError(t, conn.Close())
		})
	}
	t.Setenv("LOG_SQL_DSN", logDSN)
	oldMaster, oldLogType := common.IsMasterNode, common.LogSqlType
	common.IsMasterNode = false
	t.Cleanup(func() { common.IsMasterNode, common.LogSqlType = oldMaster, oldLogType })
	require.NoError(t, model.InitLogDB())
	pool, err := model.LOG_DB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
}

func TestMySQLTaskFundingAcrossSchemas(t *testing.T) {
	if os.Getenv("ASSET_TEST_MYSQL_DSN") == "" {
		t.Skip("requires isolated MySQL schemas")
	}
	for _, separate := range []bool{false, true} {
		for _, change := range []bool{false, true} {
			t.Run(fmt.Sprintf("separate_accounts_%t/change_%t", separate, change), func(t *testing.T) {
				checkMySQLFundingAcrossSchemas(t, separate, change)
			})
		}
	}
}

func checkMySQLFundingAcrossSchemas(t *testing.T, separate, change bool) {
	router := submissionTestRouter(t, "viduq3-pro", constant.ChannelTypeVidu, "unit", false)
	fixtureDB := model.DB
	logs := setupMySQLFundingLogSchema(t, separate)
	posts := 0
	useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
		posts++
		return tokenStackTestResponse(`{"task_id":"cross-schema-task","state":"created"}`), nil
	})
	blockTaskLogKind(t, logs, model.LogTypeConsume)
	res := seedanceCall(router, "POST", "/v1/videos", `{"model":"viduq3-pro","prompt":"scene"}`, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	req := res.Header().Get(common.RequestIdKey)
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	require.True(t, task.PrivateData.SubmissionPending)
	count := func(db *gorm.DB, table any, want int64) {
		t.Helper()
		var n int64
		if _, isLog := table.(*model.Log); isLog {
			db = db.Where("user_id = ?", task.UserId)
		}
		require.NoError(t, db.Model(table).Count(&n).Error)
		require.Equal(t, want, n)
	}
	count(logs, &model.Log{}, 0)
	require.NoError(t, logs.Exec("DROP TRIGGER block_task_log").Error)
	// Fail after the cross-schema INSERT, before the primary transaction commits.
	require.NoError(t, fixtureDB.Exec("CREATE TRIGGER reject_stats BEFORE UPDATE ON users FOR EACH ROW BEGIN IF NEW.request_count > OLD.request_count THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'temporary failure'; END IF; END").Error)
	retry := func() error {
		require.NoError(t, submissionTestRows(model.DB).Where("locked_by = ?", req).UpdateColumn("updated_at", 0).Error)
		return service.RetryTaskSubmissionAccounting(t.Context(), 100)
	}
	require.ErrorContains(t, retry(), "temporary failure")
	if separate {
		count(logs, &model.Log{}, 1)
		// A legacy installation could rotate a remote posting before the primary
		// database committed. The existing remote receipt must restore that ID.
		var original model.Log
		require.NoError(t, logs.Where("request_id = ?", req).First(&original).Error)
		require.NoError(t, logs.Delete(&original).Error)
		count(logs, &model.Log{}, 0)
	} else {
		count(logs, &model.Log{}, 0)
	}
	require.NoError(t, fixtureDB.Exec("DROP TRIGGER reject_stats").Error)
	finalSeparate := separate
	if change {
		finalSeparate = !separate
		// Restart against the same pair of schemas with a different account
		// policy while the main database still owns the pending request.
		configureMySQLFundingAccounts(t, fixtureDB, logs, finalSeparate)
	}
	require.NoError(t, retry())
	require.NoError(t, retry())
	count(logs, &model.Log{}, 1)
	count(model.DB, &model.Log{}, 0)
	var expectedReceipts int64
	if separate || finalSeparate {
		expectedReceipts++
	}
	count(logs.Where("event_type = ?", "task_log_receipt"), &model.BillingStatementEvent{}, expectedReceipts)

	var user model.User
	require.NoError(t, model.DB.First(&user, task.UserId).Error)
	require.Equal(t, 9999500, user.Quota)
	require.Equal(t, 1, user.RequestCount)
	require.Equal(t, 500, user.UsedQuota)
	require.Equal(t, 1, posts)
	fetch := seedanceCall(router, "GET", "/v1/videos/"+task.TaskID, "", 1)
	require.Equal(t, http.StatusOK, fetch.Code, fetch.Body.String())
	require.Eventually(t, func() bool {
		var n int64
		return logs.Model(&model.BillingUsageItem{}).Where("request_id = ? AND settlement_amount = ?", req, 500).Count(&n).Error == nil && n == 1
	}, 3*time.Second, 10*time.Millisecond)
	// Reproduce a process stopping before its asynchronous projection finished.
	require.NoError(t, logs.Where("request_id = ?", req).Delete(&model.BillingUsageItem{}).Error)
	n, err := model.DeleteOldLogBatch(t.Context(), common.GetTimestamp()+1, 20)
	require.NoError(t, err)
	require.Zero(t, n)
	count(logs, &model.Log{}, 1)
	count(logs, &model.BillingUsageItem{}, 0)
	// Recover the projection through the same backfill used by the admin
	// endpoint. Retrying the job and rotation must preserve a single charge.
	backfill, err := model.BackfillBillingV2FromLogs(model.BillingV2BackfillOptions{})
	require.NoError(t, err)
	require.Zero(t, backfill.Failed)
	count(logs.Where("request_id = ? AND settlement_amount = ? AND user_id = ?", req, 500, user.Id), &model.BillingUsageItem{}, 1)
	n, err = model.DeleteOldLogBatch(t.Context(), common.GetTimestamp()+1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
	count(logs, &model.Log{}, 0)
	count(logs, &model.BillingUsageItem{}, 1)
	require.NoError(t, model.DB.First(&user, task.UserId).Error)
	require.Equal(t, 9999500, user.Quota)
	require.Equal(t, 1, user.RequestCount)
	require.Equal(t, 500, user.UsedQuota)
	require.NoError(t, model.DB.First(&task, task.ID).Error)
	from := task.Status
	task.Status, task.FailReason = model.TaskStatusFailure, "provider failed"
	won, err := service.PersistPolledTask(t.Context(), &task, from)
	require.NoError(t, err)
	require.True(t, won)
	require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
	var refund model.Log
	require.NoError(t, logs.Where("type = ?", model.LogTypeRefund).Take(&refund).Error)
	require.Equal(t, 500, refund.Quota)
	require.NoError(t, model.DB.First(&user, task.UserId).Error)
	require.Equal(t, 10000000, user.Quota)
	require.Zero(t, user.UsedQuota)
	count(logs, &model.Log{}, 1)
	count(model.DB, &model.Log{}, 0)
	if finalSeparate {
		expectedReceipts++
	}
	count(logs.Where("event_type = ?", "task_log_receipt"), &model.BillingStatementEvent{}, expectedReceipts)
	require.False(t, logs.Migrator().HasTable("task_submission_log_receipts"))
	fetch = seedanceCall(router, "GET", "/v1/videos/"+task.TaskID, "", 1)
	require.Equal(t, http.StatusOK, fetch.Code, fetch.Body.String())
	require.Equal(t, "failed", gjson.GetBytes(fetch.Body.Bytes(), "status").String())
}
