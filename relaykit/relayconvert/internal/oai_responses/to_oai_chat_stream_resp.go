package oairesponses

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/relaykit/dto"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

type ResponsesToChatStreamState struct {
	ID           string
	Model        string
	Created      int64
	IncludeUsage bool

	Usage *dto.Usage

	sentStart                  bool
	finalized                  bool
	textParts                  ResponsesTextParts
	openPart                   responsePart
	pendingParts               map[responsePart]int
	sawToolCall                bool
	hasSentReasoning           bool
	needsReasoningSummaryBreak bool
	tools                      responsesTools
	nextToolIndex              int
	usageText                  strings.Builder
}

type responsePart struct {
	index, part int
	kind        string
}

// ResponsesTextParts reconciles incremental deltas with cumulative done,
// item.done and terminal snapshots. Never replay or rewrite delivered text.
type ResponsesTextParts struct {
	parts      map[responsePart]*strings.Builder
	byID       map[string]int
	byCall     map[string]int
	byPosition map[int]int
	items      map[int]responseIdentity
	next       int
	contiguous int
	seenDeltas map[responseDelta]struct{}
	deferred   []dto.ResponsesStreamResponse
}

type responseIdentity struct {
	kind, id, call string
	order          int
	positioned     bool
}

type responseDelta struct {
	sequence         int64
	output, part     int
	kind, item, text string
}

// IsReplay filters retransmitted deltas within one response. Without an
// explicit sequence number, even identical fragments can be legitimate.
func (p *ResponsesTextParts) IsReplay(e *dto.ResponsesStreamResponse) bool {
	if e.SequenceNumber == nil || !strings.HasSuffix(e.Type, ".delta") || e.Delta == "" {
		return false
	}
	key := responseDelta{sequence: *e.SequenceNumber, output: -1, part: -1, kind: e.Type, item: e.ItemID, text: e.Delta}
	if e.OutputIndex != nil {
		key.output = *e.OutputIndex
	}
	if e.ContentIndex != nil {
		key.part = *e.ContentIndex
	} else if e.SummaryIndex != nil {
		key.part = *e.SummaryIndex
	}
	if p.seenDeltas == nil {
		p.seenDeltas = make(map[responseDelta]struct{})
	}
	if _, ok := p.seenDeltas[key]; ok {
		return true
	}
	p.seenDeltas[key] = struct{}{}
	return false
}

func eventOutputKind(event *dto.ResponsesStreamResponse) (string, string) {
	kind, call := responsesOutputTypeMessage, ""
	switch event.Type {
	case "response.content_part.done":
		if event.Part != nil && (event.Part.Type == "reasoning_text" || event.Part.Type == "summary_text") {
			kind = responsesOutputTypeReasoning
		}
	case responsesEventFunctionArgsDelta, responsesEventFunctionArgsDone:
		kind = responsesOutputTypeFunctionCall
	case responsesEventCustomToolInputDelta, responsesEventCustomToolInputDone:
		kind = responsesOutputTypeCustomToolCall
	case responsesEventReasoningSummaryDelta, responsesEventReasoningSummaryDone, responsesEventReasoningTextDelta, responsesEventReasoningTextDone, "response.reasoning_summary_part.done":
		kind = responsesOutputTypeReasoning
	}
	if event.Item != nil {
		kind, call = event.Item.Type, strings.TrimSpace(event.Item.CallId)
	}
	return kind, call
}

// An ID-only snapshot cannot be attached to one of several anonymous
// outputs yet. Wait for the terminal item list to supply the mapping.
func (p *ResponsesTextParts) DeferSnapshot(event *dto.ResponsesStreamResponse) bool {
	if event.OutputIndex != nil || !strings.HasSuffix(event.Type, ".done") || event.Type == responsesEventDone {
		return false
	}
	id := responseStreamEventItemID(event)
	if _, known := p.byID[id]; known || id == "" {
		return false
	}
	kind, call := eventOutputKind(event)
	if _, known := p.byCall[call]; known {
		return false
	}
	candidates := 0
	for _, item := range p.items {
		if item.id == "" && item.kind == kind && (call == "" || item.call == "") {
			candidates++
			if candidates > 1 {
				p.deferred = append(p.deferred, *event)
				return true
			}
		}
	}
	return false
}

