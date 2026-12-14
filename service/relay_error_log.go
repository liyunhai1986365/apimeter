package service

import (
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

const ginKeyRelayErrorLog = "relay_error_log"

const imageCancellationLoggedKey = "image_cancellation_logged"

func appendImageCancellation(c *gin.Context, adminInfo map[string]any) {
	if relaycommon.SyncImageClientCanceled(c) {
		adminInfo["client_canceled"] = true
		c.Set(imageCancellationLoggedKey, true)
	}
}

// Cancellation can arrive during delivery or while waiting to retry, after
// the last consumption or error log has already been written.
func FinalizeImageCancellation(c *gin.Context, failed bool) {
	if !relaycommon.SyncImageClientCanceled(c) || c.GetBool(imageCancellationLoggedKey) {
		return
	}
	var errorLogID int
	if failed {
		raw, _ := c.Get(ginKeyRelayErrorLog)
		last, ok := raw.(relayAttemptLog)
		if !ok || last.retryIndex != c.GetInt("relay_retry_index") || last.fallbackModel != c.GetString("model_fallback_model") {
			return
		}
		errorLogID = last.id
	}
	if err := model.MarkImageClientCanceled(c, errorLogID); err != nil {
		logger.LogError(c, "failed to record image client cancellation: "+err.Error())
	}
}

type relayAttemptLog struct {
	id            int
	channelID     int
	retryIndex    int
	fallbackModel string
	err           *types.NewAPIError
}

// RecordRelayErrorLog records a failed attempt once and links its retry event.
func RecordRelayErrorLog(c *gin.Context, channelError *types.ChannelError, err *types.NewAPIError) int {
	return RecordRelayErrorLogForGroup(c, channelError, err, "")
}

// RecordRelayErrorLogForGroup can attribute a distribution failure before a channel is selected.
func RecordRelayErrorLogForGroup(c *gin.Context, channelError *types.ChannelError, err *types.NewAPIError, group string) int {
	return recordRelayError(c, channelError, err, group, false)
}

// A local terminal error following a recorded upstream attempt is the outcome
// returned to the client. It has no upstream request or failed channel.
func RecordFinalLocalRelayError(c *gin.Context, err *types.NewAPIError) {
	if _, recorded := c.Get(ginKeyRelayErrorLog); recorded {
		recordRelayError(c, nil, err, "", true)
	}
}

func recordRelayError(c *gin.Context, channelError *types.ChannelError, err *types.NewAPIError, group string, local bool) int {
	if c == nil || err == nil {
		return 0
	}
	channelId := common.GetContextKeyInt(c, constant.ContextKeyChannelId)
	if channelError != nil && channelError.ChannelId > 0 {
		channelId = channelError.ChannelId
	}
	if local {
		channelId = 0
	}
	attempt := relayAttemptLog{
		channelID: channelId, retryIndex: c.GetInt("relay_retry_index"),
		fallbackModel: c.GetString("model_fallback_model"), err: err,
	}
	if raw, ok := c.Get(ginKeyRelayErrorLog); ok {
		last := raw.(relayAttemptLog)
		// A failed channel selection can return the preceding upstream error.
		if channelError == nil && last.err == err {
			return last.id
		}
		// A fallback model starts its own retry index. Only coalesce repeated
		// reporting of one attempt (including a rewrapped final error).
		if last.channelID == attempt.channelID && last.retryIndex == attempt.retryIndex && last.fallbackModel == attempt.fallbackModel &&
			last.err.StatusCode == err.StatusCode && last.err.GetErrorCode() == err.GetErrorCode() && last.err.Error() == err.Error() {
			return last.id
		}
	}
	// A local outcome following a logged upstream failure must remain visible
	// even when standalone quota rejections are excluded from error logs.
	if !constant.ErrorLogEnabled || (!local && !types.IsRecordErrorLog(err)) {
		return 0
	}

	userId := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	tokenName := c.GetString("token_name")
	modelName := common.GetContextKeyString(c, constant.ContextKeyOriginalModel)
	tokenId := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	if group == "" {
		group = common.GetContextKeyString(c, constant.ContextKeyAutoGroup)
		if group == "" {
			group = common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
		}
	}
	channelName := common.GetContextKeyString(c, constant.ContextKeyChannelName)
	channelType := common.GetContextKeyInt(c, constant.ContextKeyChannelType)

	other := buildRelayErrorLogOther(c, err, channelId, channelName, channelType)
	if local {
		other["local_error"] = true
		other["channel_name"], other["channel_type"] = "", 0
		delete(other, "retry_route_event_ids")
	}
	startTime := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
	if startTime.IsZero() {
		startTime = time.Now()
	}
	useTimeSeconds := int(time.Since(startTime).Seconds())
	logID := model.CreateErrorLog(c, userId, channelId, modelName, tokenName, err.MaskSensitiveErrorWithStatusCode(), tokenId, useTimeSeconds, common.GetContextKeyBool(c, constant.ContextKeyIsStream), group, other)
	if logID > 0 {
		attempt.id = logID
		c.Set(ginKeyRelayErrorLog, attempt)
		if !local {
			AttachRetryRouteLog(c, logID)
		}
	}
	return logID
}

func buildRelayErrorLogOther(c *gin.Context, err *types.NewAPIError, channelId int, channelName string, channelType int) map[string]interface{} {
	// Keep this metadata-only: request/response bodies, headers and hashes belong to
	// the removed request-detail pipeline and must not be persisted here.
	other := make(map[string]interface{})
	if c.Request != nil && c.Request.URL != nil {
		other["request_path"] = c.Request.URL.Path
		other["request_method"] = c.Request.Method
	}
	other["error_type"] = err.GetErrorType()
	other["error_code"] = err.GetErrorCode()
	other["status_code"] = err.StatusCode
	other["channel_id"] = channelId
	other["channel_name"] = channelName
	other["channel_type"] = channelType
	if eventID, ok := GetCurrentRetryRouteEventID(c); ok {
		other["retry_route_event_ids"] = []int{eventID}
	}
	adminInfo := buildRelayErrorAdminInfo(c)
	if err.AdminTransportReason != "" {
		adminInfo["upstream_transport_reason"] = err.AdminTransportReason
	}
	other["admin_info"] = adminInfo
	return other
}

func buildRelayErrorAdminInfo(c *gin.Context) map[string]interface{} {
	adminInfo := make(map[string]interface{})
	adminInfo["use_channel"] = c.GetStringSlice("use_channel")
	appendImageCancellation(c, adminInfo)
	if c.GetString("model_fallback_model") != "" {
		adminInfo["model_fallback"] = map[string]interface{}{
			"primary_model":  c.GetString("model_fallback_primary"),
			"fallback_model": c.GetString("model_fallback_model"),
			"mode":           c.GetString("model_fallback_mode"),
		}
	}
	if common.GetContextKeyBool(c, constant.ContextKeyChannelIsMultiKey) {
		adminInfo["is_multi_key"] = true
		adminInfo["multi_key_index"] = common.GetContextKeyInt(c, constant.ContextKeyChannelMultiKeyIndex)
	}
	AppendChannelAffinityAdminInfo(c, adminInfo)
	AppendRetryPolicyRecoveryAdminInfo(c, adminInfo)
	AppendSmartRetryAdminInfo(c, adminInfo)
	return adminInfo
}
