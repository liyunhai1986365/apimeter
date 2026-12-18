package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/imageconv"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// Resolve missing fields once, after merging stream frames, so the response
// and the billing snapshot use the same input, candidate and thought counts.
func nanoBananaUsage(c *gin.Context, info *relaycommon.RelayInfo, metadata *dto.GeminiUsageMetadata, text string, imageOutput, markup int) dto.Usage {
	inputText := max(0, info.GetEstimatePromptTokens()-info.EstimatedPromptImageTokens)
	inputImages := info.EstimatedImageInputTokens
	details := info.PromptImageDetails
	if info.GeminiOverrideImages != nil {
		inputImages = 0
		details = info.GeminiOverrideImages
	}
	for _, detail := range details {
		inputImages += service.NanoBananaImageInputTokens(detail)
	}
	estimated := false
	var m dto.GeminiUsageMetadata
	if metadata != nil {
		m = *metadata
		if hasGeminiModality(m.PromptTokensDetails, "TEXT") {
			inputText = 0
		}
		if hasImageTokens(m.PromptTokensDetails) {
			inputImages = 0
		}
		// IMAGE alone is not the candidate total for an SVG. Add the missing
		// text before WithCandidateTokens derives totals from partial details.
		if markup > 0 && m.TotalTokenCount == 0 && m.CandidatesTokenCount == 0 &&
			hasImageTokens(m.CandidatesTokensDetails) && !hasGeminiModality(m.CandidatesTokensDetails, "TEXT") {
			textTokens := markup + service.CountTextToken(text, info.UpstreamModelName)
			m.CandidatesTokensDetails = append(append([]dto.GeminiPromptTokensDetails(nil), m.CandidatesTokensDetails...),
				dto.GeminiPromptTokensDetails{Modality: "TEXT", TokenCount: textTokens})
			estimated = true
		}
		if m.TotalTokenCount > 0 && m.PromptTokenCount == 0 && m.CandidatesTokenCount == 0 {
			// A TEXT-only breakdown is a lower bound. Resolve both sides
			// before WithCandidateTokens assigns the remainder to output.
			parts := m
			parts.TotalTokenCount = 0
			parts = parts.WithCandidateTokens()
			available := max(0, m.TotalTokenCount-parts.ToolUsePromptTokenCount-m.ThoughtsTokenCount)
			input := parts.PromptTokenCount
			// The image count alone leaves SVG markup and other output text
			// unaccounted for, including when IMAGE is explicitly zero.
			missingText := (markup > 0 || text != "") && !hasGeminiModality(m.CandidatesTokensDetails, "TEXT")
			switch {
			case !missingText && hasImageTokens(m.CandidatesTokensDetails) && !hasImageTokens(m.PromptTokensDetails):
				input = available - parts.CandidatesTokenCount
			case !hasImageTokens(m.PromptTokensDetails):
				if input == 0 {
					input = inputText
				}
				input += inputImages
				estimated = true
			}
			m.PromptTokenCount = max(0, min(input, available-parts.CandidatesTokenCount))
			m.CandidatesTokenCount = available - m.PromptTokenCount
		}
		m = m.WithCandidateTokens()
	}
	// Without a reported total, WithCandidateTokens may have summed only
	// the text details. Complete the missing modality before using that sum
	// as a bound. Explicit totals and reported image counts take precedence.
	if metadata != nil && metadata.TotalTokenCount == 0 {
		if metadata.PromptTokenCount == 0 && m.PromptTokenCount > 0 &&
			addNanoBananaImageDetail(&m.PromptTokensDetails, m.PromptTokenCount+inputImages, inputImages) {
			m.PromptTokenCount += inputImages
			estimated = true
		}
		if metadata.CandidatesTokenCount == 0 && m.CandidatesTokenCount > 0 &&
			addNanoBananaImageDetail(&m.CandidatesTokensDetails, m.CandidatesTokenCount+imageOutput, imageOutput) {
			m.CandidatesTokenCount += imageOutput
			estimated = true
		}
	}
	if m.PromptTokenCount == 0 && m.CandidatesTokenCount > 0 && m.TotalTokenCount > 0 {
		m.PromptTokenCount = max(0, m.TotalTokenCount-m.CandidatesTokenCount-m.ThoughtsTokenCount-m.ToolUsePromptTokenCount)
	}
	if m.PromptTokenCount == 0 {
		m.PromptTokenCount = inputText + inputImages
		if m.TotalTokenCount > 0 {
			m.PromptTokenCount = min(m.PromptTokenCount, max(0, m.TotalTokenCount-m.CandidatesTokenCount-m.ThoughtsTokenCount-m.ToolUsePromptTokenCount))
		}
		estimated = estimated || m.PromptTokenCount > 0
		m = m.WithCandidateTokens()
	}
	if m.CandidatesTokenCount == 0 && m.TotalTokenCount == 0 {
		// Even when the sum is zero, only estimate unreported modalities.
		// Otherwise an explicit IMAGE=0 gets billed as unclassified text.
		if !hasGeminiModality(m.CandidatesTokensDetails, "TEXT") {
			m.CandidatesTokenCount = service.CountTextToken(text, info.UpstreamModelName) + markup
		}
		if !hasImageTokens(m.CandidatesTokensDetails) {
			m.CandidatesTokenCount += imageOutput
		}
		estimated = estimated || m.CandidatesTokenCount > 0
	}
	if metadata == nil || metadata.TotalTokenCount == 0 {
		m.TotalTokenCount = m.PromptTokenCount + m.ToolUsePromptTokenCount + m.CandidatesTokenCount + m.ThoughtsTokenCount
	}
	if addNanoBananaImageDetail(&m.PromptTokensDetails, m.PromptTokenCount, inputImages) {
		estimated = true
	}
	if addNanoBananaImageDetail(&m.CandidatesTokensDetails, m.CandidatesTokenCount, imageOutput) {
		estimated = true
	}
	usage := buildUsageFromGeminiMetadata(&m, 0)
	if estimated && usage.BillingUsage != nil {
		usage.BillingUsage.Estimated = true
		common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
	}
	return usage
}

