package openai

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type chatStreamUsage struct {
	hasOutput    bool
	interrupted  bool
	controls     []string
	seenControls map[chatControl]bool
	fields       map[string]json.RawMessage
	counts       chatTokenCounts
	cached       int // Some providers report cache hits outside usage.
}

type chatToolCall struct {
	index     int
	choice    int
	id        string
	name      string
	arguments strings.Builder
}

type chatChoiceTools struct {
	byIndex map[int]*chatToolCall
	byID    map[string]*chatToolCall
	next    int
}

type chatToolCalls struct {
	byChoice map[int]*chatChoiceTools
	order    []*chatToolCall
}

// Some compatible servers omit index on ID-bearing deltas. Bind the ID to
// its slot once, even when later frames contain just one of several calls.
func (calls *chatToolCalls) resolve(choice, position int, index *int, id string) *chatToolCall {
	if calls.byChoice == nil {
		calls.byChoice = make(map[int]*chatChoiceTools)
	}
	slots := calls.byChoice[choice]
	if slots == nil {
		slots = &chatChoiceTools{byIndex: make(map[int]*chatToolCall), byID: make(map[string]*chatToolCall)}
		calls.byChoice[choice] = slots
	}
	id = strings.TrimSpace(id)
	if index != nil {
		position = *index
	} else if id != "" {
		if known := slots.byID[id]; known != nil {
			return known
		}
		if other := slots.byIndex[position]; other != nil && other.id != "" && other.id != id {
			for slots.byIndex[slots.next] != nil {
				slots.next++
			}
			position = slots.next
		}
	} else if position == 0 && slots.byIndex[0] == nil {
		var only *chatToolCall
		for i, call := range slots.byIndex {
			if i < 0 {
				continue
			}
			if only != nil {
				only = nil
				break
			}
			only = call
		}
		if only != nil {
			return only
		}
	}
	call := slots.byIndex[position]
	if call == nil {
		call = &chatToolCall{choice: choice, index: position}
		slots.byIndex[position] = call
		calls.order = append(calls.order, call)
	}
	if id != "" {
		call.id = id
		slots.byID[id] = call
	}
	return call
}

type chatStreamOutput struct {
	finished                             bool
	text, transcript, refusal, reasoning strings.Builder
	tools                                chatToolCalls
}

// Reassemble interleaved arguments before tokenization. ID-only placeholders
// participate in routing but never add a tool surcharge.
func (o *chatStreamOutput) billingText() (string, int) {
	if len(o.tools.order) == 0 && o.transcript.Len()+o.refusal.Len()+o.reasoning.Len() == 0 {
		return o.text.String(), 0
	}
	count := 0
	var text strings.Builder
	text.WriteString(o.text.String())
	text.WriteString(o.transcript.String())
	text.WriteString(o.refusal.String())
	text.WriteString(o.reasoning.String())
	for _, call := range o.tools.order {
		if call.name == "" {
			continue
		}
		if call.index == -1 && o.tools.hasModernEquivalent(call) {
			continue
		}
		text.WriteString(call.name)
		text.WriteString(call.arguments.String())
		count++
	}
	return text.String(), count
}

func (calls *chatToolCalls) hasModernEquivalent(legacy *chatToolCall) bool {
	for index, call := range calls.byChoice[legacy.choice].byIndex {
		if index >= 0 && legacy.name == call.name && legacy.arguments.String() == call.arguments.String() {
			return true
		}
	}
	return false
}

