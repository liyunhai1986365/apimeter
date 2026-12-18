package gemini

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func buildUsageFromGeminiMetadata(metadata *dto.GeminiUsageMetadata, fallbackPromptTokens int) dto.Usage {
	usage := relayconvert.UsageFromGeminiMetadata(metadata, fallbackPromptTokens)
	if usage == nil {
		return dto.Usage{}
	}
	return *usage
}

func attachEstimatedGeminiBillingUsage(usage *dto.Usage) *dto.Usage {
	if usage != nil && usage.BillingUsage == nil {
		usage.BillingUsage = dto.NewEstimatedGeminiChatBillingUsage(usage)
	}
	return usage
}

// patchGeminiZeroCompletionUsage estimates completion tokens locally when upstream
// usageMetadata was billable but reported zero completion tokens even though output
// content was actually received. Typical case: the client aborts a stream before the
// final chunk that carries candidatesTokenCount, leaving prompt-only metadata; without
// this patch the output side would settle at zero quota.
func patchGeminiZeroCompletionUsage(c *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage, responseText string, imageTokens int) {
	if usage == nil || usage.CompletionTokens > 0 {
		return
	}
	if responseText == "" && imageTokens == 0 {
		return
	}
	estimated := service.ResponseText2Usage(c, responseText, info.UpstreamModelName, usage.PromptTokens)
	usage.CompletionTokens = estimated.CompletionTokens
	if usage.CompletionTokens == 0 {
		usage.CompletionTokens = imageTokens
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	// Overwrite the metadata-derived billing usage: effectiveBillingUsage prefers
	// BillingUsage during settlement, so keeping the prompt-only metadata there
	// would still bill zero completion tokens.
	usage.BillingUsage = dto.NewEstimatedGeminiChatBillingUsage(usage)
}

func geminiResponseUsageText(response *dto.GeminiChatResponse) string {
	if response == nil {
		return ""
	}
	var text strings.Builder
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			if part.Text != "" && (!part.Thought || response.UsageMetadata.ThoughtsTokenCount == 0) {
				text.WriteString(part.Text)
			}
		}
	}
	return text.String()
}

// geminiGroundingCounter accumulates Google Search grounding across one
// upstream response (every stream frame and candidate). Gemini 3 bills each
// unique non-empty search query ("we ignore the empty web search queries when
// counting unique queries", ai.google.dev/gemini-api/docs/google-search);
// Gemini 2.5 and older bill once per grounded prompt, counted here when the
// response carries any search query. Both quantities are recorded and the
// tool price table decides which one costs money for a model. Image-search
// queries count like web-search queries; Google documents no separate rule.
// Google documents no response field holding the billed count, so the unique
// query set is the best available evidence, not a guaranteed match.
type geminiGroundingCounter struct {
	queries map[string]struct{}
}

func (g *geminiGroundingCounter) observe(response *dto.GeminiChatResponse) {
	for _, candidate := range response.Candidates {
		metadata := candidate.GroundingMetadata
		if metadata == nil {
			continue
		}
		for _, query := range slices.Concat(metadata.WebSearchQueries, metadata.ImageSearchQueries) {
			query = strings.TrimSpace(query)
			if query == "" {
				continue
			}
			if g.queries == nil {
				g.queries = make(map[string]struct{})
			}
			g.queries[query] = struct{}{}
		}
	}
}

func (g *geminiGroundingCounter) commit(info *relaycommon.RelayInfo) {
	if len(g.queries) == 0 {
		return
	}
	info.SetBillableToolCount(dto.BuildInToolGoogleSearch, len(g.queries))
	info.SetBillableToolCount(relaycommon.GoogleSearchGroundedPromptTool, 1)
}

func buildUsageFromGeminiResponse(c *gin.Context, info *relaycommon.RelayInfo, response *dto.GeminiChatResponse) dto.Usage {
	metadata := response.GetUsageMetadata()
	ctx := context.Background()
	if c != nil && c.Request != nil {
		ctx = c.Request.Context()
	}
	if info.UpstreamModelName == "gemini-nano-banana-3" {
		images, markup := geminiOutputEstimate(ctx, info, response)
		return nanoBananaUsage(c, info, metadata, geminiResponseUsageText(response), images, markup)
	}
	if dto.HasGeminiUsageMetadataTokens(metadata) {
		usage := buildUsageFromGeminiMetadata(metadata, info.GetEstimatePromptTokens())
		if usage.CompletionTokens == 0 {
			images, _ := geminiOutputEstimate(ctx, info, response)
			patchGeminiZeroCompletionUsage(c, info, &usage, geminiResponseUsageText(response), images)
		}
		return usage
	}
	usage := service.ResponseText2Usage(c, geminiResponseUsageText(response), info.UpstreamModelName, info.GetEstimatePromptTokens())
	attachEstimatedGeminiBillingUsage(usage)
	return *usage
}