func hasImageTokens(details []dto.GeminiPromptTokensDetails) bool {
	return hasGeminiModality(details, "IMAGE")
}

func hasGeminiModality(details []dto.GeminiPromptTokensDetails, modality string) bool {
	for _, detail := range details {
		if strings.EqualFold(strings.TrimSpace(detail.Modality), modality) {
			return true
		}
	}
	return false
}

func addNanoBananaImageDetail(details *[]dto.GeminiPromptTokensDetails, total, images int) bool {
	if images <= 0 || total <= 0 {
		return false
	}
	remaining := total
	for _, detail := range *details {
		if detail.Modality == "IMAGE" {
			return false
		}
		remaining -= detail.TokenCount
	}
	images = min(remaining, images)
	if images <= 0 {
		return false
	}
	resolved := append([]dto.GeminiPromptTokensDetails(nil), (*details)...)
	resolved = append(resolved, dto.GeminiPromptTokensDetails{Modality: "IMAGE", TokenCount: images})
	if len(*details) == 0 && remaining > images {
		resolved = append(resolved, dto.GeminiPromptTokensDetails{Modality: "TEXT", TokenCount: remaining - images})
	}
	*details = resolved
	return true
}

// SVG markup is text. Strip embedded binary payloads before estimating it,
// and only count raster layers we can distinguish from reused inputs.
func nanoBananaSVGEstimate(ctx context.Context, data string, inputs map[[32]byte]bool) (int, int) {
	decoder := xml.NewDecoder(base64.NewDecoder(base64.StdEncoding, strings.NewReader(data)))
	var markup strings.Builder
	encoder := xml.NewEncoder(&markup)
	seen := make(map[[32]byte]bool)
	layers := 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, 0
		}
		if start, ok := token.(xml.StartElement); ok {
			for i, attr := range start.Attr {
				if attr.Name.Local != "href" {
					continue
				}
				header, payload, ok := strings.Cut(attr.Value, ",")
				if !ok || !strings.HasPrefix(header, "data:image/") || !strings.HasSuffix(header, ";base64") {
					continue
				}
				start.Attr[i].Value = header + ","
				if inputs == nil || start.Name.Local != "image" {
					continue
				}
				key := relaycommon.SVGImageFingerprint(payload)
				if inputs[key] || seen[key] {
					continue
				}
				seen[key] = true
				if mime, _, err := service.DecodeGeneratedImageBase64Context(ctx, payload); err == nil && mime != "image/svg+xml" {
					layers += nanoBananaImageTokens(payload)
				}
			}
		}
		if err := encoder.EncodeToken(token); err != nil {
			return 0, 0
		}
	}
	if encoder.Close() != nil {
		return 0, 0
	}
	return service.CountTextToken(markup.String(), "gemini-nano-banana-3"), layers
}

// Estimate from the returned image header only. Requested resolution can
// differ from the image that the model actually produced.
func nanoBananaImageTokens(data string) int {
	reader := base64.NewDecoder(base64.StdEncoding, strings.NewReader(data))
	config, _, err := image.DecodeConfig(io.LimitReader(reader, 64<<10))
	if err != nil {
		return 1120
	}
	pixels := uint64(config.Width) * uint64(config.Height)
	switch {
	case pixels > 4096*4096:
		return 11340
	case pixels > 2048*2048:
		return 3780
	case pixels > 1024*1024:
		return 1680
	default:
		return 1120
	}
}

