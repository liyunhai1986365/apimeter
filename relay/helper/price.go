package helper

import (
	"fmt"
	"math"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	agentservice "github.com/QuantumNous/new-api/service/agent"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/tidwall/sjson"
)

func modelPriceNotConfiguredError(modelName string, userId int) error {
	if model.IsAdmin(userId) {
		return fmt.Errorf(
			"模型 %s 的价格未配置。请前往「系统设置 → 运营设置」开启自用模式，或在「系统设置 → 分组与模型定价设置」中为该模型配置价格；"+
				"Model %s price not configured. Go to System Settings → Operation Settings to enable self-use mode, or configure the model price in System Settings → Group & Model Pricing.",
			modelName, modelName,
		)
	}
	return fmt.Errorf(
		"模型 %s 的价格尚未由管理员配置，暂时无法使用，请联系站点管理员开启该模型；"+
			"Model %s has not been priced by the administrator yet. Please contact the site administrator to enable this model.",
		modelName, modelName,
	)
}

func preConsumeQuotaRangeError(modelName string, clamp *common.QuotaClamp) error {
	return fmt.Errorf("model %s pre-consume quota is out of range: operation=%s kind=%s value=%g", modelName, clamp.Op, clamp.Kind, clamp.Original)
}

const seedance2TaskPreConsumeUSDPerSecond = 0.5

// defaultTieredPreConsumeMaxTokens is the fallback completion-token estimate
// used for tiered expression pre-consume when the client omits max_tokens, so
// the pre-consumed quota still reflects a plausible output cost in paid groups.
const defaultTieredPreConsumeMaxTokens = 8192

// HandleGroupRatio checks for "auto_group" in the context and updates the group ratio and relayInfo.UsingGroup if present
func HandleGroupRatio(ctx *gin.Context, relayInfo *relaycommon.RelayInfo) types.GroupRatioInfo {
	// check auto group
	autoGroup, exists := common.GetContextKey(ctx, constant.ContextKeyAutoGroup)
	if exists {
		logger.LogDebug(ctx, "final group: %s", autoGroup)
		relayInfo.UsingGroup = autoGroup.(string)
	}

	groupRatio := agentservice.ResolveGroupRatio(ctx, relayInfo.AgentContext, relayInfo.UserGroup, relayInfo.TokenGroup, relayInfo.UsingGroup, relayInfo.OriginModelName)
	if group, ok := agentservice.ResolveGroup(relayInfo.AgentContext, relayInfo.UsingGroup); ok {
		relayInfo.UsingGroup = group.SystemGroupName
	}
	if autoGroup, exists := common.GetContextKey(ctx, constant.ContextKeyAutoGroup); exists {
		if group, ok := autoGroup.(string); ok && group != "" {
			relayInfo.UsingGroup = group
		}
	}
	relayInfo.AgentBillingSnapshot = groupRatio.Snapshot

	return types.GroupRatioInfo{
		GroupRatio:        groupRatio.GroupRatio,
		GroupSpecialRatio: groupRatio.GroupSpecialRatio,
		HasSpecialRatio:   groupRatio.HasSpecialRatio,
		BaseGroupRatio:    groupRatio.BaseGroupRatio,
		AgentGroupRatio:   groupRatio.AgentGroupRatio,
		HasAgentRatio:     groupRatio.HasAgentRatio,
		Source:            groupRatio.Source,
	}
}

