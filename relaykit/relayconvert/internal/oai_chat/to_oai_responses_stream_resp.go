package oaichat

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	"github.com/tidwall/gjson"
)

type ChatToResponsesStreamEvent struct {
	Type    string
	Payload dto.ResponsesStreamResponse
}

type ChatToResponsesStreamState struct {
	*chatToResponsesStreamChoice
	Tools   *convmeta.ResponsesToolState
	hosted  []dto.ResponsesOutput
	ID      string
	Model   string
	Created int64
	Usage   *dto.Usage
	// DeferChoiceFinish keeps each choice's items open for trailing metadata.
	// Configure before the first chunk; ordinary Chat streams close immediately.
	DeferChoiceFinish bool

	status            string
	incompleteDetails *dto.IncompleteDetails
	sentCreated       bool
	finalized         bool
	unresolvedTools   bool
	nextOutputIndex   int
	nextTextID        int
	nextReasoningID   int
	nextToolID        int
	outputOrder       []chatToResponsesOutputRef
	choices           map[int]*chatToResponsesStreamChoice
	choiceOrder       []*chatToResponsesStreamChoice
}

// Keep builders behind a pointer: switching choices must never copy a live
// strings.Builder, and late annotations must return to the original choice.
type chatToResponsesStreamChoice struct {
	parts            []dto.ResponsesOutputContent
	finishedStatus   string
	textOutputIndex  int
	textStarted      bool
	textDone         bool
	textSegment      int
	textID           int
	closedMessages   []dto.ResponsesOutput
	reasoningIndex   int
	reasoningStarted bool
	reasoningDone    bool
	reasoningSegment int
	reasoningID      int
	closedReasonings []dto.ResponsesOutput
	toolsByIndex     map[int]*chatToResponsesStreamTool
	toolsByID        map[string]*chatToResponsesStreamTool
	text             strings.Builder
	reasoning        strings.Builder
}

type chatToResponsesStreamTool struct {
	Custom      bool
	Announced   bool
	ChatIndex   int
	OutputIndex int
	ID          string
	Name        string
	Arguments   strings.Builder
	DoneStatus  string
}

type chatToResponsesOutputRef struct {
	Kind      string
	ToolIndex int
	Tool      *chatToResponsesStreamTool
	Segment   int
	Choice    *chatToResponsesStreamChoice
}

func NewChatToResponsesStreamState(id string, model string) *ChatToResponsesStreamState {
	return &ChatToResponsesStreamState{
		chatToResponsesStreamChoice: newChatToResponsesStreamChoice(),
		ID:                          id,
		Model:                       model,
		Created:                     time.Now().Unix(),
		Usage:                       &dto.Usage{},
		status:                      "completed",
	}
}

func newChatToResponsesStreamChoice() *chatToResponsesStreamChoice {
	return &chatToResponsesStreamChoice{
		textOutputIndex: -1,
		reasoningIndex:  -1,
		toolsByIndex:    make(map[int]*chatToResponsesStreamTool),
		toolsByID:       make(map[string]*chatToResponsesStreamTool),
	}
}

