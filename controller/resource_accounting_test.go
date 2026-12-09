package controller

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestTaskAccountingResourceGroupAndUsage(t *testing.T) {
	t.Run("same_database", func(t *testing.T) { checkResourceGroupAndUsage(t, false) })
	t.Run("separate_log_database", func(t *testing.T) { checkResourceGroupAndUsage(t, true) })
}

func TestTaskAccountingSynchronousResourceBusinessResult(t *testing.T) {
	const name, path = "kling_image_recognize", "/kling/v1/videos/identify-face"
	router := seedanceTestRouter(t, "https://resource.invalid", "unit", name)
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	ch.Type = constant.ChannelTypeConfigurable
	ch.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "kling-video"}})
	require.NoError(t, model.DB.Save(ch).Error)
	oldLog := common.LogConsumeEnabled
	common.LogConsumeEnabled = true
	t.Cleanup(func() { common.LogConsumeEnabled = oldLog })
	router.POST(path, middleware.ConfigurableResource("", ""), middleware.TokenAuth(), RelayConfigurableResource)
	body := ""
	useSubmissionTransport(t, func(*http.Request) (*http.Response, error) { return tokenStackTestResponse(body), nil })
	checkSource := func(t *testing.T, entry *model.Log, source string) {
		t.Helper()
		var item model.BillingUsageItem
		require.Eventually(t, func() bool {
			return model.LOG_DB.Where("log_id = ?", entry.Id).Limit(1).Find(&item).RowsAffected == 1
		}, 2*time.Second, 10*time.Millisecond)
		require.Equal(t, source, gjson.Get(entry.Other, "billing_source").String())
		require.Equal(t, source, item.BillingSource)
		require.EqualValues(t, entry.Quota, item.SettlementAmount)
	}
	for _, tc := range []struct {
		body         string
		status, cost int
	}{
		{`{"code":0,"data":{"face_id":"a"}}`, 200, 500},
		{`{"code":1203,"message":"no face"}`, 200, 0},
		{`{"code":"invalid_request","message":"rejected"}`, 200, 0},
		{`{"error":"bad provider response"}`, 502, 0},
		{`<html>unavailable</html>`, 502, 0},
	} {
		t.Run(tc.body, func(t *testing.T) {
			body = tc.body
			before, key, _, logs, _ := submissionTestBalances(t)
			res := seedanceCall(router, "POST", path, `{"video_url":"https://media.invalid/video"}`, 1)
			require.Equal(t, tc.status, res.Code, res.Body.String())
			after, keyAfter, _, logsAfter, _ := submissionTestBalances(t)
			require.Equal(t, tc.cost, before-after)
			require.Equal(t, tc.cost, key-keyAfter)
			if tc.cost == 0 {
				require.Equal(t, logs, logsAfter)
				return
			}
			require.Equal(t, logs+1, logsAfter)
			var charge model.Log
			require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", res.Header().Get(common.RequestIdKey), model.LogTypeConsume).Take(&charge).Error)
			require.Equal(t, 20, charge.ChannelId)
			require.Equal(t, name, charge.ModelName)
			require.Equal(t, "default", charge.Group)
			require.Equal(t, tc.cost, charge.Quota)
			require.False(t, gjson.Get(charge.Other, "task_id").Exists())
			checkSource(t, &charge, model.BillingSourceWallet)
		})
	}
	t.Run("subscription", func(t *testing.T) {
		sub := useTaskTestSubscription(t)
		before, _, _, _, _ := submissionTestBalances(t)
		body = `{"code":0,"data":{"face_id":"paid-face"}}`
		res := seedanceCall(router, "POST", path, `{"video_url":"https://media.invalid/video"}`, 1)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var entry model.Log
		require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", res.Header().Get(common.RequestIdKey), model.LogTypeConsume).Take(&entry).Error)
		require.NoError(t, model.DB.First(sub, sub.Id).Error)
		require.EqualValues(t, 500, sub.AmountUsed)
		after, _, _, _, _ := submissionTestBalances(t)
		require.Equal(t, before, after)
		checkSource(t, &entry, model.BillingSourceSubscription)
		require.EqualValues(t, sub.Id, gjson.Get(entry.Other, "subscription_id").Int())
	})
}

