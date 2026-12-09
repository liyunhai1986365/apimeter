package controller

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/channel/ai360"
	"github.com/QuantumNous/new-api/relay/channel/lingyiwanwu"
	"github.com/QuantumNous/new-api/relay/channel/minimax"
	"github.com/QuantumNous/new-api/relay/channel/moonshot"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

// https://platform.openai.com/docs/api-reference/models/list

var openAIModels []dto.OpenAIModels
var openAIModelsMap map[string]dto.OpenAIModels
var channelId2Models map[int][]string

func init() {
	// https://platform.openai.com/docs/models/model-endpoint-compatibility
	for i := 0; i < constant.APITypeDummy; i++ {
		if i == constant.APITypeAIProxyLibrary {
			continue
		}
		adaptor := relay.GetAdaptor(i)
		if adaptor == nil {
			continue
		}
		channelName := adaptor.GetChannelName()
		modelNames := adaptor.GetModelList()
		for _, modelName := range modelNames {
			openAIModels = append(openAIModels, dto.OpenAIModels{
				Id:      modelName,
				Object:  "model",
				Created: 1626777600,
				OwnedBy: channelName,
			})
		}
	}
	for _, modelName := range ai360.ModelList {
		openAIModels = append(openAIModels, dto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: ai360.ChannelName,
		})
	}
	for _, modelName := range moonshot.ModelList {
		openAIModels = append(openAIModels, dto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: moonshot.ChannelName,
		})
	}
	for _, modelName := range lingyiwanwu.ModelList {
		openAIModels = append(openAIModels, dto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: lingyiwanwu.ChannelName,
		})
	}
	for _, modelName := range minimax.ModelList {
		openAIModels = append(openAIModels, dto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: minimax.ChannelName,
		})
	}
	for modelName, _ := range constant.MidjourneyModel2Action {
		openAIModels = append(openAIModels, dto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: "midjourney",
		})
	}
	openAIModelsMap = make(map[string]dto.OpenAIModels)
	for _, aiModel := range openAIModels {
		openAIModelsMap[aiModel.Id] = aiModel
	}
	channelId2Models = make(map[int][]string)
	for i := 1; i <= constant.ChannelTypeDummy; i++ {
		apiType, success := common.ChannelType2APIType(i)
		if !success || apiType == constant.APITypeAIProxyLibrary {
			continue
		}
		meta := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: i,
		}}
		adaptor := relay.GetAdaptor(apiType)
		if adaptor == nil {
			continue
		}
		adaptor.Init(meta)
		channelId2Models[i] = adaptor.GetModelList()
	}
	for _, channelType := range []int{constant.ChannelTypeMiniMax, constant.ChannelTypeVertexAi, constant.ChannelTypeKling, constant.ChannelTypeVidu} {
		taskAdaptor := relay.GetTaskAdaptor(constant.TaskPlatform(strconv.Itoa(channelType)))
		channelId2Models[channelType] = lo.Uniq(append(append([]string{}, channelId2Models[channelType]...), taskAdaptor.GetModelList()...))
		for _, name := range taskAdaptor.GetModelList() {
			if _, exists := openAIModelsMap[name]; exists {
				continue
			}
			m := dto.OpenAIModels{Id: name, Object: "model", Created: 1626777600, OwnedBy: taskAdaptor.GetChannelName()}
			openAIModels = append(openAIModels, m)
			openAIModelsMap[name] = m
		}
	}
	openAIModels = lo.UniqBy(openAIModels, func(m dto.OpenAIModels) string {
		return m.Id
	})
}

func channelOwnerName(channelType int) string {
	apiType, success := common.ChannelType2APIType(channelType)
	if !success {
		return strings.ToLower(constant.GetChannelTypeName(channelType))
	}
	adaptor := relay.GetAdaptor(apiType)
	if adaptor == nil {
		return strings.ToLower(constant.GetChannelTypeName(channelType))
	}
	adaptor.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
		ChannelType: channelType,
	}})
	if name := strings.TrimSpace(adaptor.GetChannelName()); name != "" {
		return name
	}
	return strings.ToLower(constant.GetChannelTypeName(channelType))
}