func ChatCompletionsStreamChunkToResponsesEvents(chunk *dto.ChatCompletionsStreamResponse, state *ChatToResponsesStreamState) ([]ChatToResponsesStreamEvent, error) {
	if chunk == nil || state == nil || state.finalized {
		return nil, nil
	}
	if state.ID == "" {
		state.ID = chunk.Id
	}
	if state.Model == "" {
		state.Model = chunk.Model
	}
	if state.Created == 0 {
		state.Created = chunk.Created
	}
	if chunk.Usage != nil {
		state.Usage = UsageFromChatUsage(chunk.Usage)
	}

	events := state.ensureCreated()
	for _, choice := range chunk.Choices {
		text := choice.Delta.GetContentString() + chatAudioTranscript(choice.Delta.Audio)
		legacy := chatLegacyFunction(choice.Delta.FunctionCall)
		refusal := choice.Delta.Refusal
		hasRefusal := refusal != nil && *refusal != ""
		state.selectChoice(choice.Index)
		if state.DeferChoiceFinish {
			if state.finishedStatus != "" && (choice.Delta.GetReasoningContent() != "" || text != "" || hasRefusal || legacy != nil || len(choice.Delta.ToolCalls) > 0) {
				// Actual new output starts another segment. Annotation-only
				// chunks still belong to the finished, but not yet closed, one.
				events = append(events, state.doneChoiceEvents()...)
				state.finishedStatus = ""
			}
		}
		if choice.Delta.GetReasoningContent() != "" {
			events = append(events, state.appendReasoningDelta(choice.Delta.GetReasoningContent())...)
		}
		if text != "" {
			events = append(events, state.appendContentDelta("output_text", text)...)
		}

		for _, annotation := range chatAnnotationsToResponses(choice.Delta.Annotations) {
			// Refusals cannot carry citations. Do not invent an empty text
			// part when a provider attaches metadata to a refusal alone.
			if text == "" && (hasRefusal || !state.textDone && len(state.parts) > 0 && state.parts[len(state.parts)-1].Type == "refusal") {
				continue
			}
			events = append(events, state.startContent("output_text")...)
			contentIndex := len(state.parts) - 1
			part := &state.parts[contentIndex]
			index := len(part.Annotations)
			part.Annotations = append(part.Annotations, annotation)
			events = append(events, responsesStreamEvent("response.output_text.annotation.added", dto.ResponsesStreamResponse{
				OutputIndex: intPtr(state.textOutputIndex), ContentIndex: intPtr(contentIndex), ItemID: state.messageID(), AnnotationIndex: intPtr(index), Annotation: annotation,
			}))
		}
		if hasRefusal {
			events = append(events, state.appendContentDelta("refusal", *refusal)...)
		}
		toolCalls := choice.Delta.ToolCalls
		if legacy != nil {
			toolCalls = append([]dto.ToolCallResponse{{Index: intPtr(-1), Function: *legacy}}, toolCalls...)
		}
		for position, toolCall := range toolCalls {
			if legacy != nil {
				position--
			}
			toolEvents, err := state.appendToolCallDelta(position, toolCall)
			if err != nil {
				return nil, err
			}
			events = append(events, toolEvents...)
		}
		if choice.FinishReason != nil && strings.TrimSpace(*choice.FinishReason) != "" {
			state.applyFinishReason(*choice.FinishReason)
			if state.DeferChoiceFinish {
				state.finishedStatus = state.outputStatus()
			} else {
				events = append(events, state.doneChoiceEvents()...)
			}
		}
	}
	return events, nil
}

func (s *ChatToResponsesStreamState) selectChoice(index int) {
	if s.choices == nil {
		s.choices = make(map[int]*chatToResponsesStreamChoice)
	}
	choice := s.choices[index]
	if choice == nil {
		choice = newChatToResponsesStreamChoice()
		s.choices[index] = choice
		s.choiceOrder = append(s.choiceOrder, choice)
	}
	s.chatToResponsesStreamChoice = choice
}

func (s *ChatToResponsesStreamState) ensureCreated() []ChatToResponsesStreamEvent {
	if s.sentCreated {
		return nil
	}
	s.sentCreated = true
	return []ChatToResponsesStreamEvent{responsesStreamEvent(responsesEventCreated, dto.ResponsesStreamResponse{
		Type:     responsesEventCreated,
		Response: s.createdResponse(),
	})}
}

// Fail terminates the response without claiming that partial output completed.
// The failure snapshot retains the content and usage accumulated so far.
func (s *ChatToResponsesStreamState) Fail(code, message string) []ChatToResponsesStreamEvent {
	if s == nil || s.finalized {
		return nil
	}
	if code = strings.TrimSpace(code); code == "" {
		code = "server_error"
	}
	if message = strings.TrimSpace(message); message == "" {
		message = "upstream response stream failed"
	}
	s.status = "failed"
	s.incompleteDetails = nil
	events := s.ensureCreated()
	events = append(events, s.doneDeltaEvents()...)
	s.finalized = true
	response := s.finalResponse()
	response.Error = map[string]any{"code": code, "message": message}
	events = append(events, responsesStreamEvent("response.failed", dto.ResponsesStreamResponse{
		Type:     "response.failed",
		Response: response,
	}))
	return events
}