// Google publishes exact dimensions for each tier. A long edge can be
// misleading: 4096x1024 is a 2K image and 4096x16384 is an 8K image.
var nanoBananaPresets = map[string][4]string{
	"1:1":  {"1024x1024", "2048x2048", "4096x4096", "8192x8192"},
	"2:3":  {"832x1248", "1664x2496", "3328x4992", "6656x9984"},
	"3:4":  {"864x1152", "1752x2336", "3504x4672", "7008x9344"},
	"4:5":  {"895x1120", "1817x2272", "3634x4544", "7268x9088"},
	"9:16": {"756x1344", "1530x2720", "3060x5440", "6120x10880"},
	"21:9": {"1493x640", "3061x1312", "6122x2624", "12244x5248"},
	"1:4":  {"512x2048", "1024x4096", "2048x8192", "4096x16384"},
	"1:8":  {"352x2816", "704x5632", "1408x11264", "2816x22528"},
}

func nanoBananaSize(size string) (string, string) {
	size = strings.ToLower(strings.TrimSpace(size))
	if strings.Contains(size, ":") {
		return "", size
	}
	if size == "" || size == "auto" {
		return "", ""
	}
	width, height, pixels := strings.Cut(size, "x")
	if !pixels {
		return strings.ToUpper(size), ""
	}
	for ratio, sizes := range nanoBananaPresets {
		for index, preset := range sizes {
			tier := []string{"1K", "2K", "4K", "8K"}[index]
			if size == preset {
				return tier, ratio
			}
			if ratio != "21:9" && height+"x"+width == preset {
				x, y, _ := strings.Cut(ratio, ":")
				return tier, y + ":" + x
			}
		}
	}
	w, widthErr := strconv.ParseUint(width, 10, 32)
	h, heightErr := strconv.ParseUint(height, 10, 32)
	if widthErr != nil || heightErr != nil || w == 0 || h == 0 {
		return size, ""
	}
	if w*h >= 512*512 && w*h <= 2048*2048 {
		return size, ""
	}
	tier := "1K"
	if w*h > 4096*4096 {
		tier = "8K"
	} else if w*h > 2048*2048 {
		tier = "4K"
	}
	for ratio := range nanoBananaPresets {
		left, right, _ := strings.Cut(ratio, ":")
		x, _ := strconv.ParseUint(left, 10, 8)
		y, _ := strconv.ParseUint(right, 10, 8)
		if w*y == h*x {
			return tier, ratio
		}
		if ratio != "21:9" && w*x == h*y {
			return tier, right + ":" + left
		}
	}
	return tier, ""
}

func nanoBananaImageConfig(request dto.ImageRequest) map[string]any {
	config := make(map[string]any)
	size, ratio := nanoBananaSize(request.Size)
	explicit := imageRequestExtraString(request, "image_size")
	if explicit == "" {
		explicit = imageRequestExtraString(request, "resolution")
	}
	if explicit != "" {
		var presetRatio string
		size, presetRatio = nanoBananaSize(explicit)
		if presetRatio != "" {
			ratio = presetRatio
		}
	}
	if value := imageRequestExtraString(request, "aspect_ratio"); value != "" {
		ratio = value
	}
	if size == "" && (strings.EqualFold(request.Quality, "high") || strings.EqualFold(request.Quality, "hd")) {
		size = "2K"
	}
	if size != "" {
		config["imageSize"] = size
	}
	if ratio != "" && !strings.Contains(size, "x") {
		config["aspectRatio"] = ratio
	}
	if task := imageRequestExtraString(request, "task"); task != "" {
		config["task"] = task
	}
	var background string
	if common.Unmarshal(request.Background, &background) == nil && background != "" {
		config["background"] = background
	}
	if options := request.Extra["image_output_options"]; len(options) > 0 {
		config["imageOutputOptions"] = options
	} else if len(request.OutputFormat) > 0 {
		var format string
		if common.Unmarshal(request.OutputFormat, &format) == nil {
			format = strings.ToLower(strings.TrimSpace(format))
			if format == "jpg" {
				format = "jpeg"
			}
			if format == "png" || format == "jpeg" {
				options := map[string]any{"mimeType": "image/" + format}
				if format == "jpeg" && len(request.OutputCompression) > 0 {
					options["compressionQuality"] = request.OutputCompression
				}
				config["imageOutputOptions"] = options
			}
		}
	}
	return config
}