func getPreferredModelOwners(modelNames []string, groups []string) map[string]string {
	channelTypes, err := model.GetPreferredModelOwnerChannelTypes(modelNames, groups)
	if err != nil {
		common.SysLog(fmt.Sprintf("GetPreferredModelOwnerChannelTypes error: %v", err))
		return map[string]string{}
	}

	ownerByChannelType := make(map[int]string)
	owners := make(map[string]string, len(channelTypes))
	for modelName, channelType := range channelTypes {
		owner, ok := ownerByChannelType[channelType]
		if !ok {
			owner = channelOwnerName(channelType)
			ownerByChannelType[channelType] = owner
		}
		if owner != "" {
			owners[modelName] = owner
		}
	}
	return owners
}

func buildOpenAIModel(modelName string, ownerByModel map[string]string) dto.OpenAIModels {
	var oaiModel dto.OpenAIModels
	if staticModel, ok := openAIModelsMap[modelName]; ok {
		oaiModel = staticModel
	} else {
		oaiModel = dto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: "custom",
		}
	}
	if owner, ok := ownerByModel[modelName]; ok && owner != "" {
		oaiModel.OwnedBy = owner
	}
	oaiModel.SupportedEndpointTypes = model.GetModelSupportEndpointTypes(modelName)
	return oaiModel
}

func pricingPromptCost(modelName string) string {
	if price, ok := ratio_setting.GetModelPrice(modelName, false); ok {
		return fmt.Sprintf("%.6f", price)
	}
	ratio, ok, _ := ratio_setting.GetModelRatio(modelName)
	if !ok {
		return "0"
	}
	return fmt.Sprintf("%.6f", ratio)
}

func pricingCompletionCost(modelName string) string {
	ratio := ratio_setting.GetCompletionRatio(modelName)
	return fmt.Sprintf("%.6f", ratio)
}

func buildModelMetadataPricing(pricing model.Pricing) []dto.ModelMetadataPricing {
	prompt := pricingPromptCost(pricing.ModelName)
	completion := pricingCompletionCost(pricing.ModelName)
	image := "0"
	if pricing.ImageRatio != nil {
		image = fmt.Sprintf("%.6f", *pricing.ImageRatio)
	}

	label := strings.TrimSpace(pricing.Category)
	if label == "" {
		label = "chat"
	}

	return []dto.ModelMetadataPricing{
		{
			RangeStart:     0,
			RangeEnd:       nil,
			Label:          label,
			InputMode:      "",
			Resolution:     "",
			Prompt:         prompt,
			Completion:     completion,
			Image:          image,
			Request:        "0",
			Duration:       "0",
			InputCacheRead: "0",
		},
	}
}

func listModelMetadataVendorLogoMap() map[int]string {
	vendors := model.GetVendors()
	logoByID := make(map[int]string, len(vendors))
	for _, vendor := range vendors {
		if vendor.ID == 0 {
			continue
		}
		logoByID[vendor.ID] = vendor.Icon
	}
	return logoByID
}

func buildModelMetadataItems(modelNames []string) []dto.ModelMetadata {
	pricings := model.GetPricing()
	pricingByName := make(map[string]model.Pricing, len(pricings))
	for _, pricing := range pricings {
		pricingByName[pricing.ModelName] = pricing
	}
	logoByVendorID := listModelMetadataVendorLogoMap()

	items := make([]dto.ModelMetadata, 0, len(modelNames))
	for _, modelName := range modelNames {
		pricing, ok := pricingByName[modelName]
		if !ok {
			pricing = model.Pricing{ModelName: modelName}
		}
		item := dto.ModelMetadata{
			Id:                modelName,
			Name:              modelName,
			InputModalities:   pricing.InputModalities,
			OutputModalities:  pricing.OutputModalities,
			ContextLength:     pricing.ContextLength,
			MaxOutputLength:   pricing.MaxOutputTokens,
			Currency:          "USD",
			Description:       pricing.Description,
			ProviderLogoURL:   logoByVendorID[pricing.VendorID],
			Pricing:           buildModelMetadataPricing(pricing),
			SupportedFeatures: pricing.Capabilities,
			IsReady:           true,
		}
		if item.InputModalities == nil {
			item.InputModalities = []string{}
		}
		if item.OutputModalities == nil {
			item.OutputModalities = []string{}
		}
		if item.SupportedFeatures == nil {
			item.SupportedFeatures = []string{}
		}
		items = append(items, item)
	}
	return items
}

