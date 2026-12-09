package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

func openRelayRetryEventTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	originalDB := model.DB
	originalLogDB := model.LOG_DB
	originalSQLite := common.UsingSQLite
	originalMySQL := common.UsingMySQL
	originalPostgreSQL := common.UsingPostgreSQL
	originalRedisEnabled := common.RedisEnabled

	common.UsingSQLite = true
	common.UsingMySQL = false
	common.UsingPostgreSQL = false
	common.RedisEnabled = false
	model.InitColForTest()

	db, err := gorm.Open(sqlite.Open("file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Workspace{}, &model.Log{}, &model.RetryRouteEvent{}))
	model.DB = db
	model.LOG_DB = db

	t.Cleanup(func() {
		model.DB = originalDB
		model.LOG_DB = originalLogDB
		common.UsingSQLite = originalSQLite
		common.UsingMySQL = originalMySQL
		common.UsingPostgreSQL = originalPostgreSQL
		common.RedisEnabled = originalRedisEnabled
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	return db
}

func TestShouldRetryRespectsSelectedChannelRetrySwitch(t *testing.T) {
	originalRetryTimes := common.RetryTimes
	common.RetryTimes = 1
	t.Cleanup(func() {
		common.RetryTimes = originalRetryTimes
	})

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	common.SetContextKey(c, constant.ContextKeyChannelRetryEnabled, false)

	err := types.NewOpenAIError(
		errors.New("upstream overloaded"),
		types.ErrorCodeBadResponseStatusCode,
		http.StatusInternalServerError,
	)

	require.False(t, shouldRetry(c, err, 1))
}

func TestShouldRetryAllowsPendingUserTokenGroupWhenChannelRetryDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	common.SetContextKey(c, constant.ContextKeyChannelRetryEnabled, false)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{})

	err := types.NewOpenAIError(
		errors.New("upstream overloaded"),
		types.ErrorCodeBadResponseStatusCode,
		http.StatusInternalServerError,
	)

	require.True(t, shouldRetryWithTokenGroupPlan(c, err, 1, true))
	require.False(t, shouldRetryWithTokenGroupPlan(c, err, 1, false))
}

func TestShouldRetryChannelPolicyOverridesGlobalPolicy(t *testing.T) {
	origRules := operation_setting.AutomaticRetryPolicyRules
	t.Cleanup(func() { operation_setting.AutomaticRetryPolicyRules = origRules })
	operation_setting.AutomaticRetryPolicyRules = []operation_setting.RetryPolicyRule{
		{
			Name:        "global retry 500",
			Action:      operation_setting.RetryPolicyActionRetry,
			StatusCodes: "500",
		},
	}

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	common.SetContextKey(c, constant.ContextKeyChannelRetryEnabled, true)
	common.SetContextKey(c, constant.ContextKeyChannelId, 29)
	common.SetContextKey(c, constant.ContextKeyChannelType, 1)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{
		RetryPolicyRules: []dto.RetryPolicyRule{
			{
				Name:   "channel skips private ip",
				Action: operation_setting.RetryPolicyActionSkipRetry,
				MessageContains: []string{
					"private ip",
				},
			},
		},
	})
	c.Set("original_model", "gpt-image-2")

	err := types.NewOpenAIError(
		errors.New("download image failed: private ip rejected"),
		types.ErrorCodeBadResponseStatusCode,
		http.StatusInternalServerError,
	)

	require.False(t, shouldRetry(c, err, 1))
}

func TestShouldRetryGlobalPolicyOverridesStatusCodeFallback(t *testing.T) {
	origRules := operation_setting.AutomaticRetryPolicyRules
	t.Cleanup(func() { operation_setting.AutomaticRetryPolicyRules = origRules })
	operation_setting.AutomaticRetryPolicyRules = []operation_setting.RetryPolicyRule{
		{
			Name:   "global retry private ip",
			Action: operation_setting.RetryPolicyActionRetry,
			Models: []string{
				"gpt-image-2",
			},
			MessageContains: []string{
				"private ip",
			},
		},
	}

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	common.SetContextKey(c, constant.ContextKeyChannelRetryEnabled, true)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{})
	c.Set("original_model", "gpt-image-2")

	err := types.NewOpenAIError(
		errors.New("download image failed: private ip rejected"),
		types.ErrorCodeBadResponseStatusCode,
		http.StatusBadRequest,
	)

	require.True(t, shouldRetry(c, err, 1))
}

