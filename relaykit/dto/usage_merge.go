package dto

import "strings"

// WithCandidateTokens resolves missing counts on a copy. Two reported
// totals outrank modality details, which may only cover part of the output.
func (m GeminiUsageMetadata) WithCandidateTokens() GeminiUsageMetadata {
	m.PromptTokensDetails = canonicalGeminiDetails(m.PromptTokensDetails)
	m.CandidatesTokensDetails = canonicalGeminiDetails(m.CandidatesTokensDetails)
	m.ToolUsePromptTokensDetails = canonicalGeminiDetails(m.ToolUsePromptTokensDetails)
	m.ToolUsePromptTokenCount = m.toolPromptTokens()
	available := m.TotalTokenCount - m.ToolUsePromptTokenCount - m.ThoughtsTokenCount
	// Without any prompt details legacy text handlers use their local prompt
	// estimate. When details exist they can describe just one input modality.
	if m.PromptTokenCount == 0 && len(m.PromptTokensDetails) > 0 {
		m.PromptTokenCount = geminiDetailTotal(m.PromptTokensDetails)
		if m.CandidatesTokenCount > 0 && m.TotalTokenCount > 0 {
			m.PromptTokenCount = max(0, available-m.CandidatesTokenCount)
		}
	}
	if m.CandidatesTokenCount == 0 {
		if m.PromptTokenCount > 0 && m.TotalTokenCount > 0 {
			m.CandidatesTokenCount = max(0, available-m.PromptTokenCount)
		} else {
			m.CandidatesTokenCount = geminiDetailTotal(m.CandidatesTokensDetails)
		}
	}
	if m.TotalTokenCount == 0 {
		m.completeTotal()
	}
	m.PromptTokensDetails = limitGeminiTokenDetails(m.PromptTokensDetails, m.PromptTokenCount)
	m.ToolUsePromptTokensDetails = limitGeminiTokenDetails(m.ToolUsePromptTokensDetails, m.ToolUsePromptTokenCount)
	m.CandidatesTokensDetails = limitGeminiTokenDetails(m.CandidatesTokensDetails, m.CandidatesTokenCount)
	return m
}

func (m *GeminiUsageMetadata) toolPromptTokens() int {
	if m.ToolUsePromptTokenCount != 0 {
		return m.ToolUsePromptTokenCount
	}
	return geminiDetailTotal(m.ToolUsePromptTokensDetails)
}

func geminiDetailTotal(details []GeminiPromptTokensDetails) int {
	total := 0
	for _, detail := range details {
		total += max(0, detail.TokenCount)
	}
	return total
}

// A partial sum must never stand in for a reported total. Otherwise later
// frames infer a zero prompt from an output-only snapshot (or vice versa).
func (m *GeminiUsageMetadata) completeTotal() {
	if m.PromptTokenCount > 0 && m.CandidatesTokenCount > 0 {
		m.TotalTokenCount = max(m.TotalTokenCount, m.PromptTokenCount+m.toolPromptTokens()+m.CandidatesTokenCount+m.ThoughtsTokenCount)
	}
}

// Keep non-image details first and cap images at the remaining budget.
// The resolved budget can be zero even if a stale detail is positive.
func limitGeminiTokenDetails(details []GeminiPromptTokensDetails, total int) []GeminiPromptTokensDetails {
	remaining := max(0, total)
	var copied bool
	for _, images := range []bool{false, true} {
		for i, detail := range details {
			if (detail.Modality == "IMAGE") != images {
				continue
			}
			count := max(0, min(detail.TokenCount, remaining))
			if count != detail.TokenCount {
				if !copied {
					details = append([]GeminiPromptTokensDetails(nil), details...)
					copied = true
				}
				details[i].TokenCount = count
			}
			remaining -= count
		}
	}
	return details
}

