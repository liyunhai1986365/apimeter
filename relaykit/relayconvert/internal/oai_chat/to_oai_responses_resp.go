package oaichat

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

const (
	chatFinishReasonLength        = "length"
	chatFinishReasonContentFilter = "content_filter"

	responsesEventCreated                  = "response.created"
	responsesEventCompleted                = "response.completed"
	responsesEventIncomplete               = "response.incomplete"
	responsesEventOutputTextDelta          = "response.output_text.delta"
	responsesEventRefusalDelta             = "response.refusal.delta"
	responsesEventOutputItemAdded          = "response.output_item.added"
	responsesEventOutputItemDone           = "response.output_item.done"
	responsesEventFunctionArgsDelta        = "response.function_call_arguments.delta"
	responsesEventFunctionArgsDone         = "response.function_call_arguments.done"
	responsesEventReasoningSummaryDelta    = "response.reasoning_summary_text.delta"
	responsesEventReasoningSummaryDone     = "response.reasoning_summary_text.done"
	responsesOutputTypeFunctionCall        = "function_call"
	responsesOutputTypeMessage             = "message"
	responsesOutputTypeReasoning           = "reasoning"
	responsesIncompleteReasonContentFilter = "content_filter"
	responsesIncompleteReasonMaxTokens     = "max_output_tokens"
)

func ChatCompletionsResponseToResponsesResponse(resp *dto.OpenAITextResponse, id string) (*dto.OpenAIResponsesResponse, *dto.Usage, error) {
	return ChatCompletionsResponseToResponsesResponseWithTools(resp, id, nil)
}
func ChatCompletionsResponseToResponsesResponseWithTools(resp *dto.OpenAITextResponse, id string, tools *convmeta.ResponsesToolState) (*dto.OpenAIResponsesResponse, *dto.Usage, error) {
	if resp == nil {
		return nil, nil, errors.New("response is nil")
	}

	usage := UsageFromChatUsage(&resp.Usage)
	out := &dto.OpenAIResponsesResponse{
		ID:        id,
		Object:    "response",
		CreatedAt: chatCreatedAt(resp.Created),
		Status:    []byte(`"completed"`),
		Model:     resp.Model,
		Output:    make([]dto.ResponsesOutput, 0),
		Usage:     usage,
	}

	if len(resp.Choices) == 0 {
		return out, usage, nil
	}

	choice := resp.Choices[0]
	if status, details := ResponsesStatusFromChatFinishReason(choice.FinishReason); status != "" {
		out.Status = []byte(fmt.Sprintf("%q", status))
		out.IncompleteDetails = details
	}

	var parts []dto.ResponsesOutputContent
	if text := choice.Message.StringContent() + chatAudioTranscript(choice.Message.Audio); text != "" {
		parts = append(parts, dto.ResponsesOutputContent{
			Type:        "output_text",
			Text:        text,
			Annotations: chatAnnotationsToResponses(choice.Message.Annotations),
		})
	}
	if refusal := choice.Message.Refusal; refusal != nil && *refusal != "" {
		parts = append(parts, dto.ResponsesOutputContent{Type: "refusal", Refusal: *refusal})
	}
	if len(parts) > 0 {
		out.Output = append(out.Output, dto.ResponsesOutput{
			Type:    responsesOutputTypeMessage,
			ID:      fmt.Sprintf("%s_msg_0", id),
			Status:  responseOutputStatus(out),
			Role:    "assistant",
			Content: parts,
		})
	}
	if reasoning := choice.Message.GetReasoningContent(); reasoning != "" {
		out.Output = append(out.Output, dto.ResponsesOutput{
			Type:   responsesOutputTypeReasoning,
			ID:     fmt.Sprintf("%s_reasoning_0", id),
			Status: responseOutputStatus(out),
			Content: []dto.ResponsesOutputContent{
				{
					Type: "summary_text",
					Text: reasoning,
				},
			},
		})
	}

	calls := choice.Message.ParseToolCalls()
	if fn := chatLegacyFunction(choice.Message.FunctionCall); fn != nil && !mergeLegacyChatCall(calls, fn) {
		calls = append([]dto.ToolCallRequest{{Type: "function", Function: dto.FunctionRequest{Name: fn.Name, Arguments: fn.Arguments}}}, calls...)
	}
	for i, toolCall := range calls {
		if toolCall.Type == "" || toolCall.Type == "function" {
			toolCall.Function.Name = strings.TrimSpace(toolCall.Function.Name)
			if toolCall.Function.Name == "" {
				continue
			}
		}
		toolOutput, err := chatToolCallToResponsesOutput(toolCall, id, i, responseOutputStatus(out))
		if err != nil {
			return nil, nil, err
		}

		if tools.IsCustomTool(toolCall.Function.Name) {
			input := customToolInputFromArguments(toolCall.Function.Arguments)
			toolOutput.Type = "custom_tool_call"
			toolOutput.Arguments = nil
			toolOutput.Input = &input
		}
		toolOutput.Namespace, toolOutput.Name = tools.ResponsesToolName(toolOutput.Name)
		out.Output = append(out.Output, toolOutput)
	}

	return out, usage, nil
}