func (p *ResponsesTextParts) ResolveSnapshots(response *dto.OpenAIResponsesResponse) []dto.ResponsesStreamResponse {
	return p.resolveSnapshots(response, nil)
}

func (p *ResponsesTextParts) resolveSnapshots(response *dto.OpenAIResponsesResponse, tools *responsesTools) []dto.ResponsesStreamResponse {
	pending := p.deferred
	p.deferred = nil
	if response != nil && len(p.items) > 0 && len(response.Output) >= len(p.items) {
		for i := range response.Output {
			if item := &response.Output[i]; item.ID != "" || item.CallId != "" {
				idx := p.TerminalIndex(i, item)
				if identity := p.items[idx]; !identity.positioned {
					identity.order = i
					p.items[idx] = identity
				}
			}
		}
	}
	// A sparse terminal may have shifted the positions. A snapshot extending
	// an existing part can only belong to a compatible anonymous slot.
	for i := range pending {
		event := &pending[i]
		id := responseStreamEventItemID(event)
		if _, known := p.byID[id]; known {
			continue
		}
		kind, call := eventOutputKind(event)
		if _, known := p.byCall[call]; known {
			p.EventIndex(event)
			continue
		}
		var position *int
		best := -1
		var args string
		if isResponsesToolOutputType(kind) {
			if event.Item != nil {
				args = event.Item.ArgumentsString()
			} else {
				args = doneToolArguments(event)
			}
		}
		for index, item := range p.items {
			if !item.positioned || item.kind != kind || item.id != "" || (call != "" && item.call != "") {
				continue
			}
			score := 0
			if args != "" {
				var prev *strings.Builder
				if tools != nil {
					if tool := tools.byIndex[index]; tool != nil {
						prev = &tool.args
					}
				} else if kind == responsesOutputTypeCustomToolCall {
					prev = p.parts[responsePart{index, 0, "custom_tool_call_input"}]
				} else {
					prev = p.parts[responsePart{index, 0, "function_call_arguments"}]
				}
				if prev != nil && strings.HasPrefix(args, prev.String()) {
					score = prev.Len()
				}
			}
			visitTextParts(event, func(part int, field, text string, _ bool) {
				prev := p.parts[responsePart{index, part, field}]
				if prev != nil && strings.HasPrefix(text, prev.String()) {
					score += prev.Len()
				}
			})
			if position == nil || score > best || (score == best && item.order < *position) {
				best, position = score, kitutil.GetPointer(item.order)
			}
		}
		if position != nil {
			p.resolve(position, kind, id, call, false)
		}
	}
	order := func(event *dto.ResponsesStreamResponse) int {
		if index, ok := p.byID[responseStreamEventItemID(event)]; ok {
			return p.items[index].order
		}
		return p.next
	}
	sort.SliceStable(pending, func(i, j int) bool { return order(&pending[i]) < order(&pending[j]) })
	return pending
}

// EventIndex identifies an output across deltas, item snapshots and terminal
// output. A sparse terminal array may have moved an item to a different slot.
func (p *ResponsesTextParts) EventIndex(event *dto.ResponsesStreamResponse) int {
	kind, call := eventOutputKind(event)
	return p.resolve(event.OutputIndex, kind, responseStreamEventItemID(event), call, false)
}

func (p *ResponsesTextParts) TerminalIndex(position int, item *dto.ResponsesOutput) int {
	return p.resolve(&position, item.Type, strings.TrimSpace(item.ID), strings.TrimSpace(item.CallId), true)
}

