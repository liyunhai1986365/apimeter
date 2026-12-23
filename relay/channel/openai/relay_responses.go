package openai

import (
	"fmt"
	"io"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

func OaiResponsesHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	// read response body
	var responsesResponse dto.OpenAIResponsesResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	outcome := responsesStreamOutcome{info: info}
	if failure := outcome.decodeBody(responseBody, &responsesResponse); failure != nil {
		data := string(responseBody)
		if rejection := jsonRejection(data); rejection != nil {
			return nil, rejection
		}
		// Native JSON only reports usage at the top level. A provider may
		// return a failed stream event in its place, without starting a stream.
		if _, nested := failureUsageReport(data); nested {
			if dto.HasOpenAIUsageTokens(responsesResponse.Usage) {
				types.ErrOptionWithSkipRetry()(failure)
			}
			return nil, failure
		}
		usage, failure := failedResponsesUsage(info, responsesResponse.Usage, failure)
		if nativeBilledFailure(info, resp, usage, types.RelayFormatOpenAIResponses) && streamEnvelopeError(data, nil) != nil {
			markBilledFailure(c)
			service.IOCopyBytesGracefully(c, resp, responseBody)
		}
		return usage, failure
	}

	// 写入新的 response body
	service.IOCopyBytesGracefully(c, resp, responseBody)

	// Count actual tool invocations from Output (not tool declarations).
	for i := range responsesResponse.Output {
		output := &responsesResponse.Output[i]
		outcome.collectItem(i, output)
		switch output.Type {
		case dto.BuildInCallWebSearchCall:
			info.CountBillableToolCall(dto.BuildInCallWebSearchCall, "")
		case dto.BuildInCallFileSearchCall:
			info.CountBillableToolCall(dto.BuildInCallFileSearchCall, "")
		case dto.BuildInCallFunctionCall:
			info.CountBillableToolCall(dto.BuildInCallFunctionCall, output.Name)
		}
	}

	imageCounter := &relaycommon.ImageGenerationCallCounter{}
	if !relaycommon.IsNonBillableResponsesStatus(responsesResponse.Status) {
		for i := range responsesResponse.Output {
			idx := i
			imageCounter.Observe(&responsesResponse.Output[i], &idx)
		}
	}
	imageCounter.Commit(info)

	return outcome.nativeUsage(c, false), nil
}

func OaiResponsesStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, "invalid response or response body")
		return nil, types.NewError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse)
	}

	defer service.CloseResponseBodyGracefully(resp)

	outcome := responsesStreamOutcome{info: info}
	var canceled, deliveredText, deliveryFailed bool
	var streamErr *types.NewAPIError

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {

		// 检查当前数据是否包含 completed 状态和 usage 信息
		var streamResponse dto.ResponsesStreamResponse
		if err := common.UnmarshalJsonStr(data, &streamResponse); err != nil {
			logger.LogError(c, "failed to unmarshal stream response: "+err.Error())
			streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
			sr.Stop(streamErr)
			return
		}
		if outcome.parts.IsReplay(&streamResponse) {
			return
		}
		// A native client that already received output can consume cancellation
		// and any later usage corrections directly.
		isCancellation := streamResponse.Type == "response.cancelled" || streamResponse.Type == "response.canceled"
		if isCancellation && helper.ResponseStarted(c) {
			streamErr = outcome.observeEventUsage(&streamResponse, data, true)
		} else {
			streamErr = outcome.observe(c, &streamResponse, data)
		}
		if streamErr != nil {
			if outcome.rejected && !helper.ResponseStarted(c) {
				if usage, nested := failureUsageReport(data); !nested {
					guardInBandReplay(streamErr, usage)
				}
			}
			// Once output has started, preserve the original protocol failure
			// and suppress the controller's second error event.
			billed := outcome.rejected && nativeBilledFailure(info, resp, outcome.reported, types.RelayFormatOpenAIResponses)
			if (helper.ResponseStarted(c) || billed) && streamResponse.StreamError() != nil {
				if billed {
					markBilledFailure(c)
				}
				sendResponsesStreamData(c, streamResponse, data)
				outcome.observeImages(streamResponse.Response)
				common.SetContextKey(c, constant.ContextKeyRelayStreamErrorSent, true)
			}
			sr.Stop(streamErr)
			return
		}
		if err := helper.ResponseChunkData(c, streamResponse, data); err != nil {
			deliveryFailed = true
		} else if streamResponse.Type == "response.output_text.delta" && streamResponse.Delta != "" {
			deliveredText = true
		}
		outcome.delivered(&streamResponse)
		switch streamResponse.Type {
		case "response.completed", "response.done", "response.incomplete", "response.cancelled", "response.canceled":
			canceled = isCancellation
			outcome.observeImages(streamResponse.Response)
		case dto.ResponsesOutputTypeItemDone:
			item := streamResponse.Item
			if item == nil {
				return
			}
			switch item.Type {
			case dto.BuildInCallWebSearchCall, dto.BuildInCallFileSearchCall, dto.BuildInCallFunctionCall:
				info.CountBillableToolCall(item.Type, item.Name)
			case dto.ResponsesOutputTypeImageGenerationCall:
				outcome.images.Observe(item, streamResponse.OutputIndex)
			}
		}
	})

	// A completed, delivered image survives a later failure or disconnect.
	outcome.images.Commit(info)
	// A native failure after visible text used to settle the text deltas.
	// Keep explicit zeroes and earlier snapshots authoritative. In particular
	// response.created and a failed event's own payload are not output.
	if streamErr != nil && outcome.rejected && deliveredText && !deliveryFailed && info.RelayFormat == types.RelayFormatOpenAIResponses &&
		outcome.counts == (chatTokenCounts{}) && !dto.HasOpenAIUsageTokens(outcome.reported) && streamErr.GetErrorCode() != types.ErrorCodeBadResponseBody {
		outcome.parts.WriteOutputText(&outcome.output)
		if outcome.output.Len() > 0 {
			return failedStreamUsage(info, outcome.nativeUsage(c, false), streamErr)
		}
	}
	if streamErr != nil || (outcome.terminal == nil && !canceled) {
		return outcome.interrupted(c, streamErr)
	}
	return outcome.nativeUsage(c, canceled), nil
}

func (s *responsesStreamOutcome) observeImages(response *dto.OpenAIResponsesResponse) {
	if response != nil {
		for i := range response.Output {
			s.images.Observe(&response.Output[i], &i)
		}
	}
}
