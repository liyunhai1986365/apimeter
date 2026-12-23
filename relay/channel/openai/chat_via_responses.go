package openai

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/tidwall/gjson"
)

func OaiResponsesToChatHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	defer service.CloseResponseBodyGracefully(resp)

	var responsesResp dto.OpenAIResponsesResponse
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	outcome := responsesStreamOutcome{info: info}
	if failure := outcome.decodeBody(body, &responsesResp); failure != nil {
		return failedResponsesUsage(info, responsesResp.Usage, failure)
	}

	return outcome.writeResponsesAsChat(c, resp, &responsesResp)
}

func (s *responsesStreamOutcome) writeResponsesAsChat(c *gin.Context, resp *http.Response, response *dto.OpenAIResponsesResponse) (*dto.Usage, *types.NewAPIError) {
	info := s.info
	failed := func(err *types.NewAPIError) (*dto.Usage, *types.NewAPIError) {
		return failedResponsesUsage(info, response.Usage, err)
	}
	chatResult, err := relayconvert.ConvertResponse(c, info, types.RelayFormatOpenAI, response)
	if err != nil {
		return failed(types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway))
	}
	chatResp, ok := chatResult.Value.(*dto.OpenAITextResponse)
	if !ok {
		return failed(types.NewOpenAIError(fmt.Errorf("expected OpenAI chat response, got %T", chatResult.Value), types.ErrorCodeBadResponseBody, http.StatusInternalServerError))
	}
	if chatID := helper.GetResponseID(c); chatID != "" {
		chatResp.Id = chatID
	}
	// For buffered and JSON responses only estimate what the conversion kept.
	for _, choice := range chatResp.Choices {
		msg := choice.Message
		if msg.ReasoningContent != nil {
			s.output.WriteString(*msg.ReasoningContent)
		}
		s.output.WriteString(msg.StringContent())
		if msg.Refusal != nil {
			s.output.WriteString(*msg.Refusal)
		}
		for _, call := range msg.ParseToolCalls() {
			s.output.WriteString(call.Function.Arguments)
		}
	}
	usage := s.convertedUsage(c)
	chatResp.Usage.PromptTokens = usage.PromptTokens
	chatResp.Usage.CompletionTokens = usage.CompletionTokens
	chatResp.Usage.TotalTokens = usage.TotalTokens

	if info.IsStream && info.RelayFormat == types.RelayFormatClaude {
		if err := writeClaudeResponsesJSONStream(c, info, response, chatResp, usage); err != nil {
			return failed(err)
		}
		return usage, nil
	}

	responseValue := any(chatResp)
	if info.RelayFormat != types.RelayFormatOpenAI {
		targetResult, err := relayconvert.ConvertResponse(c, info, info.RelayFormat, chatResp)
		if err != nil {
			return failed(types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError))
		}
		responseValue = targetResult.Value
	}
	responseBody, err := common.Marshal(responseValue)
	if err != nil {
		return failed(types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError))
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)
	return usage, nil
}

