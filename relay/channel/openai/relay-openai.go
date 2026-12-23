package openai

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/openrouter"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func sendStreamData(c *gin.Context, info *relaycommon.RelayInfo, data string, forceFormat bool, thinkToContent bool) error {
	if data == "" {
		return nil
	}

	if !forceFormat && !thinkToContent && !info.ModelFallbackAttempted {
		return helper.StringData(c, data)
	}

	var lastStreamResponse dto.ChatCompletionsStreamResponse
	if err := common.UnmarshalJsonStr(data, &lastStreamResponse); err != nil {
		return err
	}
	lastStreamResponse.Model = info.ResponseModel(lastStreamResponse.Model)

	if !thinkToContent {
		return helper.ObjectData(c, lastStreamResponse)
	}

	hasThinkingContent := false
	hasContent := false
	var thinkingContent strings.Builder
	for _, choice := range lastStreamResponse.Choices {
		if len(choice.Delta.GetReasoningContent()) > 0 {
			hasThinkingContent = true
			thinkingContent.WriteString(choice.Delta.GetReasoningContent())
		}
		if len(choice.Delta.GetContentString()) > 0 {
			hasContent = true
		}
	}

	// Handle think to content conversion
	if info.ThinkingContentInfo.IsFirstThinkingContent {
		if hasThinkingContent {
			response := lastStreamResponse.Copy()
			for i := range response.Choices {
				// send `think` tag with thinking content
				response.Choices[i].Delta.SetContentString("<think>\n" + thinkingContent.String())
				response.Choices[i].Delta.ReasoningContent = nil
				response.Choices[i].Delta.Reasoning = nil
			}
			info.ThinkingContentInfo.IsFirstThinkingContent = false
			info.ThinkingContentInfo.HasSentThinkingContent = true
			return helper.ObjectData(c, response)
		}
	}

	if lastStreamResponse.Choices == nil || len(lastStreamResponse.Choices) == 0 {
		return helper.ObjectData(c, lastStreamResponse)
	}

	// Process each choice
	for i, choice := range lastStreamResponse.Choices {
		// Handle transition from thinking to content
		// only send `</think>` tag when previous thinking content has been sent
		if hasContent && !info.ThinkingContentInfo.SendLastThinkingContent && info.ThinkingContentInfo.HasSentThinkingContent {
			response := lastStreamResponse.Copy()
			for j := range response.Choices {
				response.Choices[j].Delta.SetContentString("\n</think>\n")
				response.Choices[j].Delta.ReasoningContent = nil
				response.Choices[j].Delta.Reasoning = nil
			}
			info.ThinkingContentInfo.SendLastThinkingContent = true
			helper.ObjectData(c, response)
		}

		// Convert reasoning content to regular content if any
		if len(choice.Delta.GetReasoningContent()) > 0 {
			lastStreamResponse.Choices[i].Delta.SetContentString(choice.Delta.GetReasoningContent())
			lastStreamResponse.Choices[i].Delta.ReasoningContent = nil
			lastStreamResponse.Choices[i].Delta.Reasoning = nil
		} else if !hasThinkingContent && !hasContent {
			// flush thinking content
			lastStreamResponse.Choices[i].Delta.ReasoningContent = nil
			lastStreamResponse.Choices[i].Delta.Reasoning = nil
		}
	}

	return helper.ObjectData(c, lastStreamResponse)
}

func (s *chatStreamUsage) emptyChatStreamFailure(info *relaycommon.RelayInfo) *types.NewAPIError {
	if s.hasOutput || s.counts != (chatTokenCounts{}) {
		return nil
	}
	if s.fields != nil {
		if u, _, err := s.reportedUsage(info); err == nil && dto.HasOpenAIUsageTokens(u) {
			return nil
		}
	}
	return emptyChatFailure(info)
}

func emptyChatFailure(info *relaycommon.RelayInfo) *types.NewAPIError {
	if info.ChannelMeta != nil && info.ChannelSetting.NoChargeEmptyFailure != nil && !*info.ChannelSetting.NoChargeEmptyFailure {
		return nil
	}
	return types.NewOpenAIError(fmt.Errorf("upstream chat response ended without output or usage"), types.ErrorCodeEmptyResponse, http.StatusBadGateway)
}

func OaiStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, "invalid response or response body")
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	defer service.CloseResponseBodyGracefully(resp)

	var output chatStreamOutput
	var reports chatStreamUsage
	var streamErr *types.NewAPIError
	var lastFrame, pendingChoice string
	var deliveryFailed bool
	seenStreamToolCalls := make(map[string]struct{})
	var streamFunctionCallNames []string

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if data == "" {
			return
		}
		lastFrame = data
		reports.observeCache(info.ChannelType, data)
		if streamErr = reports.observeError(data, false); streamErr != nil {
			sr.Stop(streamErr)
			return
		}
		raw := gjson.Get(data, "usage")
		if raw.IsObject() {
			if err := reports.observe(raw); err != nil {
				sr.Error(err)
			}
			data, _ = sjson.Delete(data, "usage")
		}
		collectStreamFunctionCallNames(lastFrame, seenStreamToolCalls, &streamFunctionCallNames)
		if err := processTokenData(info.RelayMode, lastFrame, &output); err != nil {
			sr.Error(err)
		}
		if gjson.Get(data, "choices.#").Int() > 0 {
			if !reports.acceptChoice(data) {
				return
			}
			for _, control := range reports.takeControls() {
				if err := HandleStreamFormat(c, info, control, info.ChannelSetting.ForceFormat, info.ChannelSetting.ThinkingToContent); err != nil {
					sr.Error(err)
				}
			}
		} else if isUsageOnlyFrame(data) {
			return
		}
		if info.RelayFormat != types.RelayFormatOpenAI {
			if gjson.Get(data, "choices.#").Int() == 0 {
				return
			}
			// The converters attach usage to the terminal choice. Usage-only
			// trailers must not displace that choice or close the stream early.
			data, pendingChoice = pendingChoice, data
		}
		if data != "" {
			if err := HandleStreamFormat(c, info, data, info.ChannelSetting.ForceFormat, info.ChannelSetting.ThinkingToContent); err != nil {
				deliveryFailed = true
				sr.Error(err)
			}
		}
	})

	// Restore the legacy estimate only for native Chat output already
	// delivered before a rejection or an EOF without a terminal choice.
	reports.interrupted = reports.hasOutput && !deliveryFailed && helper.ResponseStarted(c) &&
		info.RelayMode == relayconstant.RelayModeChatCompletions && info.RelayFormat == types.RelayFormatOpenAI &&
		(streamErr != nil || !output.finished && info.StreamStatus.EndReason == relaycommon.StreamEndReasonEOF)
	if streamErr != nil {
		usage, failure := reports.failure(info, streamErr)
		if reports.interrupted && usage == nil && reports.counts == (chatTokenCounts{}) && streamErr.GetErrorCode() != types.ErrorCodeBadResponseBody {
			text, tools := output.billingText()
			if text != "" {
				if estimate, _, err := reports.finish(c, info, text, tools); err == nil {
					usage, failure = failedStreamUsage(info, estimate, streamErr)
				}
			}
		}
		if nativeBilledFailure(info, resp, usage, types.RelayFormatOpenAI) {
			writeChatFailure(c, info, lastFrame, usage)
		}
		return usage, failure
	}
	if failure := reports.emptyChatStreamFailure(info); failure != nil {
		return nil, failure
	}
	for _, control := range reports.takeControls() {
		if info.RelayFormat != types.RelayFormatOpenAI {
			control, pendingChoice = pendingChoice, control
		}
		if control != "" {
			if err := HandleStreamFormat(c, info, control, info.ChannelSetting.ForceFormat, info.ChannelSetting.ThinkingToContent); err != nil {
				return reports.failure(info, types.NewError(err, types.ErrorCodeBadResponse))
			}
		}
	}
	text, toolCount := output.billingText()
	usage, public, err := reports.finish(c, info, text, toolCount)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if info.RelayFormat == types.RelayFormatOpenAI {
		writeChatTrailer(c, info, lastFrame, usage, public)
	} else if pendingChoice != "" || lastFrame != "" {
		if pendingChoice == "" {
			pendingChoice = lastFrame
		}
		pendingChoice, _ = sjson.Set(pendingChoice, "usage", usage)
		if err := HandleStreamFormat(c, info, pendingChoice, false, false); err != nil {
			logger.LogError(c, "error sending final choice: "+err.Error())
		}
		if info.RelayFormat == types.RelayFormatClaude && !info.EnsureClaudeConvertInfo().Done {
			// An upstream can end after content without an explicit finish reason.
			if err := HandleStreamFormat(c, info, `{"choices":[]}`, false, false); err != nil {
				logger.LogError(c, "error closing Claude stream: "+err.Error())
			}
		}
	}
	return usage, nil
}