func FinalizeChatCompletionsStreamToResponses(state *ChatToResponsesStreamState) []ChatToResponsesStreamEvent {
	if state == nil || state.finalized {
		return nil
	}
	events := state.doneDeltaEvents()
	state.finalized = true
	resp := state.finalResponse()
	eventType := responsesEventCompleted
	if state.status == "incomplete" {
		eventType = responsesEventIncomplete
	}
	events = append(events, responsesStreamEvent(eventType, dto.ResponsesStreamResponse{
		Type:     eventType,
		Response: resp,
	}))
	return events
}

func (s *ChatToResponsesStreamState) UsageText() string {
	if s == nil {
		return ""
	}
	var text strings.Builder
	for _, ref := range s.outputOrder {
		if ref.Kind != "message" {
			continue
		}
		parts := ref.Choice.parts
		if ref.Segment < len(ref.Choice.closedMessages) {
			parts = ref.Choice.closedMessages[ref.Segment].Content
		}
		for _, part := range parts {
			text.WriteString(part.Text)
			text.WriteString(part.Refusal)
		}
	}
	return text.String()
}

func (s *ChatToResponsesStreamState) appendContentDelta(kind, delta string) []ChatToResponsesStreamEvent {
	events := s.startContent(kind)
	index := len(s.parts) - 1
	s.text.WriteString(delta)
	event := responsesEventOutputTextDelta
	if kind == "refusal" {
		event = responsesEventRefusalDelta
		s.parts[index].Refusal = s.text.String()
	} else {
		s.parts[index].Text = s.text.String()
	}
	events = append(events, responsesStreamEvent(event, dto.ResponsesStreamResponse{
		OutputIndex:  intPtr(s.textOutputIndex),
		ContentIndex: intPtr(index),
		Delta:        delta,
		ItemID:       s.messageID(),
	}))
	return events
}

func (s *ChatToResponsesStreamState) startContent(kind string) []ChatToResponsesStreamEvent {
	var events []ChatToResponsesStreamEvent
	if s.textDone {
		s.textSegment++
		s.textStarted = false
		s.textDone = false
		s.parts = nil
	}
	if !s.textStarted {
		s.textStarted = true
		s.textID = s.nextTextID
		s.nextTextID++
		s.textOutputIndex = s.nextIndex(chatToResponsesOutputRef{Kind: "message", Segment: s.textSegment})
		events = append(events, responsesStreamEvent(responsesEventOutputItemAdded, dto.ResponsesStreamResponse{
			Type:        responsesEventOutputItemAdded,
			OutputIndex: intPtr(s.textOutputIndex),
			Item: &dto.ResponsesOutput{
				Type:    responsesOutputTypeMessage,
				ID:      s.messageID(),
				Status:  "in_progress",
				Role:    "assistant",
				Content: []dto.ResponsesOutputContent{},
			},
		}))
	}
	if n := len(s.parts); n > 0 {
		if s.parts[n-1].Type == kind {
			return events
		}
		events = append(events, s.doneContent()...)
	}
	s.text.Reset()
	part := dto.ResponsesOutputContent{Type: kind}
	if kind == "output_text" {
		part.Annotations = []any{}
	}
	s.parts = append(s.parts, part)
	return append(events, responsesStreamEvent("response.content_part.added", dto.ResponsesStreamResponse{
		OutputIndex: intPtr(s.textOutputIndex), ContentIndex: intPtr(len(s.parts) - 1), ItemID: s.messageID(), Part: (*dto.ResponsesStreamPart)(&part),
	}))
}

func (s *ChatToResponsesStreamState) doneContent() []ChatToResponsesStreamEvent {
	index := len(s.parts) - 1
	part := &s.parts[index]
	payload := dto.ResponsesStreamResponse{
		OutputIndex: intPtr(s.textOutputIndex), ContentIndex: intPtr(index), ItemID: s.messageID(),
	}
	done := payload
	event := "response.output_text.done"
	if part.Type == "refusal" {
		event = "response.refusal.done"
		done.Refusal = part.Refusal
	} else {
		done.Text = part.Text
	}
	payload.Part = (*dto.ResponsesStreamPart)(part)
	return []ChatToResponsesStreamEvent{
		responsesStreamEvent(event, done),
		responsesStreamEvent("response.content_part.done", payload),
	}
}