func ModelPriceHelper(c *gin.Context, info *relaycommon.RelayInfo, promptTokens int, meta *types.TokenCountMeta) (types.PriceData, error) {
	modelPrice, usePrice := ratio_setting.GetModelPrice(info.OriginModelName, false)

	groupRatioInfo := HandleGroupRatio(c, info)

	// Check if this model uses tiered_expr billing
	if billing_setting.GetBillingMode(info.OriginModelName) == billing_setting.BillingModeTieredExpr {
		return modelPriceHelperTiered(c, info, promptTokens, meta, groupRatioInfo)
	}

	var fixedQuotaPerUnit float64
	var modelRatio float64
	var completionRatio float64
	var cacheRatio float64
	var imageRatio float64
	var cacheCreationRatio float64
	var cacheCreationRatio5m float64
	var cacheCreationRatio1h float64
	var configured1h bool
	var audioRatio float64
	var audioCompletionRatio float64
	if !usePrice {
		var success bool
		var matchName string
		modelRatio, success, matchName = ratio_setting.GetModelRatio(info.OriginModelName)
		if !success {
			acceptUnsetRatio := false
			if info.UserSetting.AcceptUnsetRatioModel {
				acceptUnsetRatio = true
			}
			if !acceptUnsetRatio {
				return types.PriceData{}, modelPriceNotConfiguredError(matchName, info.UserId)
			}
		}
		completionRatio = ratio_setting.GetCompletionRatio(info.OriginModelName)
		cacheRatio, _ = ratio_setting.GetCacheRatio(info.OriginModelName)
		cacheCreationRatio, _ = ratio_setting.GetCreateCacheRatio(info.OriginModelName)
		cacheCreationRatio5m = cacheCreationRatio
		cacheCreationRatio1h, configured1h = ratio_setting.GetCreateCache1hRatio(info.OriginModelName)
		if !configured1h {
			cacheCreationRatio1h = cacheCreationRatio * ratio_setting.LegacyCache1hMultiplier
		}
		imageRatio, _ = ratio_setting.GetImageRatio(info.OriginModelName)
		audioRatio = ratio_setting.GetAudioRatio(info.OriginModelName)
		audioCompletionRatio = ratio_setting.GetAudioCompletionRatio(info.OriginModelName)
	} else {
		if meta.ImagePriceRatio != 0 {
			modelPrice = modelPrice * meta.ImagePriceRatio
		}
		fixedQuotaPerUnit = common.QuotaPerUnit
	}

	priceData := types.PriceData{
		ModelPrice:           modelPrice,
		ModelRatio:           modelRatio,
		CompletionRatio:      completionRatio,
		GroupRatioInfo:       groupRatioInfo,
		UsePrice:             usePrice,
		CacheRatio:           cacheRatio,
		ImageRatio:           imageRatio,
		AudioRatio:           audioRatio,
		AudioCompletionRatio: audioCompletionRatio,
		CacheCreationRatio:   cacheCreationRatio,
		CacheCreation5mRatio: cacheCreationRatio5m,
		CacheCreation1hRatio: cacheCreationRatio1h,
		FreeCacheCreation1h:  configured1h && cacheCreationRatio1h == 0,
	}
	if usePrice {
		priceData.FixedQuotaPerUnit = &fixedQuotaPerUnit
		for name, ratio := range meta.BillingRatios {
			priceData.AddOtherRatio(name, ratio)
		}
	}
	if err := updateRequestEstimate(info.OriginModelName, &priceData, promptTokens, meta); err != nil {
		return types.PriceData{}, err
	}

	if common.DebugEnabled {
		logger.LogDebug(c, "model_price_helper result: %s", priceData.ToSetting())
	}
	info.PriceData = priceData
	captureAgentQuotaSnapshot(info.AgentBillingSnapshot, priceData.QuotaToPreConsume)
	return priceData, nil
}

// The first quote and each cross-group retry use the same rounding and
// request multipliers. Model prices and token ratios stay frozen for the request.
func updateRequestEstimate(modelName string, price *types.PriceData, promptTokens int, meta *types.TokenCountMeta) error {
	ratio := price.GroupRatioInfo.GroupRatio
	var amount float64
	free := price.ModelRatio == 0
	if price.UsePrice {
		amount = price.ApplyOtherRatiosToFloat(price.ModelPrice * *price.FixedQuotaPerUnit * ratio)
		free = price.ModelPrice == 0
	} else {
		base := float64(common.Max(promptTokens, common.PreConsumedQuota)) + float64(meta.MaxTokens)
		amount = base * (price.ModelRatio * ratio)
	}
	quota, clamp := common.QuotaFromFloatChecked(amount)
	if clamp != nil {
		return preConsumeQuotaRangeError(modelName, clamp)
	}
	price.QuotaToPreConsume = quota
	price.FreeModel = !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume && (free || ratio == 0)
	return nil
}

func RefreshRequestGroupPrice(c *gin.Context, info *relaycommon.RelayInfo, promptTokens int, meta *types.TokenCountMeta) error {
	info.PriceData.GroupRatioInfo = HandleGroupRatio(c, info)
	if info.TieredBillingSnapshot != nil {
		// Settlement uses the expression and request inputs frozen by the first quote.
		return nil
	}
	if err := updateRequestEstimate(info.OriginModelName, &info.PriceData, promptTokens, meta); err != nil {
		return err
	}
	captureAgentQuotaSnapshot(info.AgentBillingSnapshot, info.PriceData.QuotaToPreConsume)
	return nil
}

// Fixed-price tasks truncate the final charge. Multiply the configured decimals
// first so an exact integer cannot land just below the truncation boundary.
func fixedTaskQuota(modelPrice, groupRatio float64) (int, *common.QuotaClamp) {
	unit := common.QuotaPerUnit
	for _, factor := range [...]float64{modelPrice, unit, groupRatio} {
		if math.IsNaN(factor) || math.IsInf(factor, 0) {
			return common.QuotaFromFloatChecked(modelPrice * unit * groupRatio)
		}
	}
	quota := decimal.NewFromFloat(modelPrice).
		Mul(decimal.NewFromFloat(unit)).
		Mul(decimal.NewFromFloat(groupRatio))
	return common.QuotaFromFloatChecked(quota.Truncate(0).InexactFloat64())
}

