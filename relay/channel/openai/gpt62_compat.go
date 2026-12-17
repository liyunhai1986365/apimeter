package openai

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	kitreasoning "github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/reasoning"
)

// A mapping can remove the client's suffix. For GPT-6, prefer that suffix
// over a mapped suffix, then fall back to the explicit request field.
func openAIModelAndEffort(origin, target string) (string, string) {
	effort, model := reasoning.ParseOpenAIReasoningEffortFromModelSuffix(target)
	if !dto.IsOpenAIGPT6Model(model) {
		return model, effort
	}
	if model_setting.ShouldPreserveThinkingSuffix(origin) || model_setting.ShouldPreserveThinkingSuffix(target) {
		return target, ""
	}
	original, _ := reasoning.ParseOpenAIReasoningEffortFromModelSuffix(origin)
	if original != "" && (original != "max" || dto.GPT6SupportsMaxEffort(model)) {
		effort = original
	}
	return model, effort
}

func gpt6Effort(model, effort string, openRouter bool) string {
	if !openRouter && (effort == "none" || effort == "minimal") && dto.GPT6SupportsMaxEffort(model) {
		return "low"
	}
	return effort
}

func applyGPT6ChatCompatibility(info *relaycommon.RelayInfo, request *dto.GeneralOpenAIRequest) error {
	candidate := info.UpstreamModelName
	openRouter := info.ChannelType == constant.ChannelTypeOpenRouter
	if openRouter && !model_setting.ShouldPreserveThinkingSuffix(info.OriginModelName) && !model_setting.ShouldPreserveThinkingSuffix(candidate) {
		// The OpenRouter adapter handles a bare -thinking alias after normalization.
		candidate = strings.TrimSuffix(candidate, "-thinking")
	}
	model, effort := openAIModelAndEffort(info.OriginModelName, candidate)
	if !dto.IsOpenAIGPT6Model(model) {
		return nil
	}
	if candidate != model {
		request.Model = model
		info.UpstreamModelName = model
	}
	if effort != "" {
		request.ReasoningEffort = effort
	}
	request.ReasoningEffort = gpt6Effort(model, request.ReasoningEffort, openRouter)
	if dto.IsOpenAIGPT63Model(model) {
		if common.JsonRawMessageToString(request.ServiceTier) == "ultrafast" {
			request.ServiceTier = nil
		}
		if err := removeGPT63ProMode(request); err != nil {
			return err
		}
	}
	if openRouter && effort != "" && len(request.Reasoning) > 0 {
		if err := mergeGPT62OpenRouterReasoningSuffix(request, effort); err != nil {
			return kitreasoning.AsClientError(err)
		}
	}
	if !openRouter {
		info.SetReasoningEffort(relaycommon.ReasoningEffortFromRequest(request))
	}
	if request.MaxCompletionTokens == nil {
		request.MaxCompletionTokens = request.MaxTokens
	}
	request.MaxTokens = nil
	if !dto.GPT6AllowsSampling(model, request.ReasoningEffort) {
		request.Temperature = nil
		request.TopP = nil
		request.LogProbs = nil
		request.TopLogProbs = nil
	}
	if len(request.Messages) > 0 && request.Messages[0].Role == "system" {
		request.Messages[0].Role = "developer"
	}
	return nil
}

func removeGPT63ProMode(request *dto.GeneralOpenAIRequest) error {
	if common.GetJsonType(request.Reasoning) != "object" {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := common.Unmarshal(request.Reasoning, &fields); err != nil {
		return err
	}
	if common.JsonRawMessageToString(fields["mode"]) != "pro" {
		return nil
	}
	delete(fields, "mode")
	if len(fields) == 0 {
		request.Reasoning = nil
		return nil
	}
	var err error
	request.Reasoning, err = common.Marshal(fields)
	return err
}

func filterGPT6ResponsesSampling(request *dto.OpenAIResponsesRequest) error {
	request.Temperature = nil
	request.TopP = nil
	request.TopLogProbs = nil
	var include []string
	if len(request.Include) == 0 || common.Unmarshal(request.Include, &include) != nil {
		return nil
	}
	filtered := slices.DeleteFunc(include, func(item string) bool {
		return item == "message.output_text.logprobs"
	})
	if len(filtered) == len(include) {
		return nil
	}
	if len(filtered) == 0 {
		request.Include = nil
		return nil
	}
	var err error
	request.Include, err = common.Marshal(filtered)
	return err
}

// A converted Claude request may already carry OpenRouter's richer reasoning
// object. Apply the suffix to that object before the generic adapter retains
// it and clears reasoning_effort, so the wire and recorded effort agree.
func mergeGPT62OpenRouterReasoningSuffix(request *dto.GeneralOpenAIRequest, effort string) error {
	intent, err := openRouterReasoningIntent(request.Reasoning)
	if err != nil {
		return err
	}
	suffix := kitreasoning.Intent{Mode: kitreasoning.ModeEnabled, Effort: kitreasoning.Effort(effort), Source: kitreasoning.SourceSuffix}
	if suffix.Effort == kitreasoning.EffortNone {
		suffix.Mode = kitreasoning.ModeDisabled
	}
	merged, _, err := kitreasoning.MergeExplicitAndSuffix(intent, suffix, request.Model)
	if err != nil {
		return err
	}
	// Preserve unknown fields and their JSON values, including explicit false
	// and large numbers, while replacing only the strength chosen by the suffix.
	var fields map[string]json.RawMessage
	if err := common.Unmarshal(request.Reasoning, &fields); err != nil {
		return fmt.Errorf("invalid reasoning config: %w", err)
	}
	if fields == nil {
		fields = make(map[string]json.RawMessage)
	}
	delete(fields, "max_tokens")
	if merged.Mode == kitreasoning.ModeDisabled || merged.Effort == kitreasoning.EffortNone {
		fields["enabled"] = json.RawMessage("false")
		delete(fields, "effort")
	} else {
		fields["enabled"] = json.RawMessage("true")
		fields["effort"], err = common.Marshal(merged.Effort)
		if err != nil {
			return err
		}
	}
	request.Reasoning, err = common.Marshal(fields)
	return err
}