func (s *ChatToResponsesStreamState) appendReasoningDelta(delta string) []ChatToResponsesStreamEvent {
	events := make([]ChatToResponsesStreamEvent, 0, 2)
	if s.reasoningDone {
		s.reasoningSegment++
		s.reasoningStarted = false
		s.reasoningDone = false
		s.reasoning.Reset()
	}
	if !s.reasoningStarted {
		s.reasoningStarted = true
		s.chatToResponsesStreamChoice.reasoningID = s.nextReasoningID
		s.nextReasoningID++
		s.reasoningIndex = s.nextIndex(chatToResponsesOutputRef{Kind: "reasoning", Segment: s.reasoningSegment})
		events = append(events, responsesStreamEvent(responsesEventOutputItemAdded, dto.ResponsesStreamResponse{
			Type:        responsesEventOutputItemAdded,
			OutputIndex: intPtr(s.reasoningIndex),
			Item: &dto.ResponsesOutput{
				Type:    responsesOutputTypeReasoning,
				ID:      s.reasoningID(),
				Status:  "in_progress",
				Content: []dto.ResponsesOutputContent{},
			},
		}))
	}
	s.reasoning.WriteString(delta)
	events = append(events, responsesStreamEvent(responsesEventReasoningSummaryDelta, dto.ResponsesStreamResponse{
		Type:         responsesEventReasoningSummaryDelta,
		OutputIndex:  intPtr(s.reasoningIndex),
		SummaryIndex: intPtr(0),
		Delta:        delta,
		ItemID:       s.reasoningID(),
	}))
	return events
}

func (s *ChatToResponsesStreamState) appendToolCallDelta(chatIndex int, toolCall dto.ToolCallResponse) ([]ChatToResponsesStreamEvent, error) {
	id := strings.TrimSpace(toolCall.ID)
	if toolCall.Index != nil {
		chatIndex = *toolCall.Index
	} else if id != "" {
		if known := s.toolsByID[id]; known != nil {
			chatIndex = known.ChatIndex
		} else if other := s.toolsByIndex[chatIndex]; other != nil && other.ID != "" && other.ID != id {
			for s.toolsByIndex[chatIndex] != nil {
				chatIndex++
			}
		}
	} else if chatIndex == 0 && len(s.toolsByIndex) == 1 {
		for index := range s.toolsByIndex {
			if index >= 0 {
				chatIndex = index
			}
		}
	}
	tool := s.toolsByIndex[chatIndex]
	if tool == nil || tool.DoneStatus != "" {
		tool = &chatToResponsesStreamTool{ChatIndex: chatIndex}
		s.toolsByIndex[chatIndex] = tool
	}
	if id != "" {
		if tool.ID != "" && tool.ID != id {
			return nil, fmt.Errorf("tool-call stream index %d changed id", chatIndex)
		}
		tool.ID = id
		s.toolsByID[id] = tool
	}
	name := dto.MergeChatToolName(tool.Name, toolCall.Function.Name)
	if tool.Announced && name != tool.Name {
		return nil, fmt.Errorf("tool-call stream index %d changed name after announcement", chatIndex)
	}
	tool.Name = name
	delta := toolCall.Function.Arguments
	tool.Arguments.WriteString(delta)
	// Names can span several chunks. Wait for the argument boundary and an
	// upstream ID before announcing. ID-less calls use a fallback at finish.
	if tool.ID == "" || tool.Name == "" || delta == "" {
		return nil, nil
	}
	if !tool.Announced && toolCall.Function.Name != "" && !gjson.Valid(tool.Arguments.String()) {
		// A provider can fragment both name and arguments in the same frame.
		// Wait for the next fragment before freezing the public tool name.
		return nil, nil
	}
	var events []ChatToResponsesStreamEvent
	if !tool.Announced {
		// Parallel calls may send their arguments in reverse order. Announce
		// earlier named slots first without reserving slots for placeholders.
		for _, earlier := range s.sortedTools() {
			if earlier == tool {
				break
			}
			if !earlier.Announced && earlier.DoneStatus == "" && earlier.ID != "" && earlier.Name != "" {
				if earlier.Arguments.Len() > 0 {
					return events, nil
				}
				events = append(events, s.emitToolDelta(earlier, "")...)
			}
		}
	}
	return append(events, s.emitToolDelta(tool, delta)...), nil
}

