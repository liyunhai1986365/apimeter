package openai

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Some Chat-compatible channels use an array of text/refusal parts in a
// delta. Expand only those frames, preserving the order within each choice.
func decodeResponsesChatChunk(data string, chunk *dto.ChatCompletionsStreamResponse) error {
	err := common.UnmarshalJsonStr(data, chunk)
	if err == nil || !gjson.Valid(data) {
		return err
	}
	parts := make(map[int][]gjson.Result)
	for i, choice := range gjson.Get(data, "choices").Array() {
		if content := choice.Get("delta.content"); content.IsArray() {
			parts[i] = content.Array()
			if data, err = sjson.Delete(data, fmt.Sprintf("choices.%d.delta.content", i)); err != nil {
				return err
			}
		}
	}
	if len(parts) == 0 {
		return err
	}
	*chunk = dto.ChatCompletionsStreamResponse{}
	if err := common.UnmarshalJsonStr(data, chunk); err != nil {
		return err
	}
	choices := chunk.Choices
	chunk.Choices = nil
	for i, choice := range choices {
		for _, part := range parts[i] {
			text, refusal := part.Get("text").Str, part.Get("refusal").Str
			if part.Type == gjson.String {
				text = part.Str
			}
			if text == "" && refusal == "" {
				continue
			}
			delta := dto.ChatCompletionsStreamResponseChoiceDelta{}
			if text != "" {
				delta.Content = &text
			}
			if refusal != "" {
				delta.Refusal = &refusal
			}
			chunk.Choices = append(chunk.Choices, dto.ChatCompletionsStreamResponseChoice{Index: choice.Index, Delta: delta})
		}
		chunk.Choices = append(chunk.Choices, choice)
	}
	return nil
}

// Only price output that survived conversion. A terminal snapshot includes
// late tool names and complete arguments, including tools with no deltas.
func (o *chatStreamOutput) addResponsesOutput(response *dto.OpenAIResponsesResponse) bool {
	has := response.IncompleteDetails != nil && response.IncompleteDetails.Reason == "content_filter"
	for i, item := range response.Output {
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				o.text.WriteString(part.Text)
				o.refusal.WriteString(part.Refusal)
			}
		case "reasoning":
			for _, part := range item.Content {
				o.reasoning.WriteString(part.Text)
			}
			if len(item.Content) == 0 {
				for _, part := range item.Summary {
					o.reasoning.WriteString(part.Text)
				}
			}
		case "function_call", "custom_tool_call":
			if name := strings.TrimSpace(item.Name); name != "" {
				call := o.tools.resolve(0, i, &i, item.CallId)
				call.name = name
				call.arguments.WriteString(item.ArgumentsString())
				has = true
			}
		}
	}
	return has || o.text.Len()+o.refusal.Len()+o.reasoning.Len() != 0
}

func missingChatToolNameError() *types.NewAPIError {
	return types.NewOpenAIError(fmt.Errorf("upstream chat tool call has arguments but no name"), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
}

func OaiChatToResponsesHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	defer service.CloseResponseBodyGracefully(resp)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	var chatResp dto.OpenAITextResponse
	body, usage, failure := decodeChatResponse(info, body, &chatResp)
	if failure != nil {
		return usage, failure
	}
	if relayconvert.HasUnresolvedChatTools(&chatResp) {
		return failedChatConversion(info, body, missingChatToolNameError())
	}

	if responseID := helper.GetResponseID(c); responseID != "" {
		chatResp.Id = responseID
	}
	convertResult, err := relayconvert.ConvertResponse(c, info, types.RelayFormatOpenAIResponses, &chatResp)
	if err != nil {
		return failedChatConversion(info, body, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError))
	}
	responsesResp, ok := convertResult.Value.(*dto.OpenAIResponsesResponse)
	if !ok {
		return failedChatConversion(info, body, types.NewOpenAIError(fmt.Errorf("expected OpenAI responses response, got %T", convertResult.Value), types.ErrorCodeBadResponseBody, http.StatusInternalServerError))
	}
	if _, failure = finishChatJSON(c, info, body, usage, responsesResp); failure != nil {
		return nil, failure
	}
	responsesResp.Usage = relayconvert.UsageFromChatUsage(usage)
	responseBody, err := common.Marshal(responsesResp)
	if err != nil {
		return failedChatConversion(info, body, types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError))
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)
	usage = responsesResp.Usage
	if usage.InputTokensDetails != nil {
		usage.PromptTokensDetails = usage.InputTokensDetails.Clone()
	}
	return usage, nil
}

func OaiChatToResponsesStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	defer service.CloseResponseBodyGracefully(resp)

	responseID := helper.GetResponseID(c)
	state, err := relayconvert.NewResponseStreamState(types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses, relayconvert.ResponseStreamOptions{
		ID:                responseID,
		Model:             info.UpstreamModelName,
		DeferChoiceFinish: true, // Keep parallel choices' tool indexes independent.
	})
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	streamErr := (*types.NewAPIError)(nil)
	rejected := false
	var reports chatStreamUsage
	var tools chatToolCalls

	// A Chat frame can contain media unsupported by Responses. Hold the
	// creation event until conversion produces something deliverable.
	var created string
	sendEvent := func(event relayconvert.ChatToResponsesStreamEvent) bool {
		data, err := common.Marshal(event.Payload)
		if err != nil {
			streamErr = types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError)
			return false
		}
		if event.Type == "response.created" {
			created = string(data)
			return true
		}
		if created != "" {
			helper.ResponseChunkData(c, dto.ResponsesStreamResponse{Type: "response.created"}, created)
			created = ""
		}
		helper.ResponseChunkData(c, dto.ResponsesStreamResponse{Type: event.Type}, string(data))
		return true
	}

	convertChunk := func(chunk *dto.ChatCompletionsStreamResponse) bool {
		for _, choice := range chunk.Choices {
			for i := range choice.Delta.ToolCalls {
				call := &choice.Delta.ToolCalls[i]
				slot := tools.resolve(choice.Index, i, call.Index, call.ID)
				if call.Index == nil {
					call.Index = &slot.index
				}
			}
		}
		results, err := relayconvert.ConvertStreamResponseChunk(c, info, state, chunk)
		if err != nil {
			streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
			return false
		}
		for _, result := range results {
			event, ok := result.Value.(relayconvert.ChatToResponsesStreamEvent)
			if !ok {
				streamErr = types.NewOpenAIError(fmt.Errorf("expected OAI responses stream event, got %T", result.Value), types.ErrorCodeBadResponse, http.StatusInternalServerError)
				return false
			}
			if !sendEvent(event) {
				return false
			}
		}
		return true
	}
	flushControls := func() bool {
		for _, frame := range reports.takeControls() {
			var chunk dto.ChatCompletionsStreamResponse
			if err := decodeResponsesChatChunk(frame, &chunk); err != nil {
				streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
				return false
			}
			if !convertChunk(&chunk) {
				return false
			}
		}
		return true
	}

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if streamErr != nil {
			sr.Stop(streamErr)
			return
		}

		if streamErr = reports.observeError(data, !reports.hasOutput); streamErr != nil {
			rejected = true
			if reports.hasOutput {
				reports.observeCache(info.ChannelType, data)
			}
			sr.Stop(streamErr)
			return
		}
		reports.observeCache(info.ChannelType, data)
		if raw := gjson.Get(data, "usage"); raw.IsObject() {
			if err := reports.observe(raw); err != nil {
				streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
				sr.Stop(streamErr)
				return
			}
		}

		var chunk dto.ChatCompletionsStreamResponse
		if err := decodeResponsesChatChunk(data, &chunk); err != nil {
			streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
			sr.Stop(streamErr)
			return
		}

		if len(chunk.Choices) == 0 {
			// Usage trailers were collected above. Do not synthesize a
			// response.created event for an empty upstream frame.
			return
		}
		if !reports.acceptChoice(data) {
			return
		}
		if !flushControls() || !convertChunk(&chunk) {
			sr.Stop(streamErr)
		}
	})

	if streamErr == nil && info.StreamStatus != nil && !info.StreamStatus.IsNormalEnd() {
		streamErr = types.NewOpenAIError(fmt.Errorf("upstream chat stream interrupted: %s", info.StreamStatus.EndReason), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	if streamErr == nil {
		if failure := reports.emptyChatStreamFailure(info); failure != nil {
			return nil, failure
		}
	}
	// A name may arrive after its arguments, even in the last frame. Include
	// buffered tool-only frames before deciding whether the stream can finish.
	if streamErr == nil && flushControls() && state.HasUnresolvedChatTools() {
		streamErr = missingChatToolNameError()
		info.StreamStatus.RecordError(streamErr.Error())
	}
	if streamErr != nil {
		failure := streamErr
		if !helper.ResponseStarted(c) || c.Request.Context().Err() != nil {
			return reports.failure(info, failure)
		}
		// Settle a rejected request only from reported usage. For local
		// interruptions the failed snapshot preserves the delivered prefix.
		var usage *dto.Usage
		results, _ := state.FailResponsesStream("server_error", failure.ToOpenAIError().Message)
		for _, result := range results {
			event, ok := result.Value.(relayconvert.ChatToResponsesStreamEvent)
			if !ok {
				continue
			}
			if response := event.Payload.Response; event.Type == "response.failed" && response != nil {
				var output chatStreamOutput
				if !rejected && output.addResponsesOutput(response) {
					text, tools := output.billingText()
					usage, _, _ = reports.finish(c, info, text, tools)
				}
				if usage == nil {
					usage, failure = reports.failure(info, failure)
				} else {
					usage, failure = failedStreamUsage(info, usage, failure)
				}
				response.Usage = relayconvert.UsageFromChatUsage(usage)
			}
			if !sendEvent(event) {
				break
			}
			if event.Type == "response.failed" {
				common.SetContextKey(c, constant.ContextKeyRelayStreamErrorSent, true)
			}
		}
		return usage, failure
	}
	finalResults, err := relayconvert.FinalizeStreamResponse(c, info, state)
	if err != nil {
		return reports.failure(info, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError))
	}
	var output chatStreamOutput
	var terminal *dto.OpenAIResponsesResponse
	for _, result := range finalResults {
		if event, ok := result.Value.(relayconvert.ChatToResponsesStreamEvent); ok && event.Payload.Response != nil {
			terminal = event.Payload.Response
		}
	}
	if terminal == nil {
		return reports.failure(info, types.NewOpenAIError(fmt.Errorf("missing final Responses snapshot"), types.ErrorCodeBadResponse, http.StatusBadGateway))
	}
	reports.hasOutput = output.addResponsesOutput(terminal)
	if failure := reports.emptyChatStreamFailure(info); failure != nil {
		return nil, failure
	}
	text, toolCount := output.billingText()
	usage, _, err := reports.finish(c, info, text, toolCount)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	terminal.Usage = relayconvert.UsageFromChatUsage(usage)
	for _, result := range finalResults {
		event, ok := result.Value.(relayconvert.ChatToResponsesStreamEvent)
		if !ok {
			return reports.failure(info, types.NewOpenAIError(fmt.Errorf("expected OAI responses stream event, got %T", result.Value), types.ErrorCodeBadResponse, http.StatusInternalServerError))
		}
		if !sendEvent(event) {
			return reports.failure(info, streamErr)
		}
	}

	return usage, nil
}