func TestShouldRetryPolicyMaxRetriesCapsRecoveryAttempts(t *testing.T) {
	origRules := operation_setting.AutomaticRetryPolicyRules
	t.Cleanup(func() { operation_setting.AutomaticRetryPolicyRules = origRules })
	operation_setting.AutomaticRetryPolicyRules = []operation_setting.RetryPolicyRule{
		{
			Name:        "codex encrypted recovery",
			Action:      operation_setting.RetryPolicyActionRetry,
			StatusCodes: "400",
			MessageContains: []string{
				"encrypted content",
			},
			RetryGroups: []string{"codex-primary"},
			MaxRetries:  1,
		},
	}

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	common.SetContextKey(c, constant.ContextKeyChannelRetryEnabled, true)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{})
	c.Set("original_model", "gpt-5")

	err := types.NewOpenAIError(
		errors.New("status_code=400, The encrypted content gAAA could not be verified"),
		types.ErrorCodeBadResponseStatusCode,
		http.StatusBadRequest,
	)

	require.True(t, shouldRetry(c, err, 2))
	c.Set("relay_retry_index", 1)
	require.False(t, shouldRetry(c, err, 1))
}

func TestShouldRetryChannelPolicyRecoveryOverridesAffinitySkip(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	common.SetContextKey(c, constant.ContextKeyChannelRetryEnabled, true)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{
		RetryPolicyRules: []dto.RetryPolicyRule{
			{
				Name:        "channel codex recovery",
				Action:      operation_setting.RetryPolicyActionRetry,
				StatusCodes: "400",
				MessageContains: []string{
					"encrypted content",
				},
				RetryGroups: []string{"codex-primary"},
				MaxRetries:  1,
			},
		},
	})
	c.Set("original_model", "gpt-5")
	c.Set("relay_retry_index", 0)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"prompt_cache_key":"codex-session"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	_, _ = service.GetPreferredChannelByAffinity(c, "gpt-5", "default")
	require.True(t, service.ShouldSkipRetryAfterChannelAffinityFailure(c))

	err := types.NewOpenAIError(
		errors.New("status_code=400, The encrypted content gAAA could not be verified"),
		types.ErrorCodeBadResponseStatusCode,
		http.StatusBadRequest,
	)

	require.True(t, shouldRetry(c, err, 1))

	recovery, ok := service.GetRetryPolicyRecovery(c)
	require.True(t, ok)
	require.Equal(t, operation_setting.RetryPolicySourceChannel, recovery.Source)
	require.Equal(t, []string{"codex-primary"}, recovery.RetryGroups)
	require.True(t, service.RetryPolicyRecoveryAllowsAffinityRetry(c))
}

func TestShouldRetryExistingRecoveryContextStillHonorsMaxRetries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	common.SetContextKey(c, constant.ContextKeyChannelRetryEnabled, true)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{})
	c.Set("original_model", "gpt-5")
	service.SetRetryPolicyRecovery(c, operation_setting.RetryPolicyDecision{
		Matched:     true,
		ShouldRetry: true,
		Source:      operation_setting.RetryPolicySourceGlobal,
		RuleName:    "codex encrypted recovery",
		RetryGroups: []string{"codex-primary"},
		MaxRetries:  1,
	})
	c.Set("relay_retry_index", 1)

	err := types.NewOpenAIError(
		errors.New("upstream overloaded"),
		types.ErrorCodeBadResponseStatusCode,
		http.StatusInternalServerError,
	)

	require.False(t, shouldRetry(c, err, 1))
}