type modelListGroups struct {
	userGroup   string
	tokenGroup  string
	ownerGroups []string
}

func getModelListGroups(c *gin.Context) (modelListGroups, error) {
	tokenGroup := common.GetContextKeyString(c, constant.ContextKeyTokenGroup)
	userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	if userGroup == "" && (tokenGroup == "" || tokenGroup == "auto") {
		var err error
		userGroup, err = model.GetUserGroup(c.GetInt("id"), false)
		if err != nil {
			return modelListGroups{}, err
		}
	}

	if groups, ok := service.TokenModelListPolicyGroups(c, tokenGroup, userGroup); ok {
		return modelListGroups{userGroup: userGroup, tokenGroup: tokenGroup, ownerGroups: groups}, nil
	}
	if tokenGroup == "auto" {
		return modelListGroups{
			userGroup:   userGroup,
			tokenGroup:  tokenGroup,
			ownerGroups: service.GetRequestAutoGroups(c, userGroup),
		}, nil
	}

	group := userGroup
	if tokenGroup != "" {
		group = tokenGroup
	}
	return modelListGroups{
		userGroup:   userGroup,
		tokenGroup:  tokenGroup,
		ownerGroups: []string{service.FixedRoutingGroup(c, group)},
	}, nil
}

func ListModels(c *gin.Context, modelType int) {
	acceptUnsetRatioModel := operation_setting.SelfUseModeEnabled
	if !acceptUnsetRatioModel {
		userId := c.GetInt("id")
		if userId > 0 {
			userSettings, _ := model.GetUserSetting(userId, false)
			if userSettings.AcceptUnsetRatioModel {
				acceptUnsetRatioModel = true
			}
		}
	}

	userModelNames := make([]string, 0)
	modelLimitEnable := common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled)
	var tokenModelLimit map[string]bool
	if modelLimitEnable {
		s, ok := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
		if ok {
			tokenModelLimit, _ = s.(map[string]bool)
		}
		if tokenModelLimit == nil {
			tokenModelLimit = map[string]bool{}
		}
	}

	hasRoutingIdentity := c.GetInt("id") > 0 ||
		common.GetContextKeyString(c, constant.ContextKeyUserGroup) != "" ||
		common.GetContextKeyString(c, constant.ContextKeyTokenGroup) != ""
	ownerGroups := []string(nil)
	models := []string(nil)
	if hasRoutingIdentity || !modelLimitEnable {
		groups, err := getModelListGroups(c)
		if err != nil {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": "get user group failed",
			})
			return
		}
		ownerGroups = groups.ownerGroups
		models = service.GetGroupsEnabledModels(ownerGroups)
	} else {
		for modelName, allowed := range tokenModelLimit {
			if allowed {
				models = append(models, modelName)
			}
		}
		sort.Strings(models)
	}
	for _, modelName := range models {
		if modelLimitEnable {
			matchingName := ratio_setting.FormatMatchingModelName(modelName)
			if !tokenModelLimit[modelName] && !tokenModelLimit[matchingName] {
				continue
			}
		}
		if !acceptUnsetRatioModel && !helper.HasModelBillingConfig(modelName) {
			continue
		}
		userModelNames = append(userModelNames, modelName)
	}

	ownerByModel := map[string]string{}
	if len(ownerGroups) > 0 && modelType != constant.ChannelTypeAnthropic && modelType != constant.ChannelTypeGemini {
		ownerByModel = getPreferredModelOwners(userModelNames, ownerGroups)
	}
	userOpenAiModels := make([]dto.OpenAIModels, 0, len(userModelNames))
	for _, modelName := range userModelNames {
		userOpenAiModels = append(userOpenAiModels, buildOpenAIModel(modelName, ownerByModel))
	}

	switch modelType {
	case constant.ChannelTypeAnthropic:
		useranthropicModels := make([]dto.AnthropicModel, len(userOpenAiModels))
		for i, model := range userOpenAiModels {
			useranthropicModels[i] = dto.AnthropicModel{
				ID:          model.Id,
				CreatedAt:   time.Unix(int64(model.Created), 0).UTC().Format(time.RFC3339),
				DisplayName: model.Id,
				Type:        "model",
			}
		}
		firstID := ""
		lastID := ""
		if len(useranthropicModels) > 0 {
			firstID = useranthropicModels[0].ID
			lastID = useranthropicModels[len(useranthropicModels)-1].ID
		}
		c.JSON(200, gin.H{
			"data":     useranthropicModels,
			"first_id": firstID,
			"has_more": false,
			"last_id":  lastID,
		})
	case constant.ChannelTypeGemini:
		userGeminiModels := make([]dto.GeminiModel, len(userOpenAiModels))
		for i, model := range userOpenAiModels {
			userGeminiModels[i] = dto.GeminiModel{
				Name:        model.Id,
				DisplayName: model.Id,
			}
		}
		c.JSON(200, gin.H{
			"models":        userGeminiModels,
			"nextPageToken": nil,
		})
	default:
		c.JSON(200, gin.H{
			"success": true,
			"data":    userOpenAiModels,
			"object":  "list",
		})
	}
}