// Collect billable text and decide whether a choice contains a real payload
// together. Empty placeholders must not incur tool overhead or commit a retry.
func chatChoicePayload(choice gjson.Result, output *chatStreamOutput) bool {
	reason := choice.Get("finish_reason").Str
	has := reason == "content_filter"
	collect := output != nil
	if !collect {
		output = &chatStreamOutput{}
	} else if reason != "" {
		output.finished = true
	}
	write := func(dst *strings.Builder, s string) {
		if s != "" {
			has = true
			if collect {
				dst.WriteString(s)
			}
		}
	}
	write(&output.text, choice.Get("text").Str)
	delta := choice.Get("delta")
	if !delta.IsObject() {
		delta = choice.Get("message")
	}
	content := delta.Get("content")
	write(&output.text, content.Str)
	if content.IsArray() {
		content.ForEach(func(_, p gjson.Result) bool {
			write(&output.text, p.Str)
			write(&output.text, p.Get("text").Str)
			write(&output.refusal, p.Get("refusal").Str)
			has = has || hasChatImage(p)
			return true
		})
	}
	if reasoning := delta.Get("reasoning_content").Str; reasoning != "" {
		write(&output.reasoning, reasoning)
	} else {
		write(&output.reasoning, delta.Get("reasoning").Str)
	}
	write(&output.refusal, delta.Get("refusal").Str)
	write(&output.transcript, delta.Get("audio.transcript").Str)
	has = has || strings.TrimSpace(delta.Get("audio.data").Str) != ""
	if images := delta.Get("images"); images.IsArray() {
		images.ForEach(func(_, image gjson.Result) bool {
			has = has || hasChatImage(image)
			return !has
		})
	}
	addTool := func(position int, tool, function gjson.Result) {
		name, args := strings.TrimSpace(function.Get("name").Str), function.Get("arguments").Str
		// A fragment has no usable tool identity until a name arrives.
		has = has || name != ""
		if !collect {
			return
		}
		id := strings.TrimSpace(tool.Get("id").Str)
		if id == "" && name == "" && args == "" {
			return
		}
		var index *int
		if raw := tool.Get("index"); raw.Type == gjson.Number {
			n := int(raw.Int())
			index = &n
		}
		call := output.tools.resolve(int(choice.Get("index").Int()), position, index, id)
		call.name = dto.MergeChatToolName(call.name, name)
		call.arguments.WriteString(args)
	}
	if legacy := delta.Get("function_call"); legacy.IsObject() {
		addTool(-1, gjson.Result{}, legacy)
	}
	if calls := delta.Get("tool_calls"); calls.IsArray() {
		calls.ForEach(func(position, call gjson.Result) bool {
			addTool(int(position.Int()), call, call.Get("function"))
			return true
		})
	}
	return has
}

func hasChatImage(image gjson.Result) bool {
	for _, field := range []string{"image_url.url", "image_url", "url", "b64_json", "data"} {
		if strings.TrimSpace(image.Get(field).Str) != "" {
			return true
		}
	}
	return strings.TrimSpace(image.Str) != ""
}

type chatControl struct {
	index  int64
	kind   string
	toolID string
}

func (s *chatStreamUsage) acceptChoice(frame string) bool {
	if s.hasOutput {
		return true
	}
	keep := false
	gjson.Get(frame, "choices").ForEach(func(_, choice gjson.Result) bool {
		if chatChoicePayload(choice, nil) {
			s.hasOutput = true
			return false
		}
		remember := func(kind, toolID string) {
			if s.seenControls == nil {
				s.seenControls = make(map[chatControl]bool)
			}
			key := chatControl{choice.Get("index").Int(), kind, toolID}
			if !s.seenControls[key] {
				s.seenControls[key] = true
				keep = true
			}
		}
		if choice.Get("delta.role").Str != "" {
			remember("role", "")
		}
		if choice.Get("finish_reason").Str != "" {
			remember("finish", "")
		}
		if choice.Get("delta.function_call.arguments").Str != "" {
			keep = true
		}
		if calls := choice.Get("delta.tool_calls"); calls.IsArray() {
			calls.ForEach(func(_, call gjson.Result) bool {
				// Argument deltas are ordered data, even if two are identical.
				if call.Get("function.arguments").Str != "" {
					keep = true
				}
				if id := strings.TrimSpace(call.Get("id").Str); id != "" {
					remember("tool", id)
				}
				return true
			})
		}
		return true
	})
	if !s.hasOutput && keep {
		s.controls = append(s.controls, frame)
	}
	return s.hasOutput
}

func (s *chatStreamUsage) takeControls() []string {
	frames := s.controls
	s.controls, s.seenControls = nil, nil
	return frames
}

// nil means unknown. Never put an estimate into a running snapshot.
type chatTokenCounts struct {
	prompt, completion, total *int
}

func (n chatTokenCounts) explicitZeroCounts() bool {
	return n.total != nil && *n.total > 0 && n.prompt != nil && *n.prompt == 0 && n.completion != nil && *n.completion == 0
}