func writeChatTrailer(c *gin.Context, info *relaycommon.RelayInfo, lastFrame string, usage *dto.Usage, public []byte) {
	if info.ShouldIncludeUsage {
		meta := gjson.Parse(lastFrame)
		model := meta.Get("model").String()
		if model == "" {
			model = info.UpstreamModelName
		}
		frame := helper.GenerateFinalUsageResponse(meta.Get("id").String(), meta.Get("created").Int(), info.ResponseModel(model), *usage)
		frame.SetSystemFingerprint(meta.Get("system_fingerprint").String())
		envelope, _ := common.Marshal(frame)
		envelope, _ = sjson.SetRawBytes(envelope, "usage", public)
		_ = helper.StringData(c, string(envelope))
	}
	helper.Done(c)
}

func collectStreamFunctionCallNames(data string, seen map[string]struct{}, names *[]string) {
	var streamResponse dto.ChatCompletionsStreamResponse
	if err := common.UnmarshalJsonStr(data, &streamResponse); err != nil {
		return
	}
	for _, choice := range streamResponse.Choices {
		for i, tc := range choice.Delta.ToolCalls {
			name := tc.Function.Name
			if name == "" {
				continue
			}
			toolIdx := i
			if tc.Index != nil {
				toolIdx = *tc.Index
			}
			key := fmt.Sprintf("%d-%d", choice.Index, toolIdx)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			*names = append(*names, name)
		}
	}
}

func OpenaiHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	var simpleResponse dto.OpenAITextResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	logger.LogDebug(c, "upstream response body: %s", responseBody)
	// Unmarshal to simpleResponse
	if info.ChannelType == constant.ChannelTypeOpenRouter && info.ChannelOtherSettings.IsOpenRouterEnterprise() {
		// 尝试解析为 openrouter enterprise
		var enterpriseResponse openrouter.OpenRouterEnterpriseResponse
		err = common.Unmarshal(responseBody, &enterpriseResponse)
		if err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		if enterpriseResponse.Success {
			responseBody = enterpriseResponse.Data
		} else {
			logger.LogError(c, fmt.Sprintf("openrouter enterprise response success=false, data: %s", enterpriseResponse.Data))
			return nil, types.NewOpenAIError(fmt.Errorf("openrouter response success=false"), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
	}

	upstreamBody := responseBody
	responseBody, usage, failure := decodeChatResponse(info, responseBody, &simpleResponse)
	if failure != nil {
		if responseBody != nil && nativeBilledFailure(info, resp, usage, types.RelayFormatOpenAI) && gjson.ValidBytes(responseBody) {
			body := publicChatFailure(responseBody, usage)
			if model := info.ResponseModel(gjson.GetBytes(body, "model").String()); model != "" {
				if withModel, err := sjson.SetBytes(body, "model", model); err == nil {
					body = withModel
				}
			}
			markBilledFailure(c)
			service.IOCopyBytesGracefully(c, resp, body)
		}
		return usage, failure
	}
	responseBody, failure = finishChatJSON(c, info, responseBody, usage, nil)
	if failure != nil {
		return nil, failure
	}
	failed := func(err error) (*dto.Usage, *types.NewAPIError) {
		return failedChatConversion(info, upstreamBody, types.NewError(err, types.ErrorCodeBadResponseBody))
	}

	for _, choice := range simpleResponse.Choices {
		if choice.FinishReason == constant.FinishReasonContentFilter {
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "openai_finish_reason=content_filter")
			break
		}
	}

	for _, choice := range simpleResponse.Choices {
		for _, tc := range choice.Message.ParseToolCalls() {
			info.CountBillableToolCall(dto.BuildInCallFunctionCall, tc.Function.Name)
		}
	}

	forceFormat := false
	if info.ChannelSetting.ForceFormat {
		forceFormat = true
	}

	originalResponseModel := simpleResponse.Model
	simpleResponse.Model = info.ResponseModel(simpleResponse.Model)

	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		if simpleResponse.Model != originalResponseModel {
			responseBody, err = sjson.SetBytes(responseBody, "model", simpleResponse.Model)
			if err != nil {
				return failed(err)
			}
		}
		if forceFormat {
			responseBody, err = common.Marshal(simpleResponse)
			if err != nil {
				return failed(err)
			}
		} else {
			break
		}
	case types.RelayFormatClaude:
		convertResult, err := relayconvert.ConvertResponse(c, info, types.RelayFormatClaude, &simpleResponse)
		if err != nil {
			return failed(err)
		}
		claudeRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return failed(err)
		}
		responseBody = claudeRespStr
	case types.RelayFormatGemini:
		convertResult, err := relayconvert.ConvertResponse(c, info, types.RelayFormatGemini, &simpleResponse)
		if err != nil {
			return failed(err)
		}
		geminiRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return failed(err)
		}
		responseBody = geminiRespStr
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)

	return usage, nil
}