// ModelPriceHelperPerCall 按次/按量计费的 PriceHelper (MJ、Task)
func ModelPriceHelperPerCall(c *gin.Context, info *relaycommon.RelayInfo) (types.PriceData, error) {
	groupRatioInfo := HandleGroupRatio(c, info)

	modelPrice, success := ratio_setting.GetModelPrice(info.OriginModelName, true)
	usePrice := success
	var modelRatio float64

	if !success {
		defaultPrice, ok := ratio_setting.GetDefaultModelPriceMap()[info.OriginModelName]
		if ok {
			modelPrice = defaultPrice
			usePrice = true
		} else {
			var ratioSuccess bool
			var matchName string
			modelRatio, ratioSuccess, matchName = ratio_setting.GetModelRatio(info.OriginModelName)
			acceptUnsetRatio := false
			if info.UserSetting.AcceptUnsetRatioModel {
				acceptUnsetRatio = true
			}
			if !ratioSuccess && !acceptUnsetRatio {
				return types.PriceData{}, modelPriceNotConfiguredError(matchName, info.UserId)
			}
		}
	}

	var quota int
	freeModel := false

	if usePrice {
		var clamp *common.QuotaClamp
		quota, clamp = fixedTaskQuota(modelPrice, groupRatioInfo.GroupRatio)
		if clamp != nil {
			return types.PriceData{}, preConsumeQuotaRangeError(info.OriginModelName, clamp)
		}
		if !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume {
			if groupRatioInfo.GroupRatio == 0 || modelPrice == 0 {
				quota = 0
				freeModel = true
			}
		}
	} else {
		// 按量计费：以模型倍率的一半作为预扣额度
		var clamp *common.QuotaClamp
		quota, clamp = common.QuotaFromFloatChecked(modelRatio / 2 * common.QuotaPerUnit * groupRatioInfo.GroupRatio)
		if clamp != nil {
			return types.PriceData{}, preConsumeQuotaRangeError(info.OriginModelName, clamp)
		}
		modelPrice = -1
		if !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume {
			if groupRatioInfo.GroupRatio == 0 || modelRatio == 0 {
				quota = 0
				freeModel = true
			}
		}
	}

	priceData := types.PriceData{
		FreeModel:      freeModel,
		ModelPrice:     modelPrice,
		ModelRatio:     modelRatio,
		UsePrice:       usePrice,
		Quota:          quota,
		GroupRatioInfo: groupRatioInfo,
	}
	if info.AgentBillingSnapshot != nil {
		captureAgentQuotaSnapshot(info.AgentBillingSnapshot, quota)
	}
	return priceData, nil
}

func HasModelBillingConfig(modelName string) bool {
	if _, ok := ratio_setting.GetModelPrice(modelName, false); ok {
		return true
	}
	if _, ok, _ := ratio_setting.GetModelRatio(modelName); ok {
		return true
	}
	if billing_setting.GetBillingMode(modelName) != billing_setting.BillingModeTieredExpr {
		return false
	}
	expr, ok := billing_setting.GetBillingExpr(modelName)
	return ok && strings.TrimSpace(expr) != ""
}

const TaskEstimatedCompletionTokens = 250000

// TaskPrice applies the selected billing mode to both native and unified submissions.
func TaskPrice(c *gin.Context, info *relaycommon.RelayInfo, estimatedCompletion int) (types.PriceData, error) {
	if billing_setting.GetBillingMode(info.OriginModelName) != billing_setting.BillingModeTieredExpr {
		info.TieredBillingSnapshot = nil
		info.BillingRequestInput = nil
		return ModelPriceHelperPerCall(c, info)
	}
	price, err := ModelPriceHelper(c, info, 0, &types.TokenCountMeta{MaxTokens: estimatedCompletion})
	price.Quota = price.QuotaToPreConsume
	return price, err
}

