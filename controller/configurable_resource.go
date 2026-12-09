package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"gorm.io/gorm"
)

type configurableTaskReservation struct {
	info         *relaycommon.RelayInfo
	accepted     bool
	syncAttempts int
}

// Keep the public resource response shape. Use a bounded diagnostic for logs
// because errors from adapters or database drivers can contain request data.
func resourceAttemptError(c *gin.Context, status int, code types.ErrorCode, diagnostic string, err error) {
	service.RecordRelayErrorLog(c, nil, types.NewErrorWithStatusCode(errors.New(diagnostic), code, status))
	c.JSON(status, gin.H{"error": err.Error()})
}

func relayConfigurableResourceAttempt(c *gin.Context, channelModel *model.Channel, profile *configurable.Profile, resource *configurable.ResourceConfig, reservation *configurableTaskReservation) *types.NewAPIError {
	requestModel := configurableResourceRequestModel(c, resource)
	if requestModel != "" {
		common.SetContextKey(c, constant.ContextKeyOriginalModel, requestModel)
		c.Set("upstream_model_name", requestModel)
	}
	c.Set(middleware.ContextKeyConfigurableResourceProfileID, profile.ID)
	c.Set(middleware.ContextKeyConfigurableResourceID, resource.ID)
	setupContext := middleware.SetupContextForSelectedChannel
	if configurableResourceHasIndependentCredentials(channelModel, resource) {
		setupContext = middleware.SetupContextForSelectedChannelWithIndependentAuth
	}
	if apiErr := setupContext(c, channelModel, requestModel); apiErr != nil {
		service.RecordRelayErrorLog(c, &types.ChannelError{ChannelId: channelModel.Id}, apiErr)
		if resource.AssetLibrary {
			assetInternalError(c, apiErr.StatusCode, "asset_service_unavailable", apiErr)
			return nil
		}
		c.JSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
		return nil
	}
	billingInfo, apiErr := beginConfigurableResourceBilling(c, profile, resource, requestModel, reservation)
	if apiErr != nil {
		service.RecordFinalLocalRelayError(c, types.NewErrorWithStatusCode(apiErr.Err, apiErr.GetErrorCode(), apiErr.StatusCode))
		c.JSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
		return nil
	}
	if !resource.AsyncTask.Enabled && billingInfo != nil && billingInfo.Billing != nil {
		defer billingInfo.Billing.Refund(c)
	}

	attemptInfo := billingInfo
	if attemptInfo == nil {
		attemptInfo = relaycommon.GenRelayInfoOpenAI(c, nil)
	}
	attemptInfo.OriginModelName = requestModel
	attemptInfo.UsingGroup = common.GetContextKeyString(c, constant.ContextKeyAutoGroup)
	if attemptInfo.UsingGroup == "" {
		attemptInfo.UsingGroup = common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	}
	attemptInfo.BeginAttempt()
	c.Set("relay_resource_attempt_info", attemptInfo)
	service.RecordSmartRetryGroupAttempt(c, attemptInfo.UsingGroup)

	client, err := service.GetHttpClientWithProxy(channelModel.GetSetting().Proxy)
	if err != nil {
		if resource.AssetLibrary {
			assetInternalError(c, http.StatusInternalServerError, "asset_service_unavailable", err)
			return nil
		}
		resourceAttemptError(c, http.StatusInternalServerError, types.ErrorCodeGetChannelFailed, "invalid channel proxy configuration", err)
		return nil
	}
	if client == nil {
		client = http.DefaultClient
	}
	if configurable.IsYHProfile(profile.ID) && resource.ID == "assets_content" {
		relayYHAssetContent(c, channelModel, resource, client)
		return nil
	}
	if configurable.IsYHProfile(profile.ID) {
		client = newYHAssetClient(c, client)
	}
	preResults, err := executeConfigurableResourcePreRequests(c, client, channelModel, resource)
	if err != nil {
		if resource.AssetLibrary {
			if respondAssetLookupError(c, err) {
				return nil
			}
			assetInternalError(c, http.StatusBadGateway, "asset_prepare_failed", err)
			return nil
		}
		resourceAttemptError(c, http.StatusBadGateway, types.ErrorCodeDoRequestFailed, "resource pre-request failed", err)
		return nil
	}
	upstreamReq, err := buildConfigurableResourceRequestWithPreResults(c, channelModel, resource, preResults)
	if err != nil {
		if resource.AssetLibrary {
			assetInternalError(c, http.StatusBadRequest, "asset_prepare_failed", err)
			return nil
		}
		resourceAttemptError(c, http.StatusBadRequest, types.ErrorCodeConvertRequestFailed, "could not prepare resource request", err)
		return nil
	}
	logger.LogInfo(c.Request.Context(), fmt.Sprintf(
		"configurable resource proxy: method=%s path=%s channel_id=%d profile=%s resource=%s upstream=%s",
		c.Request.Method,
		c.Request.URL.Path,
		channelModel.Id,
		profile.ID,
		resource.ID,
		upstreamReq.URL.Host,
	))
	async := resource.AsyncTask.Enabled
	var dispatched *atomic.Bool
	if async {
		c.Set(common.UpstreamRequestIdKey, "")
		upstreamReq, dispatched = channel.TraceTaskDispatch(upstreamReq)
	}
	submissionError := func(status int, code, receipt string) {
		reservation.accepted = true
		service.RecordTaskSubmissionIssue(c, billingInfo, code, receipt)
		message := code + ": contact the administrator with the request ID before resubmitting"
		apiErr := types.NewErrorWithStatusCode(errors.New(message), types.ErrorCode(code), status)
		if code == model.TaskSubmissionUnconfirmed {
			service.RecordRelayErrorLog(c, &types.ChannelError{ChannelId: channelModel.Id}, apiErr)
		} else {
			service.RecordFinalLocalRelayError(c, apiErr)
		}
		c.JSON(status, gin.H{"error": message})
	}
	if async {
		if err := service.SetTaskDispatch(billingInfo, true); err != nil {
			return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
		// Any exit after dispatch (including a panic) keeps ownership with the
		// durable record until a definite rejection or a persisted task.
		reservation.accepted = true
	} else if billingInfo != nil && billingInfo.IsDurableTaskSubmission() && billingInfo.Billing != nil && billingInfo.Billing.GetPreConsumedQuota() > 0 {
		stop, err := model.KeepResourceReservation(c.Request.Context(), billingInfo.RequestId)
		if err != nil {
			return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
		defer stop()
	}
	rejected := func() *types.NewAPIError {
		if async {
			if err := service.SetTaskDispatch(billingInfo, false); err != nil {
				return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
			}
			reservation.accepted = false
		}
		return nil
	}
	var creation *model.ConfigurableResourceState
	if value, ok := c.Get(assetAccessContextKey); ok {
		access := value.(*assetAccessRequest)
		if access.op.action == "create" && access.op.kind == "asset" {
			requestID := c.GetString(common.RequestIdKey)
			if requestID == "" {
				requestID = common.NewRequestId()
			}
			owner := model.AssetBinding{ChannelID: channelModel.Id, UserID: common.GetContextKeyInt(c, constant.ContextKeyUserId), Backend: profile.ID, Scope: access.scope, Kind: access.op.kind, GroupID: access.groupID, Project: access.project}
			ctx, cancel := context.WithTimeout(c.Request.Context(), model.AssetOperationTimeout)
			creation, err = model.BeginAssetCreation(ctx, requestID, owner)
			cancel()
			if err != nil {
				assetInternalError(c, http.StatusServiceUnavailable, "asset_prepare_failed", err)
				return nil
			}
			access.creation = creation
		}
	}
	resp, err := client.Do(upstreamReq)
	if err != nil {
		if async && dispatched.Load() {
			submissionError(http.StatusBadGateway, model.TaskSubmissionUnconfirmed, "")
			return nil
		}
		if resetErr := rejected(); resetErr != nil {
			return resetErr
		}
		apiErr := channel.NewUpstreamTransportError(c, upstreamReq, err, http.StatusBadGateway)
		if billingInfo != nil {
			service.ChargeViolationFeeIfNeeded(c, billingInfo, apiErr)
		}
		if upstreamReq.Method != http.MethodGet && upstreamReq.Method != http.MethodHead {
			return types.NewError(apiErr, types.ErrorCodeDoRequestFailed, types.ErrOptionWithSkipRetry())
		}
		return apiErr
	}
	defer resp.Body.Close()
	accepted := async && resp.StatusCode >= 200 && resp.StatusCode < 300
	service.CaptureUpstreamRequestID(c, resp.Header)
	var responseReader io.Reader = resp.Body
	var assetResponseBody []byte
	if resource.AssetLibrary {
		// List filtering can replace resp with a failed subsequent page.
		defer func() {
			if resp != nil {
				recordAssetHTTPFailure(c, channelModel.Id, resp.StatusCode, resp.Header, assetResponseBody)
			}
		}()
		responseReader = io.LimitReader(resp.Body, (16<<20)+1)
	}
	responseBody, err := io.ReadAll(responseReader)
	if err != nil {
		if accepted || (async && resp.StatusCode >= 500) {
			submissionError(http.StatusBadGateway, model.TaskSubmissionUnconfirmed, "")
			return nil
		}
		if resetErr := rejected(); resetErr != nil {
			return resetErr
		}
		if resource.AssetLibrary {
			assetInternalError(c, http.StatusBadGateway, "asset_response_failed", err)
			return nil
		}
		resourceAttemptError(c, http.StatusInternalServerError, types.ErrorCodeReadResponseBodyFailed, "could not read resource response", err)
		return nil
	}
	if resource.AssetLibrary && len(responseBody) > 16<<20 {
		assetAccessError(c, http.StatusBadGateway, "asset_response_too_large", fmt.Errorf("upstream asset response exceeds size limit"))
		return nil
	}
	resp, responseBody, err = filterAssetListResponse(c, client, channelModel, resource, upstreamReq, resp, responseBody)
	assetResponseBody = responseBody
	if err != nil {
		assetInternalError(c, http.StatusBadGateway, "asset_list_failed", err)
		return nil
	}
	for _, header := range []string{"Retry-After", "X-Request-Id"} {
		if value := resp.Header.Get(header); value != "" {
			c.Header(header, value)
		}
	}
	logger.LogInfo(c.Request.Context(), fmt.Sprintf(
		"configurable resource response: method=%s path=%s channel_id=%d profile=%s resource=%s upstream_status=%d",
		c.Request.Method,
		c.Request.URL.Path,
		channelModel.Id,
		profile.ID,
		resource.ID,
		resp.StatusCode,
	))
	if async && relaycommon.UnconfirmedTaskHTTPStatus(resp.StatusCode, responseBody) {
		reservation.accepted = true
		service.RecordTaskSubmissionIssue(c, billingInfo, model.TaskSubmissionUnconfirmed, "")
		service.RecordRelayErrorLog(c, &types.ChannelError{ChannelId: channelModel.Id}, types.NewErrorWithStatusCode(errors.New("upstream task submission unconfirmed"), types.ErrorCodeBadResponseStatusCode, resp.StatusCode))
		c.Data(resp.StatusCode, "application/json", responseBody)
		return nil
	}
	if !accepted && async {
		if resetErr := rejected(); resetErr != nil {
			return resetErr
		}
	}

	if !resource.AssetLibrary && service.IsRoutingStrategyTokenPolicy(c) && resp.StatusCode >= http.StatusBadRequest {
		resp.Body = io.NopCloser(bytes.NewReader(responseBody))
		apiErr := service.NormalizeViolationFeeError(service.RelayErrorHandler(c.Request.Context(), resp, false))
		if billingInfo != nil {
			service.ChargeViolationFeeIfNeeded(c, billingInfo, apiErr)
		}
		return apiErr
	}
	if !resource.AssetLibrary && resp.StatusCode >= http.StatusBadRequest {
		service.RecordRelayErrorLog(c, &types.ChannelError{ChannelId: channelModel.Id}, types.NewErrorWithStatusCode(fmt.Errorf("upstream returned %d", resp.StatusCode), types.ErrorCodeBadResponseStatusCode, resp.StatusCode))
	}

	if creation != nil && (resp.StatusCode >= 400 && resp.StatusCode < 500 || resp.StatusCode < 300 && assetResponseBusinessError(gjson.ParseBytes(responseBody))) {
		ctx, cancel := context.WithTimeout(context.Background(), model.AssetOperationTimeout)
		if err := model.DiscardAssetCreation(ctx, creation.Id); err != nil {
			common.SysError("discard rejected asset creation: " + err.Error())
		}
		cancel()
	}
	code := gjson.GetBytes(responseBody, "code")
	if profile.ID == "kling-video" && !async && resource.Billing.Enabled && resp.StatusCode >= 200 && resp.StatusCode < 300 &&
		(!gjson.ValidBytes(responseBody) || code.Type != gjson.Number && code.Type != gjson.String) {
		c.Set("resource_business_failed", true)
		apiErr := types.NewErrorWithStatusCode(errors.New("Kling returned an invalid resource response"), types.ErrorCodeBadResponseStatusCode, http.StatusBadGateway)
		service.RecordRelayErrorLog(c, &types.ChannelError{ChannelId: channelModel.Id}, apiErr)
		c.JSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
		return nil
	}
	if profile.ID == "kling-video" && !async && resp.StatusCode < 300 && (code.Type == gjson.Number && code.Num != 0 || code.Type == gjson.String && code.Str != "0") {
		c.Set("resource_business_failed", true)
		service.RecordRelayErrorLog(c, &types.ChannelError{ChannelId: channelModel.Id}, types.NewErrorWithStatusCode(errors.New("Kling rejected the resource request"), types.ErrorCodeBadResponseStatusCode, resp.StatusCode))
		c.Data(resp.StatusCode, "application/json", responseBody)
		return nil
	}
	assetQueryRevoked := false
	// Only a successful upstream operation may change local ownership. A
	// deletion returning 404/410 is passed through without local revocation.
	if resource.AssetLibrary && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := rememberAssetResponse(c, resource, responseBody); err != nil {
			if errors.Is(err, model.ErrAssetCreationPending) {
				c.Header("Retry-After", "15")
				c.JSON(http.StatusAccepted, gin.H{"status": "asset_binding_pending", "request_id": creation.StateKey})
				return nil
			}
			if raw, ok := c.Get(assetAccessContextKey); ok && errors.Is(err, model.ErrAssetRevoked) {
				if access, ok := raw.(*assetAccessRequest); ok {
					assetQueryRevoked = access.op.action == "get"
				}
			}
			// An authorized query can complete upstream before a concurrent
			// deletion, yet arrive here after revocation. Keep that response;
			// neither restore ownership/aliases nor invent an upstream error.
			if !assetQueryRevoked {
				common.SysError("persist asset access binding: " + err.Error())
				message := "upstream accepted the operation but its ownership could not be persisted; do not resubmit; contact the administrator with the request ID"
				if raw, ok := c.Get(assetAccessContextKey); ok {
					if access, ok := raw.(*assetAccessRequest); ok && access.op.action == "delete" && (access.op.kind == "group" || access.op.kind == "asset") {
						message = fmt.Sprintf("upstream deleted the %s but local revocation could not be completed; contact the administrator with the request ID", access.op.kind)
					}
				}
				assetAccessError(c, http.StatusBadGateway, "asset_binding_failed", fmt.Errorf("%s", message))
				return nil
			}
		}
	}
	if !assetQueryRevoked && profile.ID == "seedance-tgxmaas" && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := rememberTgxMaasAssetHandles(c, channelModel, resource.ID, responseBody); err != nil {
			// Preserve the accepted operation's response; returning a creation
			// error here could cause callers to create duplicate resources.
			common.SysError("persist TgxMaas asset handle: " + err.Error())
		}
	}
	var asyncTaskInfo *relaycommon.TaskInfo
	if accepted {
		if !gjson.ValidBytes(responseBody) {
			submissionError(http.StatusBadGateway, model.TaskSubmissionUnconfirmed, "")
			return nil
		}
		id := gjson.GetBytes(responseBody, resource.AsyncTask.Response.TaskIDPath)
		receipt := strings.TrimSpace(id.Str)
		var rejectedByProvider bool
		if profile.ID == "kling-video" {
			var receiptErr error
			receipt, rejectedByProvider, receiptErr = configurable.KlingSubmitReceipt(responseBody, resource.AsyncTask.Response.TaskIDPath)
			if receiptErr != nil {
				submissionError(http.StatusBadGateway, model.TaskSubmissionUnconfirmed, receipt)
				return nil
			}
		}
		if rejectedByProvider {
			if resetErr := rejected(); resetErr != nil {
				return resetErr
			}
			c.Set("resource_business_failed", true)
			service.RecordRelayErrorLog(c, &types.ChannelError{ChannelId: channelModel.Id}, types.NewErrorWithStatusCode(fmt.Errorf("Kling rejected submission with code %s", gjson.GetBytes(responseBody, "code").Raw), types.ErrorCodeBadResponseStatusCode, resp.StatusCode))
			c.Data(resp.StatusCode, "application/json", responseBody)
			return nil
		}
		if receipt == "" {
			submissionError(http.StatusBadGateway, model.TaskSubmissionUnconfirmed, receipt)
			return nil
		}
		asyncTaskInfo = configurable.ParseConfiguredTaskInfo(resource.AsyncTask.Response, responseBody)
		asyncTaskInfo.TaskID = receipt
	}
	if (!resource.AssetLibrary || (resp.StatusCode < 400 && assetResponseSuccessful(responseBody))) && (!resource.Response.Passthrough || len(resource.Response.Fields) > 0) {
		responseBody, err = configurable.BuildConfiguredResponse(resource.Response, responseBody, &relaycommon.RelayInfo{
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelType:    channelModel.Type,
				ChannelId:      channelModel.Id,
				ChannelBaseUrl: channelModel.GetBaseURL(),
				ApiKey:         common.GetContextKeyString(c, constant.ContextKeyChannelKey),
				ChannelSetting: channelModel.GetSetting(),
			},
		})
		if err != nil {
			if accepted {
				submissionError(http.StatusBadGateway, model.TaskSubmissionUnconfirmed, asyncTaskInfo.TaskID)
				return nil
			}
			resourceAttemptError(c, http.StatusInternalServerError, types.ErrorCodeBadResponseBody, "could not convert resource response", err)
			return nil
		}
	}
	if asyncTaskInfo != nil {
		reservation.accepted = true
		task, err := persistConfigurableResourceTask(c, channelModel, resource, billingInfo, asyncTaskInfo, responseBody)
		if err != nil {
			logger.LogError(c, fmt.Sprintf("persist configurable task %s: %v", billingInfo.PublicTaskID, err))
			submissionError(http.StatusInternalServerError, model.TaskPersistenceFailed, asyncTaskInfo.TaskID)
			return nil
		}
		if task.Status == model.TaskStatusFailure && profile.ID == "kling-video" {
			c.JSON(resp.StatusCode, gin.H{"code": 0, "message": "SUCCEED", "data": klingTaskItem(task, task.Action == "kling-turbo")})
			return nil
		}
		if task.AwaitingBilling() {
			// The provider can include a finished video in the creation response.
			// Acknowledge the accepted ID while local accounting recovers.
			c.Header("Location", "/v1/videos/"+url.PathEscape(task.TaskID))
			c.Header("Retry-After", strconv.Itoa(model.VideoSettlementRetrySeconds))
			format := resource.AsyncTask.Response
			ack, err := sjson.SetRawBytes([]byte(`{"code":0,"message":"SUCCEED"}`), format.TaskIDPath, []byte(gjson.GetBytes(responseBody, format.TaskIDPath).Raw))
			if err == nil {
				ack, err = sjson.SetBytes(ack, format.StatusPath, "submitted")
			}
			if err != nil {
				c.JSON(http.StatusAccepted, gin.H{"task_id": task.TaskID})
			} else {
				c.Data(http.StatusAccepted, "application/json", ack)
			}
			return nil
		}
	} else if billingInfo != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			service.ChargeViolationFeeIfNeeded(c, billingInfo, types.NewErrorWithStatusCode(fmt.Errorf("configurable resource upstream status %d", resp.StatusCode), types.ErrorCodeBadResponseStatusCode, resp.StatusCode))
		} else if err := service.SettleResourceConsumption(c, billingInfo, ""); err != nil {
			resourceAttemptError(c, http.StatusInternalServerError, types.ErrorCodeUpdateDataError, "could not settle resource charge", err)
			return nil
		}
	}
	contentType := resp.Header.Get("Content-Type")
	if strings.TrimSpace(contentType) == "" {
		contentType = "application/json"
	}
	if !configurableResourceHasIndependentHealth(channelModel, resource) {
		perfmetrics.RecordRelaySample(attemptInfo, resp.StatusCode < http.StatusBadRequest, 0)
	}
	if resource.AssetLibrary {
		responseBody, err = publicAssetResponse(responseBody)
		if err != nil {
			assetInternalError(c, http.StatusBadGateway, "asset_response_failed", err)
			return nil
		}
	}
	c.Data(resp.StatusCode, contentType, responseBody)
	return nil
}