// Re-read only the upstream report. Conversion may already have filled gaps
// from local estimates, which cannot confirm usage on a failed response.
func failedChatConversion(info *relaycommon.RelayInfo, body []byte, failure *types.NewAPIError) (*dto.Usage, *types.NewAPIError) {
	var reports chatStreamUsage
	raw := gjson.GetBytes(body, "usage")
	if !gjson.ValidBytes(body) || !raw.IsObject() || reports.observe(raw) != nil {
		return nil, failure
	}
	reports.observeCache(info.ChannelType, string(body))
	return reports.failure(info, failure)
}

// The original Chat and native Responses JSON handlers returned a typed
// top-level error with its HTTP status, without settling its usage.
func jsonRejection(body string) *types.NewAPIError {
	err := dto.GetOpenAIError(gjson.Get(body, "error").Value())
	if err == nil || err.Type == "" {
		return nil
	}
	return types.WithOpenAIError(*err, http.StatusOK)
}

// Both native Chat and Chat-to-Responses consume the same upstream JSON.
// Detect in-band failures before filling missing counters or writing a reply.
func decodeChatResponse(info *relaycommon.RelayInfo, body []byte, response *dto.OpenAITextResponse) ([]byte, *dto.Usage, *types.NewAPIError) {
	var reports chatStreamUsage
	data := string(body)
	if failure := reports.observeError(data, false); failure != nil {
		if rejection := jsonRejection(data); rejection != nil {
			return nil, nil, rejection
		}
		reports.observeCache(info.ChannelType, data)
		usage, failure := reports.failure(info, failure)
		return body, usage, failure
	}
	body, err := normalizeChatUsageBody(body)
	if err != nil {
		return nil, nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	if err := common.Unmarshal(body, response); err != nil {
		usage, failure := failedChatConversion(info, body, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError))
		return nil, usage, failure
	}
	return body, &response.Usage, nil
}

// A Chat-compatible endpoint can also serve embeddings or moderation results
// without choices. Only enforce the empty-output policy on text requests.
func finishChatJSON(c *gin.Context, info *relaycommon.RelayInfo, body []byte, u *dto.Usage, converted *dto.OpenAIResponsesResponse) ([]byte, *types.NewAPIError) {
	raw := gjson.GetBytes(body, "usage")
	hasPrompt := raw.Get("prompt_tokens").Type == gjson.Number
	hasCompletion := raw.Get("completion_tokens").Type == gjson.Number
	hasTotal := raw.Get("total_tokens").Type == gjson.Number
	u.ExplicitZeroCounts = hasPrompt && hasCompletion && u.PromptTokens == 0 && u.CompletionTokens == 0 && u.TotalTokens > 0
	if !hasPrompt || !hasCompletion || !hasTotal {
		var output chatStreamOutput
		hasOutput := false
		choices := gjson.GetBytes(body, "choices")
		if converted != nil {
			hasOutput = output.addResponsesOutput(converted)
		} else {
			choices.ForEach(func(_, choice gjson.Result) bool {
				if chatChoicePayload(choice, &output) {
					hasOutput = true
				}
				return true
			})
		}
		chat := converted != nil || info.RelayMode == relayconstant.RelayModeChatCompletions ||
			info.RelayMode == relayconstant.RelayModeCompletions || info.RelayMode == relayconstant.RelayModeUnknown && choices.Exists()
		if chat && !hasOutput && !hasPrompt && !hasCompletion && !hasTotal && !dto.HasOpenAIUsageTokens(u) {
			if failure := emptyChatFailure(info); failure != nil {
				return nil, failure
			}
		}
		text, tools := output.billingText()
		var err error
		body, err = completeChatCounters(c, info, body, u, text, tools, false)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	}
	applyUsagePostProcessing(info, u, body)
	return body, nil
}