func (s *ChatToResponsesStreamState) emitToolDelta(tool *chatToResponsesStreamTool, delta string) []ChatToResponsesStreamEvent {
	var events []ChatToResponsesStreamEvent
	if !tool.Announced {
		tool.Announced = true
		tool.OutputIndex = s.nextIndex(chatToResponsesOutputRef{Kind: "tool", Tool: tool})
		if tool.ID == "" {
			tool.ID = fmt.Sprintf("%s_call_%d", s.ID, s.nextToolID)
		}
		s.nextToolID++
		tool.Custom = s.Tools.IsCustomTool(tool.Name)
		item := s.toolOutput(tool, "in_progress")
		if tool.Custom {
			item.Input = new(string)
		} else {
			item.Arguments = chatArgumentsRawMessage("")
		}
		events = append(events, responsesStreamEvent(responsesEventOutputItemAdded, dto.ResponsesStreamResponse{
			OutputIndex: intPtr(tool.OutputIndex), ItemID: tool.ID, Item: item,
		}))
		delta = tool.Arguments.String()
	}
	if !tool.Custom && delta != "" {
		events = append(events, responsesStreamEvent(responsesEventFunctionArgsDelta, dto.ResponsesStreamResponse{
			OutputIndex: intPtr(tool.OutputIndex), ItemID: tool.ID, Delta: delta,
		}))
	}
	return events
}

func (s *ChatToResponsesStreamState) doneDeltaEvents() []ChatToResponsesStreamEvent {
	if len(s.choiceOrder) == 0 {
		return s.doneChoiceEvents()
	}
	active := s.chatToResponsesStreamChoice
	var events []ChatToResponsesStreamEvent
	for _, choice := range s.choiceOrder {
		s.chatToResponsesStreamChoice = choice
		events = append(events, s.doneChoiceEvents()...)
	}
	s.chatToResponsesStreamChoice = active
	return events
}

func (s *ChatToResponsesStreamState) doneChoiceEvents() []ChatToResponsesStreamEvent {
	events := make([]ChatToResponsesStreamEvent, 0)
	// A later segment can reuse the same tool index.
	unresolved := s.chatToResponsesStreamChoice.hasUnresolvedTools()
	s.unresolvedTools = s.unresolvedTools || unresolved
	status := s.outputStatus()
	if s.finishedStatus != "" {
		// A failed tail must not change the upstream finish of another
		// choice whose item.done was deferred only for late metadata.
		status = s.finishedStatus
	}
	if s.textStarted && !s.textDone {
		s.textDone = true
		message := s.messageOutput(status)
		s.closedMessages = append(s.closedMessages, *message)
		events = append(events, s.doneContent()...)
		events = append(events, responsesStreamEvent(responsesEventOutputItemDone, dto.ResponsesStreamResponse{
			Type:        responsesEventOutputItemDone,
			OutputIndex: intPtr(s.textOutputIndex),
			Item:        message,
		}))
	}
	if s.reasoningStarted && !s.reasoningDone {
		s.reasoningDone = true
		reasoning := s.reasoningOutput(status)
		s.closedReasonings = append(s.closedReasonings, *reasoning)
		events = append(events, responsesStreamEvent(responsesEventReasoningSummaryDone, dto.ResponsesStreamResponse{
			Type:         responsesEventReasoningSummaryDone,
			OutputIndex:  intPtr(s.reasoningIndex),
			SummaryIndex: intPtr(0),
			ItemID:       s.reasoningID(),
			Part: &dto.ResponsesReasoningSummaryPart{
				Type: "summary_text",
				Text: s.reasoning.String(),
			},
		}))
		events = append(events, responsesStreamEvent(responsesEventOutputItemDone, dto.ResponsesStreamResponse{
			Type:        responsesEventOutputItemDone,
			OutputIndex: intPtr(s.reasoningIndex),
			Item:        reasoning,
		}))
	}
	for _, tool := range s.sortedTools() {
		if tool.DoneStatus != "" {
			continue
		}
		tool.DoneStatus = status
		if tool.Name == "" || (tool.ChatIndex == -1 && s.mergeLegacyTool(tool, !unresolved)) {
			continue
		}
		if !tool.Announced {
			events = append(events, s.emitToolDelta(tool, "")...)
		}

		if tool.Custom {
			input := customToolInputFromArguments(tool.Arguments.String())
			if input != "" {
				events = append(events, responsesStreamEvent("response.custom_tool_call_input.delta", dto.ResponsesStreamResponse{OutputIndex: intPtr(tool.OutputIndex), ItemID: tool.ID, Delta: input}))
			}
			events = append(events, responsesStreamEvent("response.custom_tool_call_input.done", dto.ResponsesStreamResponse{OutputIndex: intPtr(tool.OutputIndex), ItemID: tool.ID, Input: &input}))
		} else {
			events = append(events, responsesStreamEvent(responsesEventFunctionArgsDone, dto.ResponsesStreamResponse{
				Type:        responsesEventFunctionArgsDone,
				OutputIndex: intPtr(tool.OutputIndex),
				ItemID:      tool.ID,
				Arguments:   chatArgumentsRawMessage(tool.Arguments.String()),
			}))
		}
		events = append(events, responsesStreamEvent(responsesEventOutputItemDone, dto.ResponsesStreamResponse{
			Type:        responsesEventOutputItemDone,
			OutputIndex: intPtr(tool.OutputIndex),
			Item:        s.toolOutput(tool, status),
		}))
	}
	return events
}

