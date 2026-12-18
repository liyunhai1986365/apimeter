package openai

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel/openrouter"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/bytedance/gopkg/util/gopool"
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
	seenStreamToolCalls := make(map[string]struct{})
	var streamFunctionCallNames []string

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if data == "" {
			return
		}
		lastFrame = data
		reports.observeCache(info.ChannelType, data)
		if streamErr = reports.observeError(data); streamErr != nil {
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
				sr.Error(err)
			}
		}
	})

	if streamErr != nil {
		return reports.failure(info, streamErr)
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

// Both native Chat and Chat-to-Responses consume the same upstream JSON.
// Detect in-band failures before filling missing counters or writing a reply.
func decodeChatResponse(info *relaycommon.RelayInfo, body []byte, response *dto.OpenAITextResponse) ([]byte, *dto.Usage, *types.NewAPIError) {
	var reports chatStreamUsage
	if failure := reports.observeError(string(body)); failure != nil {
		reports.observeCache(info.ChannelType, string(body))
		usage, failure := reports.failure(info, failure)
		return nil, usage, failure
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
		body, err = completeChatCounters(c, info, body, u, text, tools)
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

func OpenaiRealtimeHandler(c *gin.Context, info *relaycommon.RelayInfo) (*types.NewAPIError, *dto.RealtimeUsage) {
	if info == nil || info.ClientWs == nil || info.TargetWs == nil {
		return types.NewError(fmt.Errorf("invalid websocket connection"), types.ErrorCodeBadResponse), nil
	}

	info.IsStream = true
	clientConn := info.ClientWs
	targetConn := info.TargetWs

	clientClosed := make(chan struct{})
	targetClosed := make(chan struct{})
	sendChan := make(chan []byte, 100)
	receiveChan := make(chan []byte, 100)
	errChan := make(chan error, 2)

	usage := &dto.RealtimeUsage{}
	localUsage := &dto.RealtimeUsage{}
	sumUsage := &dto.RealtimeUsage{}

	gopool.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				errChan <- fmt.Errorf("panic in client reader: %v", r)
			}
		}()
		for {
			select {
			case <-c.Done():
				return
			default:
				_, message, err := clientConn.ReadMessage()
				if err != nil {
					if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
						errChan <- fmt.Errorf("error reading from client: %v", err)
					}
					close(clientClosed)
					return
				}

				realtimeEvent := &dto.RealtimeEvent{}
				err = common.Unmarshal(message, realtimeEvent)
				if err != nil {
					errChan <- fmt.Errorf("error unmarshalling message: %v", err)
					return
				}

				if realtimeEvent.Type == dto.RealtimeEventTypeSessionUpdate {
					if realtimeEvent.Session != nil {
						if realtimeEvent.Session.Tools != nil {
							info.RealtimeTools = realtimeEvent.Session.Tools
						}
					}
				}

				textToken, audioToken, err := service.CountTokenRealtime(info, *realtimeEvent, info.UpstreamModelName)
				if err != nil {
					errChan <- fmt.Errorf("error counting text token: %v", err)
					return
				}
				logger.LogInfo(c, fmt.Sprintf("type: %s, textToken: %d, audioToken: %d", realtimeEvent.Type, textToken, audioToken))
				localUsage.TotalTokens += textToken + audioToken
				localUsage.InputTokens += textToken + audioToken
				localUsage.InputTokenDetails.TextTokens += textToken
				localUsage.InputTokenDetails.AudioTokens += audioToken

				err = helper.WssString(c, targetConn, string(message))
				if err != nil {
					errChan <- fmt.Errorf("error writing to target: %v", err)
					return
				}

				select {
				case sendChan <- message:
				default:
				}
			}
		}
	})

	gopool.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				errChan <- fmt.Errorf("panic in target reader: %v", r)
			}
		}()
		for {
			select {
			case <-c.Done():
				return
			default:
				_, message, err := targetConn.ReadMessage()
				if err != nil {
					if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
						errChan <- fmt.Errorf("error reading from target: %v", err)
					}
					close(targetClosed)
					return
				}
				info.SetFirstResponseTime()
				realtimeEvent := &dto.RealtimeEvent{}
				err = common.Unmarshal(message, realtimeEvent)
				if err != nil {
					errChan <- fmt.Errorf("error unmarshalling message: %v", err)
					return
				}

				if realtimeEvent.Type == dto.RealtimeEventTypeResponseDone {
					realtimeUsage := realtimeEvent.Response.Usage
					if realtimeUsage != nil {
						usage.TotalTokens += realtimeUsage.TotalTokens
						usage.InputTokens += realtimeUsage.InputTokens
						usage.OutputTokens += realtimeUsage.OutputTokens
						usage.InputTokenDetails.AudioTokens += realtimeUsage.InputTokenDetails.AudioTokens
						usage.InputTokenDetails.CachedTokens += realtimeUsage.InputTokenDetails.CachedTokens
						usage.InputTokenDetails.TextTokens += realtimeUsage.InputTokenDetails.TextTokens
						usage.OutputTokenDetails.AudioTokens += realtimeUsage.OutputTokenDetails.AudioTokens
						usage.OutputTokenDetails.TextTokens += realtimeUsage.OutputTokenDetails.TextTokens
						err := preConsumeUsage(c, info, usage, sumUsage)
						if err != nil {
							errChan <- fmt.Errorf("error consume usage: %v", err)
							return
						}
						// 本次计费完成，清除
						usage = &dto.RealtimeUsage{}

						localUsage = &dto.RealtimeUsage{}
					} else {
						textToken, audioToken, err := service.CountTokenRealtime(info, *realtimeEvent, info.UpstreamModelName)
						if err != nil {
							errChan <- fmt.Errorf("error counting text token: %v", err)
							return
						}
						logger.LogInfo(c, fmt.Sprintf("type: %s, textToken: %d, audioToken: %d", realtimeEvent.Type, textToken, audioToken))
						localUsage.TotalTokens += textToken + audioToken
						info.IsFirstRequest = false
						localUsage.InputTokens += textToken + audioToken
						localUsage.InputTokenDetails.TextTokens += textToken
						localUsage.InputTokenDetails.AudioTokens += audioToken
						err = preConsumeUsage(c, info, localUsage, sumUsage)
						if err != nil {
							errChan <- fmt.Errorf("error consume usage: %v", err)
							return
						}
						// 本次计费完成，清除
						localUsage = &dto.RealtimeUsage{}
						// print now usage
					}
					logger.LogInfo(c, fmt.Sprintf("realtime streaming sumUsage: %v", sumUsage))
					logger.LogInfo(c, fmt.Sprintf("realtime streaming localUsage: %v", localUsage))
					logger.LogInfo(c, fmt.Sprintf("realtime streaming localUsage: %v", localUsage))

				} else if realtimeEvent.Type == dto.RealtimeEventTypeSessionUpdated || realtimeEvent.Type == dto.RealtimeEventTypeSessionCreated {
					realtimeSession := realtimeEvent.Session
					if realtimeSession != nil {
						// update audio format
						info.InputAudioFormat = common.GetStringIfEmpty(realtimeSession.InputAudioFormat, info.InputAudioFormat)
						info.OutputAudioFormat = common.GetStringIfEmpty(realtimeSession.OutputAudioFormat, info.OutputAudioFormat)
					}
				} else {
					textToken, audioToken, err := service.CountTokenRealtime(info, *realtimeEvent, info.UpstreamModelName)
					if err != nil {
						errChan <- fmt.Errorf("error counting text token: %v", err)
						return
					}
					logger.LogInfo(c, fmt.Sprintf("type: %s, textToken: %d, audioToken: %d", realtimeEvent.Type, textToken, audioToken))
					localUsage.TotalTokens += textToken + audioToken
					localUsage.OutputTokens += textToken + audioToken
					localUsage.OutputTokenDetails.TextTokens += textToken
					localUsage.OutputTokenDetails.AudioTokens += audioToken
				}

				err = helper.WssString(c, clientConn, string(message))
				if err != nil {
					errChan <- fmt.Errorf("error writing to client: %v", err)
					return
				}

				select {
				case receiveChan <- message:
				default:
				}
			}
		}
	})

	select {
	case <-clientClosed:
	case <-targetClosed:
	case err := <-errChan:
		//return service.OpenAIErrorWrapper(err, "realtime_error", http.StatusInternalServerError), nil
		logger.LogError(c, "realtime error: "+err.Error())
	case <-c.Done():
	}

	if usage.TotalTokens != 0 {
		_ = preConsumeUsage(c, info, usage, sumUsage)
	}

	if localUsage.TotalTokens != 0 {
		_ = preConsumeUsage(c, info, localUsage, sumUsage)
	}

	// check usage total tokens, if 0, use local usage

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
	// clear usage
	err := service.PreWssConsumeQuota(ctx, info, usage)
	return err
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
