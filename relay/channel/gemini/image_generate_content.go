package gemini

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/imageconv"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

func ConvertOpenAIImageToGenerateContent(c *gin.Context, info *relaycommon.RelayInfo, request dto.ImageRequest) (*dto.GeminiChatRequest, error) {
	model := model_setting.GeminiRequestModelName(info.OriginModelName, info.UpstreamModelName)
	banana3 := model == "gemini-nano-banana-3"
	imageReferences, err := imageconv.RequestImageReferences(request)
	if err != nil {
		return nil, fmt.Errorf("invalid image references: %w", err)
	}
	var mask string
	if banana3 {
		imageReferences, mask, err = nanoBananaEditInputs(c, &request, imageReferences)
		if err != nil {
			return nil, err
		}
	}
	var config map[string]any
	if banana3 {
		config = nanoBananaImageConfig(request)
	} else {
		config = geminiImageConfigFromOpenAIRequest(request)
	}
	if raw := request.Extra["imageConfig"]; dto.IsGeminiNanoBananaModel(model) && len(raw) > 0 {
		if err := common.Unmarshal(raw, &config); err != nil {
			return nil, fmt.Errorf("invalid imageConfig: %w", err)
		}
	}
	prompt := strings.TrimSpace(request.Prompt)
	content := make([]any, 0, 1+len(imageReferences))
	if prompt != "" {
		content = append(content, dto.MediaContent{Type: dto.ContentTypeText, Text: prompt})
	} else if !banana3 || len(imageReferences) == 0 {
		return nil, errors.New("prompt is required")
	}
	if mask != "" {
		imageReferences = append(imageReferences, mask)
	}
	for _, reference := range imageReferences {
		content = append(content, dto.MediaContent{
			Type: dto.ContentTypeImageURL,
			ImageUrl: &dto.MessageImageUrl{
				Url: reference,
			},
		})
	}

	openAIRequest := dto.GeneralOpenAIRequest{
		Model: request.Model,
		Messages: []dto.Message{
			{
				Role:    "user",
				Content: content,
			},
		},
	}
	if len(config) > 0 {
		openAIRequest.ImageConfig, err = common.Marshal(config)
		if err != nil {
			return nil, fmt.Errorf("marshal Gemini image config: %w", err)
		}
	}
	if dto.IsGeminiNanoBananaModel(model) {
		openAIRequest.ReasoningEffort = imageRequestExtraString(request, "reasoning_effort")
		if level := imageRequestExtraString(request, "thinking_level"); level != "" {
			openAIRequest.ReasoningEffort = strings.ToLower(level)
		}
		openAIRequest.ImageConfigSnake = request.Extra["image_config"]
		openAIRequest.ExtraBody, err = nanoBananaExtraBody(request)
		if err != nil {
			return nil, err
		}
	}

	convertResult, err := service.ConvertRequest(c, info, types.RelayFormatGemini, &openAIRequest)
	if err != nil {
		return nil, err
	}
	geminiRequest, ok := convertResult.Value.(*dto.GeminiChatRequest)
	if !ok {
		return nil, fmt.Errorf("expected Gemini request, got %T", convertResult.Value)
	}
	if mask != "" {
		if err := markNanoBananaMask(geminiRequest, len(imageReferences)); err != nil {
			return nil, err
		}
	}
	if banana3 {
		info.RecordGeminiImageTask(geminiRequest)
		// The Images prompt estimate only covers text. Count the images actually
		// submitted by this attempt, including multipart inputs and the mask.
		info.EstimatedImageInputTokens = len(imageReferences) * service.NanoBananaImageInputTokens(string(geminiRequest.GenerationConfig.MediaResolution))
	}
	if len(geminiRequest.GenerationConfig.ResponseModalities) == 0 {
		geminiRequest.GenerationConfig.ResponseModalities = []string{"TEXT", "IMAGE"}
	}
	if request.N != nil && *request.N > 0 {
		count := int(*request.N)
		geminiRequest.GenerationConfig.CandidateCount = &count
	}
	return geminiRequest, nil
}

func geminiImageConfigFromOpenAIRequest(request dto.ImageRequest) map[string]any {
	config := make(map[string]any)
	if aspectRatio := imageRequestExtraString(request, "aspect_ratio"); aspectRatio != "" {
		config["aspectRatio"] = aspectRatio
	} else if aspectRatio := geminiAspectRatioFromSize(request.Size); aspectRatio != "" {
		config["aspectRatio"] = aspectRatio
	}

	imageSize := imageRequestExtraString(request, "image_size")
	if imageSize == "" {
		imageSize = imageRequestExtraString(request, "resolution")
	}
	if imageSize == "" {
		imageSize = geminiImageSizeFromOpenAIRequest(request)
	}
	if imageSize = normalizeGeminiImageSize(imageSize); imageSize != "" {
		config["imageSize"] = imageSize
	}
	return config
}