func (s *ChatToResponsesStreamState) HasUnresolvedChatTools() bool {
	if s.unresolvedTools {
		return true
	}
	for _, choice := range s.choiceOrder {
		if choice.hasUnresolvedTools() {
			return true
		}
	}
	return false
}

func (choice *chatToResponsesStreamChoice) hasUnresolvedTools() bool {
	var check chatToolNameCheck
	if legacy := choice.toolsByIndex[-1]; legacy != nil && legacy.DoneStatus == "" {
		check.legacyName, check.legacyArgs = legacy.Name, legacy.Arguments.String()
	}
	for index, call := range choice.toolsByIndex {
		if index >= 0 && call.DoneStatus == "" {
			check.observeModern(call.Name, call.Arguments.String())
		}
	}
	return check.unresolved()
}

// Some gateways mirror the same call in both Chat APIs. Compare the full
// arguments at close so different chunk boundaries do not create two calls.
func (s *ChatToResponsesStreamState) mergeLegacyTool(legacy *chatToResponsesStreamTool, canSupplyName bool) bool {
	for index, call := range s.toolsByIndex {
		if index < 0 || call.DoneStatus != "" || call.Arguments.String() != legacy.Arguments.String() {
			continue
		}
		if canSupplyName && call.Name == "" && strings.TrimSpace(call.Arguments.String()) != "" {
			call.Name = legacy.Name
		}
		if call.Name == legacy.Name {
			return true
		}
	}
	return false
}

func (s *ChatToResponsesStreamState) applyFinishReason(finishReason string) {
	if status, details := ResponsesStatusFromChatFinishReason(finishReason); status != "" {
		s.status = status
		s.incompleteDetails = details
	}
}

func (s *ChatToResponsesStreamState) finalResponse() *dto.OpenAIResponsesResponse {
	output := make([]dto.ResponsesOutput, 0, len(s.outputOrder))
	// Text and reasoning were snapshotted by doneDeltaEvents. Keep their
	// emitted content and status even if later segments or a failure follow.
	for _, ref := range s.outputOrder {
		switch ref.Kind {
		case "message":
			output = append(output, ref.Choice.closedMessages[ref.Segment])
		case "reasoning":
			output = append(output, ref.Choice.closedReasonings[ref.Segment])
		case "hosted":
			output = append(output, s.hosted[ref.ToolIndex])
		case "tool":
			output = append(output, *s.toolOutput(ref.Tool, ref.Tool.DoneStatus))
		}
	}
	return &dto.OpenAIResponsesResponse{
		ID:                s.ID,
		Object:            "response",
		CreatedAt:         int(s.Created),
		Status:            []byte(fmt.Sprintf("%q", s.status)),
		IncompleteDetails: s.incompleteDetails,
		Model:             s.Model,
		Output:            output,
		Usage:             s.Usage,
	}
}