func persistConfigurableResourceTask(c *gin.Context, channelModel *model.Channel, resource *configurable.ResourceConfig, info *relaycommon.RelayInfo, taskInfo *relaycommon.TaskInfo, responseBody []byte) (*model.Task, error) {
	if c == nil || channelModel == nil || resource == nil || info == nil {
		return nil, fmt.Errorf("invalid configurable async task context")
	}
	if taskInfo == nil {
		return nil, fmt.Errorf("invalid configurable async task response")
	}
	upstreamTaskID := strings.TrimSpace(taskInfo.TaskID)
	if upstreamTaskID == "" {
		return nil, fmt.Errorf("configurable async task id is empty")
	}
	info.InitChannelMeta(c)
	info.Action = strings.TrimSpace(resource.AsyncTask.Action)
	if info.Action == "" {
		info.Action = constant.TaskActionGenerate
	}
	platform := strings.TrimSpace(resource.AsyncTask.Platform)
	if platform == "" {
		platform = fmt.Sprintf("%d", channelModel.Type)
	}
	task := model.InitTask(constant.TaskPlatform(platform), info)
	task.PrivateData.UpstreamTaskID = upstreamTaskID
	if channelModel.GetSetting().Protocol != nil && channelModel.GetSetting().Protocol.ProfileID == "kling-video" {
		setKlingTaskMetadata(c, task, responseBody)
	}
	task.PrivateData.BillingSource = info.BillingSource
	task.PrivateData.SubscriptionId = info.SubscriptionId
	task.PrivateData.TokenId = info.TokenId
	task.TokenId = info.TokenId
	task.TokenName = c.GetString("token_name")
	task.PrivateData.BillingContext = configurableResourceTaskBillingContext(info)
	task.Quota = info.PriceData.Quota
	task.Data = responseBody
	task.Action = info.Action
	task.Status = model.TaskStatus(taskInfo.Status)
	if task.Status == "" || task.Status == model.TaskStatusUnknown {
		task.Status = model.TaskStatusSubmitted
	}
	switch task.Status {
	case model.TaskStatusSuccess, model.TaskStatusFailure:
		task.Progress = "100%"
		task.FinishTime = time.Now().Unix()
	case model.TaskStatusInProgress:
		task.Progress = "30%"
		task.StartTime = time.Now().Unix()
	case model.TaskStatusQueued:
		task.Progress = "20%"
	default:
		task.Progress = "10%"
	}
	service.StageInlineVideoResult(c, task, taskInfo)
	_, err := service.PersistTaskSubmission(c, info, task)
	return task, err
}

