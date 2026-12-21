package relay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const maxSplitImageN = 10

type splitImageAttemptResult struct {
	count   int
	capture *imageResponseCapture
	payload map[string]any
	data    []any
	usage   *dto.Usage
	apiErr  *types.NewAPIError
}

func shouldSplitImageNAfterError(c *gin.Context, relayMode int, info *relaycommon.RelayInfo, request *dto.ImageRequest, apiErr *types.NewAPIError) bool {
	if relayMode != relayconstant.RelayModeImagesGenerations || info == nil || request == nil || request.N == nil || apiErr == nil {
		return false
	}
	if info.IsStream || (info.IsAsyncImageRequest && !isLocalImageAsyncWorker(c)) || *request.N < 2 || *request.N > maxSplitImageN || apiErr.StatusCode != http.StatusBadRequest {
		return false
	}
	if info.SyncImageCancellation(c) != nil {
		return false
	}

	upstreamErr := apiErr.ToOpenAIError()
	if strings.EqualFold(strings.TrimSpace(upstreamErr.Param), "n") {
		return true
	}
	if !strings.EqualFold(strings.TrimSpace(upstreamErr.Type), "invalid_value") {
		return false
	}
	message := strings.ToLower(strings.TrimSpace(upstreamErr.Message))
	return strings.Contains(message, "请求参数无法处理") ||
		strings.Contains(message, "number of images") ||
		strings.Contains(message, "image count") ||
		strings.Contains(message, "parameter n") ||
		strings.Contains(message, "n must be")
}