func nanoBananaExtraBody(request dto.ImageRequest) ([]byte, error) {
	raw := request.Extra["extra_body"]
	thinking := request.Extra["thinking_config"]
	if len(thinking) == 0 {
		thinking = request.Extra["thinkingConfig"]
	}
	if len(thinking) == 0 {
		return raw, nil
	}
	// The OpenAI Google extension expects snake_case. Keep the original JSON
	// values so its validation also handles false, zero and invalid types.
	var config map[string]json.RawMessage
	if err := common.Unmarshal(thinking, &config); err != nil {
		return nil, fmt.Errorf("invalid thinking_config: %w", err)
	}
	for camel, snake := range map[string]string{"thinkingLevel": "thinking_level", "thinkingBudget": "thinking_budget", "includeThoughts": "include_thoughts"} {
		if value, ok := config[camel]; ok {
			if _, exists := config[snake]; !exists {
				config[snake] = value
			}
			delete(config, camel)
		}
	}
	var extra struct {
		Google map[string]json.RawMessage `json:"google"`
	}
	if len(raw) > 0 {
		if err := common.Unmarshal(raw, &extra); err != nil {
			return nil, err
		}
	}
	if extra.Google == nil {
		extra.Google = make(map[string]json.RawMessage)
	}
	normalized, err := common.Marshal(config)
	if err != nil {
		return nil, err
	}
	extra.Google["thinking_config"] = normalized
	return common.Marshal(extra)
}

func nanoBananaEditInputs(c *gin.Context, request *dto.ImageRequest, refs []string) ([]string, string, error) {
	masks, err := imageconv.RequestImageReferences(dto.ImageRequest{Image: request.Mask})
	if err != nil {
		return nil, "", err
	}
	if c != nil && c.Request != nil && c.ContentType() == "multipart/form-data" {
		form, err := c.MultipartForm()
		if err != nil {
			return nil, "", err
		}
		fields := c.Request.PostForm
		extra := make(map[string]json.RawMessage, len(request.Extra))
		maps.Copy(extra, request.Extra)
		request.Extra = extra
		for _, key := range []string{"imageConfig", "image_config", "thinkingConfig", "thinking_config", "image_output_options", "extra_body"} {
			if value := strings.TrimSpace(fields.Get(key)); value != "" {
				var object map[string]json.RawMessage
				if err := common.UnmarshalJsonStr(value, &object); err != nil {
					return nil, "", fmt.Errorf("invalid %s: %w", key, err)
				}
				request.Extra[key] = json.RawMessage(value)
			}
		}
		for _, key := range []string{"image_size", "resolution", "aspect_ratio", "task", "thinking_level", "reasoning_effort"} {
			if fields.Has(key) {
				request.Extra[key], _ = common.Marshal(fields.Get(key))
			}
		}
		if fields.Has("background") {
			request.Background, _ = common.Marshal(fields.Get("background"))
		}
		if fields.Has("output_format") {
			request.OutputFormat, _ = common.Marshal(fields.Get("output_format"))
		}
		if value := fields.Get("output_compression"); value != "" {
			quality, err := strconv.Atoi(value)
			if err != nil {
				return nil, "", errors.New("output_compression must be an integer")
			}
			request.OutputCompression, _ = common.Marshal(quality)
		}
		if mask := fields.Get("mask"); mask != "" {
			masks = append(masks, mask)
		}
		for _, file := range imageconv.MultipartImageFiles(form.File) {
			url, err := multipartImageDataURL(file)
			if err != nil {
				return nil, "", err
			}
			refs = append(refs, url)
		}
		for _, file := range form.File["mask"] {
			url, err := multipartImageDataURL(file)
			if err != nil {
				return nil, "", err
			}
			masks = append(masks, url)
		}
	}
	if len(masks) == 0 {
		return refs, "", nil
	}
	if len(masks) != 1 || len(refs) == 0 {
		return nil, "", errors.New("a masked edit requires a base image and one mask")
	}
	return refs, masks[0], nil
}

func multipartImageDataURL(header *multipart.FileHeader) (string, error) {
	file, err := header.Open()
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return "", err
	}
	mime := http.DetectContentType(data)
	if !strings.HasPrefix(mime, "image/") {
		return "", fmt.Errorf("invalid image type %q", mime)
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

func markNanoBananaMask(request *dto.GeminiChatRequest, count int) error {
	if len(request.Contents) != 1 || len(request.Contents[0].Parts) < count {
		return errors.New("missing image parts for masked edit")
	}
	parts := request.Contents[0].Parts
	base, mask := &parts[len(parts)-count], &parts[len(parts)-1]
	if base.InlineData == nil || mask.InlineData == nil || mask.InlineData.MimeType != "image/png" {
		return errors.New("a masked edit requires a base image and a PNG mask")
	}
	base.ImageMetadata = []byte(`{"referenceType":"BASE_IMAGE"}`)
	mask.ImageMetadata = []byte(`{"referenceType":"MASK"}`)
	return nil
}