func TestShouldRetryGlobalFailoverPolicySetsRecoveryTargets(t *testing.T) {
	origRules := operation_setting.AutomaticRetryPolicyRules
	t.Cleanup(func() { operation_setting.AutomaticRetryPolicyRules = origRules })
	operation_setting.AutomaticRetryPolicyRules = []operation_setting.RetryPolicyRule{
		{
			Name:        "global failover 500",
			Action:      operation_setting.RetryPolicyActionFailover,
			StatusCodes: "500",
			Targets: operation_setting.RetryPolicyTargets{
				Groups:      []string{"backup"},
				ChannelIDs:  []int{28},
				ChannelTags: []string{"stable"},
			},
			Strategy: operation_setting.RetryPolicyStrategy{
				MaxRetries:           2,
				ExcludeFailedChannel: true,
			},
		},
	}

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	common.SetContextKey(c, constant.ContextKeyChannelRetryEnabled, true)
	common.SetContextKey(c, constant.ContextKeyChannelId, 12)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{})
	c.Set("original_model", "gpt-5")
	c.Set("relay_retry_index", 0)

	err := types.NewOpenAIError(
		errors.New("upstream overloaded"),
		types.ErrorCodeBadResponseStatusCode,
		http.StatusInternalServerError,
	)

	require.True(t, shouldRetry(c, err, 1))
	recovery, ok := service.GetRetryPolicyRecovery(c)
	require.True(t, ok)
	require.Equal(t, operation_setting.RetryPolicyActionFailover, recovery.Action)
	require.Equal(t, []string{"backup"}, recovery.RetryGroups)
	require.Equal(t, []int{28}, recovery.TargetChannelIDs)
	require.Equal(t, []string{"stable"}, recovery.TargetTags)
	require.Equal(t, 12, recovery.ExcludeChannelID)
	require.Equal(t, 2, recovery.MaxRetries)
}

func TestShouldRetryRecordsRetryRouteEvent(t *testing.T) {
	openRelayRetryEventTestDB(t)
	origRules := operation_setting.AutomaticRetryPolicyRules
	t.Cleanup(func() { operation_setting.AutomaticRetryPolicyRules = origRules })
	operation_setting.AutomaticRetryPolicyRules = []operation_setting.RetryPolicyRule{
		{
			Name:        "global failover 500",
			Action:      operation_setting.RetryPolicyActionFailover,
			StatusCodes: "500",
			Targets: operation_setting.RetryPolicyTargets{
				Groups: []string{"backup"},
			},
			Strategy: operation_setting.RetryPolicyStrategy{
				MaxRetries: 1,
			},
		},
	}

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	c.Set(common.RequestIdKey, "req-retry-event")
	c.Set("relay_retry_index", 0)
	common.SetContextKey(c, constant.ContextKeyChannelRetryEnabled, true)
	common.SetContextKey(c, constant.ContextKeyChannelId, 10)
	common.SetContextKey(c, constant.ContextKeyChannelName, "primary")
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-4o")
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{})

	err := types.NewOpenAIError(
		errors.New("upstream exploded"),
		types.ErrorCodeBadResponseStatusCode,
		http.StatusInternalServerError,
	)

	require.True(t, shouldRetry(c, err, 1))

	events, total, getErr := model.GetRetryRouteEvents(model.RetryRouteEventQuery{RequestId: "req-retry-event", Page: 1, PageSize: 20})
	require.NoError(t, getErr)
	require.Equal(t, int64(1), total)
	require.Equal(t, "global failover 500", events[0].RuleName)
	require.Equal(t, operation_setting.RetryPolicyActionFailover, events[0].Action)
	require.Equal(t, 10, events[0].SourceChannelId)
	require.Equal(t, "gpt-4o", events[0].OriginalModel)
}