// A wholly zero trailer must not erase a positive cumulative report.
// A partial update can still explicitly reset an individual count.
func (n chatTokenCounts) isZeroTrailer() bool {
	if n.prompt != nil && *n.prompt != 0 || n.completion != nil && *n.completion != 0 {
		return false
	}
	if n.total == nil && (n.prompt == nil || n.completion == nil) || n.total != nil && *n.total != 0 {
		return false
	}
	return true
}

func (n chatTokenCounts) merge(previous chatTokenCounts) chatTokenCounts {
	switch {
	case n.prompt == nil && n.completion == nil && n.total == nil:
		return previous
	case n.prompt == nil && n.completion == nil && previous.explicitZeroCounts():
		// A total-only trailer cannot resolve a conflict with two reported zeros.
		n.prompt, n.completion = previous.prompt, previous.completion
	case n.prompt == nil && n.completion == nil:
		// Only the total changed. The prompt of a chat request is normally
		// fixed; use a known completion instead if there is no usable prompt.
		if previous.prompt != nil && *previous.prompt <= *n.total {
			n.prompt = previous.prompt
		} else if previous.completion != nil && *previous.completion <= *n.total {
			n.completion = previous.completion
		}
	case n.total == nil:
		// A new component supersedes the old total. Prefer the other
		// component; use an earlier total only if it is all we have.
		if n.prompt == nil {
			n.prompt = previous.prompt
		}
		if n.completion == nil {
			n.completion = previous.completion
		}
		if n.prompt == nil || n.completion == nil {
			if t := previous.total; t != nil && (n.prompt == nil || *t >= *n.prompt) && (n.completion == nil || *t >= *n.completion) {
				n.total = t
			}
		}
	}
	// Any pair from the new snapshot determines the third, even if the
	// previous snapshot explicitly reported a different value for it.
	switch {
	case n.total == nil && n.prompt != nil && n.completion != nil:
		total := *n.prompt + *n.completion
		n.total = &total
	case n.prompt == nil && n.total != nil && n.completion != nil && *n.total >= *n.completion:
		prompt := *n.total - *n.completion
		n.prompt = &prompt
	case n.completion == nil && n.total != nil && n.prompt != nil && *n.total >= *n.prompt:
		completion := *n.total - *n.prompt
		n.completion = &completion
	}
	return n
}

// Complete a copy only. A later cumulative report can still supply either
// counter, including zero. Cache reads/writes overlap the modality counts.
func (n chatTokenCounts) withDetails(in dto.InputTokenDetails, out dto.OutputTokenDetails) chatTokenCounts {
	if n.prompt != nil && n.completion != nil || n.total != nil && *n.total == 0 {
		return n
	}
	input, output := chatDetailCounts(in, out)
	if n.total != nil && *n.total > 0 && (input > 0 || output > 0) {
		// The output breakdown is a lower bound. Price the balance as input.
		output = min(output, *n.total)
		input = *n.total - output
	}
	if n.prompt == nil && input > 0 {
		n.prompt = &input
	}
	if n.completion == nil && output > 0 {
		n.completion = &output
	}
	return n
}

func chatDetailCounts(in dto.InputTokenDetails, out dto.OutputTokenDetails) (int, int) {
	input := max(in.TextTokens+in.ImageTokens+in.AudioTokens, in.CachedTokens+in.CacheCreationTokensTotal())
	output := out.TextTokens + out.ImageTokens + out.AudioTokens + out.ReasoningTokens
	return input, output
}

// Keep the latest reported value of each field, not a sum of snapshots.
// Raw values distinguish absent/null from zero and preserve provider extensions.
func (s *chatStreamUsage) observe(raw gjson.Result) error {
	return s.observeChatUsage(raw, true)
}

