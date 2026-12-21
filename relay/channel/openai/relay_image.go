package openai

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// OpenaiImageHandler handles non-streaming OpenAI image responses
// (generations/edits), returning the parsed usage for billing.
func OpenaiImageHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	responseBody, err := common.ReadImageResponse(resp)
	if errors.Is(err, common.ErrImageResponseTooLarge) {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
	}
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	usage, apiErr := OpenaiImageResponseUsage(info, responseBody, resp.StatusCode)
	if apiErr != nil {
		return nil, apiErr
	}
	service.WriteImageResponse(c, resp, responseBody)
	return usage, nil
}

// OpenaiImageResponseUsage validates image/task JSON and updates the final image
// count and usage. Task completion must replace submission usage before billing.
func OpenaiImageResponseUsage(info *relaycommon.RelayInfo, responseBody []byte, statusCode int) (*dto.Usage, *types.NewAPIError) {
	var usageResp dto.SimpleResponse
	err := common.Unmarshal(responseBody, &usageResp)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	if apiErr := openaiImageResponseError(&usageResp, statusCode); apiErr != nil {
		return nil, apiErr
	}

	imageCount := relaycommon.ImageResponseCount(responseBody)
	taskID := gjson.GetBytes(responseBody, "id")
	if imageCount == 0 && (taskID.Type != gjson.String || strings.TrimSpace(taskID.String()) == "") {
		return nil, imageStreamError(fmt.Errorf("image response contains no completed images"))
	}
	info.UpdateImageCount(imageCount)

	if err := relaycommon.NormalizeImageUsage(&usageResp.Usage, responseBody); err != nil {
		return nil, imageStreamError(err)
	}
	applyImageUsagePostProcessing(info, &usageResp.Usage, responseBody)
	return &usageResp.Usage, nil
}

func applyImageUsagePostProcessing(info *relaycommon.RelayInfo, usage *dto.Usage, body []byte) {
	// Provider cache hints are a fallback. Respect a reported zero and the
	// normalized input count even when the hint is outside the usage object.
	if usage.PromptTokens <= 0 || usage.PromptTokensDetails.CachedTokens > 0 {
		return
	}
	applyUsagePostProcessing(info, usage, body)
	if usage.PromptTokensDetails.CachedTokens == 0 {
		return
	}
	report := gjson.GetBytes(body, "usage")
	if report.Get("input_tokens_details.cached_tokens").Type == gjson.Number ||
		report.Get("prompt_tokens_details.cached_tokens").Type == gjson.Number {
		usage.PromptTokensDetails.CachedTokens = 0
		return
	}
	usage.PromptTokensDetails.CachedTokens = min(max(0, usage.PromptTokensDetails.CachedTokens), usage.PromptTokens)
	if usage.InputTokensDetails != nil {
		usage.InputTokensDetails.CachedTokens = usage.PromptTokensDetails.CachedTokens
	}
}

// openaiImageDataHasField reports whether an image data entry carries a
// non-empty string value for field.
func openaiImageDataHasField(item gjson.Result, field string) bool {
	value := item.Get(field)
	return value.Type == gjson.String && strings.TrimSpace(value.String()) != ""
}

// Match the non-streaming relay's Base64 aliases and first-nonempty precedence.
func openaiImageBase64(item gjson.Result) string {
	for _, field := range []string{"b64_json", "base64", "image_base64", "imageBase64"} {
		value := item.Get(field)
		if value.Type == gjson.String {
			if encoded := strings.TrimSpace(value.String()); encoded != "" {
				return encoded
			}
		}
	}
	return ""
}