func (p *ResponsesTextParts) resolve(position *int, kind, id, call string, terminal bool) int {
	if p.byID == nil {
		p.byID = make(map[string]int)
		p.byCall = make(map[string]int)
		p.byPosition = make(map[int]int)
		p.items = make(map[int]responseIdentity)
	}
	index, known := p.byID[id]
	if !known && call != "" {
		index, known = p.byCall[call]
	}
	if !known && position != nil {
		index, known = p.byPosition[*position]
		if !known {
			if prev, ok := p.items[*position]; ok && !prev.positioned {
				index, known = *position, true
			}
		}
		if known {
			prev := p.items[index]
			known = prev.kind == kind && (prev.id == "" || id == "" || prev.id == id) &&
				(prev.call == "" || call == "" || prev.call == call)
		}
	}
	// Some providers switch from output_index to item_id without ever
	// sending both. Bind only a unique compatible anonymous output.
	if !known && position == nil {
		for i, prev := range p.items {
			if prev.kind != kind || (id != "" && prev.id != "") || (call != "" && prev.call != "") {
				continue
			}
			if known {
				known = false
				break
			}
			index, known = i, true
		}
	}
	if !known {
		index = p.next
		if position != nil {
			if _, occupied := p.items[*position]; !occupied {
				index = *position
			}
		}
		p.next = max(p.next, index+1)
		p.items[index] = responseIdentity{kind: kind, order: index}
	}
	item := p.items[index]
	if position != nil && !terminal {
		item.order, item.positioned = *position, true
		p.byPosition[*position] = index
		for {
			if _, ok := p.byPosition[p.contiguous]; !ok {
				break
			}
			p.contiguous++
		}
	} else if terminal && !item.positioned && (!known || *position > item.order) {
		item.order = *position
	}
	if id != "" {
		p.byID[id], item.id = index, id
	}
	if call != "" {
		p.byCall[call], item.call = index, call
	}
	p.items[index] = item
	return index
}

func (p *ResponsesTextParts) Append(index, part int, kind, text string, delta bool) string {
	if text == "" {
		return ""
	}
	if p.parts == nil {
		p.parts = make(map[responsePart]*strings.Builder)
	}
	key := responsePart{index, part, kind}
	b := p.parts[key]
	if b == nil {
		b = &strings.Builder{}
		p.parts[key] = b
	} else if !delta {
		var ok bool
		if text, ok = strings.CutPrefix(text, b.String()); !ok {
			return ""
		}
	}
	b.WriteString(text)
	return text
}

// Collect the same indexed parts for live conversion and buffered responses.
// A later snapshot only contributes the suffix missing from the current part.
func (p *ResponsesTextParts) collect(event *dto.ResponsesStreamResponse, index int, emit func(responsePart, string)) {
	visitTextParts(event, func(i int, kind, text string, delta bool) {
		if suffix := p.Append(index, i, kind, text, delta); suffix != "" && emit != nil {
			emit(responsePart{index, i, kind}, suffix)
		}
	})
}

func visitTextParts(event *dto.ResponsesStreamResponse, add func(int, string, string, bool)) {
	part := 0
	if event.ContentIndex != nil {
		part = *event.ContentIndex
	}
	delta := strings.HasSuffix(event.Type, ".delta")
	text := event.Text
	if delta {
		text = event.Delta
	}
	switch event.Type {
	case responsesEventOutputTextDelta, "response.output_text.done":
		add(part, "output_text", text, delta)
	case "response.refusal.delta", "response.refusal.done":
		if !delta {
			text = event.Refusal
		}
		add(part, "refusal", text, delta)
	case responsesEventReasoningSummaryDelta, responsesEventReasoningSummaryDone, responsesEventReasoningTextDelta, responsesEventReasoningTextDone:
		if event.SummaryIndex != nil {
			part = *event.SummaryIndex
		}
		add(part, "reasoning", text, delta)
	case "response.content_part.done":
		if c := event.Part; c != nil {
			switch c.Type {
			case "output_text", "text":
				add(part, "output_text", c.Text, false)
			case "refusal":
				add(part, "refusal", c.Refusal, false)
			case "reasoning_text", "summary_text":
				if event.SummaryIndex != nil {
					part = *event.SummaryIndex
				}
				add(part, "reasoning", c.Text, false)
			}
		}
	case "response.reasoning_summary_part.done":
		if event.SummaryIndex != nil {
			part = *event.SummaryIndex
		}
		if event.Part != nil {
			add(part, "reasoning", event.Part.Text, false)
		}
	case responsesEventOutputItemDone:
		item := event.Item
		if item == nil {
			return
		}
		switch item.Type {
		case responsesOutputTypeMessage:
			for i, c := range item.Content {
				switch c.Type {
				case "output_text", "text":
					add(i, "output_text", c.Text, false)
				case "refusal":
					add(i, "refusal", c.Refusal, false)
				}
			}
		case responsesOutputTypeReasoning:
			hasContent := false
			for i, c := range item.Content {
				if c.Text != "" {
					add(i, "reasoning", c.Text, false)
					hasContent = true
				}
			}
			if !hasContent {
				for i, c := range item.Summary {
					add(i, "reasoning", c.Text, false)
				}
			}
		}
	}
}