func ListModelMetadata(c *gin.Context) {
	groups, err := getModelListGroups(c)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"message": "get user group failed",
		})
		return
	}

	modelSet := make(map[string]struct{})
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		if raw, ok := common.GetContextKey(c, constant.ContextKeyTokenModelLimit); ok {
			if tokenModelLimit, ok := raw.(map[string]bool); ok {
				for modelName := range tokenModelLimit {
					if strings.TrimSpace(modelName) != "" {
						modelSet[modelName] = struct{}{}
					}
				}
			}
		}
	} else {
		for _, modelName := range service.GetGroupsEnabledModels(groups.ownerGroups) {
			if strings.TrimSpace(modelName) != "" {
				modelSet[modelName] = struct{}{}
			}
		}
	}

	modelNames := make([]string, 0, len(modelSet))
	for modelName := range modelSet {
		modelNames = append(modelNames, modelName)
	}
	sort.Strings(modelNames)

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    buildModelMetadataItems(modelNames),
		"object":  "list",
	})
}

func ChannelListModels(c *gin.Context) {
	c.JSON(200, gin.H{
		"success": true,
		"data":    openAIModels,
	})
}

func DashboardListModels(c *gin.Context) {
	c.JSON(200, gin.H{
		"success": true,
		"data":    channelId2Models,
	})
}

func EnabledListModels(c *gin.Context) {
	c.JSON(200, gin.H{
		"success": true,
		"data":    model.GetEnabledModels(),
	})
}

func RetrieveModel(c *gin.Context, modelType int) {
	modelId := c.Param("model")
	if aiModel, ok := openAIModelsMap[modelId]; ok {
		switch modelType {
		case constant.ChannelTypeAnthropic:
			c.JSON(200, dto.AnthropicModel{
				ID:          aiModel.Id,
				CreatedAt:   time.Unix(int64(aiModel.Created), 0).UTC().Format(time.RFC3339),
				DisplayName: aiModel.Id,
				Type:        "model",
			})
		default:
			c.JSON(200, aiModel)
		}
	} else {
		openAIError := types.OpenAIError{
			Message: fmt.Sprintf("The model '%s' does not exist", modelId),
			Type:    "invalid_request_error",
			Param:   "model",
			Code:    "model_not_found",
		}
		c.JSON(200, gin.H{
			"error": openAIError,
		})
	}
}