func configurableResourceTaskBillingContext(info *relaycommon.RelayInfo) *model.TaskBillingContext {
	return &model.TaskBillingContext{
		DeferredCost:          service.DeferTaskCost(info),
		ModelPrice:            info.PriceData.ModelPrice,
		GroupRatio:            info.PriceData.GroupRatioInfo.GroupRatio,
		GroupRatioSource:      info.PriceData.GroupRatioInfo.Source,
		UserGroup:             info.UserGroup,
		ModelRatio:            info.PriceData.ModelRatio,
		CompletionRatio:       info.PriceData.CompletionRatio,
		CacheRatio:            info.PriceData.CacheRatio,
		CacheCreationRatio:    info.PriceData.CacheCreationRatio,
		CacheCreation5mRatio:  info.PriceData.CacheCreation5mRatio,
		CacheCreation1hRatio:  info.PriceData.CacheCreation1hRatio,
		ImageRatio:            info.PriceData.ImageRatio,
		AudioRatio:            info.PriceData.AudioRatio,
		AudioCompletionRatio:  info.PriceData.AudioCompletionRatio,
		OtherRatios:           info.PriceData.OtherRatios,
		OriginModelName:       info.OriginModelName,
		PerCallBilling:        info.TieredBillingSnapshot == nil && (common.StringsContains(constant.TaskPricePatches, info.OriginModelName) || info.PriceData.UsePrice),
		TieredBillingSnapshot: info.TieredBillingSnapshot,
		BillingRequestInput:   info.BillingRequestInput,
		AgentBillingSnapshot:  info.AgentBillingSnapshot,
	}
}