func chatAudioTranscript(raw []byte) string {
	var audio struct {
		Transcript string `json:"transcript"`
	}
	if len(raw) == 0 || kitutil.Unmarshal(raw, &audio) != nil {
		return ""
	}
	return audio.Transcript
}

func chatLegacyFunction(raw []byte) *dto.FunctionResponse {
	var fn dto.FunctionResponse
	if len(raw) == 0 || kitutil.Unmarshal(raw, &fn) != nil || (strings.TrimSpace(fn.Name) == "" && fn.Arguments == "") {
		return nil
	}
	fn.Name = strings.TrimSpace(fn.Name)
	return &fn
}

func mergeLegacyChatCall(calls []dto.ToolCallRequest, legacy *dto.FunctionResponse) bool {
	for i := range calls {
		call := &calls[i].Function
		if call.Arguments != legacy.Arguments {
			continue
		}
		if strings.TrimSpace(call.Name) == "" && strings.TrimSpace(call.Arguments) != "" {
			// Keep the modern call ID when only the legacy mirror names it.
			call.Name = legacy.Name
		}
		if strings.TrimSpace(call.Name) == legacy.Name {
			return true
		}
	}
	return false
}

// Only a legacy/modern mirror can supply another call's missing name.
// Equal arguments alone cannot identify two parallel modern calls.
type chatToolNameCheck struct {
	legacyName, legacyArgs       string
	mirrored, needsName, missing bool
}

func (c *chatToolNameCheck) observeModern(name, args string) {
	name = strings.TrimSpace(name)
	if name == "" && strings.TrimSpace(args) != "" {
		if c.legacyName == "" || c.legacyArgs != args || c.needsName {
			c.missing = true
		}
		c.needsName = true
	} else if name != "" && c.legacyArgs == args && (c.legacyName == "" || c.legacyName == name) {
		c.mirrored = true
	}
}

func (c chatToolNameCheck) unresolved() bool {
	return c.missing || c.needsName && c.mirrored ||
		c.legacyName == "" && !c.mirrored && strings.TrimSpace(c.legacyArgs) != ""
}

func HasUnresolvedChatTools(resp *dto.OpenAITextResponse) bool {
	if resp == nil || len(resp.Choices) == 0 {
		return false
	}
	message := resp.Choices[0].Message
	var check chatToolNameCheck
	if fn := chatLegacyFunction(message.FunctionCall); fn != nil {
		check.legacyName, check.legacyArgs = fn.Name, fn.Arguments
	}
	for _, call := range message.ParseToolCalls() {
		check.observeModern(call.Function.Name, call.Function.Arguments)
	}
	return check.unresolved()
}

// Targets without a separate refusal field still need the visible response.
func visibleChatText(text string, refusal *string) string {
	if refusal != nil {
		return text + *refusal
	}
	return text
}

func ResponsesStatusFromChatFinishReason(finishReason string) (string, *dto.IncompleteDetails) {
	switch strings.TrimSpace(finishReason) {
	case chatFinishReasonLength:
		return "incomplete", &dto.IncompleteDetails{Reason: responsesIncompleteReasonMaxTokens}
	case chatFinishReasonContentFilter:
		return "incomplete", &dto.IncompleteDetails{Reason: responsesIncompleteReasonContentFilter}
	default:
		return "completed", nil
	}
}