func TestProcessChannelErrorPersistsStructuredErrorWithoutRequestDetails(t *testing.T) {
	openRelayRetryEventTestDB(t)
	originalErrorLogEnabled := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = true
	t.Cleanup(func() { constant.ErrorLogEnabled = originalErrorLogEnabled })
	require.NoError(t, model.DB.Create(&model.User{Id: 1, Username: "alice", Password: "password", Setting: "{}"}).Error)

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions?debug=1", strings.NewReader(`{"messages":[{"role":"user","content":"private prompt"}]}`))
	c.Request.Header.Set("Authorization", "Bearer sk-private")
	c.Request.RemoteAddr = "203.0.113.10:12345"
	c.Set(common.RequestIdKey, "req-structured-error")
	c.Set("id", 1)
	c.Set("username", "alice")
	c.Set("token_name", "prod-token")
	c.Set("token_id", 3)
	c.Set("original_model", "gpt-4o")
	c.Set("group", "default")
	c.Set("channel_id", 10)
	c.Set("channel_name", "primary")
	c.Set("channel_type", 1)
	event := &model.RetryRouteEvent{RequestId: "req-structured-error", Matched: true, RuleName: "failover"}
	require.NoError(t, model.RecordRetryRouteEvent(event))
	service.SetCurrentRetryRouteEventID(c, event.Id)

	err := types.NewOpenAIError(
		errors.New("upstream exploded"),
		types.ErrorCodeBadResponseStatusCode,
		http.StatusInternalServerError,
	)
	processChannelError(c, types.ChannelError{ChannelId: 10}, err)

	var log model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeError).First(&log).Error)
	require.Equal(t, "req-structured-error", log.RequestId)
	require.Equal(t, "gpt-4o", log.ModelName)
	require.Equal(t, 10, log.ChannelId)
	require.Equal(t, "203.0.113.10", log.Ip)
	require.Contains(t, log.Content, "upstream exploded")

	var other map[string]interface{}
	require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
	require.Equal(t, "/v1/chat/completions", other["request_path"])
	require.Equal(t, "POST", other["request_method"])
	require.Equal(t, "bad_response_status_code", other["error_code"])
	require.Contains(t, other, "retry_route_event_ids")
	require.NotContains(t, other, "request_hash")
	require.NotContains(t, other, "request_log_lookup")
	require.NotContains(t, other, "error_request_log_id")
	require.NotContains(t, log.Other, "private prompt")
	require.NotContains(t, log.Other, "sk-private")

	var updatedEvent model.RetryRouteEvent
	require.NoError(t, model.DB.First(&updatedEvent, event.Id).Error)
	require.Equal(t, log.Id, updatedEvent.LogId)
}

func TestRecordRelayErrorLogHonorsDisabledConfigAndNoRecordOption(t *testing.T) {
	openRelayRetryEventTestDB(t)
	originalErrorLogEnabled := constant.ErrorLogEnabled
	t.Cleanup(func() { constant.ErrorLogEnabled = originalErrorLogEnabled })

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	constant.ErrorLogEnabled = false
	require.Zero(t, service.RecordRelayErrorLog(c, nil, types.NewError(errors.New("disabled"), types.ErrorCodeBadResponse)))

	constant.ErrorLogEnabled = true
	require.Zero(t, service.RecordRelayErrorLog(c, nil, types.NewError(errors.New("expected quota rejection"), types.ErrorCodeInsufficientUserQuota, types.ErrOptionWithNoRecordErrorLog())))

	var count int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("type = ?", model.LogTypeError).Count(&count).Error)
	require.Zero(t, count)
}