func modelPriceHelperTiered(c *gin.Context, info *relaycommon.RelayInfo, promptTokens int, meta *types.TokenCountMeta, groupRatioInfo types.GroupRatioInfo) (types.PriceData, error) {
	exprStr, ok := billing_setting.GetBillingExpr(info.OriginModelName)
	if !ok {
		return types.PriceData{}, fmt.Errorf("model %s is configured as tiered_expr but has no billing expression", info.OriginModelName)
	}

	estimatedCompletionTokens := meta.MaxTokens
	if estimatedCompletionTokens == 0 {
		estimatedCompletionTokens = defaultTieredPreConsumeMaxTokens
	}

	requestInput, err := ResolveIncomingBillingExprRequestInput(c, info)
	if err != nil {
		return types.PriceData{}, err
	}
	tokenStack := info.TaskRelayInfo != nil && info.TokenStack != nil
	if tokenStack {
		requestInput.Body, err = sjson.SetBytes(requestInput.Body, "tokenstack", info.TokenStack)
		if err != nil {
			return types.PriceData{}, err
		}
	}
	if info.TaskRelayInfo != nil || info.IsAsyncImageRequest {
		requestInput = *requestInput.ForTask(exprStr)
	}

	rawCost, trace, err := billingexpr.RunExprWithRequest(exprStr, billingexpr.TokenParams{
		P:   float64(promptTokens),
		C:   float64(estimatedCompletionTokens),
		Len: float64(promptTokens),
	}, requestInput)
	if err != nil {
		return types.PriceData{}, fmt.Errorf("model %s tiered expr run failed: %w", info.OriginModelName, err)
	}

	// Expression coefficients are $/1M tokens prices; convert to quota the same way per-call billing does.
	quotaBeforeGroup := rawCost / 1_000_000 * common.QuotaPerUnit
	preConsumedQuota, clamp := billingexpr.QuotaRoundChecked(quotaBeforeGroup * groupRatioInfo.GroupRatio)
	if clamp != nil {
		return types.PriceData{}, preConsumeQuotaRangeError(info.OriginModelName, clamp)
	}

	freeModel := false
	if !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume {
		if groupRatioInfo.GroupRatio == 0 {
			preConsumedQuota = 0
			freeModel = true
		}
	}

	quotaToPreConsume := preConsumedQuota
	perSecond := !freeModel && !tokenStack && isSeedance2TaskPreConsume(c, info.OriginModelName)
	if perSecond {
		quotaToPreConsume = billingexpr.QuotaRound(seedance2TaskPreConsumeUSDPerSecond * common.QuotaPerUnit)
	}

	exprHash := billingexpr.ExprHashString(exprStr)
	snapshot := &billingexpr.BillingSnapshot{
		BillingMode:               billing_setting.BillingModeTieredExpr,
		ModelName:                 info.OriginModelName,
		ExprString:                exprStr,
		ExprHash:                  exprHash,
		GroupRatio:                groupRatioInfo.GroupRatio,
		EstimatedPromptTokens:     promptTokens,
		EstimatedCompletionTokens: estimatedCompletionTokens,
		EstimatedQuotaBeforeGroup: quotaBeforeGroup,
		EstimatedQuotaAfterGroup:  preConsumedQuota,
		EstimatedTier:             trace.MatchedTier,
		QuotaPerUnit:              common.QuotaPerUnit,
		ExprVersion:               billingexpr.ExprVersion(exprStr),
	}
	info.TieredBillingSnapshot = snapshot
	info.BillingRequestInput = &requestInput

	priceData := types.PriceData{
		FreeModel:           freeModel,
		GroupRatioInfo:      groupRatioInfo,
		QuotaToPreConsume:   quotaToPreConsume,
		PreConsumePerSecond: perSecond,
	}

	logger.LogDebug(c, "model_price_helper_tiered result: model=%s preConsume=%d estimatedQuota=%d quotaBeforeGroup=%.2f groupRatio=%.2f tier=%s", info.OriginModelName, quotaToPreConsume, preConsumedQuota, quotaBeforeGroup, groupRatioInfo.GroupRatio, trace.MatchedTier)

	info.PriceData = priceData
	captureAgentQuotaSnapshot(info.AgentBillingSnapshot, quotaToPreConsume)
	return priceData, nil
}

func isSeedance2TaskPreConsume(c *gin.Context, modelName string) bool {
	if c == nil || c.Request == nil || c.Request.URL == nil {
		return false
	}
	path := c.Request.URL.Path
	if path != "/api/v3/contents/generations/tasks" && path != "/v1/video/generations" && path != "/v1/video" {
		return false
	}
	normalizedModel := strings.ToLower(modelName)
	return strings.Contains(normalizedModel, "seedance-2.0") || strings.Contains(normalizedModel, "seedance-2-0") ||
		strings.Contains(normalizedModel, "seedance-2.5") || strings.Contains(normalizedModel, "seedance-2-5")
}

func captureAgentQuotaSnapshot(snapshot *types.AgentBillingSnapshot, chargedQuota int) {
	agentservice.UpdateBillingSnapshotQuota(snapshot, chargedQuota)
}

func baseQuotaFromCharged(snapshot *types.AgentBillingSnapshot, chargedQuota int) int {
	if snapshot == nil || snapshot.BaseGroupRatio <= 0 || snapshot.ChargedGroupRatio <= 0 {
		return chargedQuota
	}
	return common.QuotaRound(float64(chargedQuota) * snapshot.BaseGroupRatio / snapshot.ChargedGroupRatio)
}
