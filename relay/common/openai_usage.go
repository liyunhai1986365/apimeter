package common

import (
	"encoding/json"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// CanonicalResponsesUsage normalizes each snapshot before merging. A later alias can
// update an earlier native count, but never supersedes a native zero in the same event.
func CanonicalResponsesUsage(raw gjson.Result) (gjson.Result, error) {
	if !raw.Get("prompt_tokens").Exists() && !raw.Get("completion_tokens").Exists() &&
		!raw.Get("prompt_tokens_details").Exists() && !raw.Get("completion_tokens_details").Exists() {
		return raw, nil
	}
	var fields map[string]json.RawMessage
	if err := common.UnmarshalJsonStr(raw.Raw, &fields); err != nil {
		return raw, err
	}
	if err := NormalizeUsageAliases(fields, false); err != nil {
		return raw, err
	}
	body, err := common.Marshal(fields)
	return gjson.ParseBytes(body), err
}

// NormalizeUsageAliases combines breakdowns split between Chat and Responses fields.
// Merge per key, including nested cache details, with native zeroes taking priority.
func NormalizeUsageAliases(fields map[string]json.RawMessage, chat bool) error {
	for alias, native := range map[string]string{
		"prompt_tokens": "input_tokens", "completion_tokens": "output_tokens",
		"prompt_tokens_details": "input_tokens_details", "completion_tokens_details": "output_tokens_details",
	} {
		if chat {
			alias, native = native, alias
		}
		if value, ok := fields[alias]; ok {
			if len(fields[native]) == 0 || string(fields[native]) == "null" {
				fields[native] = value
			} else if len(value) > 0 && value[0] == '{' && fields[native][0] == '{' {
				merged, err := MergeUsageDetails(value, fields[native])
				if err != nil {
					return err
				}
				fields[native] = merged
			}
			delete(fields, alias)
		}
	}
	return nil
}

// MergeUsageDetails overlays cumulative reports without erasing omitted or null fields.
func MergeUsageDetails(old, incoming json.RawMessage) (json.RawMessage, error) {
	var before, after map[string]json.RawMessage
	if err := common.Unmarshal(old, &before); err != nil {
		return nil, err
	}
	if err := common.Unmarshal(incoming, &after); err != nil {
		return nil, err
	}
	if before == nil {
		before = make(map[string]json.RawMessage, len(after))
	}
	for key, value := range after {
		if string(value) == "null" {
			continue
		}
		prior := before[key]
		if len(prior) > 0 && prior[0] == '{' && value[0] == '{' {
			merged, err := MergeUsageDetails(prior, value)
			if err != nil {
				return nil, err
			}
			value = merged
		}
		before[key] = value
	}
	return common.Marshal(before)
}

// NormalizeImageUsage resolves aliases before the response is used for
// synchronous billing or saved for settlement by a local image task.
func NormalizeImageUsage(usage *dto.Usage, body []byte) error {
	if usage == nil || !dto.HasOpenAIUsageTokens(usage) {
		return nil
	}
	report := gjson.GetBytes(body, "usage")
	raw, err := CanonicalResponsesUsage(report)
	if err != nil {
		return err
	}
	if raw.Raw != report.Raw {
		*usage = dto.Usage{}
		if err := common.UnmarshalJsonStr(raw.Raw, usage); err != nil {
			return err
		}
	}
	usage.PromptTokens = usage.InputTokens
	usage.CompletionTokens = usage.OutputTokens
	if usage.InputTokensDetails != nil {
		usage.PromptTokensDetails = *usage.InputTokensDetails
	}
	if usage.PromptCacheHitTokens != 0 {
		if raw.Get("input_tokens_details.cached_tokens").Type == gjson.Number {
			usage.PromptCacheHitTokens = usage.PromptTokensDetails.CachedTokens
		} else {
			usage.PromptTokensDetails.CachedTokens = usage.PromptCacheHitTokens
		}
	}
	if usage.OutputTokensDetails != nil {
		usage.CompletionTokenDetails = *usage.OutputTokensDetails
	}
	completeImageCounts(usage, raw.Get("input_tokens").Type == gjson.Number, raw.Get("output_tokens").Type == gjson.Number)
	return nil
}

// CompleteStoredImageUsage handles old snapshots whose counters may be placeholders.
// Fresh wire reports have already been normalized with explicit zeroes preserved.
func CompleteStoredImageUsage(u *dto.Usage, body []byte) {
	if u.ExplicitZeroCounts || u.PromptTokens > 0 && u.CompletionTokens > 0 || gjson.GetBytes(body, "usage").IsObject() {
		limitImageUsageDetails(u)
		return
	}
	completeImageCounts(u, u.PromptTokens > 0, u.CompletionTokens > 0)
}

func completeImageCounts(u *dto.Usage, hasInput, hasOutput bool) {
	u.ExplicitZeroCounts = hasInput && hasOutput && u.PromptTokens == 0 && u.CompletionTokens == 0 && u.TotalTokens > 0
	in, out := u.PromptTokensDetails, u.CompletionTokenDetails
	if !hasInput {
		u.PromptTokens = max(in.TextTokens+in.ImageTokens+in.AudioTokens, in.CachedTokens)
	}
	if !hasOutput {
		u.CompletionTokens = out.TextTokens + out.ImageTokens + out.AudioTokens + out.ReasoningTokens
	}
	// A reported total plus one counter takes precedence over a partial breakdown.
	if u.TotalTokens > 0 {
		switch {
		case hasInput && !hasOutput:
			u.CompletionTokens = max(0, u.TotalTokens-u.PromptTokens)
		case hasOutput && !hasInput:
			u.PromptTokens = max(0, u.TotalTokens-u.CompletionTokens)
		case !hasInput && !hasOutput && (u.PromptTokens > 0 || u.CompletionTokens > 0):
			if u.CompletionTokens == 0 {
				u.PromptTokens = min(u.PromptTokens, u.TotalTokens)
				u.CompletionTokens = max(0, u.TotalTokens-u.PromptTokens)
			} else {
				u.CompletionTokens = min(u.CompletionTokens, u.TotalTokens)
				u.PromptTokens = max(0, u.TotalTokens-u.CompletionTokens)
			}
		}
	} else {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	u.InputTokens, u.OutputTokens = u.PromptTokens, u.CompletionTokens
	limitImageUsageDetails(u)
}

// A later report can revise the total without repeating its details. Cache
// reads and writes describe the same input as the modality breakdown.
func limitImageUsageDetails(u *dto.Usage) {
	input, output := max(0, u.PromptTokens), max(0, u.CompletionTokens)
	in, out := u.PromptTokensDetails.Clone(), u.CompletionTokenDetails
	in.TextTokens = min(max(0, in.TextTokens), input)
	in.AudioTokens = min(max(0, in.AudioTokens), input-in.TextTokens)
	in.ImageTokens = min(max(0, in.ImageTokens), input-in.TextTokens-in.AudioTokens)
	in.CachedTokens = min(max(0, in.CachedTokens), input)
	u.PromptCacheHitTokens = min(max(0, u.PromptCacheHitTokens), input)
	in.CachedCreationTokens = min(max(0, in.CachedCreationTokens), input)
	in.CacheWriteTokens = min(max(0, in.CacheWriteTokens), input)
	if split := in.CacheWriteTokensDetails; split != nil {
		writes := min(input, in.CacheCreationTokensTotal())
		split.TTL12hTokens = min(max(0, split.TTL12hTokens), writes)
		split.TTL30mTokens = min(max(0, split.TTL30mTokens), writes-split.TTL12hTokens)
	}
	out.TextTokens = min(max(0, out.TextTokens), output)
	out.AudioTokens = min(max(0, out.AudioTokens), output-out.TextTokens)
	out.ReasoningTokens = min(max(0, out.ReasoningTokens), output-out.TextTokens-out.AudioTokens)
	out.ImageTokens = min(max(0, out.ImageTokens), output-out.TextTokens-out.AudioTokens-out.ReasoningTokens)
	u.PromptTokensDetails, u.CompletionTokenDetails = in, out
	if u.InputTokensDetails != nil {
		u.InputTokensDetails = &in
	}
	if u.OutputTokensDetails != nil {
		u.OutputTokensDetails = &out
	}
}

// Correct only counters already present in the provider's report. Preserve
// missing fields, extensions and exact numbers in the rest of the response.
func CorrectImageUsageDetails(body []byte, usage *dto.Usage) ([]byte, error) {
	if usage == nil {
		return body, nil
	}
	report := gjson.GetBytes(body, "usage")
	if !report.IsObject() {
		return body, nil
	}
	in, out := usage.PromptTokensDetails, usage.CompletionTokenDetails
	input := map[string]int{
		"text_tokens": in.TextTokens, "image_tokens": in.ImageTokens, "audio_tokens": in.AudioTokens,
		"cached_tokens": in.CachedTokens, "cached_creation_tokens": in.CachedCreationTokens, "cache_write_tokens": in.CacheWriteTokens,
	}
	if split := in.CacheWriteTokensDetails; split != nil {
		input["cache_write_tokens_details.ttl_30m_tokens"] = split.TTL30mTokens
		input["cache_write_tokens_details.ttl_12h_tokens"] = split.TTL12hTokens
	}
	output := map[string]int{
		"text_tokens": out.TextTokens, "image_tokens": out.ImageTokens, "audio_tokens": out.AudioTokens, "reasoning_tokens": out.ReasoningTokens,
	}
	raw := report.Raw
	if count := report.Get("prompt_cache_hit_tokens"); count.Type == gjson.Number && count.Int() != int64(usage.PromptCacheHitTokens) {
		var err error
		raw, err = sjson.Set(raw, "prompt_cache_hit_tokens", usage.PromptCacheHitTokens)
		if err != nil {
			return nil, err
		}
	}
	for field, counts := range map[string]map[string]int{
		"input_tokens_details": input, "prompt_tokens_details": input,
		"output_tokens_details": output, "completion_tokens_details": output,
	} {
		details := report.Get(field)
		if !details.IsObject() {
			continue
		}
		for key, count := range counts {
			if current := details.Get(key); current.Type == gjson.Number && current.Int() != int64(count) {
				var err error
				raw, err = sjson.Set(raw, field+"."+key, count)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	if raw == report.Raw {
		return body, nil
	}
	return sjson.SetRawBytes(body, "usage", []byte(raw))
}

// Bill a total-only report at the base rate. There is no evidence for an
// output or image multiplier, and no modality breakdown to export.
func EstimateUnclassifiedUsage(u *dto.Usage) bool {
	if u.ExplicitZeroCounts || u.TotalTokens <= 0 || u.PromptTokens != 0 || u.CompletionTokens != 0 || u.InputTokens != 0 || u.OutputTokens != 0 {
		return false
	}
	u.PromptTokens, u.InputTokens = u.TotalTokens, u.TotalTokens
	u.UsageSource = "estimated"
	return true
}