// Translate Responses-style aliases before checking which Chat counters
// are missing. Keep the rest of the provider response byte-for-byte.
func normalizeChatUsageBody(body []byte) ([]byte, error) {
	raw := gjson.GetBytes(body, "usage")
	if !raw.Get("input_tokens").Exists() && !raw.Get("output_tokens").Exists() &&
		!raw.Get("input_tokens_details").Exists() && !raw.Get("output_tokens_details").Exists() {
		return body, nil
	}
	var fields map[string]json.RawMessage
	if err := common.UnmarshalJsonStr(raw.Raw, &fields); err != nil {
		return nil, err
	}
	if err := relaycommon.NormalizeUsageAliases(fields, true); err != nil {
		return nil, err
	}
	encoded, err := common.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return sjson.SetRawBytes(body, "usage", encoded)
}

// Prefer reported counters, then exact differences; only estimate what is missing.
func fillMissingChatUsage(body []byte, u *dto.Usage, estimatePrompt, estimateCompletion func() int) ([]byte, error) {
	raw := gjson.GetBytes(body, "usage")
	hasPrompt := raw.Get("prompt_tokens").Type == gjson.Number
	hasCompletion := raw.Get("completion_tokens").Type == gjson.Number
	hasTotal := raw.Get("total_tokens").Type == gjson.Number
	// Local estimates cannot erase confirmed reasoning, media or cached tokens.
	input, output := chatDetailCounts(u.PromptTokensDetails, u.CompletionTokenDetails)
	if !hasCompletion {
		if hasTotal && hasPrompt && u.TotalTokens >= u.PromptTokens {
			u.CompletionTokens = u.TotalTokens - u.PromptTokens
		} else if hasTotal && u.TotalTokens == 0 {
			u.CompletionTokens = 0
		} else {
			u.CompletionTokens = max(output, estimateCompletion())
			if hasTotal && u.TotalTokens >= 0 {
				u.CompletionTokens = min(u.CompletionTokens, max(0, u.TotalTokens-input))
			}
		}
	}
	if !hasPrompt {
		if hasTotal && u.TotalTokens >= u.CompletionTokens {
			u.PromptTokens = u.TotalTokens - u.CompletionTokens
		} else {
			u.PromptTokens = max(input, estimatePrompt())
		}
	}
	if !hasTotal {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	for _, counter := range []struct {
		name    string
		present bool
		value   int
	}{
		{"prompt_tokens", hasPrompt, u.PromptTokens},
		{"completion_tokens", hasCompletion, u.CompletionTokens},
		{"total_tokens", hasTotal, u.TotalTokens},
	} {
		if !counter.present {
			var err error
			body, err = sjson.SetBytes(body, "usage."+counter.name, counter.value)
			if err != nil {
				return nil, err
			}
		}
	}
	return body, nil
}

func streamTTSResponse(c *gin.Context, resp *http.Response) {
	c.Writer.WriteHeaderNow()

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		logger.LogWarn(c, "streaming not supported")
		_, err := io.Copy(c.Writer, resp.Body)
		if err != nil {
			logger.LogWarn(c, err.Error())
		}
		return
	}

	buffer := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buffer)
		//logger.LogInfo(c, fmt.Sprintf("streamTTSResponse read %d bytes", n))
		if n > 0 {
			if _, writeErr := c.Writer.Write(buffer[:n]); writeErr != nil {
				logger.LogError(c, writeErr.Error())
				break
			}
			flusher.Flush()
		}
		if err != nil {
			if err != io.EOF {
				logger.LogError(c, err.Error())
			}
			break
		}
	}
}

// Each direction has its own reader and writer. Only the running token
// estimate and session settings are shared between the two readers.
type realtimeAccounting struct {
	mu        sync.Mutex
	local     dto.RealtimeUsage
	completed realtimeIDs
	stopped   bool
}

