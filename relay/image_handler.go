package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/conversion"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/imageconv"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
)

func ImageHelper(c *gin.Context, info *relaycommon.RelayInfo) (newAPIError *types.NewAPIError) {
	info.InitChannelMeta(c)

	imageReq, ok := info.Request.(*dto.ImageRequest)
	if !ok || imageReq == nil {
		return types.NewErrorWithStatusCode(fmt.Errorf("invalid request type, expected dto.ImageRequest, got %T", info.Request), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	// Adapters can add per-image and feature multipliers during conversion.
	// A rejected attempt must leave the original pricing for the next channel.
	originalRatios := info.PriceData.OtherRatios
	info.PriceData.OtherRatios = info.PriceData.CloneOtherRatios()
	defer func() {
		var incurred *relaycommon.StreamUsageError
		if newAPIError != nil && !errors.As(newAPIError, &incurred) {
			info.PriceData.OtherRatios = originalRatios
		}
	}()
	info.OutboundImageCount = nil
	info.BillingImageCount = nil
	if info.BillingRequestInput != nil {
		info.BillingRequestInput.ResponseBody = nil
	}
	info.ImageResponseNormalized = false
	info.EstimatedImageInputTokens = 0
	// Response handling can change IsStream. Each channel attempt must start
	// with the original client intent, including after a JSON upstream error.
	info.IsStream = imageReq.IsStream(c.Request)
	info.TrackSyncImageClient(c)
	if canceled := info.SyncImageCancellation(c); canceled != nil {
		return canceled
	}

	release, busy := BeginImageWork(c)
	if busy != nil {
		return busy
	}
	defer release()

	request, err := common.DeepCopy(imageReq)
	if err != nil {
		return types.NewError(fmt.Errorf("failed to copy request to ImageRequest: %w", err), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	if info.IsAsyncImageRequest && !isLocalImageAsyncWorker(c) && shouldWrapLocalImageAsync(info) {
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		requestBody, err := storage.Bytes()
		if err != nil {
			return types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		_, taskBody, asyncErr := createLocalImageAsyncTask(c, info, requestBody)
		if asyncErr != nil {
			return asyncErr
		}
		c.Data(http.StatusOK, "application/json", taskBody)
		return nil
	}

	err = helper.ModelMappedHelper(c, info, request)
	if err != nil {
		return types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)
	info.ImageDataNormalizer = normalizeCompletedImageData
	info.ImageTaskWaiter = waitImageAsyncSubmitResponse
	originalRelayMode := info.RelayMode
	originalRequestURLPath := info.RequestURLPath
	originalHeaders := c.Request.Header
	// Image conversion may rebuild multipart headers and switch generations to
	// edits. Keep those changes local to this attempt: retries replay the original
	// body and must apply the next channel's conversion settings from scratch.
	c.Request.Header = originalHeaders.Clone()
	defer func() {
		c.Request.Header = originalHeaders
		info.RelayMode = originalRelayMode
		info.RequestURLPath = originalRequestURLPath
	}()

	var requestBody io.Reader

	if !shouldForceConvertImageRequest(info, imageReq) &&
		!isConvertedImageRequest(c, info) &&
		(model_setting.GetGlobalSettings().PassThroughRequestEnabled || info.ChannelSetting.PassThroughBodyEnabled) {
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		requestBody = common.NewReplayableBodyReader(storage)
		if _, ok := adaptor.(outboundImageCounter); ok {
			raw, readErr := storage.Bytes()
			if readErr != nil {
				return types.NewError(readErr, types.ErrorCodeReadRequestBodyFailed)
			}
			if apiErr := prepareOutboundImageCount(c, info, request, adaptor, raw); apiErr != nil {
				return apiErr
			}
		}
	} else {
		convertedRequest, err := adaptor.ConvertImageRequest(c, info, *request)
		if err != nil {
			return types.NewError(err, types.ErrorCodeConvertRequestFailed)
		}
		relaycommon.AppendRequestConversionFromRequest(info, convertedRequest)

		switch convertedRequest.(type) {
		case *bytes.Buffer:
			requestBody = convertedRequest.(io.Reader)
		default:
			jsonData, err := common.Marshal(convertedRequest)
			if err != nil {
				return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
			}

			// apply param override
			if len(info.ParamOverride) > 0 {
				jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
				if err != nil {
					return newAPIErrorFromParamOverride(err)
				}
			}

			if apiErr := prepareOutboundImageCount(c, info, request, adaptor, jsonData); apiErr != nil {
				return apiErr
			}
			logger.LogDebug(c, "image request body: %s", jsonData)
			body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
			if err != nil {
				return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
			}
			defer closer.Close()
			jsonData = nil
			requestBody = body
		}
	}

	statusCodeMappingStr := c.GetString("status_code_mapping")
	originalWriter := c.Writer

	if canceled := info.SyncImageCancellation(c); canceled != nil {
		return canceled
	}
	resp, err := adaptor.DoRequest(c, info, requestBody)
	if err != nil {
		return newImageSubmitUncertainError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	}
	var responseCapture *imageResponseCapture
	var usage any
	responseHandledBySplit := false
	var httpResp *http.Response
	if resp != nil {
		httpResp, ok = resp.(*http.Response)
		if !ok || httpResp == nil || httpResp.Body == nil {
			return newImageSubmitUncertainError(fmt.Errorf("invalid image response: %T", resp), types.ErrorCodeBadResponse, http.StatusBadGateway)
		}
		if err := common.LimitImageResponse(httpResp); err != nil {
			return newImageSubmitUncertainError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusBadGateway)
		}
		defer httpResp.Body.Close()
		contentType := strings.ToLower(httpResp.Header.Get("Content-Type"))
		if info.IsNonStreamingImageRequest() {
			info.IsStream = false
		} else if info.IsAsyncImageRequest {
			// Let the upstream choose between an async task, a completed JSON
			// response, and SSE, even when the client also requested streaming.
			// Task JSON must reach task registration instead of JSON-to-SSE.
			info.IsStream = strings.HasPrefix(contentType, "text/event-stream")
		} else if strings.HasPrefix(contentType, "application/json") && info.ApiType != constant.APITypeOpenAI && info.ApiType != constant.APITypeXai {
			// Some providers return JSON even when stream was requested. Select
			// capture from the actual response; OpenAI/xAI wrap JSON as SSE.
			info.IsStream = false
		} else {
			info.IsStream = info.IsStream || strings.HasPrefix(contentType, "text/event-stream")
		}
		if httpResp.StatusCode != http.StatusOK {
			if httpResp.StatusCode == http.StatusCreated && info.ApiType == constant.APITypeReplicate {
				// replicate channel returns 201 Created when using Prefer: wait, treat it as success.
				httpResp.StatusCode = http.StatusOK
			} else {
				newAPIError = service.RelayErrorHandler(c.Request.Context(), httpResp, false)
				if shouldSplitImageNAfterError(c, originalRelayMode, info, request, newAPIError) {
					if err := currentImageWork(c).TrySplit(int(*request.N) - 1); err != nil {
						return imageBusyError(err)
					}
					logger.LogInfo(c, fmt.Sprintf("image upstream rejected n=%d; retrying as concurrent single-image submissions", *request.N))
					responseCapture, usage, newAPIError = submitSplitImageRequests(c, info, request, c.Writer, statusCodeMappingStr)
					if newAPIError == nil {
						responseHandledBySplit = true
					}
				}
				if !responseHandledBySplit {
					// reset status code 重置状态码
					service.ResetStatusCode(newAPIError, statusCodeMappingStr)
					return imageResultFailure(c, info, usage, newAPIError)
				}
			}
		}
	}

	if !responseHandledBySplit {
		if !info.IsStream {
			responseCapture = newImageResponseCapture(originalWriter)
			c.Writer = responseCapture
		}

		usage, newAPIError = handleImageResponse(c, httpResp, info, adaptor)
		if responseCapture != nil {
			c.Writer = originalWriter
		}
		if newAPIError != nil {
			// reset status code 重置状态码
			service.ResetStatusCode(newAPIError, statusCodeMappingStr)
			return imageResultFailure(c, info, usage, markImageSubmitUncertainError(newAPIError))
		}
		if info.IsStream {
			return finishStreamImageBilling(c, info, request, usage)
		}
	}

	if responseCapture == nil {
		return newImageSubmitUncertainError(errors.New("image response was not captured"), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	if responseCapture.HasBody() {
		if syncBody, syncErr := waitImageAsyncSubmitResponse(c, info, responseCapture.BodyBytes()); syncErr != nil {
			return syncErr
		} else if len(syncBody) > 0 {
			usage, newAPIError = openai.OpenaiImageResponseUsage(info, syncBody, http.StatusOK)
			if newAPIError != nil {
				return markImageSubmitUncertainError(newAPIError)
			}
			responseCapture.ReplaceBody(http.StatusOK, syncBody)
		} else {
			if info.IsAsyncImageRequest && isImageAsyncSubmitBody(responseCapture.BodyBytes()) {
				body, err := imageAsyncSubmitResponseWithoutUsage(responseCapture.BodyBytes())
				if err != nil {
					return newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
				}
				responseCapture.ReplaceBody(responseCapture.Status(), body)
			}
			if !isLocalImageAsyncWorker(c) {
				if asyncErr := recordImageAsyncSubmitResponse(info, responseCapture.BodyBytes()); asyncErr != nil {
					return asyncErr
				}
			}
			if asyncErr := bindLocalImageAsyncTaskToUpstream(c, info, responseCapture.BodyBytes()); asyncErr != nil {
				return asyncErr
			}
		}
	}

	if isLocalImageAsyncWorker(c) && responseCapture.HasBody() && isImageAsyncSubmitBody(responseCapture.BodyBytes()) {
		return nil
	}
	if info.IsAsyncImageRequest && responseCapture.HasBody() && isImageAsyncSubmitBody(responseCapture.BodyBytes()) {
		if err := responseCapture.WriteCaptured(); err != nil {
			logger.LogError(c, fmt.Sprintf("image async submit response write failed: %s", err.Error()))
		}
		return nil
	}

	if !responseCapture.HasBody() {
		return newImageSubmitUncertainError(fmt.Errorf("image response body is empty"), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	// Some adapters only convert the upstream payload. Confirm their images
	// before estimating usage or falling back to the requested quantity.
	if info.IsNonStreamingImageRequest() && info.BillingImageCount == nil {
		count := relaycommon.ImageResponseCount(responseCapture.BodyBytes())
		if count == 0 {
			return newImageSubmitUncertainError(fmt.Errorf("image response contains no completed images"), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
		}
		info.UpdateImageCount(count)
	}
	if !responseHandledBySplit && !info.ImageResponseNormalized {
		body, normalized, err := normalizeOpenAIImageResponseByFormat(c, info, responseCapture.BodyBytes())
		if err != nil {
			failure := newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			if errors.Is(err, errInvalidGeneratedImage) {
				return failure
			}
			attachImageBillingResponseBody(info, responseCapture.BodyBytes())
			return imageResultFailure(c, info, usage, failure)
		}
		if normalized {
			responseCapture.ReplaceBody(responseCapture.Status(), body)
		}
	}

	usageData, ok := usage.(*dto.Usage)
	if !ok || usageData == nil {
		return newImageSubmitUncertainError(fmt.Errorf("invalid image usage: %T", usage), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	if corrected, err := relaycommon.CorrectImageUsageDetails(responseCapture.BodyBytes(), usageData); err != nil {
		return newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	} else if !bytes.Equal(corrected, responseCapture.BodyBytes()) {
		responseCapture.ReplaceBody(responseCapture.Status(), corrected)
	}
	estimatedUsage := ensureEstimatedImageUsageIfMissing(info, request, usageData)
	if estimatedUsage {
		common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
	}
	if estimatedUsage || isLocalImageAsyncWorker(c) {
		if body, injected := imageResponseBodyWithUsage(responseCapture.BodyBytes(), usageData); injected {
			responseCapture.ReplaceBody(responseCapture.Status(), body)
		}
	}

	imageN := prepareImageSettlement(info, usageData)

	quality := "standard"
	if request.Quality == "hd" {
		quality = "hd"
	}

	var logContent []string

	if len(request.Size) > 0 {
		logContent = append(logContent, fmt.Sprintf("大小 %s", request.Size))
	}
	if len(quality) > 0 {
		logContent = append(logContent, fmt.Sprintf("品质 %s", quality))
	}
	if imageN > 0 {
		logContent = append(logContent, fmt.Sprintf("生成数量 %d", imageN))
	}

	attachImageBillingResponseBody(info, responseCapture.BodyBytes())
	if !isLocalImageAsyncWorker(c) {
		service.PostTextConsumeQuota(c, info, usageData, logContent)
	}
	if relaycommon.SyncImageClientCanceled(c) {
		return nil
	}
	if wrapped, wrapErr := maybeWrapImageResponse(c, info, responseCapture.BodyBytes(), usageData); wrapErr != nil {
		return wrapErr
	} else if wrapped {
		return nil
	}
	// A local worker owns this recorder. Hand off the completed buffer instead
	// of copying it through Gin just to parse it again in the same goroutine.
	if isLocalImageAsyncWorker(c) {
		if recorder, ok := c.Get(localImageAsyncRecorderKey); ok {
			if r, ok := recorder.(*localImageAsyncResponseRecorder); ok && r.body.Len() == 0 {
				r.body = responseCapture.body
				r.code = responseCapture.Status()
				return nil
			}
		}
	}
	logImageCapturedResponse(c, responseCapture)
	if err := responseCapture.WriteCaptured(); err != nil {
		logger.LogError(c, fmt.Sprintf("image response write failed: %s", err.Error()))
	}
	return nil
}

// A validated image is sufficient for per-image pricing. A token-based
// delivery failure requires actual upstream usage, never a local estimate.
func billableImageFailure(info *relaycommon.RelayInfo, reported *dto.Usage, failure error) bool {
	if info.BillingImageCount == nil {
		return false
	}
	snap := info.TieredBillingSnapshot
	perImage := info.PriceData.UsePrice || snap != nil && !billingexpr.UsesTokenVariables(billingexpr.UsedVars(snap.ExprString))
	if *info.BillingImageCount == 0 {
		return !perImage && imageUsageHasAnyTokens(reported)
	}
	if imageUsageHasAnyTokens(reported) {
		return true
	}
	return perImage && errors.Is(failure, relaycommon.ErrImageStorage)
}

func imageResultFailure(c *gin.Context, info *relaycommon.RelayInfo, usage any, failure *types.NewAPIError) *types.NewAPIError {
	reported, _ := usage.(*dto.Usage)
	if !billableImageFailure(info, reported, failure) {
		return failure
	}
	if reported == nil {
		reported = &dto.Usage{}
	}
	if !info.PriceData.UsePrice && relaycommon.EstimateUnclassifiedUsage(reported) {
		common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
	}
	prepareImageSettlement(info, reported)
	return relaycommon.WithStreamUsage(failure, reported)
}

func handleImageResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, adaptor channel.Adaptor) (any, *types.NewAPIError) {
	if resp != nil && info.IsNonStreamingImageRequest() && strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return openai.BufferImageStream(c, info, resp)
	}
	return adaptor.DoResponse(c, resp, info)
}

// Called only after a successful image response. Some streaming adapters
// return JSON and rely on the original quantity instead of reporting a count.
func prepareImageSettlement(info *relaycommon.RelayInfo, usage *dto.Usage) int {
	count := info.RequestedImageCount()
	if info.BillingImageCount != nil {
		count = *info.BillingImageCount
	}
	if info.PriceData.UsePrice {
		if info.BillingImageCount == nil {
			if n := info.PriceData.OtherRatios["n"]; n > 0 {
				count = int(n)
			}
			info.UpdateImageCount(int64(count))
		}
	} else if !imageUsageHasAnyTokens(usage) {
		usage.TotalTokens = 1
		usage.PromptTokens = 1
	}
	if info.BillingImageCount != nil {
		// Apply the adapter's final count, including the stream cancellation policy.
		info.SetImageSettlementCount(count)
	}
	return count
}

func finishStreamImageBilling(c *gin.Context, info *relaycommon.RelayInfo, request *dto.ImageRequest, usage any) *types.NewAPIError {
	usageData, ok := usage.(*dto.Usage)
	if !ok || usageData == nil {
		return types.NewErrorWithStatusCode(fmt.Errorf("invalid image stream usage type: %T", usage), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if ensureEstimatedImageUsageIfMissing(info, request, usageData) {
		common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
	}

	prepareImageSettlement(info, usageData)

	logContent := []string{"流式输出"}
	if request.Size != "" {
		logContent = append(logContent, fmt.Sprintf("大小 %s", request.Size))
	}
	service.PostTextConsumeQuota(c, info, usageData, logContent)
	return nil
}

func imageStorageFailure(err error) error {
	common.SysError(fmt.Sprintf("failed to store generated image: %s", common.MaskSensitiveInfo(err.Error())))
	return relaycommon.ErrImageStorage
}

func normalizeCompletedImageData(c *gin.Context, info *relaycommon.RelayInfo, image dto.ImageData) (dto.ImageData, error) {
	if info.IsStream {
		// Bound download and storage even when the upstream keeps sending heartbeats.
		ctx, cancel := context.WithTimeout(c.Request.Context(), imageResultProcessingTimeout())
		defer cancel()
		c = c.Copy()
		c.Request = c.Request.Clone(ctx)
	}
	policy := buildImageResponsePolicy(c, info)
	result, err := imageTaskImageToOpenAIData(imageStorageContext(c, info), dto.ImageTaskImage{
		URL: image.Url, B64Json: image.B64Json,
	}, policy)
	if errors.Is(err, errInvalidGeneratedImage) {
		return dto.ImageData{}, nil
	}
	return result, err
}

func imageResultProcessingTimeout() time.Duration {
	const defaultSeconds = 180
	seconds := common.GetEnvOrDefault("IMAGE_RESULT_PROCESSING_TIMEOUT_SECONDS", defaultSeconds)
	if seconds <= 0 {
		seconds = defaultSeconds
	}
	return time.Duration(seconds) * time.Second
}

func attachImageBillingResponseBody(info *relaycommon.RelayInfo, body []byte) {
	// A partial delivery may have a separate, more complete pricing snapshot.
	if info.BillingRequestInput != nil && len(info.BillingRequestInput.ResponseBody) > 0 {
		return
	}
	info.SetImageBillingResponse(body)
}

func logImageCapturedResponse(c *gin.Context, responseCapture *imageResponseCapture) {
	if !common.DebugEnabled || responseCapture == nil {
		return
	}
	body := responseCapture.BodyBytes()
	preview := string(body[:min(len(body), 2048)])
	if len(body) > 2048 {
		preview += "...[TRUNCATED]"
	}
	logger.LogDebug(c, "image response captured: status=%d body_size=%d body=%s", responseCapture.Status(), len(body), common.MaskSensitiveInfo(preview))
}

func isConvertedImageRequest(c *gin.Context, info *relaycommon.RelayInfo) bool {
	if info != nil && info.ConversionID != "" {
		return true
	}
	return conversion.ActiveConversionID(c) != "" || c.GetBool("chat_image_compat")
}

func shouldForceConvertImageRequest(info *relaycommon.RelayInfo, request *dto.ImageRequest) bool {
	if info == nil || request == nil {
		return false
	}
	settings := dto.ChannelSettings{}
	if info.ChannelMeta != nil {
		settings = info.ChannelSetting
	}
	if configurableImageProfileFromSettings(settings) != nil {
		return true
	}
	if info.ChannelMeta != nil &&
		(info.ApiType == constant.APITypeGemini || info.ApiType == constant.APITypeVertexAi) &&
		(info.RelayMode == relayconstant.RelayModeImagesGenerations || info.RelayMode == relayconstant.RelayModeImagesEdits) {
		return true
	}
	tokenSettings := info.TokenImageSettings.Normalized()
	if tokenSettings.Format == dto.TokenImageFormatURL || tokenSettings.Format == dto.TokenImageFormatB64JSON {
		return true
	}
	if strings.TrimSpace(request.ResponseFormat) == "" && settings.OpenAIImageResponseFormatOverride() != "" {
		return true
	}
	// Volcengine's Seedream API expects a pixel size. Convert the documented
	// aspect_ratio/resolution pair before pass-through serialization.
	modelName := request.Model
	if info.ChannelMeta != nil && info.ApiType == constant.APITypeVolcEngine &&
		info.UpstreamModelName != "" {
		modelName = info.UpstreamModelName
	}
	if info.ChannelMeta != nil && info.ApiType == constant.APITypeVolcEngine &&
		strings.Contains(strings.ToLower(modelName), "seedream") &&
		strings.TrimSpace(request.Size) == "" &&
		len(request.Extra["aspect_ratio"]) > 0 {
		return true
	}
	if !imageconv.RequestHasImageInput(request) {
		return false
	}
	switch info.RelayMode {
	case relayconstant.RelayModeImagesGenerations:
		return settings.ImageGenerationWithImageToEditEnabled()
	case relayconstant.RelayModeImagesEdits:
		return settings.ImageJSONEditToMultipartEnabled()
	default:
		return false
	}
}
