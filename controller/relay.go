package controller

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/conversion"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/samber/lo"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func relayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	switch info.RelayMode {
	case relayconstant.RelayModeImagesGenerations, relayconstant.RelayModeImagesEdits:
		err = relay.ImageHelper(c, info)
	case relayconstant.RelayModeAudioSpeech:
		fallthrough
	case relayconstant.RelayModeAudioTranslation:
		fallthrough
	case relayconstant.RelayModeAudioTranscription:
		err = relay.AudioHelper(c, info)
	case relayconstant.RelayModeRerank:
		err = relay.RerankHelper(c, info)
	case relayconstant.RelayModeEmbeddings:
		err = relay.EmbeddingHelper(c, info)
	case relayconstant.RelayModeResponses, relayconstant.RelayModeResponsesCompact:
		err = relay.ResponsesHelper(c, info)
	case relayconstant.RelayModeAlphaSearch:
		err = relay.AlphaSearchHelper(c, info)
	default:
		err = relay.TextHelper(c, info)
	}
	return err
}

func geminiRelayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	if strings.Contains(c.Request.URL.Path, "embed") {
		err = relay.GeminiEmbeddingHandler(c, info)
	} else {
		err = relay.GeminiHelper(c, info)
	}
	return err
}

func relayDispatchFormat(entryFormat types.RelayFormat, info *relaycommon.RelayInfo) types.RelayFormat {
	if info != nil && info.RelayFormat != "" {
		return info.RelayFormat
	}
	return entryFormat
}