// A Responses upstream may return JSON even when the client requested a
// stream. Keep Claude's SSE contract, including any preparation pings, while
// retaining the JSON path's usage calculation for settlement.
func writeClaudeResponsesJSONStream(c *gin.Context, info *relaycommon.RelayInfo, response *dto.OpenAIResponsesResponse, chatResponse *dto.OpenAITextResponse, usage *dto.Usage) *types.NewAPIError {
	state, err := relayconvert.NewResponseStreamState(types.RelayFormatOpenAIResponses, types.RelayFormatClaude, relayconvert.ResponseStreamOptions{
		ID: chatResponse.Id, Model: chatResponse.Model, Created: int64(response.CreatedAt),
	})
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	// The terminal converter emits each message and reasoning item by index.
	terminalType := "response.completed"
	var status string
	_ = common.Unmarshal(response.Status, &status)
	if strings.TrimSpace(status) == "incomplete" {
		terminalType = "response.incomplete"
	}
	terminal := dto.ResponsesStreamResponse{Type: terminalType, Response: response}
	results, err := relayconvert.ConvertStreamResponseChunk(c, info, state, &terminal)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	state.SetUsage(usage)
	info.EnsureClaudeConvertInfo().Usage = usage
	finalResults, err := relayconvert.FinalizeStreamResponse(c, info, state)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	results = append(results, finalResults...)

	claudeEvents := make([]dto.ClaudeResponse, 0, len(results))
	for _, result := range results {
		switch value := result.Value.(type) {
		case dto.ClaudeResponse:
			claudeEvents = append(claudeEvents, value)
		case *dto.ClaudeResponse:
			if value != nil {
				claudeEvents = append(claudeEvents, *value)
			}
		default:
			return types.NewOpenAIError(fmt.Errorf("expected Claude stream response, got %T", result.Value), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
	}
	helper.StopStreamKeepAlive(c)
	helper.SetEventStreamHeaders(c)
	info.SetFirstResponseTime()
	for _, event := range claudeEvents {
		if err := helper.ClaudeData(c, event); err != nil {
			return types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
		}
	}
	return nil
}

// Keep delivered output separate from upstream reports. Buffered conversions
// must not estimate a charge for content they never sent to the client.
type responsesStreamOutcome struct {
	responsesUsageSnapshot
	info     *relaycommon.RelayInfo
	terminal *dto.OpenAIResponsesResponse
	output   strings.Builder
	parts    relayconvert.ResponsesTextParts
	images   relaycommon.ImageGenerationCallCounter
	rejected bool
}

// Images and Responses share cumulative input/output reports and their aliases.
type responsesUsageSnapshot struct {
	rawUsage json.RawMessage
	reported *dto.Usage
	counts   chatTokenCounts
}

func decodeResponsesBody(body []byte, response *dto.OpenAIResponsesResponse) *types.NewAPIError {
	return (&responsesUsageSnapshot{}).decodeBody(body, response)
}

func (snapshot *responsesUsageSnapshot) decodeBody(body []byte, response *dto.OpenAIResponsesResponse) *types.NewAPIError {
	// Compatible providers also return a single terminal event as HTTP 200 JSON.
	// Select its report before decoding the outer usage, which can be stale.
	data := string(body)
	failure := streamEnvelopeError(data, nil)
	if status := gjson.Get(data, "status").Str; dto.IsResponsesStreamFailure("", status) &&
		gjson.Get(data, "error").Type == gjson.Null && !gjson.Get(data, "response").IsObject() &&
		!gjson.Get(data, "message").Exists() && !gjson.Get(data, "code").Exists() {
		failure = newStreamFailure(types.OpenAIError{Type: "upstream_error", Message: "upstream response " + status})
	}
	if failure == nil {
		if err := common.Unmarshal(body, response); err != nil {
			failure = types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		} else if response.Usage == nil {
			return nil
		}
	}
	var raw gjson.Result
	if failure != nil {
		response.Usage = nil
		raw, _ = failureUsageReport(data)
		if !raw.IsObject() || !gjson.Valid(data) {
			return failure
		}
	} else {
		raw = gjson.Get(data, "usage")
	}
	if err := snapshot.observeUsage(raw, &dto.Usage{}); err != nil {
		response.Usage = nil
		return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	response.Usage = snapshot.reported
	return failure
}

func (s *responsesUsageSnapshot) observeUsage(raw gjson.Result, usage *dto.Usage) error {
	raw, err := relaycommon.CanonicalResponsesUsage(raw)
	if err != nil {
		return err
	}
	count := func(key string) *int {
		n := raw.Get(key)
		if n.Type != gjson.Number {
			return nil
		}
		return common.GetPointer(int(n.Int()))
	}
	counts := chatTokenCounts{count("input_tokens"), count("output_tokens"), count("total_tokens")}
	if counts.isZeroTrailer() && dto.HasOpenAIUsageTokens(s.reported) {
		return nil
	}
	s.counts = counts.merge(s.counts)
	snapshot := json.RawMessage(raw.Raw)
	if s.reported != nil {
		// Merge before decoding so null detail objects cannot clear earlier reports.
		merged, err := relaycommon.MergeUsageDetails(s.rawUsage, snapshot)
		if err != nil {
			return err
		}
		snapshot = merged
	}
	*usage = dto.Usage{}
	if err := common.Unmarshal(snapshot, usage); err != nil {
		return err
	}
	s.rawUsage = snapshot
	s.reported = usage
	if usage.PromptCacheHitTokens > 0 {
		if s.counts.allowsCacheHint(gjson.GetBytes(snapshot, "input_tokens_details.cached_tokens")) {
			if usage.InputTokensDetails == nil {
				usage.InputTokensDetails = &dto.InputTokenDetails{}
			}
			usage.InputTokensDetails.CachedTokens = usage.PromptCacheHitTokens
		} else {
			usage.PromptCacheHitTokens = 0
		}
	}
	counts = s.counts.withDetails(lo.FromPtr(usage.InputTokensDetails), lo.FromPtr(usage.OutputTokensDetails))
	usage.InputTokens = lo.FromPtr(counts.prompt)
	usage.OutputTokens = lo.FromPtr(counts.completion)
	usage.TotalTokens = lo.FromPtr(counts.total)
	usage.ExplicitZeroCounts = counts.explicitZeroCounts()
	if counts.total == nil {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	return nil
}

func (s *responsesStreamOutcome) observeEventUsage(event *dto.ResponsesStreamResponse, data string, allowEnvelope bool) *types.NewAPIError {
	var usage *dto.Usage
	if event.Response != nil {
		usage = event.Response.Usage
	}
	var raw gjson.Result
	if usage != nil {
		raw = gjson.Get(data, "response.usage")
	}
	if allowEnvelope && (usage == nil || (!s.rejected && len(raw.Map()) == 0)) {
		// Some compatible upstreams put the final snapshot on the event envelope.
		if outer := gjson.Get(data, "usage"); outer.IsObject() {
			var reported dto.Usage
			if err := common.UnmarshalJsonStr(outer.Raw, &reported); err == nil {
				raw = outer
				usage = &reported
			}
		}
	}
	if usage != nil {
		if err := s.observeUsage(raw, usage); err != nil {
			return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
		}
	}
	return nil
}

func (s *responsesStreamOutcome) observe(c *gin.Context, event *dto.ResponsesStreamResponse, data string) *types.NewAPIError {
	failure := streamEnvelopeError(data, event)
	s.rejected = failure != nil
	terminal := event.Type == "response.completed" || event.Type == "response.done" || event.Type == "response.incomplete"
	// A rejection before output may carry native response.usage. Only
	// use an envelope to complete an already running stream on failure.
	allowEnvelope := terminal
	if failure != nil {
		allowEnvelope = dto.HasOpenAIUsageTokens(s.reported) || helper.ResponseStarted(c)
	}
	if err := s.observeEventUsage(event, data, allowEnvelope); err != nil {
		return err
	}
	if failure != nil {
		return failure
	}
	if terminal {
		if event.Response == nil {
			event.Response = &dto.OpenAIResponsesResponse{}
		}
		if event.Type == "response.incomplete" && len(event.Response.Status) == 0 {
			event.Response.Status = []byte(`"incomplete"`)
		}
		event.Response.Usage = s.reported
		s.terminal = event.Response
	}
	return nil
}

func (s *responsesStreamOutcome) appendPart(index, part int, kind, text string, delta bool) {
	s.parts.Append(index, part, kind, text, delta)
}

func (s *responsesStreamOutcome) collectItem(index int, item *dto.ResponsesOutput) {
	if item == nil {
		return
	}
	switch item.Type {
	case dto.BuildInCallFunctionCall:
		s.appendPart(index, 0, "function_call_arguments", item.ArgumentsString(), false)
	case "custom_tool_call":
		s.appendPart(index, 0, "custom_tool_call_input", item.ArgumentsString(), false)
	}
	for i, part := range item.Summary {
		s.appendPart(index, i, "reasoning_summary_text", part.Text, false)
	}
	for i, part := range item.Content {
		if part.Type == "refusal" {
			s.appendPart(index, i, "refusal", part.Refusal, false)
		} else if part.Type == "reasoning_text" || part.Type == "output_text" || part.Type == "text" {
			kind := part.Type
			if kind == "text" {
				kind = "output_text"
			}
			s.appendPart(index, i, kind, part.Text, false)
		}
	}
}

func (s *responsesStreamOutcome) delivered(event *dto.ResponsesStreamResponse) {
	if s.parts.DeferSnapshot(event) {
		return
	}
	switch event.Type {
	case "response.output_item.added":
		s.parts.EventIndex(event)
	case "response.output_text.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta",
		"response.reasoning_text.delta", "response.reasoning_summary_text.delta", "response.refusal.delta",
		"response.output_text.done", "response.function_call_arguments.done", "response.custom_tool_call_input.done",
		"response.reasoning_text.done", "response.reasoning_summary_text.done", "response.refusal.done":
		kind, phase, _ := strings.Cut(strings.TrimPrefix(event.Type, "response."), ".")
		part := lo.FromPtr(event.ContentIndex)
		if kind == "reasoning_summary_text" {
			part = lo.FromPtr(event.SummaryIndex)
		}
		text := event.Delta
		if phase == "done" {
			switch kind {
			case "function_call_arguments":
				text = dto.ResponsesArgumentsString(event.Arguments)
			case "custom_tool_call_input":
				text = lo.FromPtr(event.Input)
			case "refusal":
				text = event.Refusal
			default:
				text = event.Text
			}
		}
		s.appendPart(s.parts.EventIndex(event), part, kind, text, phase == "delta")
	case "response.content_part.done", "response.reasoning_summary_part.done":
		if part := event.Part; part != nil {
			index := s.parts.EventIndex(event)
			switch part.Type {
			case "refusal":
				s.appendPart(index, lo.FromPtr(event.ContentIndex), "refusal", part.Refusal, false)
			case "output_text", "text":
				s.appendPart(index, lo.FromPtr(event.ContentIndex), "output_text", part.Text, false)
			case "reasoning_text":
				s.appendPart(index, lo.FromPtr(event.ContentIndex), "reasoning_text", part.Text, false)
			case "summary_text":
				s.appendPart(index, lo.FromPtr(event.SummaryIndex), "reasoning_summary_text", part.Text, false)
			}
		}
	case dto.ResponsesOutputTypeItemDone:
		s.collectItem(s.parts.EventIndex(event), event.Item)
	case "response.completed", "response.done", "response.incomplete":
		for _, snapshot := range s.parts.ResolveSnapshots(event.Response) {
			s.delivered(&snapshot)
		}
		if event.Response != nil {
			for i := range event.Response.Output {
				item := &event.Response.Output[i]
				s.collectItem(s.parts.TerminalIndex(i, item), item)
			}
		}
	}
}

// A missing terminal after delivery differs from an explicit rejection.
// Preserve upstream reports (including zero) and estimate only absent usage.
func (s *responsesStreamOutcome) interrupted(c *gin.Context, err *types.NewAPIError) (*dto.Usage, *types.NewAPIError) {
	if err == nil {
		err = missingResponsesTerminalError()
	}
	if !s.rejected && helper.ResponseStarted(c) {
		for _, snapshot := range s.parts.ResolveSnapshots(nil) {
			s.delivered(&snapshot)
		}
		s.parts.WriteOrderedText(&s.output)
		if s.output.Len() > 0 {
			return failedStreamUsage(s.info, s.nativeUsage(c, false), err)
		}
	}
	return s.failure(err)
}

func (s *responsesStreamOutcome) nativeUsage(c *gin.Context, canceled bool) *dto.Usage {
	usage := &dto.Usage{}
	if reported := s.reported; reported != nil {
		if reported.InputTokensDetails != nil {
			usage.PromptTokensDetails = reported.InputTokensDetails.Clone()
		}
		if reported.OutputTokensDetails != nil {
			usage.CompletionTokenDetails = *reported.OutputTokensDetails
		}
	}
	counts := s.counts.withDetails(usage.PromptTokensDetails, usage.CompletionTokenDetails)
	if counts.completion != nil {
		usage.CompletionTokens = *counts.completion
	} else if !canceled && counts.total == nil {
		if s.output.Len() == 0 {
			s.parts.WriteOrderedText(&s.output)
		}
		if s.output.Len() > 0 {
			usage.CompletionTokens = service.CountTextToken(s.output.String(), s.info.UpstreamModelName)
			common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		}
	}
	if counts.prompt != nil {
		usage.PromptTokens = *counts.prompt
	} else if !canceled && counts.total == nil && usage.CompletionTokens > 0 {
		usage.PromptTokens = s.info.GetEstimatePromptTokens()
		if usage.PromptTokens > 0 {
			common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		}
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	usage.ExplicitZeroCounts = counts.explicitZeroCounts()
	if counts.total != nil {
		usage.TotalTokens = *counts.total
	}
	return usage
}

// Complete the counters before cloning the Responses billing snapshot.
func (s *responsesStreamOutcome) convertedUsage(c *gin.Context) *dto.Usage {
	usage := s.nativeUsage(c, false)
	if s.reported == nil {
		return usage
	}
	snapshot := *s.reported
	snapshot.InputTokens, snapshot.OutputTokens, snapshot.TotalTokens = usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens
	converted := relayconvert.UsageFromResponsesUsage(&snapshot)
	if converted.BillingUsage != nil && common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens) {
		converted.BillingUsage.Estimated = true
	}
	return converted
}

func failedResponsesUsage(info *relaycommon.RelayInfo, reported *dto.Usage, err *types.NewAPIError) (*dto.Usage, *types.NewAPIError) {
	return failedStreamUsage(info, relayconvert.UsageFromResponsesUsage(reported), err)
}

func (s *responsesStreamOutcome) failure(err *types.NewAPIError) (*dto.Usage, *types.NewAPIError) {
	return failedResponsesUsage(s.info, s.reported, err)
}

func (s *responsesStreamOutcome) missingTerminal() (*dto.Usage, *types.NewAPIError) {
	return s.failure(missingResponsesTerminalError())
}

func missingResponsesTerminalError() *types.NewAPIError {
	return types.NewOpenAIError(fmt.Errorf("upstream Responses stream ended without a terminal event"), types.ErrorCodeBadResponse, http.StatusBadGateway)
}

func OaiResponsesToChatBufferedStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	defer service.CloseResponseBodyGracefully(resp)

	accumulator := relayconvert.NewResponsesBufferedAccumulator()
	reported := responsesStreamOutcome{info: info}

	scanner := helper.NewStreamScanner(resp.Body)
	scanner.Split(bufio.ScanLines)
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) < 6 || line[:5] != "data:" {
			continue
		}
		data := line[5:]
		data = strings.TrimSpace(data)
		if data == "" || data == "[DONE]" {
			if data == "[DONE]" {
				break
			}
			continue
		}

		var streamResp dto.ResponsesStreamResponse
		if err := common.UnmarshalJsonStr(data, &streamResp); err != nil {
			logger.LogError(c, "failed to unmarshal buffered responses stream event: "+err.Error())
			return reported.failure(types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError))
		}
		if failure := reported.observe(c, &streamResp, data); failure != nil {
			return reported.failure(failure)
		}
		accumulator.ProcessEvent(&streamResp)
		if reported.terminal != nil {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return reported.failure(types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError))
	}
	finalResponse := reported.terminal
	if finalResponse == nil {
		return reported.missingTerminal()
	}
	if err := accumulator.SupplementResponseOutput(finalResponse); err != nil {
		return reported.failure(types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway))
	}

	return reported.writeResponsesAsChat(c, resp, finalResponse)
}

func OaiResponsesToChatStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	defer service.CloseResponseBodyGracefully(resp)

	responseId := helper.GetResponseID(c)
	createAt := time.Now().Unix()
	state, err := relayconvert.NewResponseStreamState(types.RelayFormatOpenAIResponses, info.RelayFormat, relayconvert.ResponseStreamOptions{
		ID:      responseId,
		Model:   info.UpstreamModelName,
		Created: createAt,
	})
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	streamErr := (*types.NewAPIError)(nil)
	reported := responsesStreamOutcome{info: info}

	if info.RelayFormat == types.RelayFormatClaude && info.ClaudeConvertInfo == nil {
		info.ClaudeConvertInfo = &relaycommon.ClaudeConvertInfo{LastMessagesType: relaycommon.LastMessageTypeNone}
	}

	sendGeminiResponse := func(geminiResponse *dto.GeminiChatResponse) bool {
		if geminiResponse == nil {
			return true
		}
		geminiResponseStr, err := common.Marshal(geminiResponse)
		if err != nil {
			streamErr = types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError)
			return false
		}
		c.Render(-1, common.CustomEvent{Data: "data: " + string(geminiResponseStr)})
		_ = helper.FlushWriter(c)
		return true
	}

	// Match the JSON path's order even when tool arguments precede text.
	var content, refusals, arguments strings.Builder
	collectChat := func(chunk *dto.ChatCompletionsStreamResponse) {
		for _, choice := range chunk.Choices {
			delta := choice.Delta
			reported.output.WriteString(delta.GetReasoningContent())
			content.WriteString(delta.GetContentString())
			if delta.Refusal != nil {
				refusals.WriteString(*delta.Refusal)
			}
			for _, tool := range delta.ToolCalls {
				arguments.WriteString(tool.Function.Arguments)
			}
		}
	}
	sendStreamResult := func(result relayconvert.ResponseResult) bool {
		switch value := result.Value.(type) {
		case dto.ChatCompletionsStreamResponse:
			if len(value.Choices) == 0 && value.Usage == nil {
				return true
			}
			if err := helper.ObjectData(c, &value); err != nil {
				streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
				return false
			}
			collectChat(&value)
			return true
		case *dto.ChatCompletionsStreamResponse:
			if value == nil || (len(value.Choices) == 0 && value.Usage == nil) {
				return true
			}
			if err := helper.ObjectData(c, value); err != nil {
				streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
				return false
			}
			collectChat(value)
			return true
		case dto.ClaudeResponse:
			if err := helper.ClaudeData(c, value); err != nil {
				streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
				return false
			}
			return true
		case *dto.ClaudeResponse:
			if value == nil {
				return true
			}
			if err := helper.ClaudeData(c, *value); err != nil {
				streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
				return false
			}
			return true
		case dto.GeminiChatResponse:
			return sendGeminiResponse(&value)
		case *dto.GeminiChatResponse:
			return sendGeminiResponse(value)
		default:
			streamErr = types.NewOpenAIError(fmt.Errorf("unsupported converted stream response type %T", result.Value), types.ErrorCodeBadResponse, http.StatusInternalServerError)
			return false
		}
	}

	var start []relayconvert.ResponseResult
	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if streamErr != nil {
			sr.Stop(streamErr)
			return
		}

		var streamResp dto.ResponsesStreamResponse
		if err := common.UnmarshalJsonStr(data, &streamResp); err != nil {
			logger.LogError(c, "failed to unmarshal responses stream event: "+err.Error())
			streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
			sr.Stop(streamErr)
			return
		}

		if streamErr = reported.observe(c, &streamResp, data); streamErr != nil {
			sr.Stop(streamErr)
			return
		}

		results, err := relayconvert.ConvertStreamResponseChunk(c, info, state, &streamResp)
		if err != nil {
			streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway)
			sr.Stop(streamErr)
			return
		}
		// A role-only start must not commit HTTP 200 before a tool has
		// usable metadata or a valid terminal has arrived.
		if streamResp.Type == "response.created" {
			start = append(start, results...)
			return
		}
		if len(start) != 0 && (len(results) != 0 || reported.terminal != nil) {
			results = append(start, results...)
			start = nil
		}
		for _, result := range results {
			if !sendStreamResult(result) {
				sr.Stop(streamErr)
				return
			}
		}
		if len(results) > 0 && info.RelayFormat != types.RelayFormatOpenAI {
			reported.delivered(&streamResp)
		}
		if reported.terminal != nil {
			sr.Done()
		}
	})

	if streamErr != nil || reported.terminal == nil {
		reported.output.WriteString(content.String())
		reported.output.WriteString(refusals.String())
		reported.output.WriteString(arguments.String())
		return reported.interrupted(c, streamErr)
	}
	if info.RelayFormat == types.RelayFormatOpenAI {
		reported.output.Reset()
		reported.output.WriteString(state.ChatBillingText())
	}

	usage := reported.convertedUsage(c)
	state.SetUsage(usage)

	if info.RelayFormat == types.RelayFormatClaude && info.ClaudeConvertInfo != nil {
		info.ClaudeConvertInfo.Usage = usage
	}
	finalResults, err := relayconvert.FinalizeStreamResponse(c, info, state)
	if err != nil {
		return reported.interrupted(c, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError))
	}
	for _, result := range finalResults {
		if !sendStreamResult(result) {
			return reported.interrupted(c, streamErr)
		}
	}
	if info.RelayFormat == types.RelayFormatOpenAI && info.ShouldIncludeUsage && usage != nil {
		if err := helper.ObjectData(c, helper.GenerateFinalUsageResponse(responseId, createAt, info.UpstreamModelName, *usage)); err != nil {
			return reported.failure(types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError))
		}
	}

	if info.RelayFormat == types.RelayFormatOpenAI {
		helper.Done(c)
	}
	return usage, nil
}