func (a *realtimeAccounting) record(c *gin.Context, info *relaycommon.RelayInfo, event dto.RealtimeEvent, fromClient bool) (*dto.RealtimeUsage, error) {
	a.mu.Lock()
	if a.stopped {
		a.mu.Unlock()
		return nil, errors.New("realtime ID tracking stopped")
	}
	var trackErr error
	done := !fromClient && event.Type == dto.RealtimeEventTypeResponseDone
	if done {
		if event.Response == nil {
			a.mu.Unlock()
			return nil, fmt.Errorf("missing realtime response")
		}
		key, prefix := event.Response.ID, "response:"
		if key == "" && event.EventId != "" {
			key, prefix = event.EventId, "event:"
		}
		if key != "" {
			digest := sha256.Sum256([]byte(prefix + key))
			fresh, err := a.completed.add(digest)
			if err != nil {
				a.stopped = true
				trackErr = fmt.Errorf("track realtime response ID: %w", err)
				if !fresh {
					// A failed lookup could be a replay. Neither its usage nor the
					// local estimate may be charged on disconnect.
					estimate := a.local
					a.local = dto.RealtimeUsage{}
					a.mu.Unlock()
					return nil, errors.Join(trackErr, reviewRealtimeTurn(info, digest, event.Response.Usage, estimate))
				}
			} else if !fresh {
				a.mu.Unlock()
				return nil, nil
			}
		}
	}
	defer a.mu.Unlock()
	if done && event.Response.Usage != nil {
		// A creation/append error follows a conclusive miss. Settle this
		// last turn normally, then stop before accepting another frame.
		a.local = dto.RealtimeUsage{}
		return event.Response.Usage, trackErr
	}
	if fromClient && event.Type == dto.RealtimeEventTypeSessionUpdate && event.Session != nil && event.Session.Tools != nil {
		info.RealtimeTools = event.Session.Tools
	}
	if !fromClient && (event.Type == dto.RealtimeEventTypeSessionUpdated || event.Type == dto.RealtimeEventTypeSessionCreated) {
		if event.Session != nil {
			info.InputAudioFormat = common.GetStringIfEmpty(event.Session.InputAudioFormat, info.InputAudioFormat)
			info.OutputAudioFormat = common.GetStringIfEmpty(event.Session.OutputAudioFormat, info.OutputAudioFormat)
		}
		return nil, nil
	}
	text, audio, err := service.CountTokenRealtime(info, event, info.UpstreamModelName)
	if err != nil {
		return nil, fmt.Errorf("error counting text token: %w", err)
	}
	logger.LogInfo(c, fmt.Sprintf("type: %s, textToken: %d, audioToken: %d", event.Type, text, audio))
	a.local.TotalTokens += text + audio
	if fromClient || done {
		a.local.InputTokens += text + audio
		a.local.InputTokenDetails.TextTokens += text
		a.local.InputTokenDetails.AudioTokens += audio
	} else {
		a.local.OutputTokens += text + audio
		a.local.OutputTokenDetails.TextTokens += text
		a.local.OutputTokenDetails.AudioTokens += audio
	}
	if done {
		info.IsFirstRequest = false
		// Detach before attempting settlement. An error after a partial debit
		// must not replay this same turn in the disconnect fallback.
		usage := a.local
		a.local = dto.RealtimeUsage{}
		return &usage, trackErr
	}
	return nil, nil
}