func TestRelayTransportReasonIsPerFailureAndAdminOnly(t *testing.T) {
	db := openRelayRetryEventTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Channel{}))
	previous := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = true
	t.Cleanup(func() { constant.ErrorLogEnabled = previous })
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "alice", Setting: "{}"}).Error)

	service.InitHttpClient()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	const requestID = "req-transport-cancel-timeout"
	c.Set(common.RequestIdKey, requestID)
	c.Set("id", 1)
	c.Set("channel_id", 115)
	c.Set("original_model", "grok-4.7")
	ch := &types.ChannelError{ChannelId: 115}
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{}}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	for attempt, ctx := range []context.Context{canceled, expired, canceled} {
		c.Set("relay_retry_index", attempt)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/?key=private-test-value", nil)
		require.NoError(t, err)
		_, err = channel.DoRequest(c, req, info)
		require.Error(t, err)
		apiErr := types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
		require.Equal(t, "upstream error: do request failed", apiErr.ToOpenAIError().Message)
		id := service.RecordRelayErrorLog(c, ch, apiErr)
		require.Positive(t, id)
		require.Equal(t, id, service.RecordRelayErrorLog(c, ch, apiErr))
	}

	adminLogs, _, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 0, "", requestID, "")
	require.NoError(t, err)
	require.Len(t, adminLogs, 3)
	for i, reason := range []string{"Request canceled (context canceled)", "Upstream request timed out", "Request canceled (context canceled)"} {
		var other struct {
			AdminInfo map[string]interface{} `json:"admin_info"`
		}
		require.NoError(t, common.UnmarshalJsonStr(adminLogs[i].Other, &other))
		require.Equal(t, reason, other.AdminInfo["upstream_transport_reason"])
		require.NotContains(t, adminLogs[i].Other, "private-test-value")
	}
	userLogs, _, err := model.GetUserLogs(1, model.LogTypeError, 0, 0, "", "", 0, 10, "", requestID, "", "", nil)
	require.NoError(t, err)
	require.Len(t, userLogs, 1)
	require.Equal(t, "status_code=500, upstream error: do request failed", userLogs[0].Content)
	require.NotContains(t, userLogs[0].Other, "upstream_transport_reason")
}

func TestRelayHTTPRetryLogVisibility(t *testing.T) {
	type attempt struct {
		index, status int
		fallback      string
	}
	for _, tc := range []struct {
		name     string
		attempts []attempt
	}{
		{"repeated status on the same channel", []attempt{{0, 503, ""}, {1, 429, ""}, {2, 503, ""}}},
		{"fallback restarts retry index", []attempt{{0, 503, ""}, {0, 503, "backup-model"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openRelayRetryEventTestDB(t)
			require.NoError(t, db.AutoMigrate(&model.Channel{}))
			require.NoError(t, db.Create(&model.User{Id: 1, Username: "alice", Setting: "{}"}).Error)
			previous := constant.ErrorLogEnabled
			constant.ErrorLogEnabled = true
			t.Cleanup(func() { constant.ErrorLogEnabled = previous })

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			const requestID = "req-http-retry"
			c.Set(common.RequestIdKey, requestID)
			c.Set("id", 1)
			c.Set("channel_id", 23)
			var last *types.NewAPIError
			for _, a := range tc.attempts {
				c.Set("relay_retry_index", a.index)
				c.Set("model_fallback_model", a.fallback)
				last = types.NewOpenAIError(errors.New(http.StatusText(a.status)), types.ErrorCodeBadResponseStatusCode, a.status)
				processChannelError(c, types.ChannelError{ChannelId: 23}, last)
			}
			finalID := service.RecordRelayErrorLog(c, nil, types.NewOpenAIError(errors.New(last.Error()), last.GetErrorCode(), last.StatusCode))
			require.Positive(t, finalID)
			// Channel selection advanced the index, but returns the last upstream failure.
			c.Set("relay_retry_index", tc.attempts[len(tc.attempts)-1].index+1)
			require.Equal(t, finalID, service.RecordRelayErrorLog(c, nil, last))

			admin, total, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 0, "", requestID, "")
			require.NoError(t, err)
			require.EqualValues(t, len(tc.attempts), total)
			require.Len(t, admin, len(tc.attempts))
			require.Equal(t, finalID, admin[0].Id)
			for i, row := range admin {
				a := tc.attempts[len(tc.attempts)-1-i]
				require.EqualValues(t, a.status, gjson.Get(row.Other, "status_code").Int())
				require.Equal(t, a.fallback, gjson.Get(row.Other, "admin_info.model_fallback.fallback_model").String())
			}
			user, total, err := model.GetUserLogs(1, model.LogTypeUnknown, 0, 0, "", "", 0, 10, "", requestID, "", "", nil)
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			require.Len(t, user, 1)
			require.Equal(t, last.ErrorWithStatusCode(), user[0].Content)

			require.NoError(t, db.Create(&model.Log{UserId: 1, RequestId: requestID, Type: model.LogTypeConsume}).Error)
			user, total, err = model.GetUserLogs(1, model.LogTypeUnknown, 0, 0, "", "", 0, 10, "", requestID, "", "", nil)
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			require.Len(t, user, 1)
			require.Equal(t, model.LogTypeConsume, user[0].Type)
		})
	}
}