func UsageFromChatUsage(src *dto.Usage) *dto.Usage {
	usage := &dto.Usage{}
	if src == nil {
		return usage
	}
	usage.UsageSemantic = src.UsageSemantic
	usage.UsageSource = src.UsageSource
	usage.BillingUsage = dto.CloneBillingUsage(src.BillingUsage)
	if usage.BillingUsage == nil {
		usage.BillingUsage = dto.NewOpenAIChatBillingUsage(src)
	}
	usage.Cost = src.Cost
	if src.PromptTokens != 0 {
		usage.PromptTokens = src.PromptTokens
		usage.InputTokens = src.PromptTokens
	}
	if src.CompletionTokens != 0 {
		usage.CompletionTokens = src.CompletionTokens
		usage.OutputTokens = src.CompletionTokens
	}
	if src.TotalTokens != 0 {
		usage.TotalTokens = src.TotalTokens
	} else {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	if src.PromptTokensDetails.CachedTokens != 0 ||
		src.PromptTokensDetails.ImageTokens != 0 ||
		src.PromptTokensDetails.AudioTokens != 0 ||
		src.PromptTokensDetails.CachedCreationTokens != 0 ||
		src.PromptTokensDetails.CacheWriteTokensDetails != nil || src.PromptTokensDetails.CacheWriteTokens != 0 ||
		src.PromptTokensDetails.TextTokens != 0 {
		details := src.PromptTokensDetails.Clone()
		usage.InputTokensDetails = &details
	}
	if src.CompletionTokenDetails.ReasoningTokens != 0 ||
		src.CompletionTokenDetails.TextTokens != 0 ||
		src.CompletionTokenDetails.AudioTokens != 0 ||
		src.CompletionTokenDetails.ImageTokens != 0 {
		usage.CompletionTokenDetails = src.CompletionTokenDetails
	}
	usage.ClaudeCacheCreation5mTokens = src.ClaudeCacheCreation5mTokens
	usage.ClaudeCacheCreation1hTokens = src.ClaudeCacheCreation1hTokens
	return usage
}

func responseOutputStatus(resp *dto.OpenAIResponsesResponse) string {
	if resp == nil || responseStatusString(resp) != "incomplete" {
		return "completed"
	}
	return "incomplete"
}

func responseStatusString(resp *dto.OpenAIResponsesResponse) string {
	if resp == nil || len(resp.Status) == 0 {
		return ""
	}
	var status string
	_ = kitutil.Unmarshal(resp.Status, &status)
	return strings.TrimSpace(status)
}

func chatToolCallToResponsesOutput(toolCall dto.ToolCallRequest, responseID string, index int, status string) (dto.ResponsesOutput, error) {
	callID := strings.TrimSpace(toolCall.ID)
	if callID == "" {
		callID = fmt.Sprintf("%s_call_%d", responseID, index)
	}
	if toolCall.Type == "" || toolCall.Type == "function" {
		return dto.ResponsesOutput{
			Type:      responsesOutputTypeFunctionCall,
			ID:        callID,
			Status:    status,
			CallId:    callID,
			Name:      toolCall.Function.Name,
			Arguments: chatArgumentsRawMessage(toolCall.Function.Arguments),
		}, nil
	}
	return dto.ResponsesOutput{
		Type:      toolCall.Type,
		ID:        callID,
		Status:    status,
		CallId:    callID,
		Arguments: toolCall.Custom,
	}, nil
}

func chatArgumentsRawMessage(arguments string) []byte {
	raw, err := kitutil.Marshal(arguments)
	if err != nil {
		return []byte(`""`)
	}
	return raw
}

func chatCreatedAt(created any) int {
	switch v := created.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case float32:
		return int(v)
	case string:
		if parsed := kitutil.String2Int(v); parsed != 0 {
			return parsed
		}
	}
	return int(time.Now().Unix())
}

func responsesStreamEvent(eventType string, payload dto.ResponsesStreamResponse) ChatToResponsesStreamEvent {
	payload.Type = eventType
	return ChatToResponsesStreamEvent{
		Type:    eventType,
		Payload: payload,
	}
}

func intPtr(v int) *int {
	return &v
}

func customToolInputFromArguments(arguments string) string {
	var value map[string]any
	if err := kitutil.UnmarshalJsonStr(arguments, &value); err != nil {
		return arguments
	}
	input, ok := value[convmeta.CustomToolInputArgument]
	if !ok {
		return arguments
	}
	if text, ok := input.(string); ok {
		return text
	}
	raw, err := kitutil.Marshal(input)
	if err != nil {
		return arguments
	}
	return string(raw)
}

func chatAnnotationsToResponses(raw []byte) []any {
	annotations := []any{}
	var items []map[string]any
	if kitutil.Unmarshal(raw, &items) != nil {
		return annotations
	}
	for _, item := range items {
		if item["type"] == "url_citation" {
			if citation, ok := item["url_citation"].(map[string]any); ok {
				citation["type"] = "url_citation"
				annotations = append(annotations, citation)
				continue
			}
		}
		annotations = append(annotations, item)
	}
	return annotations
}

func WebSearchOutput(queries []string, id string) dto.ResponsesOutput {
	action, _ := kitutil.Marshal(map[string]any{"type": "search", "queries": queries})
	return dto.ResponsesOutput{Type: "web_search_call", ID: id, Status: "completed", Action: action}
}