func doneToolArguments(event *dto.ResponsesStreamResponse) string {
	if event.Type == responsesEventCustomToolInputDone && event.Input != nil {
		return *event.Input
	}
	return dto.ResponsesArgumentsString(event.Arguments)
}

// Live and buffered conversion share one tool per logical output. Arguments
// can arrive before the upstream provides a callable name and a stable ID.
type responsesTools struct {
	byIndex map[int]*responsesStreamTool
	ordered []*responsesStreamTool
}

type responsesStreamTool struct {
	item        dto.ResponsesOutput
	outputIndex int
	args        strings.Builder
	index       int
	sent        bool
	sentBytes   int
}

func (ts *responsesTools) observe(index int, e *dto.ResponsesStreamResponse) *responsesStreamTool {
	if ts.byIndex == nil {
		ts.byIndex = make(map[int]*responsesStreamTool)
	}
	t := ts.byIndex[index]
	if t == nil {
		t = &responsesStreamTool{outputIndex: index}
		ts.byIndex[index] = t
		ts.ordered = append(ts.ordered, t)
	}
	if id := responseStreamEventItemID(e); id != "" {
		t.item.ID = id
	}
	var args string
	switch e.Type {
	case responsesEventFunctionArgsDelta, responsesEventCustomToolInputDelta:
		t.args.WriteString(e.Delta)
		return t
	case responsesEventFunctionArgsDone, responsesEventCustomToolInputDone:
		args = doneToolArguments(e)
	default:
		item := *e.Item
		if item.ID == "" {
			item.ID = t.item.ID
		}
		if strings.TrimSpace(item.Name) == "" {
			item.Name = t.item.Name
		}
		if t.sent || strings.TrimSpace(item.CallId) == "" {
			item.CallId = t.item.CallId
		}
		t.item = item
		args = item.ArgumentsString()
	}
	if suffix, ok := strings.CutPrefix(args, t.args.String()); ok {
		t.args.WriteString(suffix)
	}
	return t
}

func (ts *responsesTools) validate() error {
	for _, tool := range ts.ordered {
		if strings.TrimSpace(tool.item.Name) == "" {
			return errors.New("upstream Responses stream ended without a tool name")
		}
	}
	return nil
}

func NewResponsesToChatStreamState(model string, includeUsage bool) *ResponsesToChatStreamState {
	return &ResponsesToChatStreamState{
		Model:        model,
		Created:      time.Now().Unix(),
		IncludeUsage: includeUsage,
		Usage:        &dto.Usage{},
	}
}

func (p *ResponsesTextParts) sortedKeys() []responsePart {
	keys := make([]responsePart, 0, len(p.parts))
	for k := range p.parts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		left, right := keys[i], keys[j]
		if left.index != right.index {
			if l, r := p.items[left.index].order, p.items[right.index].order; l != r {
				return l < r
			}
			return left.index < right.index
		}
		if left.part != right.part {
			return left.part < right.part
		}
		return left.kind < right.kind
	})
	return keys
}

// WriteOrderedText reconstructs native output in protocol order. Token
// boundaries can differ if parts are counted in network arrival order.
func (p *ResponsesTextParts) WriteOrderedText(dst *strings.Builder) {
	for _, key := range p.sortedKeys() {
		dst.WriteString(p.parts[key].String())
	}
}

// WriteOutputText restricts a rejected native response to visible text.
// Do not estimate charges for reasoning or tool arguments on this path.
func (p *ResponsesTextParts) WriteOutputText(dst *strings.Builder) {
	for _, key := range p.sortedKeys() {
		if key.kind == "output_text" {
			dst.WriteString(p.parts[key].String())
		}
	}
}