// ImageUsageJSON projects an adapter's normalized counts onto the Images
// wire format while preserving provider-specific fields in the original report.
func ImageUsageJSON(usage *dto.Usage, raw json.RawMessage) ([]byte, error) {
	input, output := usage.PromptTokens, usage.CompletionTokens
	if input == 0 {
		input = usage.InputTokens
	}
	if output == 0 {
		output = usage.OutputTokens
	}
	total := usage.TotalTokens
	if total == 0 {
		total = input + output
	}
	inDetails, outDetails := usage.PromptTokensDetails, usage.CompletionTokenDetails
	if inDetails == (dto.InputTokenDetails{}) && usage.InputTokensDetails != nil {
		inDetails = *usage.InputTokensDetails
	}
	if outDetails == (dto.OutputTokenDetails{}) && usage.OutputTokensDetails != nil {
		outDetails = *usage.OutputTokensDetails
	}
	encoded, err := common.Marshal(map[string]any{
		"input_tokens": input, "output_tokens": output, "total_tokens": total,
		"input_tokens_details": inDetails, "output_tokens_details": outDetails,
	})
	if err != nil || len(raw) == 0 || string(raw) == "null" {
		return encoded, err
	}
	reported, err := relaycommon.CanonicalResponsesUsage(gjson.ParseBytes(raw))
	if err != nil {
		return nil, err
	}
	return relaycommon.MergeUsageDetails(json.RawMessage(reported.Raw), encoded)
}

// OpenaiImageStreamHandler follows the upstream new-api image stream handler
// (4013729f6a2a14b9b5988d3c1a529ea97d2b2d8d), retaining the local safeguard
// against charging failed streams that never produced a completed image.
func OpenaiImageStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	return handleOpenaiImageStream(c, info, resp, false)
}

// BufferImageStream handles an upstream that returned SSE for a JSON request.
func BufferImageStream(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	return handleOpenaiImageStream(c, info, resp, true)
}