type resourceRoute struct {
	channel  *model.Channel
	profile  *configurable.Profile
	resource *configurable.ResourceConfig
	group    string
}

func selectConfigurableResourceRoute(c *gin.Context, profileID, resourceID string) (*model.Channel, *configurable.Profile, *configurable.ResourceConfig, error) {
	routes, err := configurableResourceRoutes(c, profileID, resourceID, false)
	if err != nil {
		return nil, nil, nil, err
	}
	selected := routes[0]
	service.SetResourceRoutingGroup(c, selected.group)
	return selected.channel, selected.profile, selected.resource, nil
}

func configurableResourceRoutes(c *gin.Context, profileID, resourceID string, all bool) ([]resourceRoute, error) {
	var profile *configurable.Profile
	var requested *configurable.ResourceConfig
	method, path := c.Request.Method, c.Request.URL.Path
	explicit := profileID != "" && resourceID != ""
	if explicit {
		var ok bool
		if profile, ok = configurable.GetProfile(profileID); !ok {
			return nil, fmt.Errorf("configurable profile %s not found", profileID)
		}
		if requested, ok = profile.ResourceByID(resourceID); !ok {
			return nil, fmt.Errorf("configurable resource %s not found", resourceID)
		}
	} else {
		_, requested, _ = configurable.MatchResource(method, path)
	}
	match := func(ch *model.Channel, group string) (*configurable.Profile, *configurable.ResourceConfig, bool) {
		if explicit {
			return profile, requested, configurableResourceChannelMatches(ch, profileID, resourceID, group)
		}
		return configurableResourceForChannelEndpoint(ch, method, path, group)
	}
	isAsset := requested != nil && requested.AssetLibrary
	groups := service.ResourceRoutingGroups(c)
	if raw, pinned := common.GetContextKey(c, constant.ContextKeyTokenSpecificChannelId); pinned {
		id, err := parseSpecificChannelID(raw)
		if err != nil {
			return nil, err
		}
		ch, err := model.GetChannelById(id, true)
		if err != nil {
			return nil, err
		}
		if p, r, ok := match(ch, ""); ok {
			group := pinnedResourceGroup(ch, groups)
			return []resourceRoute{{ch, p, r, group}}, nil
		}
		if cfg := assetLibrary(ch); isAsset && cfg != nil && cfg.Backend != "" && cfg.Backend != "inherit" {
			return nil, errUnsupportedAssetOperation
		}
		return nil, fmt.Errorf("specific channel %d does not match configurable resource %s %s", id, method, path)
	}
	var channels []model.Channel
	if err := model.DB.Where("type = ? AND status = ?", constant.ChannelTypeConfigurable, common.ChannelStatusEnabled).
		Order("COALESCE(priority, 0) DESC, id ASC").Find(&channels).Error; err != nil {
		return nil, err
	}
	var candidates []resourceRoute
	unsupported := false
	for _, group := range groups {
		for i := range channels {
			ch := &channels[i]
			p, r, ok := match(ch, group)
			if ok {
				name := configurableResourceRequestModel(c, r)
				// Dedicated asset endpoints historically support channels configured
				// solely for the asset library, without a relay model ability.
				dedicatedAsset := explicit && r.AssetLibrary && name == "" && !all
				if dedicatedAsset || configurableResourceChannelAbilityEnabled(ch, group, name) {
					candidates = append(candidates, resourceRoute{ch, p, r, group})
					if !all {
						return candidates, nil
					}
				}
				continue
			}
			if cfg := assetLibrary(ch); isAsset && !unsupported && cfg != nil && cfg.Backend != "" && cfg.Backend != "inherit" {
				if p, found := configurable.AssetProfile(ch.GetSetting().Protocol); found && configurableResourceChannelMatches(ch, p.ID, "", group) {
					unsupported = configurableResourceChannelAbilityEnabled(ch, group, configurableResourceRequestModel(c, nil))
				}
			}
		}
	}
	if len(candidates) != 0 {
		return candidates, nil
	}
	if unsupported {
		return nil, errUnsupportedAssetOperation
	}
	return nil, fmt.Errorf("no available configurable resource channel for %s %s", method, path)
}