// MergeGeminiUsageMetadataNonZero overlays Gemini's cumulative usage
// snapshots: a later non-zero field overwrites the current value without
// dropping fields omitted by a later chunk.
func MergeGeminiUsageMetadataNonZero(current *GeminiUsageMetadata, incoming *GeminiUsageMetadata) *GeminiUsageMetadata {
	if current == nil && incoming == nil {
		return nil
	}
	if current == nil {
		metadata := cloneGeminiUsageMetadata(*incoming)
		metadata.BillingUsage = CloneBillingUsage(incoming.BillingUsage)
		return &metadata
	}

	merged := cloneGeminiUsageMetadata(*current)
	merged.BillingUsage = CloneBillingUsage(current.BillingUsage)
	if incoming == nil {
		return &merged
	}
	if incoming.PromptTokenCount > 0 {
		merged.PromptTokenCount = incoming.PromptTokenCount
	}
	if incoming.ToolUsePromptTokenCount > 0 {
		merged.ToolUsePromptTokenCount = incoming.ToolUsePromptTokenCount
	}
	if incoming.CandidatesTokenCount > 0 {
		merged.CandidatesTokenCount = incoming.CandidatesTokenCount
	}
	if incoming.ThoughtsTokenCount > 0 {
		merged.ThoughtsTokenCount = incoming.ThoughtsTokenCount
	}
	if incoming.TotalTokenCount > 0 {
		merged.TotalTokenCount = incoming.TotalTokenCount
	}
	if incoming.CachedContentTokenCount > 0 {
		merged.CachedContentTokenCount = incoming.CachedContentTokenCount
	}
	merged.PromptTokensDetails = mergeGeminiTokenDetails(merged.PromptTokensDetails, incoming.PromptTokensDetails)
	merged.ToolUsePromptTokensDetails = mergeGeminiTokenDetails(merged.ToolUsePromptTokensDetails, incoming.ToolUsePromptTokensDetails)
	merged.CandidatesTokensDetails = mergeGeminiTokenDetails(merged.CandidatesTokensDetails, incoming.CandidatesTokensDetails)
	if incoming.BillingUsage != nil {
		merged.BillingUsage = CloneBillingUsage(incoming.BillingUsage)
		if current.BillingUsage != nil && current.BillingUsage.GeminiUsageMetadata != nil && incoming.BillingUsage.GeminiUsageMetadata != nil {
			merged.BillingUsage.GeminiUsageMetadata = MergeGeminiUsageMetadataNonZero(current.BillingUsage.GeminiUsageMetadata, incoming.BillingUsage.GeminiUsageMetadata)
			merged.BillingUsage.Estimated = current.BillingUsage.Estimated || incoming.BillingUsage.Estimated
		}
	}
	if incoming.BillingUsage == nil && merged.BillingUsage != nil && merged.BillingUsage.GeminiUsageMetadata != nil {
		merged.BillingUsage.GeminiUsageMetadata = MergeGeminiUsageMetadataNonZero(merged.BillingUsage.GeminiUsageMetadata, incoming)
	}
	merged.completeTotal()
	return &merged
}

func normalizeGeminiModality(modality string) string {
	return strings.ToUpper(strings.TrimSpace(modality))
}

// Normalize only the billing copy. The original response may still be forwarded.
func canonicalGeminiDetails(details []GeminiPromptTokensDetails) []GeminiPromptTokensDetails {
	copied := false
	for i, detail := range details {
		if modality := normalizeGeminiModality(detail.Modality); modality != detail.Modality {
			if !copied {
				details = append([]GeminiPromptTokensDetails(nil), details...)
				copied = true
			}
			details[i].Modality = modality
		}
	}
	return details
}

// mergeGeminiTokenDetails overlays per-modality counts the same way as the
// scalar counts: every stream frame carries a cumulative snapshot, so a
// modality the incoming frame reports replaces all earlier entries for it,
// and a modality it omits keeps its earlier value. Duplicate entries inside
// one snapshot are kept as-is; settlement sums them.
func mergeGeminiTokenDetails(current []GeminiPromptTokensDetails, incoming []GeminiPromptTokensDetails) []GeminiPromptTokensDetails {
	reported := make(map[string]bool, len(incoming))
	known := make(map[string]bool, len(current))
	for _, detail := range current {
		known[normalizeGeminiModality(detail.Modality)] = true
	}
	for _, detail := range incoming {
		modality := normalizeGeminiModality(detail.Modality)
		// A first explicit zero rules out estimation. A later zero trailer
		// must not erase an earlier cumulative count for that modality.
		if detail.TokenCount > 0 || (detail.TokenCount == 0 && modality != "" && !known[modality]) {
			reported[modality] = true
		}
	}
	merged := make([]GeminiPromptTokensDetails, 0, len(current)+len(incoming))
	for _, detail := range current {
		if !reported[normalizeGeminiModality(detail.Modality)] {
			merged = append(merged, detail)
		}
	}
	for _, detail := range incoming {
		if detail.TokenCount >= 0 && reported[normalizeGeminiModality(detail.Modality)] {
			merged = append(merged, detail)
		}
	}
	return merged
}