func handleOpenaiImageStream(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response, buffered bool) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, imageStreamError(fmt.Errorf("invalid image response"))
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return OpenaiImageHandler(c, info, resp)
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		info.IsStream = true
		return openaiImageJSONAsStreamHandler(c, info, resp)
	}

	info.IsStream = !buffered
	var reports responsesUsageSnapshot
	var completedImages int64
	var completed []json.RawMessage
	var failedCompletion json.RawMessage
	var conversionFailures int64
	var apiErr *types.NewAPIError
	errorForwarded, writeFailed := false, false

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		raw := common.StringToByteSlice(data)
		var chunk struct {
			Type    string    `json:"type"`
			Usage   dto.Usage `json:"usage"`
			Error   any       `json:"error"`
			Message string    `json:"message"`
			Code    any       `json:"code"`
		}
		if err := common.Unmarshal(raw, &chunk); err != nil {
			apiErr = imageStreamError(fmt.Errorf("invalid image stream event: %w", err))
			sr.Stop(apiErr)
			return
		}
		if strings.ContainsAny(chunk.Type, "\r\n") {
			apiErr = imageStreamError(fmt.Errorf("image stream event has an invalid type"))
			sr.Stop(apiErr)
			return
		}
		upstreamError := imageStreamUpstreamError(chunk.Error)
		eventType := strings.ToLower(strings.TrimSpace(chunk.Type))
		isError := upstreamError != nil || eventType == "error" || eventType == "upstream_error" || strings.HasSuffix(eventType, ".failed")
		if isError {
			if upstreamError == nil {
				upstreamError = &types.OpenAIError{Type: "upstream_error", Message: chunk.Message, Code: chunk.Code}
			}
			if upstreamError.Message == "" {
				upstreamError.Message = "image generation failed"
			}
			apiErr = types.WithOpenAIError(*upstreamError, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			if buffered {
				sr.Stop(apiErr)
				return
			}
			sr.Error(apiErr)
		}

		usageData := raw
		if conversionFailures == 0 && !isError && (eventType == "image_generation.completed" || eventType == "image_edit.completed") {
			image := gjson.ParseBytes(raw)
			if !openaiImageDataHasField(image, "url") && openaiImageBase64(image) == "" {
				if buffered {
					return
				}
				apiErr = imageStreamError(fmt.Errorf("image stream completed without an image"))
				sr.Stop(apiErr)
				return
			}
			normalizeContext := c.Copy()
			normalizeContext.Request = c.Request.Clone(sr.Context())
			normalized, err := normalizeOpenaiStreamImage(normalizeContext, info, raw)
			if err != nil {
				// A final usage frame may follow a completed image even if
				// storing it locally failed. Never forward the unconverted data.
				apiErr = imageStreamError(fmt.Errorf("normalize completed image: %w", err))
				if info.TieredBillingSnapshot != nil {
					failedCompletion = raw
				}
				conversionFailures++
				sr.StopReading(apiErr)
			} else if len(normalized) == 0 {
				return
			} else {
				raw = normalized
				completedImages++
				if buffered || info.TieredBillingSnapshot != nil {
					completed = append(completed, raw)
				}
			}
		}
		// A usage-only frame can precede the first result. Keep the snapshot
		// pending until an image completes, without counting preview usage.
		if report := gjson.GetBytes(usageData, "usage"); report.IsObject() && !isError && !strings.Contains(eventType, "partial") {
			if err := reports.observeUsage(report, &chunk.Usage); err != nil {
				apiErr = imageStreamError(err)
				sr.Stop(apiErr)
				return
			}
		}
		if buffered || conversionFailures > 0 {
			return
		}
		if err := writeOpenaiImageStreamChunk(c, raw); err != nil {
			writeFailed = true
			sr.Stop(err)
		} else if isError {
			errorForwarded = true
		}
	}, helper.StreamScannerOptions{BufferResponse: buffered, DrainBufferedOnCancel: buffered})

	if completedImages == 0 && apiErr == nil {
		apiErr = imageStreamError(fmt.Errorf("image stream ended before a completed image: %s", info.StreamStatus.Summary()))
	}
	if apiErr == nil {
		switch info.StreamStatus.EndReason {
		case relaycommon.StreamEndReasonScannerErr, relaycommon.StreamEndReasonTimeout, relaycommon.StreamEndReasonPanic:
			apiErr = imageStreamError(fmt.Errorf("image stream interrupted: %s", info.StreamStatus.Summary()))
		}
	}
	if !buffered && apiErr != nil && !errorForwarded && !writeFailed && c.Request.Context().Err() == nil {
		body, err := common.Marshal(map[string]any{"type": "error", "error": apiErr.ToOpenAIError()})
		if err == nil {
			_ = writeOpenaiImageStreamChunk(c, body)
		}
	}
	if completedImages == 0 && conversionFailures == 0 {
		// Preview/error/usage-only chunks are not a successful image result.
		return nil, apiErr
	}

	usage, usageBody, err := reports.imageUsage()
	if err != nil {
		return nil, imageStreamError(err)
	}
	applyImageUsagePostProcessing(info, usage, usageBody)
	if conversionFailures > 0 && (dto.HasOpenAIUsageTokens(usage) || errors.Is(apiErr, relaycommon.ErrImageStorage)) {
		completedImages += conversionFailures
		// Preserve pricing metadata such as size even when the image could
		// not be delivered. Only the successful events reach the client.
		if failedCompletion != nil {
			billingBody, err := completedImageJSON(append(completed, failedCompletion), usageBody)
			if err != nil {
				return usage, imageStreamError(err)
			}
			info.SetImageBillingResponse(billingBody)
		}
		if completedImages == conversionFailures {
			info.UpdateImageCount(completedImages)
			if failedCompletion == nil {
				info.SetImageBillingResponse(usageBody)
			}
			return usage, apiErr
		}
	}
	if completedImages == 0 {
		return nil, apiErr
	}
	if buffered {
		body, err := completedImageJSON(completed, usageBody)
		if err != nil {
			return nil, imageStreamError(err)
		}
		info.UpdateImageCount(completedImages)
		info.ImageResponseNormalized = true
		resp.Header.Set("Content-Type", "application/json")
		service.WriteImageResponse(c, resp, body)
		return usage, nil
	}
	// A failed client write may race with the scanner reaching EOF/[DONE].
	// Reserve the requested quantity only for client interruptions. Upstream
	// failures and timeouts must settle only the images actually completed.
	clientInterrupted := writeFailed || c.Request.Context().Err() != nil ||
		info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone ||
		info.StreamStatus.EndReason == relaycommon.StreamEndReasonPingFail
	info.ConfirmImageCount(c, completedImages, clientInterrupted)
	if len(completed) > 0 && failedCompletion == nil {
		// Expose data[] just like a non-streaming image response, and retain
		// the final completion's top-level metadata for native SSE pricing.
		var payload map[string]json.RawMessage
		_ = common.Unmarshal(completed[len(completed)-1], &payload)
		payload["data"], _ = common.Marshal(completed)
		payload["usage"], _ = common.Marshal(usage)
		body, _ := common.Marshal(payload)
		info.SetImageBillingResponse(body)
	}
	if info.StreamStatus.EndReason == relaycommon.StreamEndReasonDone && !writeFailed && c.Request.Context().Err() == nil {
		_ = writeOpenaiImageStreamDone(c)
	}
	return usage, nil
}