// A privileged pin may address a channel outside the token's normal group list.
func pinnedResourceGroup(ch *model.Channel, groups []string) string {
	for _, group := range groups {
		if slices.Contains(ch.GetGroups(), group) {
			return group
		}
	}
	return ""
}

func configurableResourceForChannelEndpoint(channelModel *model.Channel, method, path, group string) (*configurable.Profile, *configurable.ResourceConfig, bool) {
	if channelModel != nil && channelModel.Scope == model.ChannelScopeUserOwned {
		return nil, nil, false
	}
	if channelModel == nil || channelModel.Type != constant.ChannelTypeConfigurable || channelModel.Status != common.ChannelStatusEnabled {
		return nil, nil, false
	}
	setting := channelModel.GetSetting()
	if setting.Protocol == nil || strings.TrimSpace(setting.Protocol.ProfileID) == "" {
		return nil, nil, false
	}
	if strings.TrimSpace(group) != "" {
		groupMatched := false
		for _, channelGroup := range channelModel.GetGroups() {
			if channelGroup == group {
				groupMatched = true
				break
			}
		}
		if !groupMatched {
			return nil, nil, false
		}
	}
	// Video, audio and other capability resources keep their original protocol
	// even when the administrator disables or replaces the asset library.
	if profile, ok := configurable.GetProfile(setting.Protocol.ProfileID); ok {
		if resource, found := profile.ResourceForEndpoint(method, path); found && !resource.AssetLibrary {
			return profile, resource, true
		}
	}
	profile, ok := configurable.AssetProfile(setting.Protocol)
	if !ok {
		return nil, nil, false
	}
	resource, ok := profile.ResourceForEndpoint(method, path)
	if !ok {
		return nil, nil, false
	}
	return profile, resource, true
}

func configurableResourceRequestModel(c *gin.Context, resource *configurable.ResourceConfig) string {
	if resource != nil && resource.FixedModel {
		return strings.TrimSpace(resource.Model)
	}
	source, err := configurableResourceSource(c)
	if err != nil {
		return ""
	}
	modelName := firstConfigurableResourceModelName(source, "model", "model_name")
	if modelName != "" {
		return modelName
	}
	if query, ok := source["query"].(map[string]any); ok {
		modelName = firstConfigurableResourceModelName(query, "model", "model_name")
	}
	if modelName != "" {
		return modelName
	}
	if resource != nil {
		return strings.TrimSpace(resource.Model)
	}
	return ""
}

func firstConfigurableResourceModelName(source map[string]any, keys ...string) string {
	for _, key := range keys {
		value, _ := source[key].(string)
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func beginConfigurableResourceBilling(c *gin.Context, profile *configurable.Profile, resource *configurable.ResourceConfig, modelName string, reservation *configurableTaskReservation) (*relaycommon.RelayInfo, *types.NewAPIError) {
	if profile == nil || resource == nil || (!resource.Billing.Enabled && !resource.AsyncTask.Enabled) {
		return nil, nil
	}
	modelName = strings.TrimSpace(modelName)
	var info *relaycommon.RelayInfo
	if resource.AsyncTask.Enabled {
		info = reservation.info
	}
	if info == nil {
		var err error
		info, err = relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeGenRelayInfoFailed, types.ErrOptionWithStatusCode(http.StatusBadRequest))
		}
		if resource.AsyncTask.Enabled {
			info.PublicTaskID = model.GenerateTaskID()
			reservation.info = info
		}
	}
	info.UsingGroup = common.GetContextKeyString(c, constant.ContextKeyAutoGroup)
	if info.UsingGroup == "" {
		info.UsingGroup = common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	}
	info.PriceData = types.PriceData{}
	info.OriginModelName = modelName
	info.RequestModelName = modelName
	info.CurrentModelName = modelName
	info.ForcePreConsume = true
	info.DurableSubmission = resource.AsyncTask.Enabled
	info.InitChannelMeta(c)
	if !resource.AsyncTask.Enabled {
		info.Action = resource.ID
	}
	if !resource.Billing.Enabled || modelName == "" {
		return info, nil
	}
	var priceData types.PriceData
	var err error
	if resource.AsyncTask.Enabled {
		priceData, err = helper.TaskPrice(c, info, helper.TaskEstimatedCompletionTokens)
	} else {
		priceData, err = helper.ModelPriceHelperPerCall(c, info)
	}
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest))
	}
	info.PriceData = priceData
	if priceData.FreeModel {
		return info, nil
	}
	if !resource.AsyncTask.Enabled && priceData.Quota > 0 {
		info.DurableSubmission = true
		if reservation != nil {
			// Synchronous retries refund each failed attempt. Give its successor
			// a separate reservation while all consume logs retain the public request ID.
			reservation.syncAttempts++
			if reservation.syncAttempts > 1 {
				info.RequestId += "-" + strconv.Itoa(reservation.syncAttempts)
			}
		}
	}
	if info.Billing != nil {
		if err := info.Billing.Reserve(priceData.Quota); err != nil {
			return nil, types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
		return info, nil
	}
	if apiErr := service.PreConsumeBilling(c, priceData.Quota, info); apiErr != nil {
		return nil, apiErr
	}
	return info, nil
}

func configurableResourceChannelAbilityEnabled(channelModel *model.Channel, group string, modelName string) bool {
	if channelModel == nil || channelModel.Id <= 0 || strings.TrimSpace(group) == "" {
		return false
	}
	modelName = strings.TrimSpace(modelName)
	if modelName != "" {
		return model.IsChannelEnabledForGroupModel(group, modelName, channelModel.Id)
	}
	var count int64
	if err := model.DB.Model(&model.Ability{}).
		Where(model.CommonGroupCol()+" = ? AND channel_id = ? AND enabled = ?", group, channelModel.Id, true).
		Count(&count).Error; err != nil {
		return false
	}
	return count > 0
}

func configurableResourceChannelMatches(channelModel *model.Channel, profileID, resourceID, group string) bool {
	if channelModel != nil && channelModel.Scope == model.ChannelScopeUserOwned {
		return false
	}
	if channelModel == nil || channelModel.Type != constant.ChannelTypeConfigurable || channelModel.Status != common.ChannelStatusEnabled {
		return false
	}
	setting := channelModel.GetSetting()
	if setting.Protocol == nil {
		return false
	}
	profileMatches := false
	if strings.TrimSpace(setting.Protocol.ProfileID) == profileID && resourceID != "" {
		if profile, ok := configurable.GetProfile(profileID); ok {
			if resource, found := profile.ResourceByID(resourceID); found && !resource.AssetLibrary {
				profileMatches = true
			}
		}
	}
	if !profileMatches {
		assetProfile, ok := configurable.AssetProfile(setting.Protocol)
		if !ok || assetProfile.ID != profileID {
			return false
		}
	}
	if strings.TrimSpace(group) == "" {
		return true
	}
	for _, channelGroup := range channelModel.GetGroups() {
		if channelGroup == group {
			return true
		}
	}
	return false
}

