package relay

import (
	"encoding/json"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
)

func ensureEstimatedImageUsageIfMissing(info *relaycommon.RelayInfo, request *dto.ImageRequest, usage *dto.Usage) bool {
	if usage == nil || request == nil {
		return false
	}
	if imageUsageHasAnyTokens(usage) {
		return info != nil && !info.PriceData.UsePrice && relaycommon.EstimateUnclassifiedUsage(usage)
	}
	modelName := strings.TrimSpace(request.Model)
	if modelName == "" && info != nil {
		modelName = info.OriginModelName
	}
	if !strings.EqualFold(modelName, "gpt-image-2") {
		return false
	}

	promptTokens := 0
	if info != nil {
		promptTokens = info.GetEstimatePromptTokens()
	}
	if promptTokens <= 0 {
		promptTokens = service.CountTextToken(request.Prompt, modelName)
	}
	if promptTokens <= 0 {
		promptTokens = 1
	}

	imageInputTokens := estimateGPTImage2InputImageTokens(info, request)
	inputTokens := promptTokens + imageInputTokens
	outputRequest := *request
	if info != nil && info.BillingImageCount != nil && *info.BillingImageCount > 0 {
		outputRequest.N = common.GetPointer(uint(*info.BillingImageCount))
	}
	outputTokens := dto.EstimateGPTImage2OutputTokens(&outputRequest)
	usage.PromptTokens = inputTokens
	usage.CompletionTokens = outputTokens
	usage.TotalTokens = inputTokens + outputTokens
	usage.InputTokens = inputTokens
	usage.OutputTokens = outputTokens
	usage.UsageSource = "estimated"
	usage.PromptTokensDetails.TextTokens = promptTokens
	usage.PromptTokensDetails.ImageTokens = imageInputTokens
	usage.CompletionTokenDetails.ImageTokens = outputTokens
	usage.InputTokensDetails = &dto.InputTokenDetails{
		TextTokens:  promptTokens,
		ImageTokens: imageInputTokens,
	}
	usage.OutputTokensDetails = &dto.OutputTokenDetails{
		ImageTokens: outputTokens,
	}
	return true
}

func estimateGPTImage2InputImageTokens(info *relaycommon.RelayInfo, request *dto.ImageRequest) int {
	inputImageCount := estimateGPTImage2InputImageCount(info, request)
	if inputImageCount <= 0 {
		return 0
	}
	return dto.EstimateGPTImage2ImageTokens(request) * inputImageCount
}

func estimateGPTImage2InputImageCount(info *relaycommon.RelayInfo, request *dto.ImageRequest) int {
	if request == nil {
		return 0
	}

	count := 0
	count += rawImageItemCount(request.Image)
	count += rawImageItemCount(request.Images)
	if raw, ok := request.Extra["image"]; ok {
		count += rawImageItemCount(raw)
	}
	if raw, ok := request.Extra["images"]; ok {
		count += rawImageItemCount(raw)
	}
	if raw, ok := request.Extra["image_urls"]; ok {
		count += rawImageItemCount(raw)
	}
	if raw, ok := request.Extra["input"]; ok {
		count += inputImageURLsCount(raw)
	}
	if count > 0 {
		return count
	}
	if info != nil && info.RelayMode == relayconstant.RelayModeImagesEdits {
		return 1
	}
	return 0
}

func rawImageItemCount(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var values []any
	if err := common.Unmarshal(raw, &values); err == nil {
		return len(values)
	}
	var value string
	if err := common.Unmarshal(raw, &value); err == nil && strings.TrimSpace(value) != "" {
		return 1
	}
	var object map[string]any
	if err := common.Unmarshal(raw, &object); err == nil && len(object) > 0 {
		return 1
	}
	return 0
}

func inputImageURLsCount(raw json.RawMessage) int {
	var input struct {
		ImageURLs []string `json:"image_urls"`
	}
	if err := common.Unmarshal(raw, &input); err != nil {
		return 0
	}
	return len(input.ImageURLs)
}

func imageUsageHasAnyTokens(usage *dto.Usage) bool {
	return relaydto.HasOpenAIUsageTokens(usage)
}

func imageResponseBodyWithUsage(body []byte, usage *dto.Usage) ([]byte, bool) {
	if !imageUsageHasAnyTokens(usage) {
		return nil, false
	}
	var payload map[string]json.RawMessage
	if err := common.Unmarshal(body, &payload); err != nil || payload == nil {
		return nil, false
	}
	if raw := payload["usage"]; len(raw) > 0 {
		var existing dto.Usage
		if err := common.Unmarshal(raw, &existing); err != nil || imageUsageHasAnyTokens(&existing) {
			return nil, false
		}
	}
	encoded, err := openai.ImageUsageJSON(usage, payload["usage"])
	if err != nil {
		return nil, false
	}
	payload["usage"] = encoded
	updated, err := common.Marshal(payload)
	return updated, err == nil
}