func OpenaiRealtimeHandler(c *gin.Context, info *relaycommon.RelayInfo) (*types.NewAPIError, *dto.RealtimeUsage) {
	if info == nil || info.ClientWs == nil || info.TargetWs == nil {
		return types.NewError(fmt.Errorf("invalid websocket connection"), types.ErrorCodeBadResponse), nil
	}
	info.IsStream = true
	if info.Billing != nil {
		defer model.MaintainRealtimeLease(info.RequestId)()
	}
	var accounting realtimeAccounting
	sumUsage := &dto.RealtimeUsage{}
	finished := make(chan error, 2)
	var readers sync.WaitGroup
	forward := func(src, dst *websocket.Conn, fromClient bool) {
		defer readers.Done()
		var err error
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic in realtime reader: %v", r)
			}
			finished <- err
		}()
		for {
			var message []byte
			_, message, err = src.ReadMessage()
			if err != nil {
				if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					err = nil
				}
				return
			}
			if !fromClient {
				info.SetFirstResponseTime()
			}
			var event dto.RealtimeEvent
			if err = common.Unmarshal(message, &event); err != nil {
				return
			}
			completed, recordErr := accounting.record(c, info, event, fromClient)
			// Only upstream response.done events produce a completed turn.
			// Neither settlement nor socket I/O runs under the accounting lock.
			if completed != nil {
				if err = preConsumeUsage(c, info, completed, sumUsage); err != nil {
					err = errors.Join(recordErr, err)
					return
				}
				logger.LogInfo(c, fmt.Sprintf("realtime streaming sumUsage: %v", sumUsage))
			}
			if recordErr != nil {
				err = recordErr
				// Only try to forward a confirmed turn. A stalled peer must
				// not prevent shutdown after losing the index.
				if completed == nil {
					return
				}
				if deadlineErr := dst.SetWriteDeadline(time.Now().Add(2 * time.Second)); deadlineErr != nil {
					err = errors.Join(err, deadlineErr)
					return
				}
			}
			if writeErr := dst.WriteMessage(websocket.TextMessage, message); writeErr != nil || recordErr != nil {
				err = errors.Join(recordErr, writeErr)
				return
			}
		}
	}
	readers.Add(2)
	go forward(info.ClientWs, info.TargetWs, true)
	go forward(info.TargetWs, info.ClientWs, false)
	select {
	case err := <-finished:
		if err != nil {
			logger.LogError(c, "realtime error: "+err.Error())
		}
	case <-c.Request.Context().Done():
	}
	// Unblock both socket operations before joining. No reader can mutate
	// the final usage or the pooled Gin context after this handler returns.
	_ = info.ClientWs.Close()
	_ = info.TargetWs.Close()
	readers.Wait()
	if err := accounting.completed.close(); err != nil {
		logger.LogError(c, "close realtime ID file: "+err.Error())
	}
	if accounting.local.TotalTokens != 0 {
		_ = preConsumeUsage(c, info, &accounting.local, sumUsage)
	}
	return nil, sumUsage
}

func preConsumeUsage(ctx *gin.Context, info *relaycommon.RelayInfo, usage *dto.RealtimeUsage, totalUsage *dto.RealtimeUsage) error {
	if usage == nil || totalUsage == nil {
		return fmt.Errorf("invalid usage pointer")
	}

	totalUsage.TotalTokens += usage.TotalTokens
	totalUsage.InputTokens += usage.InputTokens
	totalUsage.OutputTokens += usage.OutputTokens
	totalUsage.InputTokenDetails.CachedTokens += usage.InputTokenDetails.CachedTokens
	totalUsage.InputTokenDetails.TextTokens += usage.InputTokenDetails.TextTokens
	totalUsage.InputTokenDetails.AudioTokens += usage.InputTokenDetails.AudioTokens
	totalUsage.OutputTokenDetails.TextTokens += usage.OutputTokenDetails.TextTokens
	totalUsage.OutputTokenDetails.AudioTokens += usage.OutputTokenDetails.AudioTokens
	// Reserve only the difference from the amount held for this connection.
	return service.PreWssConsumeQuota(ctx, info, totalUsage)
}

// OpenaiHandlerWithUsage is shared by the OpenAI and xAI image adaptors.
func OpenaiHandlerWithUsage(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid image response"), types.ErrorCodeBadResponse, http.StatusBadGateway)
	}
	if info.IsStream || strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return OpenaiImageStreamHandler(c, info, resp)
	}
	return OpenaiImageHandler(c, info, resp)
}