func parseSpecificChannelID(raw any) (int, error) {
	switch v := raw.(type) {
	case int:
		return v, nil
	case string:
		var id int
		if _, err := fmt.Sscanf(v, "%d", &id); err != nil {
			return 0, err
		}
		return id, nil
	default:
		return 0, fmt.Errorf("invalid specific channel id")
	}
}

func buildConfigurableResourceRequest(c *gin.Context, channelModel *model.Channel, resource *configurable.ResourceConfig) (*http.Request, error) {
	return buildConfigurableResourceRequestWithPreResults(c, channelModel, resource, nil)
}

func buildConfigurableResourceRequestWithPreResults(c *gin.Context, channelModel *model.Channel, resource *configurable.ResourceConfig, preResults map[string]any) (*http.Request, error) {
	if channelModel == nil || resource == nil {
		return nil, fmt.Errorf("invalid configurable resource context")
	}
	method := strings.ToUpper(strings.TrimSpace(resource.Upstream.Method))
	if method == "" {
		method = strings.ToUpper(strings.TrimSpace(resource.Public.Method))
	}
	if method == "" {
		method = http.MethodGet
	}
	upstreamPath := replacePathParams(resource.Upstream.Path, c)
	if upstreamPath == "" {
		upstreamPath = replacePathParams(resource.Public.Path, c)
	}
	requestURL := strings.TrimRight(configurableResourceBaseURL(channelModel, resource), "/") + "/" + strings.TrimLeft(upstreamPath, "/")
	if raw, ok := c.Get(yhAssetContextKey); ok {
		state := raw.(*yhAssetRequest)
		method, upstreamPath = state.method, state.path
		requestURL = configurable.YHURL(configurableResourceBaseURL(channelModel, resource), upstreamPath)
	}

	var bodyReader io.Reader
	if method != http.MethodGet && method != http.MethodHead {
		bodyBytes, err := buildConfigurableResourceBodyWithPreResults(c, resource, preResults)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(bodyBytes)
	}
	if len(resource.Query.Fields) > 0 || ((method == http.MethodGet || method == http.MethodHead) && len(resource.Request.Fields) > 0) {
		query, err := buildConfigurableResourceQueryWithPreResults(c, resource, preResults)
		if err != nil {
			return nil, err
		}
		if encoded := query.Encode(); encoded != "" {
			separator := "?"
			if strings.Contains(requestURL, "?") {
				separator = "&"
			}
			requestURL += separator + encoded
		}
	}
	// TgxMaas details use GET; project scope must survive the Action/body
	// conversion instead of being discarded with the body.
	if converted, ok := c.Get(tgxMaasAssetQueryKey); ok && (assetLibrary(channelModel) == nil || !configurable.IsAssetActionBackend(assetLibrary(channelModel).Backend)) {
		parsed, err := url.Parse(requestURL)
		if err != nil {
			return nil, err
		}
		query := parsed.Query()
		for key, values := range converted.(url.Values) {
			query[key] = values
		}
		parsed.RawQuery = query.Encode()
		requestURL = parsed.String()
	}
	req, err := http.NewRequestWithContext(c.Request.Context(), method, requestURL, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if bodyReader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	apiKey := common.GetContextKeyString(c, constant.ContextKeyChannelKey)
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	configurable.ApplyConfiguredHeaders(req, resource.Upstream.Headers, apiKey, "")
	if err := rewriteAssetListRequest(c, resource, req, 1, ""); err != nil {
		return nil, err
	}
	if err := authorizeConfigurableResourceRequest(c, channelModel, resource, req); err != nil {
		return nil, err
	}
	return req, nil
}

func buildConfigurableResourceBody(c *gin.Context, resource *configurable.ResourceConfig) ([]byte, error) {
	return buildConfigurableResourceBodyWithPreResults(c, resource, nil)
}

func buildConfigurableResourceBodyWithPreResults(c *gin.Context, resource *configurable.ResourceConfig, preResults map[string]any) ([]byte, error) {
	if body, ok := c.Get(tgxMaasAssetBodyKey); ok {
		return body.([]byte), nil
	}
	if len(resource.Request.Fields) == 0 {
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return nil, err
		}
		raw, err := storage.Bytes()
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return []byte("{}"), nil
		}
		if !gjson.ValidBytes(raw) || !gjson.ParseBytes(raw).IsObject() {
			return nil, fmt.Errorf("resource body must be a JSON object")
		}
		return raw, nil
	}
	source, err := configurableResourceSource(c)
	if err != nil {
		return nil, err
	}
	if len(preResults) > 0 {
		source["pre"] = preResults
	}
	body, err := configurable.BuildMappedMap(resource.Request.Fields, source, nil)
	if err != nil {
		return nil, err
	}
	return common.Marshal(body)
}

func buildConfigurableResourceQuery(c *gin.Context, resource *configurable.ResourceConfig) (url.Values, error) {
	return buildConfigurableResourceQueryWithPreResults(c, resource, nil)
}

func buildConfigurableResourceQueryWithPreResults(c *gin.Context, resource *configurable.ResourceConfig, preResults map[string]any) (url.Values, error) {
	source, err := configurableResourceSource(c)
	if err != nil {
		return nil, err
	}
	if len(preResults) > 0 {
		source["pre"] = preResults
	}
	fields := make([]configurable.FieldMapping, 0, len(resource.Request.Fields)+len(resource.Query.Fields))
	if c != nil && c.Request != nil && (c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead) {
		fields = append(fields, resource.Request.Fields...)
	}
	fields = append(fields, resource.Query.Fields...)
	mapped, err := configurable.BuildMappedMap(fields, source, nil)
	if err != nil {
		return nil, err
	}
	values := url.Values{}
	for key, value := range mapped {
		if value == nil {
			continue
		}
		switch v := value.(type) {
		case []any:
			for _, item := range v {
				values.Add(key, fmt.Sprint(item))
			}
		case []string:
			for _, item := range v {
				values.Add(key, item)
			}
		default:
			values.Set(key, fmt.Sprint(v))
		}
	}
	return values, nil
}