func TestShouldRetryPolicyCanRouteChannelErrors(t *testing.T) {
	origRules := operation_setting.AutomaticRetryPolicyRules
	t.Cleanup(func() { operation_setting.AutomaticRetryPolicyRules = origRules })
	operation_setting.AutomaticRetryPolicyRules = []operation_setting.RetryPolicyRule{
		{
			Name:       "invalid key failover",
			Action:     operation_setting.RetryPolicyActionFailover,
			ErrorCodes: []types.ErrorCode{types.ErrorCodeChannelInvalidKey},
			Targets: operation_setting.RetryPolicyTargets{
				Groups: []string{"backup"},
			},
		},
	}

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	common.SetContextKey(c, constant.ContextKeyChannelRetryEnabled, true)
	common.SetContextKey(c, constant.ContextKeyChannelId, 12)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{})
	c.Set("original_model", "gpt-5")
	c.Set("relay_retry_index", 0)

	err := types.NewError(
		errors.New("channel invalid key"),
		types.ErrorCodeChannelInvalidKey,
	)

	require.True(t, shouldRetry(c, err, 1))
	recovery, ok := service.GetRetryPolicyRecovery(c)
	require.True(t, ok)
	require.Equal(t, operation_setting.RetryPolicyActionFailover, recovery.Action)
	require.Equal(t, []string{"backup"}, recovery.RetryGroups)
	require.Equal(t, 12, recovery.ExcludeChannelID)
}

func TestBuildRetryPolicyInputIncludesTokenWorkspace(t *testing.T) {
	db := openRelayRetryEventTestDB(t)
	require.NoError(t, db.Create(&model.Token{Id: 45, UserId: 1, WorkspaceId: 501, Name: "project-key", Key: "sk-project"}).Error)

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	common.SetContextKey(c, constant.ContextKeyTokenId, 45)

	input := buildRetryPolicyInput(c, types.NewOpenAIError(
		errors.New("upstream overloaded"),
		types.ErrorCodeBadResponseStatusCode,
		http.StatusInternalServerError,
	))

	require.Equal(t, 501, input.WorkspaceID)
}

func TestShouldRetryPolicyCanSkipChannelErrors(t *testing.T) {
	origRules := operation_setting.AutomaticRetryPolicyRules
	t.Cleanup(func() { operation_setting.AutomaticRetryPolicyRules = origRules })
	operation_setting.AutomaticRetryPolicyRules = []operation_setting.RetryPolicyRule{
		{
			Name:       "invalid key stop",
			Action:     operation_setting.RetryPolicyActionSkipRetry,
			ErrorCodes: []types.ErrorCode{types.ErrorCodeChannelInvalidKey},
		},
	}

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	common.SetContextKey(c, constant.ContextKeyChannelRetryEnabled, true)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{})
	c.Set("original_model", "gpt-5")
	c.Set("relay_retry_index", 0)

	err := types.NewError(
		errors.New("channel invalid key"),
		types.ErrorCodeChannelInvalidKey,
	)

	require.False(t, shouldRetry(c, err, 1))
	_, ok := service.GetRetryPolicyRecovery(c)
	require.False(t, ok)
}