func applyUsagePostProcessing(info *relaycommon.RelayInfo, usage *dto.Usage, responseBody []byte) {
	if info == nil || usage == nil {
		return
	}

	usage.ApplyOutputTokenDetails()

	switch info.ChannelType {
	case constant.ChannelTypeDeepSeek:
		if usage.PromptTokensDetails.CachedTokens == 0 && usage.PromptCacheHitTokens != 0 {
			usage.PromptTokensDetails.CachedTokens = usage.PromptCacheHitTokens
		}
	case constant.ChannelTypeZhipu_v4:
		// 智普的cached_tokens在标准位置: usage.prompt_tokens_details.cached_tokens
		if usage.PromptTokensDetails.CachedTokens == 0 {
			if usage.InputTokensDetails != nil && usage.InputTokensDetails.CachedTokens > 0 {
				usage.PromptTokensDetails.CachedTokens = usage.InputTokensDetails.CachedTokens
			} else if cachedTokens, ok := extractCachedTokensFromBody(responseBody); ok {
				usage.PromptTokensDetails.CachedTokens = cachedTokens
			} else if usage.PromptCacheHitTokens > 0 {
				usage.PromptTokensDetails.CachedTokens = usage.PromptCacheHitTokens
			}
		}
	case constant.ChannelTypeMoonshot:
		// Moonshot的cached_tokens在非标准位置: choices[].usage.cached_tokens
		if usage.PromptTokensDetails.CachedTokens == 0 {
			if usage.InputTokensDetails != nil && usage.InputTokensDetails.CachedTokens > 0 {
				usage.PromptTokensDetails.CachedTokens = usage.InputTokensDetails.CachedTokens
			} else if cachedTokens, ok := extractMoonshotCachedTokensFromBody(responseBody); ok {
				usage.PromptTokensDetails.CachedTokens = cachedTokens
			} else if cachedTokens, ok := extractCachedTokensFromBody(responseBody); ok {
				usage.PromptTokensDetails.CachedTokens = cachedTokens
			} else if usage.PromptCacheHitTokens > 0 {
				usage.PromptTokensDetails.CachedTokens = usage.PromptCacheHitTokens
			}
		}
	case constant.ChannelTypeOpenAI:
		if usage.PromptTokensDetails.CachedTokens == 0 {
			if cachedTokens, ok := extractLlamaCachedTokensFromBody(responseBody); ok {
				usage.PromptTokensDetails.CachedTokens = cachedTokens
			}
		}
	}
}

func extractCachedTokensFromBody(body []byte) (int, bool) {
	if len(body) == 0 {
		return 0, false
	}

	var payload struct {
		Usage struct {
			PromptTokensDetails struct {
				CachedTokens *int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			CachedTokens         *int `json:"cached_tokens"`
			PromptCacheHitTokens *int `json:"prompt_cache_hit_tokens"`
		} `json:"usage"`
	}

	if err := common.Unmarshal(body, &payload); err != nil {
		return 0, false
	}

	if payload.Usage.PromptTokensDetails.CachedTokens != nil {
		return *payload.Usage.PromptTokensDetails.CachedTokens, true
	}
	if payload.Usage.CachedTokens != nil {
		return *payload.Usage.CachedTokens, true
	}
	if payload.Usage.PromptCacheHitTokens != nil {
		return *payload.Usage.PromptCacheHitTokens, true
	}
	return 0, false
}

// extractMoonshotCachedTokensFromBody 从Moonshot的非标准位置提取cached_tokens
// Moonshot的流式响应格式: {"choices":[{"usage":{"cached_tokens":111}}]}
func extractMoonshotCachedTokensFromBody(body []byte) (int, bool) {
	if len(body) == 0 {
		return 0, false
	}

	var payload struct {
		Choices []struct {
			Usage struct {
				CachedTokens *int `json:"cached_tokens"`
			} `json:"usage"`
		} `json:"choices"`
	}

	if err := common.Unmarshal(body, &payload); err != nil {
		return 0, false
	}

	// 遍历choices查找cached_tokens
	for _, choice := range payload.Choices {
		if choice.Usage.CachedTokens != nil && *choice.Usage.CachedTokens > 0 {
			return *choice.Usage.CachedTokens, true
		}
	}

	return 0, false
}

// extractLlamaCachedTokensFromBody 从llama.cpp的非标准位置提取cache_n
func extractLlamaCachedTokensFromBody(body []byte) (int, bool) {
	if len(body) == 0 {
		return 0, false
	}

	var payload struct {
		Timings struct {
			CachedTokens *int `json:"cache_n"`
		} `json:"timings"`
	}

	if err := common.Unmarshal(body, &payload); err != nil {
		return 0, false
	}

	if payload.Timings.CachedTokens == nil {
		return 0, false
	}
	return *payload.Timings.CachedTokens, true
}