func Relay(c *gin.Context, relayFormat types.RelayFormat) {

	requestId := c.GetString(common.RequestIdKey)
	//group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	//originalModel := common.GetContextKeyString(c, constant.ContextKeyOriginalModel)

	var (
		newAPIError *types.NewAPIError
		ws          *websocket.Conn
	)

	if relayFormat == types.RelayFormatOpenAIRealtime {
		var err error
		ws, err = upgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			helper.WssError(c, ws, types.NewError(err, types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry()).ToOpenAIError())
			return
		}
		defer ws.Close()
	}

	defer func() {
		defer service.FinalizeImageCancellation(c, newAPIError != nil)
		if newAPIError != nil {
			common.SetContextKey(c, constant.ContextKeyRelayFailed, true)
			service.MarkRetryRouteFinal(c, false, "failed")
			service.RecordRelayErrorLog(c, nil, newAPIError)
			logger.LogError(c, fmt.Sprintf("relay error: %s", newAPIError.Error()))
			newAPIError.SetMessage(common.MessageWithRequestId(newAPIError.Error(), requestId))
			if relayFormat != types.RelayFormatOpenAIRealtime && c.Writer != nil && c.Writer.Written() {
				if strings.HasPrefix(c.Writer.Header().Get("Content-Type"), "text/event-stream") {
					writeRelayStreamError(c, relayFormat, newAPIError)
				}
				return
			}
			if relayFormat != types.RelayFormatOpenAIRealtime {
				c.Header("Content-Type", "application/json; charset=utf-8")
			}
			switch relayFormat {
			case types.RelayFormatOpenAIRealtime:
				helper.WssError(c, ws, newAPIError.ToOpenAIError())
			case types.RelayFormatClaude:
				c.JSON(newAPIError.StatusCode, gin.H{
					"type":  "error",
					"error": newAPIError.ToClaudeError(),
				})
			default:
				c.JSON(newAPIError.StatusCode, gin.H{
					"error": newAPIError.ToOpenAIError(),
				})
			}
		} else {
			service.MarkRetryRouteFinal(c, true, "success")
		}
	}()

	// Native image edits can materialize multipart files during validation.
	// Reserve before that step. Converted requests are identified below.
	if relayFormat == types.RelayFormatOpenAIImage {
		release, busy := relay.BeginImageWork(c)
		if busy != nil {
			newAPIError = busy
			return
		}
		defer release()
	}
	request, err := helper.GetAndValidateRequest(c, relayFormat)
	if err != nil {
		// Map "request body too large" to 413 so clients can handle it correctly
		if common.IsRequestBodyTooLargeError(err) || errors.Is(err, common.ErrRequestBodyTooLarge) {
			newAPIError = types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
		} else {
			newAPIError = types.NewError(err, types.ErrorCodeInvalidRequest)
		}
		return
	}
	relayMode := relayconstant.Path2RelayMode(c.Request.URL.Path)
	if contextRelayMode := c.GetInt("relay_mode"); contextRelayMode != 0 {
		relayMode = contextRelayMode
	}
	request, conversionPlan, err := conversion.ApplyRequest(c, relayFormat, relayMode, request)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeInvalidRequest)
		return
	}
	if conversionPlan != nil {
		conversionPlan.Store(c)
	}

	relayInfo, err := relaycommon.GenRelayInfo(c, relayFormat, request, ws)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeGenRelayInfoFailed)
		return
	}
	if relayFormat != types.RelayFormatOpenAIImage && (relayInfo.RelayMode == relayconstant.RelayModeImagesGenerations || relayInfo.RelayMode == relayconstant.RelayModeImagesEdits) {
		release, busy := relay.BeginImageWork(c)
		if busy != nil {
			newAPIError = busy
			return
		}
		defer release()
	}
	if relayInfo.IsAsyncImageRequest && relayInfo.RelayMode == relayconstant.RelayModeImagesGenerations {
		relayInfo.ForcePreConsume = true
	}
	relayInfo.WalletUsageRequest = !(relayInfo.IsAsyncImageRequest && (relayInfo.RelayMode == relayconstant.RelayModeImagesGenerations || relayInfo.RelayMode == relayconstant.RelayModeImagesEdits))

	generalSettings := operation_setting.GetGeneralSetting()
	if relayFormat == types.RelayFormatClaude && relayInfo.IsStream && generalSettings.PingIntervalEnabled {
		stopKeepAlive := helper.StartStreamKeepAlive(c, time.Duration(generalSettings.PingIntervalSeconds)*time.Second)
		defer stopKeepAlive()
	}

	needSensitiveCheck := setting.ShouldCheckPromptSensitive()
	needCountToken := constant.CountToken
	// Avoid building huge CombineText (strings.Join) when token counting and sensitive check are both disabled.
	var meta *types.TokenCountMeta
	if needSensitiveCheck || needCountToken {
		meta = request.GetTokenCountMeta()
	} else {
		meta = fastTokenCountMetaForPricing(request)
	}

	if needSensitiveCheck && meta != nil {
		contains, words := service.CheckSensitiveText(meta.CombineText)
		if contains {
			logger.LogWarn(c, fmt.Sprintf("user sensitive words detected: %s", strings.Join(words, ", ")))
			newAPIError = types.NewError(err, types.ErrorCodeSensitiveWordsDetected)
			return
		}
	}

	tokens, err := service.EstimateRequestToken(c, meta, relayInfo)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeCountTokenFailed)
		return
	}

	relayInfo.SetEstimatePromptTokens(tokens)

	priceData, err := helper.ModelPriceHelper(c, relayInfo, tokens, meta)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest))
		return
	}

	// common.SetContextKey(c, constant.ContextKeyTokenCountMeta, meta)

	if priceData.FreeModel {
		logger.LogInfo(c, fmt.Sprintf("模型 %s 免费，跳过预扣费", relayInfo.OriginModelName))
		newAPIError = service.PrepareFreeWalletUsage(relayInfo)
	} else {
		newAPIError = service.PreConsumeBilling(c, priceData.QuotaToPreConsume, relayInfo)
	}
	if newAPIError != nil {
		return
	}

	var deliveryFailed bool
	var retryFunding service.RetryFunding
	defer retryFunding.ReleaseUnused(c)
	defer func() {
		// Only return quota if downstream failed and quota was actually pre-consumed
		if newAPIError != nil && !deliveryFailed {
			newAPIError = service.NormalizeViolationFeeError(newAPIError)
			if relayInfo.Billing != nil {
				relayInfo.Billing.Refund(c)
			}
			service.ChargeViolationFeeIfNeeded(c, relayInfo, newAPIError)
		}
	}()

	relayInfo.RetryIndex = 0
	relayInfo.LastError = nil

	modelAttempts := buildModelAttempts(relayInfo)
	for attemptIndex, attemptModel := range modelAttempts {
		relayInfo.CurrentModelName = attemptModel
		if attemptIndex > 0 {
			relayInfo.ModelFallbackAttempted = true
			relayInfo.FallbackModelName = attemptModel
			c.Set("model_fallback_primary", relayInfo.OriginModelName)
			c.Set("model_fallback_model", attemptModel)
			c.Set("model_fallback_mode", relayInfo.ModelFallbackMode)
			resetModelAttemptContext(c)
			logger.LogInfo(c, fmt.Sprintf("模型 %s 故障后尝试备选模型 %s", relayInfo.OriginModelName, attemptModel))
		}
		retryParam := &service.RetryParam{
			Ctx:        c,
			TokenGroup: relayInfo.TokenGroup,
			ModelName:  attemptModel,
			Retry:      common.GetPointer(0),
		}
		shouldTryNextModel := false
		for ; retryParam.GetRetry() <= retryParam.MaxGroupRetries(); retryParam.IncreaseRetry() {
			if !retryParam.BeginAttempt() {
				break
			}
			relayInfo.RetryIndex = retryParam.GetAttempt()
			channel, channelErr := getChannel(c, relayInfo, retryParam)
			if channelErr != nil {
				logger.LogError(c, channelErr.Error())
				newAPIError = relayErrorAfterChannelSelectionFailure(relayInfo, channelErr)
				break
			}

			if group := common.GetContextKeyString(c, constant.ContextKeyAutoGroup); group != "" && group != relayInfo.UsingGroup {
				retryFunding.Select(c, relayInfo)
				if err := helper.RefreshRequestGroupPrice(c, relayInfo, tokens, meta); err != nil {
					newAPIError = types.NewErrorWithStatusCode(err, types.ErrorCodeModelPriceError, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
					service.RecordFinalLocalRelayError(c, newAPIError)
					break
				}
				if newAPIError = service.PrepareBillingForSelectedGroup(c, relayInfo); newAPIError != nil {
					service.RecordFinalLocalRelayError(c, newAPIError)
					break
				}
			}

			addUsedChannel(c, channel.Id)
			bodyStorage, bodyErr := common.GetBodyStorage(c)
			if bodyErr != nil {
				// Ensure consistent 413 for oversized bodies even when error occurs later (e.g., retry path)
				if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
					newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
				} else {
					newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
				}
				break
			}
			c.Request.Body = io.NopCloser(bodyStorage)

			service.RecordSmartRetryGroupAttempt(c, common.GetContextKeyString(c, constant.ContextKeyAutoGroup))
			relayInfo.BeginAttempt()
			var response *helper.WalletResponse
			if wallet, _ := service.WalletResponseState(relayInfo); wallet && relayFormat != types.RelayFormatOpenAIRealtime {
				response = &helper.WalletResponse{ResponseWriter: c.Writer}
				c.Writer = response
				relayInfo.DeliverWalletResponse = response.Deliver
			}
			switch relayDispatchFormat(relayFormat, relayInfo) {
			case types.RelayFormatOpenAIRealtime:
				newAPIError = relay.WssHelper(c, relayInfo)
			case types.RelayFormatClaude:
				newAPIError = relay.ClaudeHelper(c, relayInfo)
			case types.RelayFormatGemini:
				newAPIError = geminiRelayHandler(c, relayInfo)
			default:
				newAPIError = relayHandler(c, relayInfo)
			}
			if response != nil {
				c.Writer = response.ResponseWriter
				relayInfo.DeliverWalletResponse = nil
				_, recorded := service.WalletResponseState(relayInfo)
				err := response.Finish(newAPIError == nil && recorded)
				if newAPIError == nil && (!recorded || err != nil) {
					deliveryFailed = true
					if err == nil {
						err = helper.ErrWalletUsageNotSaved
					}
					newAPIError = types.NewErrorWithStatusCode(err, types.ErrorCodeBadResponse, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
					// The upstream already consumed this request. A known result
					// cannot be refunded or safely retried because delivery failed.
					relayInfo.LastError = newAPIError
					return
				}
			}

			if newAPIError == nil {
				perfmetrics.RecordRelaySample(relayInfo, true, 0)
				relayInfo.LastError = nil
				return
			}

			// A client can disconnect after a billable result was received.
			service.SettleInterruptedStream(c, relayInfo, newAPIError)
			// Keep client cancellations out of upstream health and retry decisions.
			if canceled := relayInfo.SyncImageCancellation(c); canceled != nil {
				newAPIError = canceled
				relayInfo.LastError = canceled
				return
			}
			newAPIError = service.NormalizeViolationFeeError(newAPIError)
			relayInfo.LastError = newAPIError
			service.MarkSmartRetryChannelFailure(c, channel, retryParam.ModelName, false)
			if shouldRecordPerfFailure(newAPIError) {
				recordRelayAttemptFailure(c, relayInfo)
			}

			processChannelError(c, *types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()), newAPIError)

			if !selectedChannelAllowsRetry(c) {
				retryParam.AdvanceToNextTokenGroup()
			}
			remainingRetries := retryParam.RemainingSystemRetries()
			if !shouldRetryWithTokenGroupPlan(c, newAPIError, remainingRetries, retryParam.HasNextTokenGroup()) {
				if attemptIndex == 0 && len(modelAttempts) > 1 && canTryFallbackModel(c, newAPIError) {
					shouldTryNextModel = true
				}
				break
			}
			if !service.WaitBeforeSmartRetry(c) {
				break
			}
		}
		if !shouldTryNextModel {
			break
		}
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := fmt.Sprintf("重试：%s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}
}

func recordRelayAttemptFailure(c *gin.Context, info *relaycommon.RelayInfo) {
	snapshot := *info
	if group := common.GetContextKeyString(c, constant.ContextKeyAutoGroup); group != "" {
		snapshot.UsingGroup = group
	}
	perfmetrics.RecordRelaySample(&snapshot, false, 0)
}

func writeRelayStreamError(c *gin.Context, format types.RelayFormat, apiError *types.NewAPIError) {
	// The HTTP status is already committed; preserve the error in the stream
	// and in the outcome consumed by successful-request rate limiting.
	helper.StopStreamKeepAlive(c)
	common.SetContextKey(c, constant.ContextKeyRelayFailed, true)
	if common.GetContextKeyBool(c, constant.ContextKeyRelayStreamErrorSent) {
		return
	}
	helper.ExtendWriteDeadline(c)
	switch format {
	case types.RelayFormatGemini:
		_ = helper.ObjectData(c, gin.H{"error": dto.GeminiAPIError{Code: apiError.StatusCode, Message: apiError.ToOpenAIError().Message}})
	case types.RelayFormatClaude:
		_ = helper.ClaudeData(c, dto.ClaudeResponse{Type: "error", Error: apiError.ToClaudeError()})
	case types.RelayFormatOpenAIResponses:
		err := apiError.ToOpenAIError()
		event := gin.H{"type": "error", "code": apiError.GetErrorCode(), "message": err.Message, "param": err.Param}
		if !helper.ResponseStarted(c) {
			event["sequence_number"] = 0 // Preparation pings are SSE comments, not response events.
		}
		if data, marshalErr := common.Marshal(event); marshalErr == nil {
			_ = helper.ResponseChunkData(c, dto.ResponsesStreamResponse{Type: "error"}, string(data))
		}
	default:
		_ = helper.ObjectData(c, gin.H{"error": apiError.ToOpenAIError()})
		helper.Done(c)
	}
}

func relayErrorAfterChannelSelectionFailure(info *relaycommon.RelayInfo, channelErr *types.NewAPIError) *types.NewAPIError {
	if info != nil && info.LastError != nil {
		return info.LastError
	}
	return channelErr
}

func shouldRecordPerfFailure(err *types.NewAPIError) bool {
	if err == nil {
		return false
	}
	if err.StatusCode >= http.StatusBadRequest &&
		err.StatusCode < http.StatusInternalServerError &&
		err.StatusCode != http.StatusTooManyRequests {
		return false
	}
	return true
}

var upgrader = websocket.Upgrader{
	Subprotocols: []string{"realtime"}, // WS 握手支持的协议，如果有使用 Sec-WebSocket-Protocol，则必须在此声明对应的 Protocol TODO add other protocol
	CheckOrigin: func(r *http.Request) bool {
		return true // 允许跨域
	},
}

func addUsedChannel(c *gin.Context, channelId int) {
	useChannel := c.GetStringSlice("use_channel")
	useChannel = append(useChannel, fmt.Sprintf("%d", channelId))
	c.Set("use_channel", useChannel)
}

func buildModelAttempts(info *relaycommon.RelayInfo) []string {
	if info == nil {
		return nil
	}
	primaryModel := info.OriginModelName
	attempts := []string{primaryModel}
	userFallbackSetting := model_setting.UserModelFallbackSetting{
		Mode: model_setting.ModelFallbackModeInherit,
	}
	if info.UserSetting.ModelFallback != nil {
		parsed, ok := parseUserModelFallbackSetting(info.UserSetting.ModelFallback)
		if ok {
			userFallbackSetting = parsed
		}
	}
	rule, mode, ok := model_setting.ResolveModelFallbackRule(primaryModel, userFallbackSetting)
	info.ModelFallbackMode = mode
	if ok {
		attempts = append(attempts, rule.FallbackModel)
	}
	return attempts
}

func parseUserModelFallbackSetting(raw any) (model_setting.UserModelFallbackSetting, bool) {
	switch value := raw.(type) {
	case model_setting.UserModelFallbackSetting:
		return value, true
	case map[string]any:
		bytes, err := common.Marshal(value)
		if err != nil {
			return model_setting.UserModelFallbackSetting{}, false
		}
		var setting model_setting.UserModelFallbackSetting
		if err := common.Unmarshal(bytes, &setting); err != nil {
			return model_setting.UserModelFallbackSetting{}, false
		}
		return setting, true
	default:
		bytes, err := common.Marshal(value)
		if err != nil {
			return model_setting.UserModelFallbackSetting{}, false
		}
		var setting model_setting.UserModelFallbackSetting
		if err := common.Unmarshal(bytes, &setting); err != nil {
			return model_setting.UserModelFallbackSetting{}, false
		}
		return setting, true
	}
}

func canTryFallbackModel(c *gin.Context, err *types.NewAPIError) bool {
	if err == nil || !relayRetrySafetyAllows(c, err) || !service.SmartRetryBudgetAvailable(c) {
		return false
	}
	if helper.ResponseStarted(c) {
		return false
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		return false
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) || types.IsSkipRetryError(err) {
		return false
	}
	code := err.StatusCode
	if code >= 200 && code < 300 {
		return false
	}
	if code < 100 || code > 599 {
		return true
	}
	if operation_setting.IsAlwaysSkipRetryCode(err.GetErrorCode()) {
		return false
	}
	return model_setting.ShouldFallbackByStatusCode(code)
}

func resetModelAttemptContext(c *gin.Context) {
	service.ClearRetryPolicyRecovery(c)
	for _, key := range []constant.ContextKey{
		constant.ContextKeyAutoGroup,
		constant.ContextKeyAutoGroupIndex,
		constant.ContextKeyAutoGroupRetryIndex,
	} {
		delete(c.Keys, string(key))
	}
}

func fastTokenCountMetaForPricing(request dto.Request) *types.TokenCountMeta {
	if request == nil {
		return &types.TokenCountMeta{}
	}
	meta := &types.TokenCountMeta{
		TokenType: types.TokenTypeTokenizer,
	}
	switch r := request.(type) {
	case *dto.GeneralOpenAIRequest:
		maxCompletionTokens := lo.FromPtrOr(r.MaxCompletionTokens, uint(0))
		maxTokens := lo.FromPtrOr(r.MaxTokens, uint(0))
		if maxCompletionTokens > maxTokens {
			meta.MaxTokens = int(maxCompletionTokens)
		} else {
			meta.MaxTokens = int(maxTokens)
		}
	case *dto.OpenAIResponsesRequest:
		meta.MaxTokens = int(lo.FromPtrOr(r.MaxOutputTokens, uint(0)))
	case *dto.ClaudeRequest:
		meta.MaxTokens = int(lo.FromPtr(r.MaxTokens))
	case *dto.ImageRequest:
		// Pricing for image requests depends on ImagePriceRatio; safe to compute even when CountToken is disabled.
		return r.GetTokenCountMeta()
	default:
		// Best-effort: leave CombineText empty to avoid large allocations.
	}
	return meta
}

func getChannel(c *gin.Context, info *relaycommon.RelayInfo, retryParam *service.RetryParam) (*model.Channel, *types.NewAPIError) {
	if info.ChannelMeta == nil {
		retryParam.AdoptInitialSelection()
		if _, failed := c.Get("relay_initial_channel_error"); !failed {
			if raw, ok := c.Get("relay_selected_channel"); ok {
				return raw.(*model.Channel), nil
			}
			autoBan := 0
			if c.GetBool("auto_ban") {
				autoBan = 1
			}
			return &model.Channel{Id: c.GetInt("channel_id"), Type: c.GetInt("channel_type"), Name: c.GetString("channel_name"), AutoBan: &autoBan}, nil
		}
		delete(c.Keys, "relay_initial_channel_error")
	}
	// A channel with no usable credentials is a selection failure, not a client
	// failure. Exclude it and keep looking without dispatching an upstream call.
	for selection := 0; selection < service.SmartMaxAttempts; selection++ {
		channel, selectGroup, err := service.CacheGetRandomSatisfiedChannel(retryParam)
		if err != nil {
			return nil, types.NewError(fmt.Errorf("获取分组 %s 下模型 %s 的可用渠道失败（retry）: %s", selectGroup, retryParam.ModelName, err), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
		}
		if channel == nil {
			return nil, types.NewError(fmt.Errorf("分组 %s 下模型 %s 的可用渠道不存在（retry）", selectGroup, retryParam.ModelName), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
		}
		if apiErr := middleware.SetupContextForSelectedChannel(c, channel, retryParam.ModelName); apiErr != nil {
			if !service.IsRoutingStrategyTokenPolicy(c) {
				return nil, apiErr
			}
			service.MarkSmartRetryChannelFailure(c, channel, retryParam.ModelName, true)
			continue
		}
		service.UpdateCurrentRetryRouteTarget(c, channel, selectGroup)
		return channel, nil
	}
	return nil, types.NewError(errors.New("no usable channel credentials within selection budget"), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
}

// Safety constraints precede operator rules. A rule may recover an upstream
// parameter error, but may never replay an emitted response or a cancelled call.
func relayRetrySafetyAllows(c *gin.Context, err *types.NewAPIError) bool {
	if err == nil || types.IsSkipRetryError(err) || operation_setting.IsAlwaysSkipRetryCode(err.GetErrorCode()) {
		return false
	}
	if (err.StatusCode >= 200 && err.StatusCode < 300) || err.StatusCode == http.StatusRequestEntityTooLarge || err.StatusCode == http.StatusUnprocessableEntity {
		return false
	}
	if c == nil {
		return true
	}
	if helper.ResponseStarted(c) {
		return false
	}
	if c.Request != nil && c.Request.Context().Err() != nil {
		return false
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		return false
	}
	if _, ok := common.GetContextKey(c, constant.ContextKeyTokenSpecificChannelId); ok {
		return false
	}
	return true
}

func shouldRetry(c *gin.Context, openaiErr *types.NewAPIError, retryTimes int) bool {
	return shouldRetryWithTokenGroupPlan(c, openaiErr, retryTimes, false)
}

func shouldRetryWithTokenGroupPlan(c *gin.Context, openaiErr *types.NewAPIError, retryTimes int, hasNextTokenGroup bool) bool {
	if !relayRetrySafetyAllows(c, openaiErr) || retryTimes <= 0 || !service.SmartRetryBudgetAvailable(c) {
		return false
	}
	if !selectedChannelAllowsRetry(c) && !hasNextTokenGroup {
		return false
	}
	retryIndex, _ := c.Get("relay_retry_index")
	if currentRetry, ok := retryIndex.(int); ok && service.RetryPolicyRecoveryExceeded(c, currentRetry) {
		return false
	}
	if decision := operation_setting.ShouldRetryByPolicy(buildRetryPolicyInput(c, openaiErr)); decision.Matched {
		return shouldRetryByPolicyDecision(c, decision, retryIndex, openaiErr)
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) {
		return false
	}
	if types.IsChannelError(openaiErr) {
		return true
	}
	code := openaiErr.StatusCode
	if code < 100 || code > 599 {
		return true
	}
	return operation_setting.ShouldRetryByStatusCode(code)
}

func shouldRetryByPolicyDecision(c *gin.Context, decision operation_setting.RetryPolicyDecision, retryIndex any, openaiErr *types.NewAPIError) bool {
	if !decision.ShouldRetry {
		service.RecordRetryRouteDecision(c, decision, openaiErr)
		service.ClearRetryPolicyRecovery(c)
		return false
	}
	service.SetRetryPolicyRecovery(c, decision)
	if currentRetry, ok := retryIndex.(int); ok && service.RetryPolicyRecoveryExceeded(c, currentRetry) {
		return false
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) && !service.RetryPolicyRecoveryAllowsAffinityRetry(c) {
		return false
	}
	service.RecordRetryRouteDecision(c, decision, openaiErr)
	return true
}

func buildRetryPolicyInput(c *gin.Context, err *types.NewAPIError) operation_setting.RetryPolicyInput {
	input := operation_setting.RetryPolicyInput{}
	if err != nil {
		input.ErrorType = err.GetErrorType()
		input.ErrorCode = err.GetErrorCode()
		input.StatusCode = err.StatusCode
		input.ErrorMessage = err.Error()
	}
	if c == nil {
		return input
	}
	input.ModelName = c.GetString("original_model")
	if input.ModelName == "" {
		input.ModelName = common.GetContextKeyString(c, constant.ContextKeyOriginalModel)
	}
	input.ChannelID = common.GetContextKeyInt(c, constant.ContextKeyChannelId)
	input.ChannelType = common.GetContextKeyInt(c, constant.ContextKeyChannelType)
	input.Group = common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	if input.Group == "" {
		input.Group = c.GetString("group")
	}
	if c.Request != nil && c.Request.URL != nil {
		input.RequestPath = c.Request.URL.Path
	}
	input.IsStream = common.GetContextKeyBool(c, constant.ContextKeyIsStream)
	input.TokenID = common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	input.WorkspaceID = retryPolicyInputWorkspaceID(input.TokenID)
	if channelSetting, ok := common.GetContextKeyType[dto.ChannelSettings](c, constant.ContextKeyChannelSetting); ok {
		input.ChannelRules = retryPolicyRulesToOperationRules(channelSetting.RetryPolicyRules)
	}
	return input
}

func retryPolicyInputWorkspaceID(tokenID int) int {
	if tokenID <= 0 || model.DB == nil {
		return 0
	}
	var token model.Token
	if err := model.DB.Select("id", "workspace_id").Where("id = ?", tokenID).First(&token).Error; err != nil {
		return 0
	}
	return token.WorkspaceId
}

func retryPolicyRulesToOperationRules(rules []dto.RetryPolicyRule) []operation_setting.RetryPolicyRule {
	if len(rules) == 0 {
		return nil
	}
	result := make([]operation_setting.RetryPolicyRule, 0, len(rules))
	for _, rule := range rules {
		result = append(result, operation_setting.RetryPolicyRule{
			Enabled:         rule.Enabled,
			Priority:        rule.Priority,
			Name:            rule.Name,
			Action:          rule.Action,
			Targets:         retryPolicyTargetsToOperationTargets(rule.Targets),
			Strategy:        retryPolicyStrategyToOperationStrategy(rule.Strategy),
			Models:          rule.Models,
			Groups:          rule.Groups,
			RequestPaths:    rule.RequestPaths,
			Stream:          rule.Stream,
			TokenIDs:        rule.TokenIDs,
			WorkspaceIDs:    rule.WorkspaceIDs,
			ChannelIDs:      rule.ChannelIDs,
			ChannelTypes:    rule.ChannelTypes,
			ErrorTypes:      rule.ErrorTypes,
			ErrorCodes:      rule.ErrorCodes,
			StatusCodes:     rule.StatusCodes,
			MessageContains: rule.MessageContains,
			RetryGroups:     rule.RetryGroups,
			MaxRetries:      rule.MaxRetries,
			Conditions: operation_setting.RetryPolicyConditions{
				Models:          rule.Conditions.Models,
				Groups:          rule.Conditions.Groups,
				RequestPaths:    rule.Conditions.RequestPaths,
				Stream:          rule.Conditions.Stream,
				TokenIDs:        rule.Conditions.TokenIDs,
				WorkspaceIDs:    rule.Conditions.WorkspaceIDs,
				ChannelIDs:      rule.Conditions.ChannelIDs,
				ChannelTypes:    rule.Conditions.ChannelTypes,
				ErrorTypes:      rule.Conditions.ErrorTypes,
				ErrorCodes:      rule.Conditions.ErrorCodes,
				StatusCodes:     rule.Conditions.StatusCodes,
				MessageContains: rule.Conditions.MessageContains,
			},
		})
	}
	return result
}

func retryPolicyTargetsToOperationTargets(targets dto.RetryPolicyTargets) operation_setting.RetryPolicyTargets {
	return operation_setting.RetryPolicyTargets{
		Groups:      targets.Groups,
		ChannelIDs:  targets.ChannelIDs,
		ChannelTags: targets.ChannelTags,
		Model:       targets.Model,
	}
}

func retryPolicyStrategyToOperationStrategy(strategy dto.RetryPolicyStrategy) operation_setting.RetryPolicyStrategy {
	return operation_setting.RetryPolicyStrategy{
		MaxRetries:           strategy.MaxRetries,
		ExcludeFailedChannel: strategy.ExcludeFailedChannel,
		PreferHealthy:        strategy.PreferHealthy,
		ProtectLast:          strategy.ProtectLast,
		SampleRate:           strategy.SampleRate,
	}
}

func processChannelError(c *gin.Context, channelError types.ChannelError, err *types.NewAPIError) {
	logger.LogError(c, fmt.Sprintf("channel error (channel #%d, status code: %d): %s", channelError.ChannelId, err.StatusCode, err.Error()))
	// 不要使用context获取渠道信息，异步处理时可能会出现渠道信息不一致的情况
	// do not use context to get channel info, there may be inconsistent channel info when processing asynchronously
	if service.ShouldDisableChannel(err) && channelError.AutoBan {
		gopool.Go(func() {
			service.DisableChannel(channelError, err.ErrorWithStatusCode())
		})
	}
	service.RecordRelayErrorLog(c, &channelError, err)
}

func RelayMidjourney(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatMjProxy, nil, nil)

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"description": fmt.Sprintf("failed to generate relay info: %s", err.Error()),
			"type":        "upstream_error",
			"code":        4,
		})
		return
	}

	var mjErr *taskdto.MidjourneyResponse
	switch relayInfo.RelayMode {
	case relayconstant.RelayModeMidjourneyNotify:
		mjErr = relay.RelayMidjourneyNotify(c)
	case relayconstant.RelayModeMidjourneyTaskFetch, relayconstant.RelayModeMidjourneyTaskFetchByCondition:
		mjErr = relay.RelayMidjourneyTask(c, relayInfo.RelayMode)
	case relayconstant.RelayModeMidjourneyTaskImageSeed:
		mjErr = relay.RelayMidjourneyTaskImageSeed(c)
	case relayconstant.RelayModeSwapFace:
		mjErr = relay.RelaySwapFace(c, relayInfo)
	default:
		mjErr = relay.RelayMidjourneySubmit(c, relayInfo)
	}
	//err = relayMidjourneySubmit(c, relayMode)
	log.Println(mjErr)
	if mjErr != nil {
		statusCode := http.StatusBadRequest
		if mjErr.Code == 30 {
			mjErr.Result = "当前分组负载已饱和，请稍后再试，或升级账户以提升服务质量。"
			statusCode = http.StatusTooManyRequests
		}
		c.JSON(statusCode, gin.H{
			"description": fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result),
			"type":        "upstream_error",
			"code":        mjErr.Code,
		})
		channelId := c.GetInt("channel_id")
		logger.LogError(c, fmt.Sprintf("relay error (channel #%d, status code %d): %s", channelId, statusCode, fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result)))
	}
}