func submitSplitImageRequests(
	c *gin.Context,
	info *relaycommon.RelayInfo,
	request *dto.ImageRequest,
	writer gin.ResponseWriter,
	statusCodeMapping string,
) (*imageResponseCapture, *dto.Usage, *types.NewAPIError) {
	if request == nil || request.N == nil || *request.N < 2 || *request.N > maxSplitImageN {
		return nil, nil, types.NewErrorWithStatusCode(
			fmt.Errorf("image split count must be between 2 and %d", maxSplitImageN),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	requestedCount := int(*request.N)
	combined := make(map[string]any)
	combinedData := make([]any, 0, requestedCount)
	var pricingData []any
	billable := 0
	combinedUsageJSON := make(map[string]any)
	var combinedCapture *imageResponseCapture
	var lastError *types.NewAPIError
	var deliveryError *types.NewAPIError

	results := make([]splitImageAttemptResult, requestedCount)
	var waitGroup sync.WaitGroup
	waitGroup.Add(requestedCount)
	// Each attempt owns its context, relay state, adaptor, and capture; indexed results preserve request order.
	for index := 0; index < requestedCount; index++ {
		go func(index int) {
			defer waitGroup.Done()
			defer func() {
				// A worker panic cannot be recovered by the HTTP middleware.
				if cause := recover(); cause != nil {
					results[index] = splitImageAttemptResult{apiErr: newImageSubmitUncertainError(
						fmt.Errorf("image split worker panicked (%T)", cause), types.ErrorCodeBadResponse, http.StatusBadGateway)}
				}
			}()
			results[index] = submitSingleSplitImageRequest(c, info, request, writer, statusCodeMapping)
		}(index)
	}
	waitGroup.Wait()

	for index, result := range results {
		if result.apiErr != nil {
			lastError = result.apiErr
			logSplitImageFailure(c, index, requestedCount, lastError)
			if result.usage == nil {
				continue
			}
			deliveryError = result.apiErr
		}
		if combinedCapture == nil && result.capture != nil {
			combinedCapture = newImageResponseCapture(writer)
			for key, values := range result.capture.Header() {
				combinedCapture.Header()[key] = append([]string(nil), values...)
			}
			for key, value := range result.payload {
				if key != "data" && key != "usage" {
					combined[key] = value
				}
			}
		}
		combinedData = append(combinedData, result.data...)
		if info.TieredBillingSnapshot != nil {
			pricingData = append(pricingData, imageResponseItems(result.payload["data"])...)
		}
		billable += result.count
		if result.usage.UsageSource == "estimated" {
			common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		}
		if rawUsage, ok := result.payload["usage"].(map[string]any); ok {
			mergeNumericJSONMap(combinedUsageJSON, rawUsage)
		}
	}
	if billable == 0 && deliveryError == nil {
		if lastError == nil {
			lastError = newImageSubmitUncertainError(fmt.Errorf("all split image submissions failed"), types.ErrorCodeBadResponse, http.StatusBadGateway)
		}
		return nil, nil, lastError
	}

	combined["data"] = combinedData
	if len(combinedUsageJSON) > 0 {
		combined["usage"] = combinedUsageJSON
	}
	body, err := common.Marshal(combined)
	if err != nil {
		return nil, nil, newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if deliveryError != nil && len(pricingData) > 0 {
		pricingBody, err := sjson.SetBytes(body, "data", pricingData)
		if err != nil {
			return nil, nil, newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		info.SetImageBillingResponse(pricingBody)
	}
	// A fully failed delivery has no public data[] to validate. Keep its
	// confirmed quantity and merged usage on the failure path.
	if combinedCapture == nil {
		var report dto.SimpleResponse
		if err := common.Unmarshal(body, &report); err != nil {
			return nil, nil, newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		if err := relaycommon.NormalizeImageUsage(&report.Usage, body); err != nil {
			return nil, nil, newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		if billable == 0 {
			info.BillingImageCount = common.GetPointer(0)
		} else {
			applySplitImageSuccessCount(info, request, billable)
		}
		attachImageBillingResponseBody(info, body)
		return nil, &report.Usage, deliveryError
	}
	// Settle from the same aggregate that local async workers will read.
	totalUsage, apiErr := openai.OpenaiImageResponseUsage(info, body, http.StatusOK)
	if apiErr != nil {
		return nil, nil, markImageSubmitUncertainError(apiErr)
	}
	applySplitImageSuccessCount(info, request, billable)
	combinedCapture.ReplaceBody(http.StatusOK, body)
	logger.LogInfo(c, fmt.Sprintf("assembled %d billable images from %d single-image submissions", billable, requestedCount))
	return combinedCapture, totalUsage, nil
}

func submitSingleSplitImageRequest(
	c *gin.Context,
	info *relaycommon.RelayInfo,
	request *dto.ImageRequest,
	writer gin.ResponseWriter,
	statusCodeMapping string,
) splitImageAttemptResult {
	attemptContext := cloneSplitImageContext(c)
	attemptInfo := cloneSplitImageRelayInfo(info)
	attemptRequest, err := common.DeepCopy(request)
	if err != nil {
		return splitImageAttemptResult{apiErr: types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())}
	}
	attemptRequest.N = common.GetPointer(uint(1))
	attemptInfo.Request = attemptRequest

	attemptAdaptor := GetAdaptor(attemptInfo.ApiType)
	if attemptAdaptor == nil {
		return splitImageAttemptResult{apiErr: types.NewError(fmt.Errorf("invalid api type: %d", attemptInfo.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())}
	}
	attemptAdaptor.Init(attemptInfo)

	requestBody, closer, apiErr := buildSplitImageRequestBody(attemptContext, attemptInfo, attemptAdaptor, attemptRequest)
	if apiErr != nil {
		return splitImageAttemptResult{apiErr: apiErr}
	}
	if closer != nil {
		defer closer.Close()
	}
	if canceled := attemptInfo.SyncImageCancellation(attemptContext); canceled != nil {
		return splitImageAttemptResult{apiErr: canceled}
	}
	respValue, err := attemptAdaptor.DoRequest(attemptContext, attemptInfo, requestBody)
	if err != nil {
		return splitImageAttemptResult{apiErr: newImageSubmitUncertainError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)}
	}
	resp, ok := respValue.(*http.Response)
	if !ok || resp == nil || resp.Body == nil {
		return splitImageAttemptResult{apiErr: newImageSubmitUncertainError(fmt.Errorf("image split response is missing"), types.ErrorCodeBadResponse, http.StatusBadGateway)}
	}
	if err := common.LimitImageResponse(resp); err != nil {
		return splitImageAttemptResult{apiErr: newImageSubmitUncertainError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusBadGateway)}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusCreated && attemptInfo.ApiType == constant.APITypeReplicate {
		resp.StatusCode = http.StatusOK
	}
	if resp.StatusCode != http.StatusOK {
		apiErr = service.RelayErrorHandler(attemptContext.Request.Context(), resp, false)
		service.ResetStatusCode(apiErr, statusCodeMapping)
		return splitImageAttemptResult{apiErr: apiErr}
	}
	capture := newImageResponseCapture(writer)
	attemptContext.Writer = capture
	usageValue, responseErr := handleImageResponse(attemptContext, resp, attemptInfo, attemptAdaptor)
	usage, ok := usageValue.(*dto.Usage)
	if responseErr != nil {
		service.ResetStatusCode(responseErr, statusCodeMapping)
		return failedSplitImage(attemptInfo, usage, markImageSubmitUncertainError(responseErr))
	}
	if !ok || usage == nil {
		return splitImageAttemptResult{apiErr: newImageSubmitUncertainError(fmt.Errorf("invalid image split usage type: %T", usageValue), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)}
	}
	if capture.HasBody() {
		syncBody, syncErr := waitImageAsyncSubmitResponse(attemptContext, attemptInfo, capture.BodyBytes())
		if syncErr != nil {
			return splitImageAttemptResult{apiErr: syncErr}
		}
		if len(syncBody) > 0 {
			usage, responseErr = openai.OpenaiImageResponseUsage(attemptInfo, syncBody, http.StatusOK)
			if responseErr != nil {
				return splitImageAttemptResult{apiErr: markImageSubmitUncertainError(responseErr)}
			}
			capture.ReplaceBody(http.StatusOK, syncBody)
		}
	}
	if !capture.HasBody() {
		return splitImageAttemptResult{apiErr: newImageSubmitUncertainError(fmt.Errorf("image split response body is empty"), types.ErrorCodeBadResponseBody, http.StatusBadGateway)}
	}
	if !attemptInfo.ImageResponseNormalized {
		body, changed, err := normalizeOpenAIImageResponseByFormat(attemptContext, attemptInfo, capture.BodyBytes())
		if err != nil {
			failure := newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			if errors.Is(err, errInvalidGeneratedImage) {
				return splitImageAttemptResult{apiErr: failure}
			}
			return failedSplitImage(attemptInfo, usage, failure)
		}
		if changed {
			capture.ReplaceBody(capture.Status(), body)
		}
	}

	var payload map[string]any
	if err := common.Unmarshal(capture.BodyBytes(), &payload); err != nil {
		return splitImageAttemptResult{apiErr: newImageSubmitUncertainError(fmt.Errorf("parse image split response: %w", err), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)}
	}
	// A single generated image can include multiple files (SVG and PNG preview).
	var data []any
	for _, item := range imageResponseItems(payload["data"]) {
		image, _ := item.(map[string]any)
		if stringFromImageMap(image, "url", "b64_json", "base64", "image_base64", "imageBase64") != "" {
			data = append(data, image)
		}
	}
	if len(data) == 0 {
		return splitImageAttemptResult{apiErr: newImageSubmitUncertainError(fmt.Errorf("image split response has no completed image"), types.ErrorCodeBadResponseBody, http.StatusBadGateway)}
	}
	// Keep every result. A provider can report fewer billable images than
	// files (e.g. a layered SVG with a PNG preview).
	count := len(data)
	if attemptInfo.BillingImageCount != nil {
		count = *attemptInfo.BillingImageCount
	}
	attemptInfo.UpdateImageCount(int64(count))
	// A sibling's reported usage must never suppress this call's estimate.
	ensureEstimatedImageUsageIfMissing(attemptInfo, attemptRequest, usage)
	if common.GetContextKeyBool(attemptContext, constant.ContextKeyLocalCountTokens) {
		usage.UsageSource = "estimated"
	}
	return splitImageAttemptResult{count: count, capture: capture, payload: payload, data: data, usage: usage}.withUsage()
}

func failedSplitImage(info *relaycommon.RelayInfo, usage *dto.Usage, failure *types.NewAPIError) splitImageAttemptResult {
	if !billableImageFailure(info, usage, failure) {
		return splitImageAttemptResult{apiErr: failure}
	}
	if usage == nil {
		usage = &dto.Usage{}
	}
	if !info.PriceData.UsePrice {
		relaycommon.EstimateUnclassifiedUsage(usage)
	}
	payload := make(map[string]any)
	if info.TieredBillingSnapshot != nil && info.BillingRequestInput != nil {
		if raw := gjson.GetBytes(info.BillingRequestInput.ResponseBody, "data"); raw.Exists() {
			payload["data"] = raw.Value()
		}
	}
	count := 1
	if info.BillingImageCount != nil {
		count = *info.BillingImageCount
	}
	return splitImageAttemptResult{count: count, payload: payload, usage: usage, apiErr: failure}.withUsage()
}

func (result splitImageAttemptResult) withUsage() splitImageAttemptResult {
	if imageUsageHasAnyTokens(result.usage) {
		var raw json.RawMessage
		if result.capture != nil {
			raw = json.RawMessage(gjson.GetBytes(result.capture.BodyBytes(), "usage").Raw)
		}
		encoded, err := openai.ImageUsageJSON(result.usage, raw)
		if err != nil {
			return splitImageAttemptResult{apiErr: newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)}
		}
		var normalized map[string]any
		if err := common.Unmarshal(encoded, &normalized); err != nil {
			return splitImageAttemptResult{apiErr: newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)}
		}
		result.payload["usage"] = normalized
	}
	if result.capture != nil {
		// The decoded data and header are sufficient for aggregation.
		result.capture.body = bytes.Buffer{}
	}
	return result
}

func cloneSplitImageContext(c *gin.Context) *gin.Context {
	cloned := c.Copy()
	if c.Request != nil {
		cloned.Request = c.Request.Clone(c.Request.Context())
	}
	return cloned
}

func cloneSplitImageRelayInfo(info *relaycommon.RelayInfo) *relaycommon.RelayInfo {
	cloned := *info
	cloned.IsStream = false
	cloned.StreamStatus = nil
	cloned.IsAsyncImageRequest = false
	cloned.BillingImageCount = nil
	cloned.OutboundImageCount = nil
	cloned.UpstreamRequestBodySize = 0
	cloned.PriceData.OtherRatios = cloneFloatRatios(info.PriceData.OtherRatios)
	cloned.RequestHeaders = cloneStringMap(info.RequestHeaders)
	cloned.RuntimeHeadersOverride = cloneAnyMap(info.RuntimeHeadersOverride)
	cloned.ParamOverrideAudit = append([]string(nil), info.ParamOverrideAudit...)
	cloned.RequestConversionChain = append([]types.RelayFormat(nil), info.RequestConversionChain...)
	cloned.BillingRequestInput = cloneImageAsyncBillingRequestInput(info.BillingRequestInput)
	if info.ChannelMeta != nil {
		channelMeta := *info.ChannelMeta
		channelMeta.ParamOverride = cloneAnyMap(info.ChannelMeta.ParamOverride)
		channelMeta.HeadersOverride = cloneAnyMap(info.ChannelMeta.HeadersOverride)
		cloned.ChannelMeta = &channelMeta
	}
	return &cloned
}

func cloneStringMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(source))
	for key, value := range source {
		cloned[key] = value
	}
	return cloned
}

func cloneAnyMap(source map[string]any) map[string]any {
	if len(source) == 0 {
		return nil
	}
	cloned := make(map[string]any, len(source))
	for key, value := range source {
		cloned[key] = value
	}
	return cloned
}

func logSplitImageFailure(c *gin.Context, index, requestedCount int, apiErr *types.NewAPIError) {
	message := "unknown error"
	if apiErr != nil {
		message = apiErr.MaskSensitiveErrorWithStatusCode()
	}
	logger.LogWarn(c, fmt.Sprintf("skipping failed split image submission %d/%d: %s", index+1, requestedCount, message))
}

func applySplitImageSuccessCount(info *relaycommon.RelayInfo, request *dto.ImageRequest, successCount int) {
	if info == nil || request == nil || successCount < 1 {
		return
	}
	request.N = common.GetPointer(uint(successCount))
	info.UpdateImageCount(int64(successCount))
	// Token-based usage is already summed per successful call; only per-call pricing needs an n multiplier.
	if !info.PriceData.UsePrice {
		delete(info.PriceData.OtherRatios, "n")
	}
	info.SetImageSettlementCount(successCount)
}

func buildSplitImageRequestBody(c *gin.Context, info *relaycommon.RelayInfo, adaptor channel.Adaptor, request *dto.ImageRequest) (io.Reader, io.Closer, *types.NewAPIError) {
	convertedRequest, err := adaptor.ConvertImageRequest(c, info, *request)
	if err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed)
	}
	if buffer, ok := convertedRequest.(*bytes.Buffer); ok {
		return buffer, nil, nil
	}

	jsonData, err := common.Marshal(convertedRequest)
	if err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	if _, ok := convertedRequest.(dto.ImageRequest); ok && len(request.Extra) > 0 {
		// Keep nested parameters exact when adding provider-specific fields.
		var payload map[string]json.RawMessage
		if err := common.Unmarshal(jsonData, &payload); err != nil {
			return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		for key, raw := range request.Extra {
			if _, exists := payload[key]; exists || len(raw) == 0 {
				continue
			}
			var value any
			if err := common.Unmarshal(raw, &value); err == nil {
				payload[key] = raw
			}
		}
		jsonData, err = common.Marshal(payload)
		if err != nil {
			return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
	}
	if len(info.ParamOverride) > 0 {
		jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
		if err != nil {
			return nil, nil, newAPIErrorFromParamOverride(err)
		}
	}
	jsonData, err = singleImageRequestBody(jsonData, info.ApiType)
	if err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	logger.LogDebug(c, "split image request body: %s", jsonData)
	body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
	if err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	info.UpstreamRequestBodySize = body.Size()
	return body, closer, nil
}

// Provider parameters and channel overrides can supersede request.N. Pin the
// actual wire count last, without re-encoding unrelated JSON numbers.
func singleImageRequestBody(body []byte, apiType int) ([]byte, error) {
	path := "n"
	switch apiType {
	case constant.APITypeAli:
		path = "parameters.n"
	case constant.APITypeGemini, constant.APITypeVertexAi:
		path = "generationConfig.candidateCount"
		if gjson.GetBytes(body, "instances").Exists() {
			path = "parameters.sampleCount"
		}
	case constant.APITypeReplicate:
		path = "input.num_outputs"
	case constant.APITypeSiliconFlow:
		path = "batch_size"
	default:
		if !gjson.GetBytes(body, path).Exists() {
			return body, nil
		}
	}
	return sjson.SetBytes(body, path, 1)
}

func cloneFloatRatios(source map[string]float64) map[string]float64 {
	if len(source) == 0 {
		return nil
	}
	cloned := make(map[string]float64, len(source))
	for key, value := range source {
		cloned[key] = value
	}
	return cloned
}

func mergeNumericJSONMap(total map[string]any, values map[string]any) {
	for key, value := range values {
		switch typed := value.(type) {
		case float64:
			if existing, ok := total[key].(float64); ok {
				total[key] = existing + typed
			} else {
				total[key] = typed
			}
		case map[string]any:
			nested, ok := total[key].(map[string]any)
			if !ok {
				nested = make(map[string]any)
				total[key] = nested
			}
			mergeNumericJSONMap(nested, typed)
		default:
			if _, exists := total[key]; !exists {
				total[key] = value
			}
		}
	}
}