type geminiImageEstimate struct {
	markupTokens int
	inputs       map[[32]byte]bool
	tokens       int
	pngTokens    int
	svg          bool
}

func (estimate *geminiImageEstimate) observe(ctx context.Context, model string, part dto.GeminiPart) {
	if part.InlineData == nil || part.InlineData.MimeType == "" {
		return
	}
	if model != "gemini-nano-banana-3" {
		estimate.tokens += 1400
		return
	}
	if part.Thought || part.InlineData.Data == "" {
		return
	}
	switch strings.ToLower(part.InlineData.MimeType) {
	case "image/svg+xml":
		// The free PNG preview can arrive in a different frame from its SVG.
		estimate.svg = true
		estimate.tokens -= estimate.pngTokens
		estimate.pngTokens = 0
		markup, layers := nanoBananaSVGEstimate(ctx, part.InlineData.Data, estimate.inputs)
		estimate.markupTokens += markup
		estimate.tokens += layers
	case "image/png":
		if !estimate.svg {
			tokens := nanoBananaImageTokens(part.InlineData.Data)
			estimate.pngTokens += tokens
			estimate.tokens += tokens
		}
	case "image/jpeg":
		estimate.tokens += nanoBananaImageTokens(part.InlineData.Data)
	}
}

func geminiOutputEstimate(ctx context.Context, info *relaycommon.RelayInfo, response *dto.GeminiChatResponse) (int, int) {
	if response == nil {
		return 0, 0
	}
	total, markup := 0, 0
	for _, candidate := range response.Candidates {
		estimate := geminiImageEstimate{svg: info.GeminiSVGLayering, inputs: info.GeminiSVGInputs}
		for _, part := range candidate.Content.Parts {
			estimate.observe(ctx, info.UpstreamModelName, part)
		}
		total += estimate.tokens
		markup += estimate.markupTokens
	}
	return total, markup
}

func responseGeminiChat2OpenAI(c *gin.Context, response *dto.GeminiChatResponse) *dto.OpenAITextResponse {
	return relayconvert.ResponseGeminiChat2OpenAI(helper.GetResponseID(c), common.GetTimestamp(), response)
}

func streamResponseGeminiChat2OpenAI(geminiResponse *dto.GeminiChatResponse) (*dto.ChatCompletionsStreamResponse, bool) {
	return relayconvert.StreamResponseGeminiChat2OpenAI(geminiResponse)
}

func handleStream(c *gin.Context, info *relaycommon.RelayInfo, resp *dto.ChatCompletionsStreamResponse) error {
	streamData, err := common.Marshal(resp)
	if err != nil {
		return fmt.Errorf("failed to marshal stream response: %w", err)
	}
	err = openai.HandleStreamFormat(c, info, string(streamData), info.ChannelSetting.ForceFormat, info.ChannelSetting.ThinkingToContent)
	if err != nil {
		return fmt.Errorf("failed to handle stream format: %w", err)
	}
	return nil
}

func handleFinalStream(c *gin.Context, info *relaycommon.RelayInfo, resp *dto.ChatCompletionsStreamResponse) error {
	streamData, err := common.Marshal(resp)
	if err != nil {
		return fmt.Errorf("failed to marshal stream response: %w", err)
	}
	openai.HandleFinalResponse(c, info, string(streamData), resp.Id, resp.Created, resp.Model, resp.GetSystemFingerprint(), resp.Usage, false)
	return nil
}

func geminiStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response, callback func(data string, geminiResponse *dto.GeminiChatResponse) bool, observers ...func(*dto.GeminiChatResponse)) (*dto.Usage, *types.NewAPIError) {
	var usage = &dto.Usage{}
	images := make(map[int64]geminiImageEstimate)
	var hasBillableUsageMetadata bool
	var metadataSnapshot *dto.GeminiUsageMetadata
	var grounding geminiGroundingCounter
	defer grounding.commit(info)
	var responseText, thoughtText strings.Builder
	callbackStopped := false
	hasOutput := false
	sawNonErrorFrame := false
	var upstreamErr *types.NewAPIError

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if !callbackStopped && sr.Context().Err() != nil {
			callbackStopped = true
			sr.StopReading(sr.Context().Err())
		}
		var geminiResponse dto.GeminiChatResponse
		if err := common.UnmarshalJsonStr(data, &geminiResponse); err != nil {
			if callbackStopped {
				// A malformed buffered frame must not hide later usage after
				// the output callback has already failed.
				sr.Error(fmt.Errorf("unmarshal: %w", err))
				return
			}
			sr.Stop(fmt.Errorf("unmarshal: %w", err))
			return
		}

		if len(geminiResponse.Candidates) == 0 && geminiResponse.PromptFeedback != nil && geminiResponse.PromptFeedback.BlockReason != nil {
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, fmt.Sprintf("gemini_block_reason=%s", *geminiResponse.PromptFeedback.BlockReason))
		}

		grounding.observe(&geminiResponse)
		// Pure observers collect metadata even after output has stopped. They
		// must not convert chunks or perform I/O while buffered frames drain.
		for _, observe := range observers {
			if observe != nil {
				observe(&geminiResponse)
			}
		}

		for index, candidate := range geminiResponse.Candidates {
			id := candidate.Index
			if id == 0 && index > 0 {
				id = int64(index)
			}
			estimate := images[id]
			estimate.inputs = info.GeminiSVGInputs
			estimate.svg = estimate.svg || info.GeminiSVGLayering
			for _, part := range candidate.Content.Parts {
				estimate.observe(sr.Context(), info.UpstreamModelName, part)
				if part.Text != "" || (part.InlineData != nil && part.InlineData.Data != "") ||
					(part.FileData != nil && part.FileData.FileUri != "") || part.FunctionCall != nil ||
					part.FunctionResponse != nil || part.ExecutableCode != nil || part.CodeExecutionResult != nil {
					hasOutput = true
				}
				if part.Thought && info.UpstreamModelName == "gemini-nano-banana-3" {
					thoughtText.WriteString(part.Text)
				} else if part.Text != "" {
					responseText.WriteString(part.Text)
				}
			}
			images[id] = estimate
		}

		// A zero-only detail frame can rule out a local modality estimate
		// without making an otherwise rejected request billable.
		if metadata := geminiResponse.GetUsageMetadata(); metadata != nil {
			metadataSnapshot = dto.MergeGeminiUsageMetadataNonZero(metadataSnapshot, metadata)
			hasBillableUsageMetadata = hasBillableUsageMetadata || dto.HasGeminiUsageMetadataTokens(metadata)
		}

		if failure := geminiResponse.Error; failure != nil {
			code := failure.Code
			if code < 400 || code > 599 {
				code = http.StatusBadGateway
			}
			message := failure.Message
			if message == "" {
				message = http.StatusText(code)
			}
			upstreamErr = types.WithOpenAIError(types.OpenAIError{Message: message, Code: failure.Status}, code)
			// Native clients can consume the original error, including provider
			// details. Converted clients get their own protocol's terminal event.
			if !callbackStopped && info.RelayFormat == types.RelayFormatGemini && callback(data, &geminiResponse) {
				common.SetContextKey(c, constant.ContextKeyRelayStreamErrorSent, true)
			}
			sr.Stop(upstreamErr)
			return
		}
		sawNonErrorFrame = true
		if !callbackStopped && !callback(data, &geminiResponse) {
			callbackStopped = true
			// Stop generating upstream tokens, but retain authoritative usage
			// already present in the scanner buffer or callback queue.
			sr.StopReading(fmt.Errorf("gemini callback stopped"))
		}
		if !callbackStopped && sr.Context().Err() != nil {
			// EOF can win the status race while the final callback is still
			// blocked. Record a timeout/cancellation that happened during it so
			// finalization cannot mistake that EOF for a successful response.
			callbackStopped = true
			sr.StopReading(sr.Context().Err())
		}
	}, helper.StreamScannerOptions{DrainBufferedOnCancel: true})

	if upstreamErr != nil && !hasOutput && !hasBillableUsageMetadata && len(grounding.queries) == 0 {
		return nil, upstreamErr // Pure upstream rejection, with no work to settle.
	}
	imageTokens, markup := 0, 0
	for _, estimate := range images {
		imageTokens += estimate.tokens
		markup += estimate.markupTokens
	}
	if info.UpstreamModelName == "gemini-nano-banana-3" && (hasBillableUsageMetadata || sawNonErrorFrame || hasOutput || len(grounding.queries) > 0) {
		if metadataSnapshot == nil || metadataSnapshot.ThoughtsTokenCount == 0 {
			responseText.WriteString(thoughtText.String())
		}
		*usage = nanoBananaUsage(c, info, metadataSnapshot, responseText.String(), imageTokens, markup)
	} else if !hasBillableUsageMetadata {
		if sawNonErrorFrame || hasOutput || len(grounding.queries) > 0 {
			usage = service.ResponseText2Usage(c, responseText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		} else {
			usage = &dto.Usage{}
		}
		if imageTokens != 0 && usage.CompletionTokens == 0 {
			usage.CompletionTokens += imageTokens
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
			common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		}
		attachEstimatedGeminiBillingUsage(usage)
	} else {
		*usage = buildUsageFromGeminiMetadata(metadataSnapshot, info.GetEstimatePromptTokens())
		patchGeminiZeroCompletionUsage(c, info, usage, responseText.String(), imageTokens)
	}

	if upstreamErr != nil {
		return usage, upstreamErr
	}
	return usage, geminiStreamFinalizationError(info)
}

func GeminiChatStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (resultUsage *dto.Usage, resultErr *types.NewAPIError) {
	defer func() {
		if resultUsage != nil {
			resultErr = relaycommon.WithStreamUsage(resultErr, resultUsage)
		}
	}()
	id := helper.GetResponseID(c)
	createAt := common.GetTimestamp()

	model := info.ResponseModel(info.UpstreamModelName)
	state := relayconvert.NewGeminiToChatStreamState(id, createAt)
	var conversionErr error
	started := false
	start := func() error {
		if started {
			return nil
		}
		if err := handleStream(c, info, helper.GenerateStartEmptyResponse(id, createAt, model, nil)); err != nil {
			return err
		}
		started = true
		return nil
	}
	usage, apiErr := geminiStreamHandler(c, info, resp, func(data string, response *dto.GeminiChatResponse) bool {
		// Gemini's leading metadata has no Chat counterpart. Don't commit
		// the response before the channel returns a candidate or usage.
		if !started && len(response.Candidates) == 0 && response.PromptFeedback == nil && !dto.HasGeminiUsageMetadataTokens(response.GetUsageMetadata()) {
			return true
		}
		chunks, err := state.ConvertChunk(response, model, nil)
		if err != nil {
			conversionErr = err
			return false
		}
		if err := start(); err != nil {
			conversionErr = err
			return false
		}
		for _, chunk := range chunks {
			if err := handleStream(c, info, chunk); err != nil {
				conversionErr = err
				return false
			}
		}
		return true
	})
	if conversionErr != nil {
		return usage, types.NewOpenAIError(conversionErr, types.ErrorCodeBadResponse, http.StatusBadGateway)
	}
	if apiErr != nil {
		return usage, apiErr
	}
	chunks, err := state.Finalize(model)
	if err != nil {
		return usage, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway)
	}
	if err := start(); err != nil {
		return usage, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway)
	}
	for _, chunk := range chunks {
		if err := handleStream(c, info, chunk); err != nil {
			return usage, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway)
		}
	}

	response := helper.GenerateFinalUsageResponse(id, createAt, info.ResponseModel(info.UpstreamModelName), *usage)
	handleErr := handleFinalStream(c, info, response)
	if handleErr != nil {
		common.SysLog("send final response failed: " + handleErr.Error())
	}
	return usage, nil
}

// Normal EOF and [DONE] may need a synthesized terminal chunk for compatible
// upstreams. A recorded read/parse failure must not be turned into a normal stop.
func geminiStreamFinalizationError(info *relaycommon.RelayInfo) *types.NewAPIError {
	if info == nil || info.StreamStatus == nil {
		return nil
	}
	status := info.StreamStatus
	if status.IsNormalEnd() && status.EndError == nil && !status.HasErrors() {
		return nil
	}
	err := status.EndError
	if err == nil {
		err = fmt.Errorf("Gemini stream ended unexpectedly: %s", status.Summary())
	}
	return types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway)
}

func GeminiChatHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	service.CloseResponseBodyGracefully(resp)
	logger.LogDebug(c, "Gemini response body: %s", responseBody)
	var geminiResponse dto.GeminiChatResponse
	err = common.Unmarshal(responseBody, &geminiResponse)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	var grounding geminiGroundingCounter
	grounding.observe(&geminiResponse)
	grounding.commit(info)
	if len(geminiResponse.Candidates) == 0 {
		usage := buildUsageFromGeminiResponse(c, info, &geminiResponse)

		var newAPIError *types.NewAPIError
		if geminiResponse.PromptFeedback != nil && geminiResponse.PromptFeedback.BlockReason != nil {
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, fmt.Sprintf("gemini_block_reason=%s", *geminiResponse.PromptFeedback.BlockReason))
			newAPIError = types.NewOpenAIError(
				errors.New("request blocked by Gemini API: "+*geminiResponse.PromptFeedback.BlockReason),
				types.ErrorCodePromptBlocked,
				http.StatusBadRequest,
			)
		} else {
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "gemini_empty_candidates")
			newAPIError = types.NewOpenAIError(
				errors.New("empty response from Gemini API"),
				types.ErrorCodeEmptyResponse,
				http.StatusInternalServerError,
			)
		}

		service.ResetStatusCode(newAPIError, c.GetString("status_code_mapping"))

		switch info.RelayFormat {
		case types.RelayFormatClaude:
			c.JSON(newAPIError.StatusCode, gin.H{
				"type":  "error",
				"error": newAPIError.ToClaudeError(),
			})
		default:
			c.JSON(newAPIError.StatusCode, gin.H{
				"error": newAPIError.ToOpenAIError(),
			})
		}
		return &usage, nil
	}
	fullTextResponse := responseGeminiChat2OpenAI(c, &geminiResponse)
	fullTextResponse.Model = info.ResponseModel(info.UpstreamModelName)
	usage := buildUsageFromGeminiResponse(c, info, &geminiResponse)

	fullTextResponse.Usage = usage

	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		responseBody, err = common.Marshal(fullTextResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatClaude:
		convertResult, err := relayconvert.ConvertResponse(c, info, types.RelayFormatClaude, fullTextResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		claudeRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responseBody = claudeRespStr
	case types.RelayFormatGemini:
		break
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)

	return &usage, nil
}

func GeminiEmbeddingHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, types.NewOpenAIError(readErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	var geminiResponse dto.GeminiBatchEmbeddingResponse
	if jsonErr := common.Unmarshal(responseBody, &geminiResponse); jsonErr != nil {
		return nil, types.NewOpenAIError(jsonErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	// convert to openai format response
	openAIResponse := dto.OpenAIEmbeddingResponse{
		Object: "list",
		Data:   make([]dto.OpenAIEmbeddingResponseItem, 0, len(geminiResponse.Embeddings)),
		Model:  info.ResponseModel(info.UpstreamModelName),
	}

	for i, embedding := range geminiResponse.Embeddings {
		openAIResponse.Data = append(openAIResponse.Data, dto.OpenAIEmbeddingResponseItem{
			Object:    "embedding",
			Embedding: embedding.Values,
			Index:     i,
		})
	}

	usage := buildGeminiEmbeddingUsage(c, info, geminiResponse.UsageMetadata)
	openAIResponse.Usage = *usage

	jsonResponse, jsonErr := common.Marshal(openAIResponse)
	if jsonErr != nil {
		return nil, types.NewOpenAIError(jsonErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	service.IOCopyBytesGracefully(c, resp, jsonResponse)
	return usage, nil
}

func GeminiImageHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	responseBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, types.NewOpenAIError(readErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	_ = resp.Body.Close()

	var geminiResponse dto.GeminiImageResponse
	if jsonErr := common.Unmarshal(responseBody, &geminiResponse); jsonErr != nil {
		return nil, types.NewOpenAIError(jsonErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	if len(geminiResponse.Predictions) == 0 {
		return nil, types.NewOpenAIError(errors.New("no images generated"), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	// convert to openai format response
	openAIResponse := dto.ImageResponse{
		Created: common.GetTimestamp(),
		Data:    make([]dto.ImageData, 0, len(geminiResponse.Predictions)),
	}

	var lastErr error
	generatedImages := 0
	for _, prediction := range geminiResponse.Predictions {
		if prediction.RaiFilteredReason != "" || strings.TrimSpace(prediction.BytesBase64Encoded) == "" {
			continue // only completed, unfiltered images count toward settlement
		}
		image, err := geminiImageResult(c, info, prediction.BytesBase64Encoded)
		if err != nil {
			if errors.Is(err, relaycommon.ErrImageStorage) {
				generatedImages++
			}
			lastErr = err
			continue
		}
		if image.Url != "" || image.B64Json != "" {
			generatedImages++
			openAIResponse.Data = append(openAIResponse.Data, image)
		}
	}
	if generatedImages == 0 {
		if lastErr != nil {
			return nil, types.NewError(lastErr, types.ErrorCodeBadResponseBody)
		}
		return nil, types.NewOpenAIError(errors.New("no images generated"), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	info.ConfirmImageCount(c, int64(generatedImages), false)
	if len(openAIResponse.Data) == 0 {
		return nil, types.NewError(lastErr, types.ErrorCodeBadResponseBody)
	}
	// https://github.com/google-gemini/cookbook/blob/719a27d752aac33f39de18a8d3cb42a70874917e/quickstarts/Counting_Tokens.ipynb
	// each image has fixed 258 tokens
	const imageTokens = 258
	usage := &dto.Usage{
		PromptTokens: imageTokens * len(openAIResponse.Data),
		TotalTokens:  imageTokens * len(openAIResponse.Data),
		UsageSource:  "estimated",
	}
	jsonResponse, jsonErr := common.Marshal(openAIResponse)
	if jsonErr != nil {
		return nil, types.NewError(jsonErr, types.ErrorCodeBadResponseBody)
	}
	common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	_, _ = c.Writer.Write(jsonResponse)
	return usage, nil
}

type GeminiModelsResponse struct {
	Models        []dto.GeminiModel `json:"models"`
	NextPageToken string            `json:"nextPageToken"`
}

func FetchGeminiModels(baseURL, apiKey, proxyURL string) ([]string, error) {
	client, err := service.GetHttpClientWithProxy(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("创建HTTP客户端失败: %v", err)
	}

	allModels := make([]string, 0)
	nextPageToken := ""
	maxPages := 100 // Safety limit to prevent infinite loops

	for page := 0; page < maxPages; page++ {
		url := fmt.Sprintf("%s/v1beta/models", baseURL)
		if nextPageToken != "" {
			url = fmt.Sprintf("%s?pageToken=%s", url, nextPageToken)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		request, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("创建请求失败: %v", err)
		}

		request.Header.Set("x-goog-api-key", apiKey)

		response, err := client.Do(request)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("请求失败: %v", err)
		}

		if response.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			cancel()
			return nil, fmt.Errorf("服务器返回错误 %d: %s", response.StatusCode, string(body))
		}

		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		cancel()
		if err != nil {
			return nil, fmt.Errorf("读取响应失败: %v", err)
		}

		var modelsResponse GeminiModelsResponse
		if err = common.Unmarshal(body, &modelsResponse); err != nil {
			return nil, fmt.Errorf("解析响应失败: %v", err)
		}

		for _, model := range modelsResponse.Models {
			modelNameValue, ok := model.Name.(string)
			if !ok {
				continue
			}
			modelName := strings.TrimPrefix(modelNameValue, "models/")
			allModels = append(allModels, modelName)
		}

		nextPageToken = modelsResponse.NextPageToken
		if nextPageToken == "" {
			break
		}
	}

	return allModels, nil
}

func buildGeminiEmbeddingUsage(c *gin.Context, info *relaycommon.RelayInfo, metadata *dto.GeminiEmbeddingUsageMetadata) *dto.Usage {
	if native := metadata.GeminiUsageMetadata(); native != nil {
		usage := buildUsageFromGeminiMetadata(native, 0)
		return &usage
	}
	return attachEstimatedGeminiBillingUsage(service.ResponseText2Usage(c, "", info.UpstreamModelName, info.GetEstimatePromptTokens()))
}