func RelayNotImplemented(c *gin.Context) {
	err := types.OpenAIError{
		Message: "API not implemented",
		Type:    "new_api_error",
		Param:   "",
		Code:    "api_not_implemented",
	}
	c.JSON(http.StatusNotImplemented, gin.H{
		"error": err,
	})
}

func RelayNotFound(c *gin.Context) {
	err := types.OpenAIError{
		Message: fmt.Sprintf("Invalid URL (%s %s)", c.Request.Method, c.Request.URL.Path),
		Type:    "invalid_request_error",
		Param:   "",
		Code:    "",
	}
	c.JSON(http.StatusNotFound, gin.H{
		"error": err,
	})
}

func RelayTaskFetch(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, &taskdto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}
	if relayInfo.RelayMode == relayconstant.RelayModeImageTaskFetchByID {
		if taskErr := relay.ImageTaskFetch(c); taskErr != nil {
			respondTaskError(c, taskErr)
		}
		return
	}
	if taskErr := relay.RelayTaskFetch(c, relayInfo.RelayMode); taskErr != nil {
		respondTaskError(c, taskErr)
	}
}

func RelayTask(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, &taskdto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}

	if taskErr := relay.ResolveOriginTask(c, relayInfo); taskErr != nil {
		respondTaskError(c, taskErr)
		return
	}
	if err := lockAssetVideoChannel(c, relayInfo); err != nil {
		if respondAssetLookupError(c, err) {
			return
		}
		status, code := http.StatusBadRequest, "invalid_asset_reference"
		if errors.Is(err, model.ErrAssetNotOwned) {
			status, code = http.StatusNotFound, "asset_not_found"
		} else if errors.Is(err, errAssetStateUnavailable) {
			status, code = http.StatusInternalServerError, "asset_state_unavailable"
		} else if common.IsRequestBodyTooLargeError(err) || errors.Is(err, common.ErrRequestBodyTooLarge) {
			status, code = http.StatusRequestEntityTooLarge, "read_request_body_failed"
		}
		respondTaskError(c, service.TaskErrorWrapperLocal(err, code, status))
		return
	}

	var result *relay.TaskSubmitResult
	var taskErr *taskdto.TaskError
	upstreamAccepted := false
	var receiptError *types.NewAPIError
	var receiptChannel *types.ChannelError
	var recordedLocal *taskdto.TaskError
	defer func() {
		if receiptError != nil {
			processChannelError(c, *receiptChannel, receiptError)
		}
		if taskErr != nil && taskErr.LocalError && taskErr != recordedLocal {
			service.RecordFinalLocalRelayError(c, types.NewErrorWithStatusCode(errors.New(taskErr.Message), types.ErrorCode(taskErr.Code), taskErr.StatusCode))
		}
	}()
	retryParam := &service.RetryParam{
		Ctx:        c,
		TokenGroup: relayInfo.TokenGroup,
		ModelName:  relayInfo.OriginModelName,
		Retry:      common.GetPointer(0),
	}

	for ; retryParam.GetRetry() <= retryParam.MaxGroupRetries(); retryParam.IncreaseRetry() {
		if !retryParam.BeginAttempt() {
			break
		}
		var channel *model.Channel

		if lockedCh, ok := relayInfo.LockedChannel.(*model.Channel); ok && lockedCh != nil {
			channel = lockedCh
			if relayInfo.OriginTaskID != "" {
				if setupErr := middleware.SetupContextForSelectedChannelWithIndependentAuth(c, channel, relayInfo.OriginModelName); setupErr != nil {
					taskErr = service.TaskErrorWrapperLocal(setupErr.Err, "setup_locked_channel_failed", http.StatusInternalServerError)
					break
				}
				common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, channel.ChannelInfo.IsMultiKey)
				common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, relayInfo.OriginTaskKeyIndex)
				common.SetContextKey(c, constant.ContextKeyChannelKey, relayInfo.OriginTaskKey)
				common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, relayInfo.OriginTaskBaseURL)
			} else if retryParam.GetRetry() > 0 {
				if setupErr := middleware.SetupContextForSelectedChannel(c, channel, relayInfo.OriginModelName); setupErr != nil {
					taskErr = service.TaskErrorWrapperLocal(setupErr.Err, "setup_locked_channel_failed", http.StatusInternalServerError)
					break
				}
			}
		} else {
			var channelErr *types.NewAPIError
			channel, channelErr = getChannel(c, relayInfo, retryParam)
			if channelErr != nil {
				logger.LogError(c, channelErr.Error())
				taskErr = service.TaskErrorWrapperLocal(channelErr.Err, "get_channel_failed", http.StatusInternalServerError)
				break
			}
		}

		addUsedChannel(c, channel.Id)
		bodyStorage, bodyErr := common.GetBodyStorage(c)
		if bodyErr != nil {
			if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusRequestEntityTooLarge)
			} else {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusBadRequest)
			}
			break
		}
		c.Request.Body = io.NopCloser(bodyStorage)

		service.RecordSmartRetryGroupAttempt(c, common.GetContextKeyString(c, constant.ContextKeyAutoGroup))
		relayInfo.BeginAttempt()
		result, taskErr = relay.RelayTaskSubmit(c, relayInfo)
		if taskErr == nil {
			perfmetrics.RecordRelaySample(relayInfo, true, 0)
			break
		}
		if c.GetBool(relay.TaskSubmitAcceptedKey) {
			service.RecordTaskSubmissionIssue(c, relayInfo, model.TaskSubmissionUnconfirmed, c.GetString(relaycommon.TaskSubmitReceiptKey))
			raw, status := taskErr.RawBody, taskErr.StatusCode
			upstreamFailure := status >= 500 && taskErr.Code == "fail_to_fetch_task"
			taskErr = service.TaskErrorWrapperLocal(errors.New("upstream submission could not be confirmed; do not resubmit; contact the administrator with the request ID"), model.TaskSubmissionUnconfirmed, http.StatusBadGateway)
			if upstreamFailure {
				taskErr.RawBody, taskErr.StatusCode = raw, status
			}
			service.RecordRelayErrorLog(c, &types.ChannelError{ChannelId: channel.Id}, types.NewErrorWithStatusCode(taskErr.Error, types.ErrorCodeBadResponseBody, taskErr.StatusCode))
			recordedLocal = taskErr
			break
		}
		if taskErr.LocalError {
			break
		}
		service.MarkSmartRetryChannelFailure(c, channel, retryParam.ModelName, false)
		if shouldRecordPerfFailure(&types.NewAPIError{StatusCode: taskErr.StatusCode}) {
			recordRelayAttemptFailure(c, relayInfo)
		}

		channelErr := types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey,
			common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan())
		apiErr := types.NewOpenAIError(taskErr.Error, types.ErrorCodeBadResponseStatusCode, taskErr.StatusCode)
		if result != nil {
			// A Sand error with a generation receipt also creates a consumption
			// row. Write the final failure after it, including on early returns.
			c.Set("task_submit_error_receipt", true)
			receiptChannel, receiptError = channelErr, apiErr
			break
		}
		processChannelError(c, *channelErr, apiErr)

		if relayInfo.LockedChannel != nil {
			break
		}
		if !selectedChannelAllowsRetry(c) {
			retryParam.AdvanceToNextTokenGroup()
		}
		if !shouldRetryTaskRelay(c, channel.Id, taskErr, retryParam.RemainingSystemRetries(), retryParam.HasNextTokenGroup()) {
			break
		}
		if !service.WaitBeforeSmartRetry(c) {
			break
		}
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := fmt.Sprintf("重试：%s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}

	// An upstream error can still identify a real, billable task to poll.
	if result != nil {
		upstreamAccepted = true
		task := model.InitTask(result.Platform, relayInfo)
		sand := relaycommon.IsSandVideoProfile(task.PrivateData.MagiProfileID)

		task.PrivateData.UpstreamTaskID = result.UpstreamTaskID
		if sand {
			task.PrivateData.SandArk = c.GetBool("sand_ark")
			task.PrivateData.SandQueryPath = c.GetString("sand_query_path")
		}
		if task.PrivateData.TokenStack != nil {
			task.PrivateData.SeedanceDraft = c.GetBool("tokenstack_video_draft")
		}
		// A failed YH attempt can leave its marker in the shared retry context.
		// Only persist it when the final successful channel also uses YH.
		if relayInfo.ChannelType == constant.ChannelTypeConfigurable &&
			relayInfo.ChannelSetting.Protocol != nil && relayInfo.ChannelSetting.Protocol.ProfileID == "seedance-yh" {
			task.PrivateData.SeedanceDraft = c.GetBool("yh_video_draft")
			task.PrivateData.YHServiceTier = c.GetString("yh_video_service_tier")
		}
		pending, nativeResponse := c.Get(configurable.NativeTaskSubmitResponseKey)
		seedance := relayInfo.ChannelType == constant.ChannelTypeVolcEngine || relayInfo.ChannelType == constant.ChannelTypeDoubaoVideo ||
			(relayInfo.ChannelType == constant.ChannelTypeConfigurable && relayInfo.ChannelSetting.Protocol != nil && relaycommon.IsSeedanceVideoProfile(relayInfo.ChannelSetting.Protocol.ProfileID))
		// Persist the upstream's official ID for generic submissions too. Lookup
		// and pending-response validation must not depend on the client format.
		if seedance || (nativeResponse && task.PrivateData.MagiProfileID == "") {
			officialID := gjson.GetBytes(result.TaskData, "upstream_task_id")
			if officialID.Type == gjson.String && strings.HasPrefix(officialID.String(), "cgt-") {
				task.PrivateData.OfficialTaskID = officialID.String()
			}
		}
		if nativeResponse && task.PrivateData.OfficialTaskID != "" {
			if response, err := sjson.SetBytes(pending.([]byte), "id", task.PrivateData.OfficialTaskID); err == nil {
				c.Set(configurable.NativeTaskSubmitResponseKey, response)
			}
		}
		task.PrivateData.BillingSource = relayInfo.BillingSource
		task.PrivateData.SubscriptionId = relayInfo.SubscriptionId
		task.PrivateData.TokenId = relayInfo.TokenId
		task.TokenId = relayInfo.TokenId
		task.TokenName = c.GetString("token_name")
		task.PrivateData.BillingContext = configurableResourceTaskBillingContext(relayInfo)
		task.Quota = result.Quota
		task.Data = result.TaskData
		if relayInfo.ChannelSetting.Protocol != nil && relayInfo.ChannelSetting.Protocol.ProfileID == "kling-video" {
			setKlingTaskMetadata(c, task, result.TaskData)
		}
		task.Action = relayInfo.Action
		if inline := relayInfo.InlineVideoResult; inline != nil && (inline.Status == model.TaskStatusSuccess || inline.Status == model.TaskStatusFailure) {
			task.Status, task.Progress, task.FinishTime = model.TaskStatus(inline.Status), "100%", common.GetTimestamp()
			service.StageInlineVideoResult(c, task, inline)
		}
		existing, insertErr := service.PersistTaskSubmission(c, relayInfo, task)
		ambiguousReceipt := errors.Is(insertErr, model.ErrAmbiguousVideoTask)
		if (existing != nil && insertErr == nil) || ambiguousReceipt {
			// This request has its own reservation. Release it before replying.
			if relayInfo.Billing != nil {
				releaseErr := service.SetTaskDispatch(relayInfo, false)
				if releaseErr == nil {
					releaseErr = relayInfo.Billing.RefundNow(c)
				}
				if err := releaseErr; err != nil {
					common.SysError("release duplicate Sand task reservation: " + err.Error())
					taskErr = service.TaskErrorWrapperLocal(errors.New("could not release duplicate reservation"), "task_billing_failed", http.StatusInternalServerError)
					respondTaskError(c, taskErr)
					return
				}
			}
			if relayInfo.Billing == nil && relayInfo.SandQueryPath != "" {
				if err := service.SetTaskDispatch(relayInfo, false); err != nil {
					respondTaskError(c, service.TaskErrorWrapperLocal(err, "task_billing_failed", http.StatusInternalServerError))
					return
				}
			}
			if ambiguousReceipt || existing.UserId != task.UserId || !existing.AllowsVideoToken(task.TokenId) {
				taskErr = service.TaskErrorWrapperLocal(errors.New("generation receipt already assigned"), "generation_conflict", http.StatusConflict)
				respondTaskError(c, taskErr)
				return
			}
			task = existing
			if nativeResponse && taskErr == nil {
				responseID := task.TaskID
				if task.PrivateData.MagiProfileID == relaycommon.OfficialMagiProfileID && c.Request.URL.Path == relaycommon.SandGenerationsPath && strings.HasPrefix(responseID, "task_") {
					responseID = task.GetUpstreamTaskID()
				}
				body := pending.([]byte)
				body, _ = sjson.SetBytes(body, "id", responseID)
				if gjson.GetBytes(body, "task_id").Exists() {
					body, _ = sjson.SetBytes(body, "task_id", responseID)
				}
				c.Set(configurable.NativeTaskSubmitResponseKey, body)
			}
		}
		if insertErr != nil {
			logger.LogError(c, fmt.Sprintf("insert task %s: %v", task.TaskID, insertErr))
			service.RecordTaskSubmissionIssue(c, relayInfo, model.TaskPersistenceFailed, result.UpstreamTaskID)
			message := "upstream task accepted but local persistence failed; do not resubmit; contact the administrator with the request ID"
			if sand && taskErr != nil {
				// Sand already disclosed this numeric generation_id in its native error envelope.
				message = fmt.Sprintf("upstream task %s accepted but local persistence failed; do not resubmit", result.UpstreamTaskID)
			}
			taskErr = service.TaskErrorWrapperLocal(errors.New(message), model.TaskPersistenceFailed, http.StatusInternalServerError)
		} else if sand && taskErr != nil {
			// An error can acknowledge a generation. Publish its lookup address
			// only after persistence and the duplicate receipt ownership check.
			path, id := "/v1/videos", task.TaskID
			switch c.Request.URL.Path {
			case relaycommon.SandGenerationsPath, relaycommon.SandArkTasksPath:
				path, id = c.Request.URL.Path, result.UpstreamTaskID
			default:
				taskErr.Data = gin.H{"task_id": id}
			}
			c.Header("Location", path+"/"+url.PathEscape(id))
		} else if taskErr == nil && task.Platform != constant.TaskPlatformSuno && (task.AwaitingBilling() || task.Status == model.TaskStatusFailure) {
			writeLocalVideoReceipt(c, task)
		} else if pending, ok := c.Get(configurable.NativeTaskSubmitResponseKey); ok && taskErr == nil {
			status := http.StatusOK
			if task.PrivateData.MagiProfileID == relaycommon.OfficialMagiProfileID && c.Request.URL.Path == relaycommon.SandGenerationsPath {
				status = http.StatusAccepted
				c.Header("Location", relaycommon.SandGenerationsPath+"/"+gjson.GetBytes(pending.([]byte), "id").String())
			}
			c.Data(status, "application/json", pending.([]byte))
		} else if taskErr == nil {
			result.PublishResponse(c)
		}
	}

	if taskErr != nil {
		if !upstreamAccepted && !c.GetBool(relay.TaskSubmitAcceptedKey) && relayInfo.Billing != nil {
			if err := relayInfo.Billing.RefundNow(c); err != nil {
				logger.LogError(c, fmt.Sprintf("task refund pending request=%s user=%d token=%d channel=%d reserved=%d: %v", relayInfo.RequestId, relayInfo.UserId, relayInfo.TokenId, relayInfo.ChannelId, relayInfo.Billing.GetPreConsumedQuota(), err))
				taskErr = service.TaskErrorWrapperLocal(errors.New("could not release rejected task reservation"), "task_billing_failed", http.StatusInternalServerError)
			}
		}
		service.MarkRetryRouteFinal(c, false, "failed")
		respondTaskError(c, taskErr)
	} else if result != nil {
		service.MarkRetryRouteFinal(c, true, "success")
	}
}