// ChatBillingText matches the buffered message's field order. Call only after
// successful delivery, since the state contains every converted part.
func (s *ResponsesToChatStreamState) ChatBillingText() string {
	var text strings.Builder
	keys := s.textParts.sortedKeys()
	for _, kind := range []string{"reasoning", "output_text", "refusal"} {
		for _, key := range keys {
			if key.kind == kind {
				text.WriteString(s.textParts.parts[key].String())
			}
		}
	}
	for _, tool := range s.tools.ordered {
		text.WriteString(tool.args.String())
	}
	return text.String()
}

func (s *ResponsesToChatStreamState) UsageText() string {
	if s == nil {
		return ""
	}
	return s.usageText.String()
}

func ResponsesStreamEventToChatChunks(event *dto.ResponsesStreamResponse, state *ResponsesToChatStreamState) ([]dto.ChatCompletionsStreamResponse, error) {
	if event == nil || state == nil {
		return nil, nil
	}
	if failure := event.StreamError(); failure != nil {
		return nil, errors.New(failure.Message)
	}
	if state.textParts.IsReplay(event) || state.textParts.DeferSnapshot(event) {
		return nil, nil
	}

	switch event.Type {
	case responsesEventCreated:
		state.applyResponseMetadata(event.Response)
		return state.ensureStart(), nil
	case responsesEventReasoningSummaryDelta, responsesEventReasoningTextDelta, responsesEventReasoningSummaryDone, responsesEventReasoningTextDone,
		responsesEventOutputTextDelta, "response.output_text.done", "response.refusal.delta", "response.refusal.done",
		"response.content_part.done", "response.reasoning_summary_part.done":
		chunks := state.partChunks(event, state.textParts.EventIndex(event))
		if (event.Type == responsesEventReasoningSummaryDone || event.Type == responsesEventReasoningTextDone) && state.hasSentReasoning {
			state.needsReasoningSummaryBreak = true
		}
		return chunks, nil
	case responsesEventOutputItemAdded, responsesEventOutputItemDone:
		index := state.textParts.EventIndex(event)
		if event.Item != nil && isResponsesToolOutputType(event.Item.Type) {
			return state.toolDelta(state.tools.observe(index, event), false), nil
		}
		if event.Type == responsesEventOutputItemDone {
			return state.partChunks(event, index), nil
		}
		return nil, nil
	case responsesEventFunctionArgsDelta, responsesEventCustomToolInputDelta, responsesEventFunctionArgsDone, responsesEventCustomToolInputDone:
		return state.toolDelta(state.tools.observe(state.textParts.EventIndex(event), event), false), nil
	case responsesEventCompleted, responsesEventDone, responsesEventIncomplete:
		response := event.Response
		if event.Type == responsesEventIncomplete {
			response = ensureIncompleteResponse(response)
		}
		state.applyResponseMetadata(response)
		var chunks []dto.ChatCompletionsStreamResponse
		for _, snapshot := range state.textParts.resolveSnapshots(response, &state.tools) {
			more, err := ResponsesStreamEventToChatChunks(&snapshot, state)
			if err != nil {
				return nil, err
			}
			chunks = append(chunks, more...)
		}
		chunks = append(chunks, state.terminalOutputChunks(response)...)
		if err := state.tools.validate(); err != nil {
			return nil, err
		}
		chunks = append(chunks, state.finalize(response)...)
		return chunks, nil
	default:
		return nil, nil
	}
}

func FinalizeResponsesToChatStream(state *ResponsesToChatStreamState) []dto.ChatCompletionsStreamResponse {
	if state == nil || state.finalized {
		return nil
	}
	var chunks []dto.ChatCompletionsStreamResponse
	for _, snapshot := range state.textParts.resolveSnapshots(nil, &state.tools) {
		more, _ := ResponsesStreamEventToChatChunks(&snapshot, state)
		chunks = append(chunks, more...)
	}
	return append(chunks, state.finalize(nil)...)
}

func (s *ResponsesToChatStreamState) applyResponseMetadata(response *dto.OpenAIResponsesResponse) {
	if response == nil {
		return
	}
	if response.ID != "" && s.ID == "" {
		s.ID = response.ID
	}
	if response.Model != "" {
		s.Model = response.Model
	}
	if response.CreatedAt != 0 {
		s.Created = int64(response.CreatedAt)
	}
	if response.Usage != nil {
		s.Usage = UsageFromResponsesUsage(response.Usage)
	}
}