func checkResourceGroupAndUsage(t *testing.T, split bool) {
	t.Helper()
	const name, collection = "kling_extend", "/kling/v1/videos/video-extend"
	const ordered = `{"type":"ordered","groups":["default","video"]}`
	r := seedanceTestRouter(t, "https://video.invalid", "test", name)
	db := model.DB
	oldLog := common.LogConsumeEnabled
	common.LogConsumeEnabled = true
	t.Cleanup(func() { common.LogConsumeEnabled = oldLog })
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"default","video":"video"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"video":2}`))
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	ch.Group, ch.Type, ch.Priority = "video", constant.ChannelTypeConfigurable, common.GetPointer(int64(100))
	ch.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "kling-video"}})
	require.NoError(t, db.Save(ch).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "video", Model: name, ChannelId: 20, Enabled: true}).Error)
	token := db.Model(&model.Token{}).Where("id = ?", 1)
	require.NoError(t, token.Update("group_policy", ordered).Error)
	r.POST(collection, middleware.ConfigurableResource("", ""), middleware.TokenAuth(), RelayConfigurableResource)
	r.POST("/configured-extend", middleware.ConfigurableResource("kling-video", "video_extend_create"), middleware.TokenAuth(), RelayConfigurableResource)
	r.GET(collection+"/:id", middleware.ConfigurableResource("", ""), middleware.TokenAuth(), RelayConfigurableResource)
	calls := 0
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		calls++
		return tokenStackTestResponse(fmt.Sprintf(`{"code":0,"data":{"task_id":"job-%d","task_status":"submitted"}}`, calls)), nil
	})
	create := func(path string, status int) {
		t.Helper()
		res := seedanceCall(r, "POST", path, `{"video_id":"prior","prompt":"extend"}`, 1)
		require.Equal(t, status, res.Code, res.Body.String())
	}
	// Both public routing styles find the only eligible group.
	create(collection, 200)
	create("/configured-extend", 200)
	// The first group wins once it has a channel, despite its lower priority.
	primary := *ch
	primary.Id, primary.Group, primary.Priority = 21, "default", common.GetPointer(int64(1))
	require.NoError(t, db.Create(&primary).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "default", Model: name, ChannelId: 21, Enabled: true}).Error)
	create(collection, 200)
	var tasks []model.Task
	require.NoError(t, db.Order("id").Find(&tasks).Error)
	require.Len(t, tasks, 3)
	require.Equal(t, []int{20, 20, 21}, []int{tasks[0].ChannelId, tasks[1].ChannelId, tasks[2].ChannelId})
	// Read job-1 through the same key after a higher-ranked group became eligible.
	before, beforeKey, _, _, _ := submissionTestBalances(t)
	var beforeUser model.User
	require.NoError(t, db.First(&beforeUser, 1).Error)
	var beforeChannel model.Channel
	require.NoError(t, db.First(&beforeChannel, 20).Error)
	logDB := db
	if split {
		logDB = testdb.AssetOpener(t, "file:resource_usage_split?mode=memory&cache=shared")()
		require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.BillingStatementEvent{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
		model.LOG_DB = logDB
	}
	blockTaskLogKind(t, logDB, model.LogTypeConsume)
	result := seedanceCall(r, "GET", collection+"/job-1", "", 1)
	require.Equal(t, 200, result.Code, result.Body.String())
	reqID := result.Header().Get(common.RequestIdKey)
	issue := submissionByRequest(t, db, reqID)
	require.Equal(t, model.ResourceChargePending, issue.Status)
	require.Equal(t, tasks[0].TaskID, issue.PublicTaskID)
	require.NoError(t, logDB.Exec("DROP TRIGGER block_task_log").Error)
	require.NoError(t, submissionTestRows(db).Where("locked_by = ?", issue.RequestID).UpdateColumn("updated_at", 0).Error)
	if split {
		// The log commits remotely before the primary transaction rolls back.
		failUsage := "CREATE TRIGGER block_resource_usage BEFORE UPDATE ON users FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'usage unavailable'"
		if db.Dialector.Name() == "sqlite" {
			failUsage = "CREATE TRIGGER block_resource_usage BEFORE UPDATE ON users BEGIN SELECT RAISE(ABORT, 'usage unavailable'); END"
		}
		require.NoError(t, db.Exec(failUsage).Error)
		require.Error(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
		var n int64
		require.NoError(t, logDB.Model(&model.Log{}).Where("request_id = ? AND type = ?", reqID, model.LogTypeConsume).Count(&n).Error)
		require.EqualValues(t, 1, n)
		require.NoError(t, db.Exec("DROP TRIGGER block_resource_usage").Error)
		require.NoError(t, submissionTestRows(db).Where("locked_by = ?", issue.RequestID).UpdateColumn("updated_at", 0).Error)
	}
	for range 2 {
		require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
	}
	var entries []model.Log
	require.NoError(t, logDB.Where("request_id = ? AND type = ?", reqID, model.LogTypeConsume).Find(&entries).Error)
	require.Len(t, entries, 1)
	require.Equal(t, 20, entries[0].ChannelId)
	require.Equal(t, "video", entries[0].Group)
	require.Equal(t, 1000, entries[0].Quota)
	require.Equal(t, tasks[0].TaskID, gjson.Get(entries[0].Other, "task_id").String())
	var afterUser model.User
	require.NoError(t, db.First(&afterUser, 1).Error)
	require.Equal(t, beforeUser.UsedQuota+1000, afterUser.UsedQuota)
	require.Equal(t, beforeUser.RequestCount+1, afterUser.RequestCount)
	var afterChannel model.Channel
	require.NoError(t, db.First(&afterChannel, 20).Error)
	require.Equal(t, beforeChannel.UsedQuota+1000, afterChannel.UsedQuota)
	require.Equal(t, 404, seedanceCall(r, "GET", collection+"/missing", "", 1).Code)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"kling_extend":0}`))
	require.Equal(t, 200, seedanceCall(r, "GET", collection+"/job-1", "", 1).Code)
	after, afterKey, _, _, _ := submissionTestBalances(t)
	require.Equal(t, before-1000, after)
	require.Equal(t, beforeKey-1000, afterKey)
	require.Equal(t, 3, calls)
	// An Auto key with a restricted snapshot cannot fall back to other groups.
	require.NoError(t, token.Updates(map[string]any{"group": "auto", "group_policy": "", "auto_groups": `["default"]`}).Error)
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", 21).Update("enabled", false).Error)
	create("/configured-extend", 503)
	require.Equal(t, 3, calls)
}