func executeConfigurableResourcePreRequests(c *gin.Context, client *http.Client, channelModel *model.Channel, resource *configurable.ResourceConfig) (map[string]any, error) {
	if len(resource.PreRequests) == 0 {
		return nil, nil
	}
	results := map[string]any{}
	for _, preRequest := range resource.PreRequests {
		preID := strings.TrimSpace(preRequest.ID)
		if preID == "" {
			return nil, fmt.Errorf("configurable resource pre_request id is required")
		}
		if skipConfigurablePreRequest(c, preRequest, results) {
			continue
		}
		managedResult, _, managedOK, err := resolveManagedConfigurablePreRequest(c, client, channelModel, resource, preRequest)
		if err != nil {
			return nil, err
		}
		if managedOK {
			results[preID] = managedResult
			if err := rememberAssetPreGroupContext(c.Request.Context(), c, resource, preID, managedResult); err != nil {
				return nil, err
			}
			continue
		}
		req, err := buildConfigurablePreRequest(c, channelModel, resource, preRequest, results)
		if err != nil {
			return nil, err
		}
		logger.LogInfo(c.Request.Context(), fmt.Sprintf(
			"configurable resource pre_request proxy: method=%s path=%s channel_id=%d resource=%s pre_request=%s upstream=%s",
			c.Request.Method,
			c.Request.URL.Path,
			channelModel.Id,
			resource.ID,
			preID,
			req.URL.Host,
		))
		resp, err := client.Do(req)
		if err != nil {
			return nil, channel.NewUpstreamTransportError(c, req, err, http.StatusBadGateway)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		logger.LogInfo(c.Request.Context(), fmt.Sprintf(
			"configurable resource pre_request response: method=%s path=%s channel_id=%d resource=%s pre_request=%s upstream_status=%d",
			c.Request.Method,
			c.Request.URL.Path,
			channelModel.Id,
			resource.ID,
			preID,
			resp.StatusCode,
		))
		if resource.AssetLibrary && (resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices || (gjson.ValidBytes(body) && !assetResponseSuccessful(body))) {
			return nil, &assetLookupError{channelID: channelModel.Id, status: resp.StatusCode, header: resp.Header, body: body}
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			return nil, fmt.Errorf("configurable resource pre_request %s failed with status %d: %s", preID, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		result, err := configurablePreRequestResult(preRequest, body)
		if err != nil {
			return nil, err
		}
		results[preID] = result
		resultMap, _ := result.(map[string]any)
		if err := persistConfigurablePreRequestResult(c, channelModel, resource, preRequest, resultMap); err != nil {
			return nil, err
		}
	}
	return results, nil
}

func persistConfigurablePreRequestResult(c *gin.Context, channelModel *model.Channel, resource *configurable.ResourceConfig, preRequest configurable.PreRequestConfig, result map[string]any) error {
	ctx := context.Background()
	if resource.AssetLibrary {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, model.AssetOperationTimeout)
		defer cancel()
	}
	if result != nil {
		if err := rememberAssetPreGroupContext(ctx, c, resource, preRequest.ID, result); err != nil {
			return err
		}
	}
	return saveManagedConfigurablePreRequestResult(ctx, c, channelModel, resource, preRequest, result)
}

func resolveManagedConfigurablePreRequest(c *gin.Context, client *http.Client, channelModel *model.Channel, resource *configurable.ResourceConfig, preRequest configurable.PreRequestConfig) (map[string]any, *model.ConfigurableResourceState, bool, error) {
	if preRequest.ManagedState == nil {
		return nil, nil, false, nil
	}
	stateKey := strings.TrimSpace(preRequest.ManagedState.Key)
	if stateKey == "" {
		return nil, nil, false, fmt.Errorf("configurable resource managed_state key is required")
	}
	ctx := context.Background()
	if resource.AssetLibrary {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(c.Request.Context(), model.AssetOperationTimeout)
		defer cancel()
	}
	stateKey, err := configurableResourceStateKeyForRequest(ctx, c, channelModel, resource, stateKey)
	if err != nil {
		return nil, nil, false, err
	}
	state, err := model.FindActiveConfigurableResourceStateContext(
		ctx,
		channelModel.Id,
		common.GetContextKeyString(c, middleware.ContextKeyConfigurableResourceProfileID),
		resource.ID,
		preRequest.ID,
		common.GetContextKeyInt(c, constant.ContextKeyUserId),
		common.GetContextKeyInt(c, constant.ContextKeyTokenId),
		stateKey,
	)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, false, fmt.Errorf("read configurable resource managed_state %s: %w", preRequest.ID, err)
	}
	if errors.Is(err, gorm.ErrRecordNotFound) || state == nil || strings.TrimSpace(state.StateValue) == "" {
		return nil, &model.ConfigurableResourceState{}, false, nil
	}
	ok, result, err := validateManagedConfigurablePreRequest(ctx, c, client, channelModel, resource, preRequest, state.StateValue)
	if err != nil {
		return nil, state, false, err
	}
	if !ok {
		if err := model.MarkConfigurableResourceStateInvalidContext(ctx, state); err != nil {
			return nil, state, false, err
		}
		return nil, state, false, nil
	}
	if len(result) == 0 {
		result = map[string]any{}
	}
	valuePath := strings.TrimSpace(preRequest.ManagedState.ValuePath)
	if valuePath == "" {
		valuePath = "id"
	}
	result[valuePath] = state.StateValue
	// A reused asset group has not changed. Rewriting its shared cache row on
	// every upload adds a hot exclusive lock and can overwrite a newer group.
	if resource.AssetLibrary {
		return result, state, true, nil
	}
	state.LastUsedAt = common.GetTimestamp()
	state.UpdatedAt = state.LastUsedAt
	if err := model.UpsertConfigurableResourceState(state); err != nil {
		return nil, state, false, err
	}
	return result, state, true, nil
}

func validateManagedConfigurablePreRequest(ctx context.Context, c *gin.Context, client *http.Client, channelModel *model.Channel, resource *configurable.ResourceConfig, preRequest configurable.PreRequestConfig, stateValue string) (bool, map[string]any, error) {
	validate := preRequest.ManagedState.Validate
	if strings.TrimSpace(validate.Path) == "" {
		return true, map[string]any{strings.TrimSpace(preRequest.ManagedState.ValuePath): stateValue}, nil
	}
	method := strings.ToUpper(strings.TrimSpace(validate.Method))
	if method == "" {
		method = http.MethodGet
	}
	path := strings.ReplaceAll(validate.Path, "{group_id}", stateValue)
	path = strings.ReplaceAll(path, "{value}", stateValue)
	requestURL := strings.TrimRight(configurableResourceBaseURL(channelModel, resource), "/") + "/" + strings.TrimLeft(path, "/")
	req, err := http.NewRequest(method, requestURL, nil)
	if err != nil {
		return false, nil, err
	}
	if resource.AssetLibrary {
		req = req.WithContext(ctx)
	}
	req.Header.Set("Accept", "application/json")
	apiKey := common.GetContextKeyString(c, constant.ContextKeyChannelKey)
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	configurable.ApplyConfiguredHeaders(req, resource.Upstream.Headers, apiKey, "")
	configurable.ApplyConfiguredHeaders(req, validate.Headers, apiKey, "")
	if err := authorizeConfigurableResourceRequest(c, channelModel, resource, req); err != nil {
		return false, nil, err
	}
	logger.LogInfo(c.Request.Context(), fmt.Sprintf(
		"configurable resource managed_state validate: method=%s path=%s channel_id=%d resource=%s pre_request=%s upstream=%s",
		c.Request.Method,
		c.Request.URL.Path,
		channelModel.Id,
		resource.ID,
		preRequest.ID,
		req.URL.Host,
	))
	resp, err := client.Do(req)
	if err != nil {
		return false, nil, channel.NewUpstreamTransportError(c, req, err, http.StatusBadGateway)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return false, nil, readErr
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		// Only a missing group permits recreation. Transient upstream failures
		// must preserve the cached group and stop the asset operation.
		if resource.AssetLibrary && resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusGone {
			return false, nil, &assetLookupError{channelID: channelModel.Id, status: resp.StatusCode, header: resp.Header, body: body}
		}
		return false, nil, nil
	}
	if resource.AssetLibrary && gjson.ValidBytes(body) && !assetResponseSuccessful(body) {
		return false, nil, &assetLookupError{channelID: channelModel.Id, status: resp.StatusCode, header: resp.Header, body: body}
	}
	var result map[string]any
	if err := common.Unmarshal(body, &result); err != nil {
		return false, nil, err
	}
	return true, result, nil
}

func saveManagedConfigurablePreRequestResult(ctx context.Context, c *gin.Context, channelModel *model.Channel, resource *configurable.ResourceConfig, preRequest configurable.PreRequestConfig, result map[string]any) error {
	if preRequest.ManagedState == nil {
		return nil
	}
	stateKey := strings.TrimSpace(preRequest.ManagedState.Key)
	valuePath := strings.TrimSpace(preRequest.ManagedState.ValuePath)
	if valuePath == "" {
		valuePath = "id"
	}
	value, _ := result[valuePath].(string)
	if strings.TrimSpace(value) == "" {
		return nil
	}
	stateKey, err := configurableResourceStateKeyForRequest(ctx, c, channelModel, resource, stateKey)
	if err != nil {
		return err
	}
	return model.UpsertConfigurableResourceStateContext(ctx, &model.ConfigurableResourceState{
		ChannelID:    channelModel.Id,
		ProfileID:    common.GetContextKeyString(c, middleware.ContextKeyConfigurableResourceProfileID),
		ResourceID:   resource.ID,
		PreRequestID: preRequest.ID,
		UserID:       common.GetContextKeyInt(c, constant.ContextKeyUserId),
		TokenID:      common.GetContextKeyInt(c, constant.ContextKeyTokenId),
		StateKey:     stateKey,
		StateValue:   value,
		Status:       model.ConfigurableResourceStateStatusActive,
	})
}

func skipConfigurablePreRequest(c *gin.Context, preRequest configurable.PreRequestConfig, preResults map[string]any) bool {
	path := strings.TrimSpace(preRequest.SkipIfPresent)
	if path == "" {
		return false
	}
	source, err := configurableResourceSource(c)
	if err != nil {
		return false
	}
	if len(preResults) > 0 {
		source["pre"] = preResults
	}
	return !isConfigurableResourceEmptyValue(configurableValueFromSource(path, source))
}

func configurableValueFromSource(path string, source map[string]any) any {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	parts := strings.Split(path, ".")
	var current any = source
	for _, part := range parts {
		m, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current = m[part]
	}
	return current
}

func isConfigurableResourceEmptyValue(value any) bool {
	if value == nil {
		return true
	}
	if s, ok := value.(string); ok {
		return strings.TrimSpace(s) == ""
	}
	return false
}

func buildConfigurablePreRequest(c *gin.Context, channelModel *model.Channel, resource *configurable.ResourceConfig, preRequest configurable.PreRequestConfig, preResults map[string]any) (*http.Request, error) {
	method := strings.ToUpper(strings.TrimSpace(preRequest.Upstream.Method))
	if method == "" {
		method = http.MethodGet
	}
	upstreamPath := replacePathParams(preRequest.Upstream.Path, c)
	requestURL := strings.TrimRight(configurableResourceBaseURL(channelModel, resource), "/") + "/" + strings.TrimLeft(upstreamPath, "/")
	source, err := configurableResourceSource(c)
	if err != nil {
		return nil, err
	}
	if len(preResults) > 0 {
		source["pre"] = preResults
	}
	var bodyReader io.Reader
	if method != http.MethodGet && method != http.MethodHead {
		bodyBytes := []byte("{}")
		if len(preRequest.Request.Fields) > 0 {
			body, err := configurable.BuildMappedMap(preRequest.Request.Fields, source, nil)
			if err != nil {
				return nil, err
			}
			bodyBytes, err = common.Marshal(body)
			if err != nil {
				return nil, err
			}
		}
		bodyReader = bytes.NewReader(bodyBytes)
	} else if len(preRequest.Request.Fields) > 0 {
		mapped, err := configurable.BuildMappedMap(preRequest.Request.Fields, source, nil)
		if err != nil {
			return nil, err
		}
		query := url.Values{}
		for key, value := range mapped {
			if value != nil {
				query.Set(key, fmt.Sprint(value))
			}
		}
		if encoded := query.Encode(); encoded != "" {
			requestURL += "?" + encoded
		}
	}
	req, err := http.NewRequest(method, requestURL, bodyReader)
	if err != nil {
		return nil, err
	}
	if resource.AssetLibrary {
		req = req.WithContext(c.Request.Context())
	}
	req.Header.Set("Accept", "application/json")
	if bodyReader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	apiKey := common.GetContextKeyString(c, constant.ContextKeyChannelKey)
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	configurable.ApplyConfiguredHeaders(req, resource.Upstream.Headers, apiKey, "")
	configurable.ApplyConfiguredHeaders(req, preRequest.Upstream.Headers, apiKey, "")
	if err := authorizeConfigurableResourceRequest(c, channelModel, resource, req); err != nil {
		return nil, err
	}
	return req, nil
}

func configurablePreRequestResult(preRequest configurable.PreRequestConfig, body []byte) (any, error) {
	if len(preRequest.Response.Fields) == 0 {
		var result map[string]any
		if err := common.Unmarshal(body, &result); err != nil {
			return nil, err
		}
		return result, nil
	}
	result := map[string]any{}
	for _, field := range preRequest.Response.Fields {
		if strings.TrimSpace(field.To) == "" {
			continue
		}
		value := field.Value
		if field.From != "" {
			value = gjson.GetBytes(body, field.From).Value()
		}
		if field.OmitEmpty && value == nil {
			continue
		}
		result[field.To] = value
	}
	return result, nil
}

func configurableResourceSource(c *gin.Context) (map[string]any, error) {
	source := map[string]any{
		"body":  map[string]any{},
		"query": map[string]any{},
		"path":  map[string]any{},
	}
	if c.Request != nil && c.Request.Body != nil && c.Request.ContentLength != 0 {
		var body map[string]any
		if err := common.UnmarshalBodyReusable(c, &body); err != nil {
			return nil, err
		}
		source["body"] = body
		for key, value := range body {
			source[key] = value
		}
	}
	query := make(map[string]any)
	for key, values := range c.Request.URL.Query() {
		if len(values) == 1 {
			query[key] = values[0]
		} else if len(values) > 1 {
			items := make([]any, 0, len(values))
			for _, value := range values {
				items = append(items, value)
			}
			query[key] = items
		}
	}
	source["query"] = query
	pathValues := make(map[string]any)
	for _, param := range c.Params {
		pathValues[param.Key] = param.Value
	}
	source["path"] = pathValues
	return source, nil
}

func replacePathParams(path string, c *gin.Context) string {
	result := path
	for upstreamName, publicName := range configurableResourcePathParams(c) {
		value := c.Param(publicName)
		if strings.TrimSpace(value) == "" {
			continue
		}
		result = strings.ReplaceAll(result, "{"+upstreamName+"}", value)
		result = strings.ReplaceAll(result, ":"+upstreamName, value)
	}
	for _, param := range c.Params {
		result = strings.ReplaceAll(result, "{"+param.Key+"}", param.Value)
		result = strings.ReplaceAll(result, ":"+param.Key, param.Value)
	}
	return result
}

func configurableResourcePathParams(c *gin.Context) map[string]string {
	profileID := strings.TrimSpace(c.GetString(middleware.ContextKeyConfigurableResourceProfileID))
	resourceID := strings.TrimSpace(c.GetString(middleware.ContextKeyConfigurableResourceID))
	profile, ok := configurable.GetProfile(profileID)
	if !ok {
		return nil
	}
	resource, ok := profile.ResourceByID(resourceID)
	if !ok {
		return nil
	}
	return resource.PathParams
}