func (s *ResponsesToChatStreamState) ensureStart() []dto.ChatCompletionsStreamResponse {
	if s.sentStart {
		return nil
	}
	s.sentStart = true
	return []dto.ChatCompletionsStreamResponse{s.makeChunk(dto.ChatCompletionsStreamResponseChoiceDelta{
		Role:    "assistant",
		Content: kitutil.GetPointer(""),
	}, nil)}
}

func (s *ResponsesToChatStreamState) textDelta(delta string) []dto.ChatCompletionsStreamResponse {
	if delta == "" {
		return nil
	}
	s.usageText.WriteString(delta)
	chunks := s.ensureStart()
	chunks = append(chunks, s.makeChunk(dto.ChatCompletionsStreamResponseChoiceDelta{
		Content: &delta,
	}, nil))
	return chunks
}

func (s *ResponsesToChatStreamState) partChunks(event *dto.ResponsesStreamResponse, index int) []dto.ChatCompletionsStreamResponse {
	var chunks []dto.ChatCompletionsStreamResponse
	item := s.textParts.items[index]
	// A snapshot can arrive before an earlier output. Once a gap appears,
	// keep the unsent suffixes in the same buffers used for reconciliation.
	gap := item.positioned && item.order >= s.textParts.contiguous
	unplaced := !item.positioned && item.id != ""
	delta := strings.HasSuffix(event.Type, ".delta")
	s.textParts.collect(event, index, func(key responsePart, text string) {
		previous := responsePart{index, key.part - 1, key.kind}
		partGap := key.part > 0 && s.textParts.parts[previous] == nil
		// A previous delta can still get a suffix in a later done event.
		interleaved := s.openPart.kind == key.kind && s.openPart != key
		if gap || unplaced || partGap || interleaved || s.pendingParts != nil {
			if s.pendingParts == nil {
				s.pendingParts = make(map[responsePart]int)
			}
			if _, pending := s.pendingParts[key]; !pending {
				s.pendingParts[key] = s.textParts.parts[key].Len() - len(text)
			}
			return
		}
		chunks = append(chunks, s.emitPart(key.kind, text)...)
		if delta {
			s.openPart = key
		}
	})
	if !delta && s.openPart.index == index {
		s.openPart = responsePart{}
	}
	return chunks
}

func (s *ResponsesToChatStreamState) emitPart(kind, text string) []dto.ChatCompletionsStreamResponse {
	switch kind {
	case "reasoning":
		return s.reasoningDelta(text)
	case "refusal":
		s.usageText.WriteString(text)
		return append(s.ensureStart(), s.makeChunk(dto.ChatCompletionsStreamResponseChoiceDelta{Refusal: &text}, nil))
	default:
		return s.textDelta(text)
	}
}

func (s *ResponsesToChatStreamState) terminalOutputChunks(response *dto.OpenAIResponsesResponse) []dto.ChatCompletionsStreamResponse {
	if s == nil || response == nil || len(response.Output) == 0 {
		return nil
	}

	var chunks []dto.ChatCompletionsStreamResponse
	for i := range response.Output {
		out := &response.Output[i]
		index := s.textParts.TerminalIndex(i, out)
		event := &dto.ResponsesStreamResponse{Type: responsesEventOutputItemDone, Item: out}
		switch {
		case out.Type == responsesOutputTypeMessage || out.Type == responsesOutputTypeReasoning:
			chunks = append(chunks, s.partChunks(event, index)...)
		case isResponsesToolOutputType(out.Type):
			chunks = append(chunks, s.toolDelta(s.tools.observe(index, event), true)...)
		}
	}
	return chunks
}