func (s *chatStreamUsage) observeChatUsage(raw gjson.Result, allowAliases bool) error {
	var incoming map[string]json.RawMessage
	if err := common.UnmarshalJsonStr(raw.Raw, &incoming); err != nil {
		return err
	}
	if allowAliases {
		if err := relaycommon.NormalizeUsageAliases(incoming, true); err != nil {
			return err
		}
	} else {
		// Before any output a rejection can only report native Chat counters.
		// In particular, a total alone must not be repriced as output tokens.
		delete(incoming, "input_tokens")
		delete(incoming, "output_tokens")
		delete(incoming, "input_tokens_details")
		delete(incoming, "output_tokens_details")
	}
	take := func(key string) (*int, error) {
		raw := incoming[key]
		delete(incoming, key)
		if len(raw) == 0 {
			return nil, nil
		}
		var value *int
		err := common.Unmarshal(raw, &value)
		return value, err
	}
	var n chatTokenCounts
	var err error
	if n.prompt, err = take("prompt_tokens"); err != nil {
		return err
	}
	if n.completion, err = take("completion_tokens"); err != nil {
		return err
	}
	if n.total, err = take("total_tokens"); err != nil {
		return err
	}
	if n.isZeroTrailer() && s.fields != nil {
		// Include prior detail-only reports in the check, without applying
		// any outer cache hint from this rejection.
		prior := *s
		prior.cached = 0
		if usage, _, err := prior.reportedUsage(nil); err == nil && dto.HasOpenAIUsageTokens(usage) {
			return nil
		}
	}
	s.counts = n.merge(s.counts)
	if s.fields == nil {
		s.fields = make(map[string]json.RawMessage)
	}
	for key, value := range incoming {
		if string(value) == "null" {
			continue
		}
		if old := s.fields[key]; strings.HasSuffix(key, "_details") && len(old) > 0 && old[0] == '{' && value[0] == '{' {
			var err error
			value, err = relaycommon.MergeUsageDetails(old, value)
			if err != nil {
				return err
			}
		}
		s.fields[key] = value
	}
	return nil
}

// An empty inner object is an explicit report. Only null or missing usage
// falls back to the outer report on the same event.
func failureUsageReport(data string) (gjson.Result, bool) {
	if nested := gjson.Get(data, "response.usage"); nested.IsObject() {
		return nested, true
	}
	return gjson.Get(data, "usage"), false
}

// A non-native report in an HTTP 200 event can indicate work upstream
// without being a billable snapshot for this protocol. Dropping it must not
// replay the attempt. Direct HTTP rejections never enter this path.
func guardInBandReplay(failure *types.NewAPIError, raw gjson.Result) {
	if !raw.IsObject() {
		return
	}
	var snapshot responsesUsageSnapshot
	if snapshot.observeUsage(raw, &dto.Usage{}) == nil && dto.HasOpenAIUsageTokens(snapshot.reported) {
		types.ErrOptionWithSkipRetry()(failure)
	}
}

func (s *chatStreamUsage) observeError(data string, rejectTyped bool) *types.NewAPIError {
	failure := streamEnvelopeError(data, nil)
	if failure == nil {
		return nil
	}
	usage, nested := failureUsageReport(data)
	if !usage.IsObject() {
		return failure
	}
	if !s.hasOutput {
		if nested || (rejectTyped && jsonRejection(data) != nil) {
			guardInBandReplay(failure, usage)
			return failure
		}
		if !usage.Get("prompt_tokens").Exists() && !usage.Get("completion_tokens").Exists() {
			guardInBandReplay(failure, usage)
		}
	} else if nested || gjson.Get(data, "object").Str == "response" {
		var err error
		usage, err = relaycommon.CanonicalResponsesUsage(usage)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	}
	if err := s.observeChatUsage(usage, s.hasOutput); err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	return failure
}

func (s *chatStreamUsage) observeCache(channel int, frame string) {
	var count gjson.Result
	switch channel {
	case constant.ChannelTypeMoonshot:
		count = gjson.Get(frame, "choices.#(usage.cached_tokens>0).usage.cached_tokens")
	case constant.ChannelTypeOpenAI:
		count = gjson.Get(frame, "timings.cache_n")
	}
	// Envelope hints belong to the outer report, just like top-level usage.
	if count.Type == gjson.Number && !gjson.Get(frame, "response.usage").IsObject() {
		s.cached = int(count.Int())
	}
}

// Provider hints only fill a missing cache count. A reported zero for
// input, total, or the cache itself rules out a cache hit.
func (n chatTokenCounts) allowsCacheHint(cached gjson.Result) bool {
	return cached.Type != gjson.Number && (n.prompt == nil || *n.prompt > 0) &&
		(n.total == nil || *n.total > 0)
}