// Write back inferred counters before the buffered response is read by a
// split request or async worker. Omitted details and provider extensions survive.
func (s *responsesUsageSnapshot) imageUsage() (*dto.Usage, []byte, error) {
	if s.reported == nil {
		return &dto.Usage{}, nil, nil
	}
	var fields map[string]json.RawMessage
	if err := common.Unmarshal(s.rawUsage, &fields); err != nil {
		return nil, nil, err
	}
	for key, count := range map[string]*int{
		"input_tokens": s.counts.prompt, "output_tokens": s.counts.completion, "total_tokens": s.counts.total,
	} {
		if count == nil {
			delete(fields, key)
			continue
		}
		fields[key], _ = common.Marshal(*count)
	}
	body, err := common.Marshal(map[string]any{"usage": fields})
	if err != nil {
		return nil, nil, err
	}
	return s.reported, body, relaycommon.NormalizeImageUsage(s.reported, body)
}

// Restore the Images response shape without exposing event or task IDs.
// Retain the original usage fields so absent counters stay distinguishable from zero.
func completedImageJSON(events []json.RawMessage, lastUsageData []byte) ([]byte, error) {
	images := make([]map[string]json.RawMessage, 0, len(events))
	body := make(map[string]any)
	for _, event := range events {
		var item map[string]json.RawMessage
		if err := common.Unmarshal(event, &item); err != nil {
			return nil, err
		}
		if created := item["created_at"]; len(created) > 0 {
			body["created"] = created
		}
		for _, field := range []string{"size", "quality", "output_format", "background", "model"} {
			if value, ok := item[field]; ok {
				body[field] = value
			}
		}
		for _, field := range []string{"id", "type", "created_at", "usage", "sequence_number"} {
			delete(item, field)
		}
		images = append(images, item)
	}
	if body["created"] == nil {
		body["created"] = time.Now().Unix()
	}
	body["data"] = images
	if usage := gjson.GetBytes(lastUsageData, "usage"); usage.IsObject() {
		body["usage"] = json.RawMessage(usage.Raw)
	}
	return common.Marshal(body)
}

// writeOpenaiImageStreamChunk rebuilds the SSE frame for an image stream chunk:
// it emits an "event:" line derived from the JSON "type" field (when present)
// followed by the verbatim "data:" payload, mirroring helper.ResponseChunkData.
func writeOpenaiImageStreamChunk(c *gin.Context, data []byte) error {
	var payload struct {
		Type string `json:"type"`
	}
	_ = common.Unmarshal(data, &payload)
	if eventName := strings.TrimSpace(payload.Type); eventName != "" {
		return helper.ResponseChunkData(c, dto.ResponsesStreamResponse{Type: eventName}, string(data))
	}
	return helper.StringData(c, string(data))
}