func (s *ResponsesToChatStreamState) reasoningDelta(delta string) []dto.ChatCompletionsStreamResponse {
	if delta == "" {
		return nil
	}
	if s.needsReasoningSummaryBreak {
		if strings.HasPrefix(delta, "\n\n") {
			s.needsReasoningSummaryBreak = false
		} else if strings.HasPrefix(delta, "\n") {
			delta = "\n" + delta
			s.needsReasoningSummaryBreak = false
		} else {
			delta = "\n\n" + delta
			s.needsReasoningSummaryBreak = false
		}
	}
	s.usageText.WriteString(delta)
	chunks := s.ensureStart()
	chunks = append(chunks, s.makeChunk(dto.ChatCompletionsStreamResponseChoiceDelta{
		ReasoningContent: &delta,
	}, nil))
	s.hasSentReasoning = true
	return chunks
}

func (s *ResponsesToChatStreamState) toolDelta(tool *responsesStreamTool, final bool) []dto.ChatCompletionsStreamResponse {
	name, id := strings.TrimSpace(tool.item.Name), strings.TrimSpace(tool.item.CallId)
	if !final && (name == "" || id == "") {
		return nil
	}
	if id == "" {
		id = strings.TrimSpace(tool.item.ID)
		if id == "" {
			id = fmt.Sprintf("call_output_%d", tool.outputIndex)
		}
	}
	if tool.sent && tool.sentBytes == tool.args.Len() {
		return nil
	}
	if !tool.sent {
		tool.index = s.nextToolIndex
		s.nextToolIndex++
	} else {
		name = ""
	}
	args := tool.args.String()[tool.sentBytes:]
	tool.sentBytes = tool.args.Len()
	tool.sent = true
	call := dto.ToolCallResponse{ID: id, Type: "function", Function: dto.FunctionResponse{Name: name, Arguments: args}}
	call.SetIndex(tool.index)
	s.usageText.WriteString(args)
	s.usageText.WriteString(name)
	s.sawToolCall = true
	return append(s.ensureStart(), s.makeChunk(dto.ChatCompletionsStreamResponseChoiceDelta{
		ToolCalls: []dto.ToolCallResponse{call},
	}, nil))
}

func (s *ResponsesToChatStreamState) finalize(response *dto.OpenAIResponsesResponse) []dto.ChatCompletionsStreamResponse {
	if s.finalized {
		return nil
	}
	s.finalized = true

	var chunks []dto.ChatCompletionsStreamResponse
	if s.pendingParts != nil {
		for _, key := range s.textParts.sortedKeys() {
			if offset, ok := s.pendingParts[key]; ok {
				chunks = append(chunks, s.emitPart(key.kind, s.textParts.parts[key].String()[offset:])...)
			}
		}
		s.pendingParts = nil
	}
	chunks = append(chunks, s.flushAllPendingTools()...)
	chunks = append(chunks, s.ensureStart()...)

	finishReason := "stop"
	if mappedReason, ok := ResponsesFinishReasonFromStatus(response); ok {
		finishReason = mappedReason
	} else if s.sawToolCall {
		finishReason = "tool_calls"
	}
	chunks = append(chunks, s.makeChunk(dto.ChatCompletionsStreamResponseChoiceDelta{}, &finishReason))
	if s.IncludeUsage && s.Usage != nil {
		chunks = append(chunks, dto.ChatCompletionsStreamResponse{
			Id:      s.ID,
			Object:  "chat.completion.chunk",
			Created: s.Created,
			Model:   s.Model,
			Choices: make([]dto.ChatCompletionsStreamResponseChoice, 0),
			Usage:   s.Usage,
		})
	}
	return chunks
}

func (s *ResponsesToChatStreamState) flushAllPendingTools() []dto.ChatCompletionsStreamResponse {
	var chunks []dto.ChatCompletionsStreamResponse
	for _, tool := range s.tools.ordered {
		chunks = append(chunks, s.toolDelta(tool, true)...)
	}
	return chunks
}

func (s *ResponsesToChatStreamState) makeChunk(delta dto.ChatCompletionsStreamResponseChoiceDelta, finishReason *string) dto.ChatCompletionsStreamResponse {
	return dto.ChatCompletionsStreamResponse{
		Id:      s.ID,
		Object:  "chat.completion.chunk",
		Created: s.Created,
		Model:   s.Model,
		Choices: []dto.ChatCompletionsStreamResponseChoice{
			{
				Index:        0,
				Delta:        delta,
				FinishReason: finishReason,
			},
		},
	}
}