func (s *chatStreamUsage) reportedUsage(info *relaycommon.RelayInfo) (*dto.Usage, []byte, error) {
	for k, v := range map[string]*int{"prompt_tokens": s.counts.prompt, "completion_tokens": s.counts.completion, "total_tokens": s.counts.total} {
		if v != nil {
			s.fields[k] = strconv.AppendInt(nil, int64(*v), 10)
		}
	}
	body, err := common.Marshal(map[string]any{"usage": s.fields})
	if err != nil {
		return nil, nil, err
	}
	var snapshot dto.SimpleResponse
	if err := common.Unmarshal(body, &snapshot); err != nil {
		return nil, nil, err
	}
	usage := &snapshot.Usage
	usage.ExplicitZeroCounts = s.counts.explicitZeroCounts()
	if s.counts.allowsCacheHint(gjson.GetBytes(s.fields["prompt_tokens_details"], "cached_tokens")) {
		applyUsagePostProcessing(info, usage, body)
		if usage.PromptTokensDetails.CachedTokens == 0 {
			usage.PromptTokensDetails.CachedTokens = max(s.cached, usage.PromptCacheHitTokens)
		}
	} else {
		usage.PromptCacheHitTokens = 0
	}
	return usage, body, nil
}

// Failure settlement may use an upstream snapshot, never a local estimate.
func (s *chatStreamUsage) failure(info *relaycommon.RelayInfo, apiErr *types.NewAPIError) (*dto.Usage, *types.NewAPIError) {
	if s.fields == nil && s.cached == 0 {
		return nil, apiErr
	}
	usage, _, err := s.reportedUsage(info)
	if err != nil {
		return nil, apiErr
	}
	counts := s.counts.withDetails(usage.PromptTokensDetails, usage.CompletionTokenDetails)
	if counts.prompt != nil {
		usage.PromptTokens = *counts.prompt
	}
	if counts.completion != nil {
		usage.CompletionTokens = *counts.completion
	}
	if counts.total == nil {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	return failedStreamUsage(info, usage, apiErr)
}

func failedStreamUsage(info *relaycommon.RelayInfo, usage *dto.Usage, apiErr *types.NewAPIError) (*dto.Usage, *types.NewAPIError) {
	// Empty rejection snapshots are retryable until the controller sees output.
	if dto.HasOpenAIUsageTokens(usage) {
		return usage, relaycommon.WithStreamUsage(apiErr, usage)
	}
	if info != nil && info.ResponsesUsageInfo != nil {
		for _, tool := range info.ResponsesUsageInfo.BuiltInTools {
			if tool != nil && tool.CallCount > 0 {
				if usage == nil {
					usage = &dto.Usage{}
				}
				return usage, relaycommon.WithStreamUsage(apiErr, usage)
			}
		}
	}
	return nil, apiErr
}

func (s *chatStreamUsage) finish(c *gin.Context, info *relaycommon.RelayInfo, text string, tools int) (*dto.Usage, json.RawMessage, error) {
	usage, body, err := s.reportedUsage(info)
	if err != nil {
		return nil, nil, err
	}
	body, err = completeChatCounters(c, info, body, usage, text, tools, s.interrupted)
	if err != nil {
		return nil, nil, err
	}
	return usage, json.RawMessage(gjson.GetBytes(body, "usage").Raw), nil
}

func completeChatCounters(c *gin.Context, info *relaycommon.RelayInfo, body []byte, usage *dto.Usage, text string, tools int, interrupted bool) ([]byte, error) {
	prompt := func() int {
		common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		return info.GetEstimatePromptTokens()
	}
	completion := func() int {
		if text == "" && tools == 0 {
			return 0
		}
		common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		// Only a missing completion count reaches this fallback.
		if interrupted || info.StreamStatus != nil && info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
			return service.EstimateTokenByModel(info.UpstreamModelName, text) + tools*7
		}
		return service.CountTextToken(text, info.UpstreamModelName) + tools*7
	}
	return fillMissingChatUsage(body, usage, prompt, completion)
}

// Never discard a tool, finish reason, or vendor event along with its usage.
func isUsageOnlyFrame(frame string) bool {
	payload := false
	gjson.Parse(frame).ForEach(func(k, v gjson.Result) bool {
		switch k.String() {
		case "id", "object", "created", "model", "system_fingerprint", "usage":
		case "choices":
			payload = v.Get("#").Int() > 0
		default:
			payload = true
		}
		return !payload
	})
	return !payload
}