// Render the client's creation receipt from the local billing state. An
// upstream acknowledgement can already contain a video awaiting payment.
func writeLocalVideoReceipt(c *gin.Context, task *model.Task) {
	if task.AwaitingBilling() {
		c.Header("Retry-After", fmt.Sprint(model.VideoSettlementRetrySeconds))
	}
	switch c.Request.URL.Path {
	case relaycommon.SandGenerationsPath, relaycommon.SandArkTasksPath, "/api/v3/contents/generations/tasks":
		id := task.GetUpstreamTaskID()
		if body, ok := c.Get(configurable.NativeTaskSubmitResponseKey); ok {
			if renderedID := gjson.GetBytes(body.([]byte), "id"); renderedID.Type == gjson.String && renderedID.Str != "" {
				id = renderedID.Str
			}
		}
		status := http.StatusOK
		if task.PrivateData.MagiProfileID == relaycommon.OfficialMagiProfileID && c.Request.URL.Path == relaycommon.SandGenerationsPath {
			status = http.StatusAccepted
			c.Header("Location", relaycommon.SandGenerationsPath+"/"+id)
		}
		c.JSON(status, gin.H{"id": id})
	case "/api/v1/services/aigc/video-generation/video-synthesis":
		status := "PENDING"
		if task.Status == model.TaskStatusFailure {
			status = "FAILED"
		}
		c.JSON(http.StatusOK, gin.H{"request_id": gjson.GetBytes(task.Data, "request_id").Str, "output": gin.H{"task_id": task.TaskID, "task_status": status}})
	default:
		if c.GetString(relaycommon.MagiNativeModeKey) != "" {
			body, _ := configurable.MagiTaskResponse(task)
			c.Data(http.StatusOK, "application/json", body)
			return
		}
		if task.Status == model.TaskStatusFailure {
			c.JSON(http.StatusOK, task.ToOpenAIVideo())
			return
		}
		video := dto.NewOpenAIVideo()
		video.ID, video.TaskID, video.Model, video.CreatedAt = task.TaskID, task.TaskID, task.Properties.OriginModelName, task.CreatedAt
		c.JSON(http.StatusOK, video)
	}
}