func imageRequestExtraString(request dto.ImageRequest, key string) string {
	raw := request.Extra[key]
	if len(raw) == 0 {
		return ""
	}
	var value string
	if err := common.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

func geminiAspectRatioFromSize(size string) string {
	size = strings.ToLower(strings.TrimSpace(strings.ReplaceAll(size, "×", "x")))
	if strings.Contains(size, ":") {
		return size
	}
	known := map[string]string{
		"256x256":   "1:1",
		"512x512":   "1:1",
		"1024x1024": "1:1",
		"2048x2048": "1:1",
		"1024x1536": "2:3",
		"1536x1024": "3:2",
		"1024x1792": "9:16",
		"1792x1024": "16:9",
		"1152x864":  "4:3",
		"864x1152":  "3:4",
	}
	return known[size]
}

func geminiImageSizeFromOpenAIRequest(request dto.ImageRequest) string {
	size := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(request.Size, "×", "x")))
	parts := strings.Split(size, "x")
	if len(parts) == 2 {
		width, widthErr := strconv.Atoi(strings.TrimSpace(parts[0]))
		height, heightErr := strconv.Atoi(strings.TrimSpace(parts[1]))
		if widthErr == nil && heightErr == nil && width > 0 && height > 0 {
			maxSide := width
			if height > maxSide {
				maxSide = height
			}
			switch {
			case maxSide > 2048:
				return "4K"
			case maxSide > 1024:
				return "2K"
			default:
				return "1K"
			}
		}
	}
	if strings.EqualFold(request.Quality, "high") || strings.EqualFold(request.Quality, "hd") {
		return "2K"
	}
	return ""
}

func normalizeGeminiImageSize(size string) string {
	switch strings.ToUpper(strings.TrimSpace(size)) {
	case "0.5K":
		return "0.5K"
	case "1K":
		return "1K"
	case "2K":
		return "2K"
	case "4K":
		return "4K"
	default:
		return ""
	}
}

// Gemini estimates usage from the output parts. Resolve each image before
// counting it, keeping the original bytes for resolution-based estimates.
func geminiImageResult(c *gin.Context, info *relaycommon.RelayInfo, encoded string) (dto.ImageData, error) {
	image := dto.ImageData{B64Json: encoded}
	if info.ImageDataNormalizer == nil {
		return image, nil
	}
	result, err := info.ImageDataNormalizer(c, info, image)
	if err == nil {
		info.ImageResponseNormalized = true
	}
	return result, err
}

func GeminiGenerateContentImageHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	var geminiResponse dto.GeminiChatResponse
	if err := common.Unmarshal(responseBody, &geminiResponse); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	openAIResponse := dto.ImageResponse{
		Created: common.GetTimestamp(),
		Data:    make([]dto.ImageData, 0),
	}
	billable := 0
	sawPreview := false
	var lastErr error
	for _, candidate := range geminiResponse.Candidates {
		images := make([]dto.ImageData, len(candidate.Content.Parts))
		hasSVG, savedSVG := info.GeminiSVGLayering, false
		var failedImages, failedPreviews int
		for index, part := range candidate.Content.Parts {
			if part.Thought || part.InlineData == nil || part.InlineData.Data == "" || !strings.HasPrefix(strings.ToLower(part.InlineData.MimeType), "image/") {
				continue
			}
			isSVG := info.UpstreamModelName == "gemini-nano-banana-3" && strings.EqualFold(part.InlineData.MimeType, "image/svg+xml")
			hasSVG = hasSVG || isSVG
			if info.GeminiSVGLayering && strings.EqualFold(part.InlineData.MimeType, "image/png") {
				sawPreview = true
			}
			image, err := geminiImageResult(c, info, part.InlineData.Data)
			if err != nil {
				lastErr = err
				if errors.Is(err, relaycommon.ErrImageStorage) {
					failedImages++
					if strings.EqualFold(part.InlineData.MimeType, "image/png") {
						failedPreviews++
					}
					candidate.Content.Parts[index].InlineData = nil
					continue
				}
			}
			if err != nil || image.Url == "" && image.B64Json == "" {
				candidate.Content.Parts[index].InlineData = nil
				continue
			}
			savedSVG = savedSVG || isSVG
			images[index] = image
		}
		if hasSVG {
			failedImages -= failedPreviews
		}
		billable += failedImages
		// The preview can precede its SVG. Return it only with the original,
		// and exclude orphaned previews from the token estimate as well.
		for index, image := range images {
			if image.Url == "" && image.B64Json == "" {
				continue
			}
			part := &candidate.Content.Parts[index]
			if hasSVG && strings.EqualFold(part.InlineData.MimeType, "image/png") {
				if !savedSVG {
					part.InlineData = nil
					continue
				}
			} else {
				billable++
			}
			openAIResponse.Data = append(openAIResponse.Data, image)
		}
	}
	if billable == 0 {
		var reported *dto.Usage
		if sawPreview {
			// An orphaned preview confirms zero completed images. Preserve
			// reported token costs without estimating a replacement image.
			info.BillingImageCount = common.GetPointer(0)
			reported = reportedGeminiImageUsage(&geminiResponse)
		}
		if lastErr != nil {
			return reported, types.NewError(lastErr, types.ErrorCodeBadResponseBody)
		}
		return reported, types.NewOpenAIError(errors.New("Gemini response contains no generated images"), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	info.ConfirmImageCount(c, int64(billable), false)
	if len(openAIResponse.Data) == 0 {
		return reportedGeminiImageUsage(&geminiResponse), types.NewError(lastErr, types.ErrorCodeBadResponseBody)
	}

	jsonResponse, err := common.Marshal(openAIResponse)
	if err != nil {
		return reportedGeminiImageUsage(&geminiResponse), types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	usage := buildUsageFromGeminiResponse(c, info, &geminiResponse)
	service.IOCopyBytesGracefully(c, resp, jsonResponse)

	return &usage, nil
}

// Failed delivery may settle provider counters, never the local fallback.
func reportedGeminiImageUsage(response *dto.GeminiChatResponse) *dto.Usage {
	metadata := response.GetUsageMetadata()
	if !dto.HasGeminiUsageMetadataTokens(metadata) {
		return nil
	}
	usage := buildUsageFromGeminiMetadata(metadata, 0)
	return &usage
}