func (s *ChatToResponsesStreamState) createdResponse() *dto.OpenAIResponsesResponse {
	return &dto.OpenAIResponsesResponse{
		ID:        s.ID,
		Object:    "response",
		CreatedAt: int(s.Created),
		Status:    []byte(`"in_progress"`),
		Model:     s.Model,
		Output:    []dto.ResponsesOutput{},
	}
}

func (s *ChatToResponsesStreamState) nextIndex(ref chatToResponsesOutputRef) int {
	index := s.nextOutputIndex
	s.nextOutputIndex++
	ref.Choice = s.chatToResponsesStreamChoice
	s.outputOrder = append(s.outputOrder, ref)
	return index
}

func (s *ChatToResponsesStreamState) sortedTools() []*chatToResponsesStreamTool {
	indexes := make([]int, 0, len(s.toolsByIndex))
	for index := range s.toolsByIndex {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	tools := make([]*chatToResponsesStreamTool, 0, len(indexes))
	for _, index := range indexes {
		tools = append(tools, s.toolsByIndex[index])
	}
	return tools
}

func (s *ChatToResponsesStreamState) outputStatus() string {
	if s.status == "incomplete" || s.status == "failed" {
		return "incomplete"
	}
	return "completed"
}

func (s *ChatToResponsesStreamState) messageID() string {
	return fmt.Sprintf("%s_msg_%d", s.ID, s.textID)
}

func (s *ChatToResponsesStreamState) reasoningID() string {
	return fmt.Sprintf("%s_reasoning_%d", s.ID, s.chatToResponsesStreamChoice.reasoningID)
}

func (s *ChatToResponsesStreamState) messageOutput(status string) *dto.ResponsesOutput {
	return &dto.ResponsesOutput{
		Type:    responsesOutputTypeMessage,
		ID:      s.messageID(),
		Status:  status,
		Role:    "assistant",
		Content: s.parts,
	}
}

func (s *ChatToResponsesStreamState) reasoningOutput(status string) *dto.ResponsesOutput {
	return &dto.ResponsesOutput{
		Type:   responsesOutputTypeReasoning,
		ID:     s.reasoningID(),
		Status: status,
		Content: []dto.ResponsesOutputContent{
			{
				Type: "summary_text",
				Text: s.reasoning.String(),
			},
		},
	}
}

func (s *ChatToResponsesStreamState) toolOutput(tool *chatToResponsesStreamTool, status string) *dto.ResponsesOutput {
	namespace, name := s.Tools.ResponsesToolName(tool.Name)
	if tool.Custom {
		input := customToolInputFromArguments(tool.Arguments.String())
		return &dto.ResponsesOutput{Type: "custom_tool_call", ID: tool.ID, Status: status, CallId: tool.ID, Name: name, Namespace: namespace, Input: &input}
	}

	return &dto.ResponsesOutput{
		Type:      responsesOutputTypeFunctionCall,
		ID:        tool.ID,
		Status:    status,
		CallId:    tool.ID,
		Name:      name,
		Namespace: namespace,
		Arguments: chatArgumentsRawMessage(tool.Arguments.String()),
	}
}

// Emit one complete search item after Gemini's late grounding metadata arrives.
func (s *ChatToResponsesStreamState) AddWebSearch(queries []string) []ChatToResponsesStreamEvent {
	if s == nil || s.finalized || len(queries) == 0 {
		return nil
	}
	events := s.ensureCreated()
	item := WebSearchOutput(queries, fmt.Sprintf("ws_%s_%d", s.ID, len(s.hosted)))
	index := s.nextIndex(chatToResponsesOutputRef{Kind: "hosted", ToolIndex: len(s.hosted)})
	s.hosted = append(s.hosted, item)
	pending := item
	pending.Status = "in_progress"
	events = append(events, responsesStreamEvent(responsesEventOutputItemAdded, dto.ResponsesStreamResponse{OutputIndex: intPtr(index), Item: &pending}))
	for _, event := range []string{"response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed"} {
		events = append(events, responsesStreamEvent(event, dto.ResponsesStreamResponse{OutputIndex: intPtr(index), ItemID: item.ID}))
	}
	return append(events, responsesStreamEvent(responsesEventOutputItemDone, dto.ResponsesStreamResponse{OutputIndex: intPtr(index), Item: &item}))
}