func TestResourceRetryLogsTerminalProxyFailure(t *testing.T) {
	for _, strategy := range model.RoutingStrategies() {
		t.Run(strategy, func(t *testing.T) {
			preserveSmartRetryTestConfiguration(t)
			const name, path = "kling_image_recognize", "/kling/v1/videos/identify-face"
			r := seedanceTestRouter(t, "https://unit.invalid", "unit", name)
			db := model.DB
			oldError := constant.ErrorLogEnabled
			constant.ErrorLogEnabled = true
			t.Cleanup(func() { constant.ErrorLogEnabled = oldError })
			common.RetryTimes = 3
			require.NoError(t, db.AutoMigrate(&model.RoutingStrategySnapshot{}, &model.RetryRouteEvent{}))
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"default","backup":"backup"}`))
			require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"backup":1}`))
			require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["default","backup"]`))
			require.NoError(t, model.UpsertRoutingStrategySnapshot(&model.RoutingStrategySnapshot{Strategy: strategy, UserGroup: "default", Groups: `["default","backup"]`, Scores: `{}`, Config: `{}`}))
			require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 1).Updates(map[string]any{"group": "auto", "group_policy": fmt.Sprintf(`{"type":"routing_strategy","strategy":"%s"}`, strategy), "cross_group_retry": true}).Error)
			base, err := model.GetChannelById(20, true)
			require.NoError(t, err)
			base.Type = constant.ChannelTypeConfigurable
			base.RetryEnabled = common.GetPointer(false)
			cfg := dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "kling-video"}}
			base.SetSetting(cfg)
			require.NoError(t, db.Save(base).Error)
			backup := *base
			backup.Id, backup.Group, backup.Name = 21, "backup", "backup"
			cfg.Proxy = "invalid-in-review"
			backup.SetSetting(cfg)
			require.NoError(t, db.Create(&backup).Error)
			createConfigurableResourceAbility(t, db, 21, name, true, 0)
			require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", 21).Update("group", "backup").Error)
			r.POST(path, middleware.ConfigurableResource("", ""), middleware.TokenAuth(), RelayConfigurableResource)
			calls := 0
			useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
				calls++
				response := tokenStackTestResponse(`{"error":{"message":"first overloaded","type":"server_error"}}`)
				response.StatusCode = http.StatusServiceUnavailable
				response.Header.Set("X-Request-Id", "primary-attempt")
				response.Header.Set("Retry-After", "30")
				return response, nil
			})
			res := seedanceCall(r, "POST", path, `{"video_url":"https://media.invalid/video"}`, 1)
			id := res.Header().Get(common.RequestIdKey)
			admin, _, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 0, "", id, "")
			require.NoError(t, err)
			user, _, err := model.GetUserLogs(1, model.LogTypeError, 0, 0, "", "", 0, 10, "", id, "", "", nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusInternalServerError, res.Code)
			require.Equal(t, 1, calls)
			require.Len(t, admin, 2)
			require.Len(t, user, 1)
			require.Equal(t, 21, admin[0].ChannelId)
			require.Equal(t, 20, admin[1].ChannelId)
			require.Equal(t, "primary-attempt", admin[1].UpstreamRequestId)
			require.Empty(t, admin[0].UpstreamRequestId)
			require.Empty(t, res.Header().Get("X-Request-Id"))
			require.Empty(t, res.Header().Get("Retry-After"))
			require.EqualValues(t, 503, gjson.Get(admin[1].Other, "status_code").Int())
			require.EqualValues(t, 500, gjson.Get(admin[0].Other, "status_code").Int())
			require.EqualValues(t, http.StatusInternalServerError, gjson.Get(user[0].Other, "status_code").Int())
			require.Equal(t, admin[0].Content, user[0].Content)
		})
	}
}