// respondTaskError 统一输出 Task 错误响应（含 429 限流提示改写）
func respondTaskError(c *gin.Context, taskErr *taskdto.TaskError) {
	if len(taskErr.RawBody) > 0 {
		c.Data(taskErr.StatusCode, "application/json", taskErr.RawBody)
		return
	}
	if taskErr.StatusCode == http.StatusTooManyRequests {
		if c.GetBool("task_submit_error_receipt") {
			taskErr.Message = "上游已返回任务编号，请查询该任务的进度"
		} else {
			taskErr.Message = "当前分组上游负载已饱和，请稍后再试"
		}
	}
	c.JSON(taskErr.StatusCode, taskErr)
}

func shouldRetryTaskRelay(c *gin.Context, channelId int, taskErr *taskdto.TaskError, retryTimes int, hasNextTokenGroup bool) bool {
	if c.GetBool(relay.TaskSubmitAcceptedKey) || taskErr == nil || taskErr.SkipRetry || taskErr.LocalError || taskErr.Code == "do_request_failed" || taskErr.Code == "copy_response_body_failed" {
		return false
	}
	// A submit timeout may have already created a task. Preserve origin-bound
	// continuation and never duplicate an ambiguously accepted submission.
	if taskErr.StatusCode == 408 || operation_setting.IsAlwaysSkipRetryStatusCode(taskErr.StatusCode) {
		return false
	}
	cause := taskErr.Error
	if cause == nil {
		cause = errors.New(taskErr.Message)
	}
	err := types.NewOpenAIError(cause, types.ErrorCodeBadResponseStatusCode, taskErr.StatusCode)
	return shouldRetryWithTokenGroupPlan(c, err, retryTimes, hasNextTokenGroup)
}

func selectedChannelAllowsRetry(c *gin.Context) bool {
	if c == nil {
		return true
	}
	value, exists := common.GetContextKey(c, constant.ContextKeyChannelRetryEnabled)
	if !exists {
		return true
	}
	enabled, ok := value.(bool)
	if !ok {
		return true
	}
	return enabled
}