func imageStreamError(err error) *types.NewAPIError {
	if errors.Is(err, relaycommon.ErrImageStorage) {
		return types.NewErrorWithStatusCode(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
	}
	return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
}

func imageStreamUpstreamError(value any) *types.OpenAIError {
	switch value := value.(type) {
	case string:
		if strings.TrimSpace(value) == "" {
			return nil
		}
	case bool:
		if !value {
			return nil
		}
	case map[string]any:
		if len(value) == 0 {
			return nil
		}
	}
	return dto.GetOpenAIError(value)
}

// Some providers report errors with HTTP 200 or omit the error type.
// Empty error placeholders must not invalidate otherwise successful images.
func openaiImageResponseError(response *dto.SimpleResponse, status int) *types.NewAPIError {
	if upstreamError := imageStreamUpstreamError(response.Error); upstreamError != nil {
		if status >= http.StatusOK && status < http.StatusMultipleChoices {
			status = http.StatusBadGateway
		}
		return types.WithOpenAIError(*upstreamError, status, types.ErrOptionWithSkipRetry())
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return types.NewOpenAIError(fmt.Errorf("image upstream returned HTTP %d", status), types.ErrorCodeBadResponse, status)
	}
	return nil
}

func openaiImageJSONAsStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	responseBody, err := common.ReadImageResponse(resp)
	if errors.Is(err, common.ErrImageResponseTooLarge) {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
	}
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	// Only decode usage/error. Do not Unmarshal data[] into dto.ImageResponse —
	// b64_json values are large and would be copied into Go strings then
	// re-marshaled for each SSE event.
	var usageResp dto.SimpleResponse
	if err := common.Unmarshal(responseBody, &usageResp); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if apiErr := openaiImageResponseError(&usageResp, resp.StatusCode); apiErr != nil {
		return nil, apiErr
	}
	imageCount := relaycommon.ImageResponseCount(responseBody)
	if imageCount == 0 && !info.IsAsyncImageRequest && info.ImageTaskWaiter != nil {
		// A successful submission can contain a task ID instead of images.
		// Resolve it before emitting SSE so polling errors remain refundable.
		resolved, apiErr := info.ImageTaskWaiter(c, info, responseBody)
		if apiErr != nil {
			return nil, apiErr
		}
		if len(resolved) > 0 {
			responseBody = resolved
			usageResp = dto.SimpleResponse{}
			if err := common.Unmarshal(responseBody, &usageResp); err != nil {
				return nil, imageStreamError(err)
			}
			if apiErr := openaiImageResponseError(&usageResp, http.StatusOK); apiErr != nil {
				return nil, apiErr
			}
			imageCount = relaycommon.ImageResponseCount(responseBody)
		}
	}
	if imageCount == 0 {
		return nil, imageStreamError(fmt.Errorf("image response contains no completed images"))
	}
	if err := relaycommon.NormalizeImageUsage(&usageResp.Usage, responseBody); err != nil {
		return nil, imageStreamError(err)
	}
	applyImageUsagePostProcessing(info, &usageResp.Usage, responseBody)
	responseBody, err = relaycommon.CorrectImageUsageDetails(responseBody, &usageResp.Usage)
	if err != nil {
		return nil, imageStreamError(err)
	}
	// Finish format/storage conversion before writing any events. A storage
	// failure must not leave the client with a partly emitted JSON fallback.
	var images [][]byte
	var confirmed []json.RawMessage
	var conversionErr error
	data := gjson.GetBytes(responseBody, "data")
	items := data.Array()
	for _, item := range items {
		if !openaiImageDataHasField(item, "url") && openaiImageBase64(item) == "" {
			continue
		}
		raw := responseBody[item.Index : item.Index+len(item.Raw)]
		normalized, err := normalizeOpenaiStreamImage(c, info, raw)
		if err != nil {
			// Keep the original metadata for delivery errors, but never
			// count entries the normalizer rejected as invalid images.
			if conversionErr == nil || errors.Is(err, relaycommon.ErrImageStorage) {
				conversionErr = err
			}
		} else if len(normalized) == 0 {
			continue
		} else {
			images = append(images, normalized)
		}
		confirmed = append(confirmed, raw)
	}
	imageCount = int64(len(confirmed))
	if imageCount == 0 {
		return nil, imageStreamError(fmt.Errorf("image response contains no completed images"))
	}
	if len(confirmed) != len(items) || !data.IsArray() {
		responseBody, err = sjson.SetBytes(responseBody, "data", confirmed)
		if err != nil {
			return nil, imageStreamError(err)
		}
	}
	info.ConfirmImageCount(c, imageCount, false)
	info.SetImageBillingResponse(responseBody)
	if conversionErr != nil {
		return &usageResp.Usage, imageStreamError(fmt.Errorf("normalize completed image: %w", conversionErr))
	}
	if info.StreamStatus == nil {
		info.StreamStatus = relaycommon.NewStreamStatus()
	}
	eventType := "image_generation.completed"
	if info.RelayMode == relayconstant.RelayModeImagesEdits {
		eventType = "image_edit.completed"
	}

	helper.SetEventStreamHeaders(c)
	c.Status(http.StatusOK)

	created := gjson.GetBytes(responseBody, "created").Int()
	if created == 0 {
		created = time.Now().Unix()
	}
	if info != nil {
		info.SetFirstResponseTime()
	}

	validUsage := service.ValidUsage(&usageResp.Usage)
	var usageJSON []byte
	if validUsage {
		usageJSON, err = common.Marshal(usageResp.Usage)
		if err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
	}

	response := gjson.ParseBytes(responseBody)
	for _, imageBody := range images {
		image := gjson.ParseBytes(imageBody)
		payload, err := common.Marshal(struct {
			Type string `json:"type"`
		}{Type: eventType})
		if err != nil {
			return nil, imageStreamError(err)
		}
		payload, err = sjson.SetBytes(payload, "created_at", created)
		if err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		if validUsage {
			payload, err = sjson.SetRawBytes(payload, "usage", usageJSON)
			if err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
		}
		// b64_json goes last: every sjson.Set* reallocates the whole payload,
		// so inserting the large blob after all small fields avoids re-copying
		// multi-MB buffers.
		for _, field := range []string{"url", "revised_prompt", "size", "quality", "output_format", "background", "b64_json"} {
			value := image.Get(field)
			valueBody := imageBody
			switch field {
			case "size", "quality", "output_format", "background":
				// OpenAI puts shared image metadata at the response root.
				// Preserve per-image values when an upstream supplies them.
				if value.Type != gjson.String || strings.TrimSpace(value.String()) == "" {
					value = response.Get(field)
					valueBody = responseBody
				}
			}
			if value.Type != gjson.String || value.Raw == `""` {
				continue
			}
			raw := []byte(value.Raw)
			if value.Index > 0 {
				raw = valueBody[value.Index : value.Index+len(value.Raw)]
			}
			payload, err = sjson.SetRawBytes(payload, field, raw)
			if err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
		}
		if writeErr := helper.ResponseChunkData(c, dto.ResponsesStreamResponse{Type: eventType}, string(payload)); writeErr != nil {
			info.ConfirmImageCount(c, imageCount, true)
			if info != nil && info.StreamStatus != nil {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, writeErr)
			}
			return &usageResp.Usage, nil
		}
		info.ReceivedResponseCount++
	}
	if err := writeOpenaiImageStreamDone(c); err != nil {
		info.ConfirmImageCount(c, imageCount, true)
		if info != nil && info.StreamStatus != nil {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
		}
		return &usageResp.Usage, nil
	}
	if info != nil {
		if info.StreamStatus == nil {
			info.StreamStatus = relaycommon.NewStreamStatus()
		}
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
	}
	info.ConfirmImageCount(c, imageCount, false)
	return &usageResp.Usage, nil
}