type ResponsesBufferedAccumulator struct {
	finalized bool
	textParts ResponsesTextParts
	tools     responsesTools
}

func NewResponsesBufferedAccumulator() *ResponsesBufferedAccumulator {
	return &ResponsesBufferedAccumulator{}
}

func (a *ResponsesBufferedAccumulator) ProcessEvent(event *dto.ResponsesStreamResponse) {
	if a == nil || event == nil || a.textParts.IsReplay(event) || a.textParts.DeferSnapshot(event) {
		return
	}
	switch event.Type {
	case responsesEventOutputItemAdded, responsesEventOutputItemDone:
		index := a.textParts.EventIndex(event)
		if event.Item != nil && isResponsesToolOutputType(event.Item.Type) {
			a.tools.observe(index, event)
		} else {
			a.textParts.collect(event, index, nil)
		}
	case responsesEventFunctionArgsDelta, responsesEventCustomToolInputDelta, responsesEventFunctionArgsDone, responsesEventCustomToolInputDone:
		a.tools.observe(a.textParts.EventIndex(event), event)
	case responsesEventReasoningSummaryDelta, responsesEventReasoningTextDelta, responsesEventReasoningSummaryDone, responsesEventReasoningTextDone,
		responsesEventOutputTextDelta, "response.output_text.done", "response.refusal.delta", "response.refusal.done",
		"response.content_part.done", "response.reasoning_summary_part.done":
		a.textParts.collect(event, a.textParts.EventIndex(event), nil)
	}
}

func (a *ResponsesBufferedAccumulator) SupplementResponseOutput(resp *dto.OpenAIResponsesResponse) error {
	if a == nil || resp == nil {
		return nil
	}
	if a.finalized {
		return a.tools.validate()
	}
	a.finalized = true
	for _, snapshot := range a.textParts.resolveSnapshots(resp, &a.tools) {
		a.ProcessEvent(&snapshot)
	}
	// Terminal output can be sparse. Preserve tools and provider-specific
	// items, then project the reconciled parts into the single Chat message.
	var other []dto.ResponsesOutput
	for i := range resp.Output {
		item := &resp.Output[i]
		index := a.textParts.TerminalIndex(i, item)
		event := &dto.ResponsesStreamResponse{Type: responsesEventOutputItemDone, Item: item}
		switch {
		case item.Type == responsesOutputTypeMessage || item.Type == responsesOutputTypeReasoning:
			a.textParts.collect(event, index, nil)
		case isResponsesToolOutputType(item.Type):
			a.tools.observe(index, event)
		default:
			other = append(other, *item)
		}
	}
	resp.Output = append(other, a.BuildOutput()...)
	return a.tools.validate()
}

func (a *ResponsesBufferedAccumulator) BuildOutput() []dto.ResponsesOutput {
	if a == nil {
		return nil
	}
	out := make([]dto.ResponsesOutput, 0, 2+len(a.tools.ordered))
	keys := a.textParts.sortedKeys()
	var message, reasoning []dto.ResponsesOutputContent
	for _, k := range keys {
		text := a.textParts.parts[k].String()
		switch k.kind {
		case "reasoning":
			reasoning = append(reasoning, dto.ResponsesOutputContent{Type: "reasoning_text", Text: text})
		case "refusal":
			message = append(message, dto.ResponsesOutputContent{Type: "refusal", Refusal: text})
		default:
			message = append(message, dto.ResponsesOutputContent{Type: "output_text", Text: text})
		}
	}
	if len(reasoning) > 0 {
		out = append(out, dto.ResponsesOutput{Type: responsesOutputTypeReasoning, Content: reasoning})
	}
	for _, tool := range a.tools.ordered {
		item := tool.item
		if item.Type == responsesOutputTypeCustomToolCall {
			item.Input = kitutil.GetPointer(tool.args.String())
		} else {
			item.Arguments, _ = kitutil.Marshal(tool.args.String())
		}
		out = append(out, item)
	}
	if len(message) > 0 {
		out = append(out, dto.ResponsesOutput{Type: responsesOutputTypeMessage, Role: "assistant", Content: message})
	}
	return out
}