// normalizeOpenaiStreamImage preserves event metadata and applies the same
// completed-image policy as the non-streaming relay. Previews bypass it.
func normalizeOpenaiStreamImage(c *gin.Context, info *relaycommon.RelayInfo, raw []byte) ([]byte, error) {
	image := gjson.ParseBytes(raw)
	original := dto.ImageData{Url: image.Get("url").String(), B64Json: image.Get("b64_json").String()}
	normalized := dto.ImageData{Url: original.Url, B64Json: openaiImageBase64(image)}
	var err error
	if info.ImageDataNormalizer != nil {
		normalized, err = info.ImageDataNormalizer(c, info, normalized)
		if err != nil {
			return nil, err
		}
		if normalized.Url == "" && normalized.B64Json == "" {
			return nil, nil
		}
	}
	// Remove alias payloads before adding canonical fields, so URL responses
	// cannot leak Base64 and large images are not duplicated in the event.
	for _, field := range []string{"base64", "image_base64", "imageBase64"} {
		if image.Get(field).Exists() {
			raw, err = sjson.DeleteBytes(raw, field)
			if err != nil {
				return nil, err
			}
		}
	}
	for _, field := range []struct{ name, before, after string }{
		{"url", original.Url, normalized.Url},
		{"b64_json", original.B64Json, normalized.B64Json},
	} {
		if field.before != field.after {
			raw, err = sjson.SetBytes(raw, field.name, field.after)
			if err != nil {
				return nil, err
			}
		}
	}
	return raw, nil
}

func writeOpenaiImageStreamDone(c *gin.Context) error {
	return helper.StringData(c, "[DONE]")
}
