package service

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	agentservice "github.com/QuantumNous/new-api/service/agent"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"

	"github.com/bytedance/gopkg/util/gopool"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

type TokenDetails struct {
	TextTokens  int
	AudioTokens int
}

type QuotaInfo struct {
	InputDetails  TokenDetails
	OutputDetails TokenDetails
	ModelName     string
	UsePrice      bool
	ModelPrice    float64
	ModelRatio    float64
	GroupRatio    float64
}

type quotaNotifyPlan struct {
	threshold      int
	notifyType     string
	remainingQuota int
}

func defaultQuotaNotifyThresholds() []quotaNotifyPlan {
	return []quotaNotifyPlan{
		{threshold: int(10 * common.QuotaPerUnit), notifyType: dto.NotifyTypeQuotaExceed + "_usd_10"},
		{threshold: int(5 * common.QuotaPerUnit), notifyType: dto.NotifyTypeQuotaExceed + "_usd_5"},
		{threshold: 0, notifyType: dto.NotifyTypeQuotaExceed + "_insufficient"},
	}
}

func quotaNotifyPlans(userQuota int, consumeQuota int, customThreshold float64) []quotaNotifyPlan {
	remainingQuota := userQuota - consumeQuota
	if customThreshold > 0 {
		threshold := int(customThreshold)
		if userQuota > 0 && remainingQuota <= 0 {
			return []quotaNotifyPlan{{
				threshold:      0,
				notifyType:     dto.NotifyTypeQuotaExceed + "_insufficient",
				remainingQuota: remainingQuota,
			}}
		}
		if userQuota < threshold || remainingQuota >= threshold {
			return nil
		}
		return []quotaNotifyPlan{{
			threshold:      threshold,
			notifyType:     dto.NotifyTypeQuotaExceed,
			remainingQuota: remainingQuota,
		}}
	}

	plans := make([]quotaNotifyPlan, 0, 3)
	var selected *quotaNotifyPlan
	for _, plan := range defaultQuotaNotifyThresholds() {
		crossedThreshold := userQuota >= plan.threshold && remainingQuota < plan.threshold
		if plan.threshold == 0 {
			crossedThreshold = userQuota > 0 && remainingQuota <= 0
		}
		if crossedThreshold {
			plan.remainingQuota = remainingQuota
			selected = &plan
		}
	}
	if selected != nil {
		plans = append(plans, *selected)
	}
	return plans
}

func filterQuotaNotifyPlansByState(plans []quotaNotifyPlan, state map[string]int) []quotaNotifyPlan {
	if len(plans) == 0 || len(state) == 0 {
		return plans
	}
	filtered := make([]quotaNotifyPlan, 0, len(plans))
	for _, plan := range plans {
		if sentThreshold, ok := state[plan.notifyType]; ok && sentThreshold == plan.threshold {
			continue
		}
		filtered = append(filtered, plan)
	}
	return filtered
}

func markQuotaNotifyStateSent(state map[string]int, plan quotaNotifyPlan) map[string]int {
	if state == nil {
		state = make(map[string]int)
	}
	state[plan.notifyType] = plan.threshold
	return state
}

func normalizeQuotaNotifyState(state map[string]int, remainingQuota int) bool {
	if len(state) == 0 {
		return false
	}
	changed := false
	for notifyType, threshold := range state {
		recovered := remainingQuota >= threshold
		if threshold == 0 {
			recovered = remainingQuota > 0
		}
		if recovered {
			delete(state, notifyType)
			changed = true
		}
	}
	return changed
}

func persistUserQuotaNotifyState(userId int, state map[string]int) error {
	user, err := model.GetUserById(userId, true)
	if err != nil {
		return err
	}
	setting := user.GetSetting()
	setting.QuotaNotifyState = state
	user.SetSetting(setting)
	if err := model.DB.Model(&model.User{}).Where("id = ?", userId).Update("setting", user.Setting).Error; err != nil {
		return err
	}
	return model.InvalidateUserCache(userId)
}

func reserveUserQuotaNotifyState(userId int, plan quotaNotifyPlan, remainingQuota int) (bool, error) {
	for i := 0; i < 3; i++ {
		user, err := model.GetUserById(userId, true)
		if err != nil {
			return false, err
		}
		setting := user.GetSetting()
		if setting.QuotaNotifyState == nil {
			setting.QuotaNotifyState = map[string]int{}
		}
		normalizeQuotaNotifyState(setting.QuotaNotifyState, remainingQuota)
		if sentThreshold, ok := setting.QuotaNotifyState[plan.notifyType]; ok && sentThreshold == plan.threshold {
			return false, nil
		}
		setting.QuotaNotifyState = markQuotaNotifyStateSent(setting.QuotaNotifyState, plan)

		oldSetting := user.Setting
		user.SetSetting(setting)
		res := model.DB.Model(&model.User{}).
			Where("id = ? AND setting = ?", userId, oldSetting).
			Update("setting", user.Setting)
		if res.Error != nil {
			return false, res.Error
		}
		if res.RowsAffected == 1 {
			return true, model.InvalidateUserCache(userId)
		}
	}
	return false, fmt.Errorf("failed to reserve quota notify state for user %d after retries", userId)
}

func hasCustomModelRatio(modelName string, currentRatio float64) bool {
	defaultRatio, exists := ratio_setting.GetDefaultModelRatioMap()[modelName]
	if !exists {
		return true
	}
	return currentRatio != defaultRatio
}

func calculateAudioQuota(info QuotaInfo) (int, *common.QuotaClamp) {
	if info.UsePrice {
		modelPrice := decimal.NewFromFloat(info.ModelPrice)
		quotaPerUnit := decimal.NewFromFloat(common.QuotaPerUnit)
		groupRatio := decimal.NewFromFloat(info.GroupRatio)

		quota := modelPrice.Mul(quotaPerUnit).Mul(groupRatio)
		return common.QuotaFromDecimalChecked(quota)
	}

	completionRatio := decimal.NewFromFloat(ratio_setting.GetCompletionRatio(info.ModelName))
	audioRatio := decimal.NewFromFloat(ratio_setting.GetAudioRatio(info.ModelName))
	audioCompletionRatio := decimal.NewFromFloat(ratio_setting.GetAudioCompletionRatio(info.ModelName))

	groupRatio := decimal.NewFromFloat(info.GroupRatio)
	modelRatio := decimal.NewFromFloat(info.ModelRatio)
	ratio := groupRatio.Mul(modelRatio)

	inputTextTokens := decimal.NewFromInt(int64(info.InputDetails.TextTokens))
	outputTextTokens := decimal.NewFromInt(int64(info.OutputDetails.TextTokens))
	inputAudioTokens := decimal.NewFromInt(int64(info.InputDetails.AudioTokens))
	outputAudioTokens := decimal.NewFromInt(int64(info.OutputDetails.AudioTokens))

	quota := decimal.Zero
	quota = quota.Add(inputTextTokens)
	quota = quota.Add(outputTextTokens.Mul(completionRatio))
	quota = quota.Add(inputAudioTokens.Mul(audioRatio))
	quota = quota.Add(outputAudioTokens.Mul(audioRatio).Mul(audioCompletionRatio))

	quota = quota.Mul(ratio)

	// If ratio is not zero and quota is less than or equal to zero, set quota to 1
	if !ratio.IsZero() && quota.LessThanOrEqual(decimal.Zero) {
		quota = decimal.NewFromInt(1)
	}

	return common.QuotaFromDecimalChecked(quota)
}

// Personal provider logs and channel statistics retain the provider's estimated
// spend. Only the actual platform charge counts toward user spend and agent profit.
func settleRelayUsage(ctx *gin.Context, info *relaycommon.RelayInfo, estimate int) (int, bool) {
	platformQuota := estimate
	if info.BillingSource == BillingSourceUserOwnedProvider {
		platformQuota = 0
		info.AgentBillingSnapshot = nil
	}
	if err := SettleBilling(ctx, info, platformQuota); err != nil {
		logger.LogError(ctx, "error settling billing: "+err.Error())
		if info.BillingSource == BillingSourceSubscription {
			return 0, false
		}
	}
	if settlement := info.SubscriptionSettlement; settlement != nil {
		estimate = int(settlement.Consumed)
		platformQuota = estimate
	}
	agentservice.UpdateBillingSnapshotQuota(info.AgentBillingSnapshot, platformQuota)
	return estimate, true
}

func recordRelayUsage(ctx *gin.Context, info *relaycommon.RelayInfo, params model.RecordConsumeLogParams, hasUsage bool) {
	session, ok := info.Billing.(*BillingSession)
	if !info.IsDurableTaskSubmission() && info.RequestId != "" && (info.BillingSource == BillingSourceWallet || (info.BillingSource == "" && info.SubscriptionId == 0)) && (ok || info.Billing == nil) {
		recordWalletUsage(ctx, session, info, params, hasUsage)
		return
	}
	if ok && info.BillingSource == BillingSourceSubscription && !info.IsDurableTaskSubmission() {
		if hold := ImageSubscriptionHold(info); hold != nil && hold.ReceiptID > 0 {
			recordSubscriptionUsage(ctx, session, info, params, hasUsage)
			return
		}
	}
	quota, ok := settleRelayUsage(ctx, info, params.Quota)
	if !ok {
		return
	}
	params.Quota = quota
	appendSettlementInfo(info, params.Other)
	appendChannelCostInfo(params.Other, info, quota)
	if hasUsage {
		platformQuota := params.Quota
		if info.BillingSource == BillingSourceUserOwnedProvider {
			platformQuota = 0
		}
		model.UpdateUserUsedQuotaAndRequestCount(info.UserId, platformQuota)
		model.UpdateChannelUsedQuota(info.ChannelId, params.Quota)
	}
	params.Force = info.AgentBillingSnapshot != nil && hasUsage
	logID := model.RecordConsumeLog(ctx, info.UserId, params)
	if params.Force {
		if err := agentservice.SettleConsume(info.AgentBillingSnapshot, info.UserId, logID, params.Quota); err != nil {
			logger.LogError(ctx, "error settling agent ledger: "+err.Error())
		}
	}
}

// Persist the measured usage before debiting either balance. A restart can then
// finish the same request using its frozen quota, log and revenue attribution.
func recordWalletUsage(ctx *gin.Context, session *BillingSession, info *relaycommon.RelayInfo, params model.RecordConsumeLogParams, hasUsage bool) {
	reserved := info.FinalPreConsumedQuota
	tokenReserved := reserved
	if session != nil {
		session.mu.Lock()
		defer session.mu.Unlock()
		if session.walletUsage && session.settled {
			return
		}
		if session.refunded || session.refundRequested {
			logger.LogError(ctx, "cannot charge refunded wallet request "+info.RequestId)
			return
		}
		reserved, tokenReserved = session.preConsumedQuota, session.tokenConsumed
	}
	agentservice.UpdateBillingSnapshotQuota(info.AgentBillingSnapshot, params.Quota)
	appendSettlementInfo(info, params.Other)
	appendChannelCostInfo(params.Other, info, params.Quota)
	params.Force = info.AgentBillingSnapshot != nil && hasUsage
	log := model.PrepareConsumeLog(ctx, info.UserId, params)
	if log != nil {
		log.RequestId = info.RequestId
	}
	work := model.TaskSubmissionCharge{Quota: params.Quota, Log: log, Agent: info.AgentBillingSnapshot, TrackUsage: hasUsage, SkipToken: info.IsPlayground}
	payload, err := common.Marshal(work)
	if err == nil {
		issue := model.TaskSubmissionIssue{RequestID: info.RequestId, Status: model.WalletUsagePending, UserID: info.UserId,
			TokenID: info.TokenId, ChannelID: params.ChannelId, FundingSource: BillingSourceWallet, ModelName: params.ModelName,
			ReservedQuota: reserved, TokenQuota: tokenReserved, ChargeData: string(payload)}
		if session != nil && session.walletUsage {
			if delivery := info.DeliverWalletResponse; delivery != nil {
				err = issue.FinishWalletUsageBeforeDelivery(delivery)
			} else {
				err = issue.FinishWalletUsage()
			}
		} else {
			err = issue.Record()
		}
	}
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("stage wallet request %s user=%d token=%d channel=%d reserved=%d actual=%d: %v", info.RequestId, info.UserId, info.TokenId, params.ChannelId, reserved, params.Quota, err))
		return
	}
	if session != nil {
		session.settled = true
	}
	posted, err := completeTaskSubmission(ctx, info.RequestId, ctx)
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("post wallet request %s: %v", info.RequestId, err))
		return
	}
	if posted != nil {
		notifyBillingSettlement(info, posted.Quota, reserved)
	}
}

// A log outage or process exit after the debit must leave enough committed
// data for the accounting worker to reproduce this response's original bill.
func recordSubscriptionUsage(ctx *gin.Context, session *BillingSession, info *relaycommon.RelayInfo, params model.RecordConsumeLogParams, hasUsage bool) {
	reserved := session.GetPreConsumedQuota()
	logEnabled := common.LogConsumeEnabled || info.AgentBillingSnapshot != nil && hasUsage
	// Obtain request and user settings before locking a database connection.
	// For an overage, retain evidence even when ordinary logging is disabled.
	params.Force = logEnabled || params.Quota > reserved
	log := model.PrepareConsumeLog(ctx, info.UserId, params)
	issue := model.TaskSubmissionIssue{RequestID: info.RequestId, UserID: info.UserId, TokenID: info.TokenId,
		ChannelID: params.ChannelId, ModelName: params.ModelName, FundingSource: BillingSourceSubscription, SubscriptionID: info.SubscriptionId}
	err := session.settle(params.Quota, func(tx *gorm.DB, result types.SubscriptionSettlement) error {
		final := int(result.Consumed)
		work := model.TaskSubmissionCharge{Quota: params.Quota, Log: log, Agent: info.AgentBillingSnapshot,
			TrackUsage: hasUsage || final > 0, ReplayedUsage: result.Replayed, OverageLogOnly: !logEnabled}
		if log != nil {
			log.RequestId = issue.RequestID
		}
		finalizeSubscriptionLog(&work, info, params.Other, result)
		if session.realtimeRecorded {
			issue.Status = model.RealtimeActive
		} else if session.tracksSubscriptionDispatch() {
			issue.Status = model.SubscriptionInFlight
		}
		return model.StageSubscriptionUsage(tx, &issue, &work)
	})
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("settle subscription request %s: %v", info.RequestId, err))
		return
	}
	if !info.SubscriptionSettlement.Replayed {
		snapshot := *info
		notifyBillingSettlement(&snapshot, int(snapshot.SubscriptionSettlement.Consumed), reserved)
	}
	if _, err := completeTaskSubmission(ctx, info.RequestId, ctx); err != nil {
		logger.LogError(ctx, fmt.Sprintf("post subscription request %s: %v", info.RequestId, err))
	}
}

// Rebuild only the pricing inputs frozen at the last completed turn.
// Looking up the channel or group again could apply a newer price.
func finalizeRecoveredRealtimeSubscription(work *model.TaskSubmissionCharge, result types.SubscriptionSettlement) error {
	var other map[string]any
	if work.Log != nil {
		var err error
		other, err = common.StrToMap(work.Log.Other)
		if err != nil || other == nil {
			return errors.New("invalid realtime subscription log")
		}
	}
	channelRatio, _ := other["channel_ratio"].(float64)
	info := &relaycommon.RelayInfo{BillingSource: BillingSourceSubscription, AgentBillingSnapshot: work.Agent,
		ChannelMeta: &relaycommon.ChannelMeta{ChannelRatio: channelRatio}}
	finalizeSubscriptionLog(work, info, other, result)
	return nil
}

// Both normal completion and restart recovery must use the committed amount
// for the channel margin and agent split, even if the last top-up failed.
func finalizeSubscriptionLog(work *model.TaskSubmissionCharge, info *relaycommon.RelayInfo, other map[string]any, result types.SubscriptionSettlement) {
	requested := work.Quota
	work.Quota = int(result.Consumed)
	frozen := *info
	frozen.SubscriptionSettlement = &result
	frozen.SubscriptionPostDelta = result.Applied
	agentservice.UpdateBillingSnapshotQuota(work.Agent, work.Quota)
	if work.OverageLogOnly && result.Uncollected == 0 {
		work.Log = nil
	}
	if log := work.Log; log != nil {
		log.Quota = work.Quota
		appendSettlementInfo(&frozen, other)
		appendChannelCostInfo(other, &frozen, work.Quota)
		if result.Uncollected > 0 {
			other["settlement_error"] = "subscription_limit"
			other["requested_quota"] = requested
			other["uncollected_quota"] = result.Uncollected
			log.Content += fmt.Sprintf(" (subscription limit: charged %d of %d quota)", work.Quota, requested)
		}
		log.Other = common.MapToJsonStr(other)
	}
}

func PreWssConsumeQuota(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, usage *dto.RealtimeUsage) error {
	if relayInfo.BillingSource == BillingSourceUserOwnedProvider {
		return nil
	}
	if relayInfo.ChannelMeta == nil {
		relayInfo.ChannelMeta = &relaycommon.ChannelMeta{}
	}
	if relayInfo.Billing == nil {
		if relayInfo.UsePrice || relayInfo.PriceData.UsePrice {
			return nil
		}
		relayInfo.WalletUsageRequest, relayInfo.ForcePreConsume = true, true
		if err := PreConsumeBilling(ctx, 0, relayInfo); err != nil {
			return err
		}
	}
	session, ok := relayInfo.Billing.(*BillingSession)
	if !ok {
		return errors.New("missing realtime billing session")
	}
	if !relayInfo.PriceData.UsePrice && !relayInfo.UsePrice {
		modelRatio, _, _ := ratio_setting.GetModelRatio(relayInfo.OriginModelName)
		autoGroup, exists := common.GetContextKey(ctx, constant.ContextKeyAutoGroup)
		if exists {
			logger.LogDebug(ctx, "final group: %s", autoGroup)
			relayInfo.UsingGroup = autoGroup.(string)
		}

		groupRatio := agentservice.ResolveGroupRatio(ctx, relayInfo.AgentContext, relayInfo.UserGroup, relayInfo.TokenGroup, relayInfo.UsingGroup, relayInfo.OriginModelName)
		if agentGroup, ok := agentservice.ResolveGroup(relayInfo.AgentContext, relayInfo.UsingGroup); ok {
			relayInfo.UsingGroup = agentGroup.SystemGroupName
		}
		if autoGroup, exists := common.GetContextKey(ctx, constant.ContextKeyAutoGroup); exists {
			if group, ok := autoGroup.(string); ok && group != "" {
				relayInfo.UsingGroup = group
			}
		}
		relayInfo.AgentBillingSnapshot = groupRatio.Snapshot
		relayInfo.PriceData.GroupRatioInfo = types.GroupRatioInfo{
			GroupRatio:        groupRatio.GroupRatio,
			GroupSpecialRatio: groupRatio.GroupSpecialRatio,
			HasSpecialRatio:   groupRatio.HasSpecialRatio,
			BaseGroupRatio:    groupRatio.BaseGroupRatio,
			AgentGroupRatio:   groupRatio.AgentGroupRatio,
			HasAgentRatio:     groupRatio.HasAgentRatio,
			Source:            groupRatio.Source,
		}
		relayInfo.PriceData.ModelRatio = modelRatio
		relayInfo.PriceData.UsePrice = relayInfo.UsePrice
	}
	modelName := relayInfo.OriginModelName
	if relayInfo.ChannelMeta != nil && relayInfo.UpstreamModelName != "" {
		modelName = relayInfo.UpstreamModelName
	}
	params := realtimeConsumption(ctx, relayInfo, modelName, usage, "")
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.settled || session.refunded || session.refundRequested {
		return errors.New("closed realtime request")
	}
	if params.Quota < 0 {
		return errors.New("invalid realtime quota")
	}
	// Save evidence before growing the hold. The receipt stores the actual
	// amount reserved, so a crash on either side of Reserve cannot debit twice.
	agentservice.UpdateBillingSnapshotQuota(relayInfo.AgentBillingSnapshot, params.Quota)
	appendSettlementInfo(relayInfo, params.Other)
	appendChannelCostInfo(params.Other, relayInfo, params.Quota)
	params.Force = relayInfo.AgentBillingSnapshot != nil || relayInfo.SubscriptionId > 0 && params.Quota > session.preConsumedQuota
	log := model.PrepareConsumeLog(ctx, relayInfo.UserId, params)
	if log != nil {
		log.RequestId = relayInfo.RequestId
	}
	work := model.TaskSubmissionCharge{Log: log, Quota: params.Quota, Agent: relayInfo.AgentBillingSnapshot, TrackUsage: usage.TotalTokens > 0, SkipToken: relayInfo.IsPlayground}
	if sub, ok := session.funding.(*SubscriptionFunding); ok {
		work.SubscriptionHold = &sub.hold
		work.OverageLogOnly = !common.LogConsumeEnabled && relayInfo.AgentBillingSnapshot == nil
	}
	issue := model.TaskSubmissionIssue{RequestID: relayInfo.RequestId, UserID: relayInfo.UserId, TokenID: relayInfo.TokenId, ChannelID: params.ChannelId, ModelName: modelName, SubscriptionID: relayInfo.SubscriptionId, FundingSource: session.funding.Source(), ReservedQuota: session.preConsumedQuota, TokenQuota: session.tokenConsumed}
	if err := model.SaveRealtimeUsage(issue, work); err != nil {
		return err
	}
	session.realtimeRecorded = true
	if relayInfo.PriceData.UsePrice || relayInfo.UsePrice {
		return nil
	}
	return session.reserveLocked(params.Quota)
}

func PostWssConsumeQuota(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, modelName string,
	usage *dto.RealtimeUsage, extraContent string) {
	params := realtimeConsumption(ctx, relayInfo, modelName, usage, extraContent)
	recordRelayUsage(ctx, relayInfo, params, usage.TotalTokens > 0)
}

func realtimeConsumption(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, modelName string, usage *dto.RealtimeUsage, extraContent string) model.RecordConsumeLogParams {

	var tieredResult *billingexpr.TieredResult
	tieredOk, tieredQuota, tieredRes := TryTieredSettle(relayInfo, billingexpr.TokenParams{
		P:   float64(usage.InputTokens),
		C:   float64(usage.OutputTokens),
		Len: float64(usage.InputTokens),
	})
	if tieredOk {
		tieredResult = tieredRes
	}

	useTimeSeconds := time.Now().Unix() - relayInfo.StartTime.Unix()
	textInputTokens := usage.InputTokenDetails.TextTokens
	textOutTokens := usage.OutputTokenDetails.TextTokens

	audioInputTokens := usage.InputTokenDetails.AudioTokens
	audioOutTokens := usage.OutputTokenDetails.AudioTokens

	tokenName := ctx.GetString("token_name")
	completionRatio := decimal.NewFromFloat(ratio_setting.GetCompletionRatio(modelName))
	audioRatio := decimal.NewFromFloat(ratio_setting.GetAudioRatio(relayInfo.OriginModelName))
	audioCompletionRatio := decimal.NewFromFloat(ratio_setting.GetAudioCompletionRatio(modelName))

	modelRatio := relayInfo.PriceData.ModelRatio
	groupRatio := relayInfo.PriceData.GroupRatioInfo.GroupRatio
	modelPrice := relayInfo.PriceData.ModelPrice
	usePrice := relayInfo.PriceData.UsePrice

	quotaInfo := QuotaInfo{
		InputDetails: TokenDetails{
			TextTokens:  textInputTokens,
			AudioTokens: audioInputTokens,
		},
		OutputDetails: TokenDetails{
			TextTokens:  textOutTokens,
			AudioTokens: audioOutTokens,
		},
		ModelName:  modelName,
		UsePrice:   usePrice,
		ModelPrice: modelPrice,
		ModelRatio: modelRatio,
		GroupRatio: groupRatio,
	}

	quota, clamp := calculateAudioQuota(quotaInfo)
	noteQuotaClamp(relayInfo, clamp)
	if tieredOk {
		quota = tieredQuota
		if tieredResult != nil {
			noteQuotaClamp(relayInfo, tieredResult.Clamp)
		}
	}

	totalTokens := usage.TotalTokens
	var logContent string
	if !usePrice {
		logContent = fmt.Sprintf("模型倍率 %.2f，补全倍率 %.2f，音频倍率 %.2f，音频补全倍率 %.2f，分组倍率 %.2f",
			modelRatio, completionRatio.InexactFloat64(), audioRatio.InexactFloat64(), audioCompletionRatio.InexactFloat64(), groupRatio)
	} else {
		logContent = fmt.Sprintf("模型价格 %.2f，分组倍率 %.2f", modelPrice, groupRatio)
	}

	// record all the consume log even if quota is 0
	if totalTokens == 0 {
		// in this case, must be some error happened
		// we cannot just return, because we may have to return the pre-consumed quota
		quota = 0
		logContent += "（可能是上游超时）"
		logger.LogError(ctx, fmt.Sprintf("total tokens is 0, cannot consume quota, userId %d, channelId %d, "+
			"tokenId %d, model %s， pre-consumed quota %d", relayInfo.UserId, relayInfo.ChannelId, relayInfo.TokenId, modelName, relayInfo.FinalPreConsumedQuota))
	}
	logModel := modelName
	if extraContent != "" {
		logContent += ", " + extraContent
	}
	other := GenerateWssOtherInfo(ctx, relayInfo, usage, modelRatio, groupRatio,
		completionRatio.InexactFloat64(), audioRatio.InexactFloat64(), audioCompletionRatio.InexactFloat64(), modelPrice, relayInfo.PriceData.GroupRatioInfo.GroupSpecialRatio)
	if tieredResult != nil {
		InjectTieredBillingInfo(other, relayInfo, tieredResult)
	}
	attachQuotaSaturation(ctx, relayInfo, other)
	return model.RecordConsumeLogParams{
		ChannelId:        relayInfo.ChannelId,
		PromptTokens:     usage.InputTokens,
		CompletionTokens: usage.OutputTokens,
		ModelName:        logModel,
		TokenName:        tokenName,
		Quota:            quota,
		Content:          logContent,
		TokenId:          relayInfo.TokenId,
		UseTimeSeconds:   int(useTimeSeconds),
		IsStream:         relayInfo.IsStream,
		Group:            relayInfo.UsingGroup,
		Other:            other,
	}
}

func CalcOpenRouterCacheCreateTokens(usage dto.Usage, priceData types.PriceData) int {
	if priceData.CacheCreationRatio == 1 {
		return 0
	}
	quotaPrice := priceData.ModelRatio / common.QuotaPerUnit
	promptCacheCreatePrice := quotaPrice * priceData.CacheCreationRatio
	promptCacheReadPrice := quotaPrice * priceData.CacheRatio
	completionPrice := quotaPrice * priceData.CompletionRatio

	cost, _ := usage.Cost.(float64)
	totalPromptTokens := float64(usage.PromptTokens)
	completionTokens := float64(usage.CompletionTokens)
	promptCacheReadTokens := float64(usage.PromptTokensDetails.CachedTokens)

	return int(math.Round((cost -
		totalPromptTokens*quotaPrice +
		promptCacheReadTokens*(quotaPrice-promptCacheReadPrice) -
		completionTokens*completionPrice) /
		(promptCacheCreatePrice - quotaPrice)))
}

func PostAudioConsumeQuota(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, usage *dto.Usage, extraContent string) {
	postAudioConsumeQuota(ctx, relayInfo, usage, extraContent, true)
}

func postAudioConsumeQuota(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, usage *dto.Usage, extraContent string, recordSuccess bool) {
	if !recordSuccess && usage.TotalTokens == 0 {
		return // The controller refunds interrupted streams with no audio usage.
	}
	var tieredUsedVars map[string]bool
	if snap := relayInfo.TieredBillingSnapshot; snap != nil {
		tieredUsedVars = billingexpr.UsedVars(snap.ExprString)
	}
	var tieredResult *billingexpr.TieredResult
	tieredOk, tieredQuota, tieredRes := TryTieredSettle(relayInfo, BuildTieredTokenParams(usage, false, tieredUsedVars))
	if tieredOk {
		tieredResult = tieredRes
	}

	useTimeSeconds := time.Now().Unix() - relayInfo.StartTime.Unix()
	textInputTokens := usage.PromptTokensDetails.TextTokens
	textOutTokens := usage.CompletionTokenDetails.TextTokens

	audioInputTokens := usage.PromptTokensDetails.AudioTokens
	audioOutTokens := usage.CompletionTokenDetails.AudioTokens

	tokenName := ctx.GetString("token_name")
	completionRatio := decimal.NewFromFloat(ratio_setting.GetCompletionRatio(relayInfo.OriginModelName))
	audioRatio := decimal.NewFromFloat(ratio_setting.GetAudioRatio(relayInfo.OriginModelName))
	audioCompletionRatio := decimal.NewFromFloat(ratio_setting.GetAudioCompletionRatio(relayInfo.OriginModelName))

	modelRatio := relayInfo.PriceData.ModelRatio
	groupRatio := relayInfo.PriceData.GroupRatioInfo.GroupRatio
	modelPrice := relayInfo.PriceData.ModelPrice
	usePrice := relayInfo.PriceData.UsePrice

	quotaInfo := QuotaInfo{
		InputDetails: TokenDetails{
			TextTokens:  textInputTokens,
			AudioTokens: audioInputTokens,
		},
		OutputDetails: TokenDetails{
			TextTokens:  textOutTokens,
			AudioTokens: audioOutTokens,
		},
		ModelName:  relayInfo.OriginModelName,
		UsePrice:   usePrice,
		ModelPrice: modelPrice,
		ModelRatio: modelRatio,
		GroupRatio: groupRatio,
	}

	quota, clamp := calculateAudioQuota(quotaInfo)
	noteQuotaClamp(relayInfo, clamp)
	if tieredOk {
		quota = tieredQuota
		if tieredResult != nil {
			noteQuotaClamp(relayInfo, tieredResult.Clamp)
		}
	}

	totalTokens := usage.TotalTokens
	var logContent string
	if !usePrice {
		logContent = fmt.Sprintf("模型倍率 %.2f，补全倍率 %.2f，音频倍率 %.2f，音频补全倍率 %.2f，分组倍率 %.2f",
			modelRatio, completionRatio.InexactFloat64(), audioRatio.InexactFloat64(), audioCompletionRatio.InexactFloat64(), groupRatio)
	} else {
		logContent = fmt.Sprintf("模型价格 %.2f，分组倍率 %.2f", modelPrice, groupRatio)
	}

	// record all the consume log even if quota is 0
	if totalTokens == 0 {
		// in this case, must be some error happened
		// we cannot just return, because we may have to return the pre-consumed quota
		quota = 0
		logContent += "（可能是上游超时）"
		logger.LogError(ctx, fmt.Sprintf("total tokens is 0, cannot consume quota, userId %d, channelId %d, "+
			"tokenId %d, model %s， pre-consumed quota %d", relayInfo.UserId, relayInfo.ChannelId, relayInfo.TokenId, relayInfo.OriginModelName, relayInfo.FinalPreConsumedQuota))
	}
	logModel := relayInfo.OriginModelName
	if extraContent != "" {
		logContent += ", " + extraContent
	}
	other := GenerateAudioOtherInfo(ctx, relayInfo, usage, modelRatio, groupRatio,
		completionRatio.InexactFloat64(), audioRatio.InexactFloat64(), audioCompletionRatio.InexactFloat64(), modelPrice, relayInfo.PriceData.GroupRatioInfo.GroupSpecialRatio)
	if tieredResult != nil {
		InjectTieredBillingInfo(other, relayInfo, tieredResult)
	}
	attachQuotaSaturation(ctx, relayInfo, other)
	recordRelayUsage(ctx, relayInfo, model.RecordConsumeLogParams{
		ChannelId:        relayInfo.ChannelId,
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		ModelName:        logModel,
		TokenName:        tokenName,
		Quota:            quota,
		Content:          logContent,
		TokenId:          relayInfo.TokenId,
		UseTimeSeconds:   int(useTimeSeconds),
		IsStream:         relayInfo.IsStream,
		Group:            relayInfo.UsingGroup,
		Other:            other,
	}, totalTokens > 0)
	if recordSuccess {
		perfmetrics.RecordRelaySample(relayInfo, true, int64(usage.CompletionTokens))
	}
}

func PreConsumeTokenQuota(relayInfo *relaycommon.RelayInfo, quota int) error {
	if quota < 0 {
		return errors.New("quota 不能为负数！")
	}
	if relayInfo.IsPlayground {
		return nil
	}
	reserve := model.TryReserveTokenQuota
	if relayInfo.IsDurableTaskSubmission() {
		reserve = model.TryReserveTaskTokenQuota
	}
	reserved, err := reserve(relayInfo.TokenId, relayInfo.TokenKey, quota, relayInfo.TokenUnlimited)
	if err != nil {
		return err
	}
	if !reserved {
		remainQuota := 0
		if token, tokenErr := model.GetTokenByKey(relayInfo.TokenKey, false); tokenErr == nil && token != nil {
			remainQuota = token.RemainQuota
		}
		return fmt.Errorf("token quota is not enough, token remain quota: %s, need quota: %s", logger.FormatQuota(remainQuota), logger.FormatQuota(quota))
	}
	return nil
}

type postConsumeQuotaResult struct {
	FundingApplied bool
	TokenApplied   bool
}

func PostConsumeQuota(relayInfo *relaycommon.RelayInfo, quota int, preConsumedQuota int, sendEmail bool) error {
	_, err := postConsumeQuotaWithResult(relayInfo, quota, preConsumedQuota, sendEmail)
	return err
}

func postConsumeQuotaWithResult(relayInfo *relaycommon.RelayInfo, quota int, preConsumedQuota int, sendEmail bool) (result postConsumeQuotaResult, err error) {

	// 1) Consume from wallet quota OR subscription item
	if relayInfo != nil && relayInfo.BillingSource == BillingSourceSubscription {
		if relayInfo.SubscriptionId == 0 {
			return result, errors.New("subscription id is missing")
		}
		delta := int64(quota)
		if delta != 0 {
			if err := model.PostConsumeUserSubscriptionDelta(relayInfo.SubscriptionId, delta); err != nil {
				return result, err
			}
			relayInfo.SubscriptionPostDelta += delta
		}
	} else {
		// Wallet
		if quota > 0 {
			err = model.DecreaseUserQuota(relayInfo.UserId, quota, false)
		} else {
			err = model.IncreaseUserQuota(relayInfo.UserId, -quota, false)
		}
		if err != nil {
			return result, err
		}
	}
	result.FundingApplied = true

	if !relayInfo.IsPlayground {
		if quota > 0 {
			err = model.DecreaseTokenQuota(relayInfo.TokenId, relayInfo.TokenKey, quota)
		} else {
			err = model.IncreaseTokenQuota(relayInfo.TokenId, relayInfo.TokenKey, -quota)
		}
		if err != nil {
			return result, err
		}
		result.TokenApplied = true
	}

	if sendEmail {
		if (quota + preConsumedQuota) != 0 {
			checkAndSendQuotaNotify(relayInfo, quota, preConsumedQuota)
		}
	}

	return result, nil
}

func checkAndSendQuotaNotify(relayInfo *relaycommon.RelayInfo, quota int, preConsumedQuota int) {
	gopool.Go(func() {
		userSetting := relayInfo.UserSetting
		consumeQuota := quota + preConsumedQuota
		remainingQuota := relayInfo.UserQuota - consumeQuota
		if userSetting.QuotaNotifyState == nil {
			userSetting.QuotaNotifyState = map[string]int{}
		}
		stateChanged := normalizeQuotaNotifyState(userSetting.QuotaNotifyState, remainingQuota)
		plans := filterQuotaNotifyPlansByState(
			quotaNotifyPlans(relayInfo.UserQuota, consumeQuota, userSetting.QuotaWarningThreshold),
			userSetting.QuotaNotifyState,
		)
		if stateChanged && len(plans) == 0 {
			if err := persistUserQuotaNotifyState(relayInfo.UserId, userSetting.QuotaNotifyState); err != nil {
				common.SysError(fmt.Sprintf("failed to persist quota notify state for user %d: %s", relayInfo.UserId, err.Error()))
			}
		}
		for _, plan := range plans {
			reserved, err := reserveUserQuotaNotifyState(relayInfo.UserId, plan, remainingQuota)
			if err != nil {
				common.SysError(fmt.Sprintf("failed to reserve quota notify state for user %d: %s", relayInfo.UserId, err.Error()))
				continue
			}
			if !reserved {
				continue
			}
			prompt := "您的额度即将用尽"
			topUpLink := PaymentReturnURL("/wallet")

			// 根据通知方式生成不同的内容格式
			var content string
			var values []interface{}

			notifyType := userSetting.NotifyType
			if notifyType == "" {
				notifyType = dto.NotifyTypeEmail
			}

			if notifyType == dto.NotifyTypeBark {
				// Bark推送使用简短文本，不支持HTML
				content = "{{value}}，剩余额度：{{value}}，请及时充值"
				values = []interface{}{prompt, logger.FormatQuota(plan.remainingQuota)}
			} else if notifyType == dto.NotifyTypeGotify {
				content = "{{value}}，当前剩余额度为 {{value}}，请及时充值。"
				values = []interface{}{prompt, logger.FormatQuota(plan.remainingQuota)}
			} else {
				// 默认内容格式，适用于Email和Webhook（支持HTML）
				content = "{{value}}，当前剩余额度为 {{value}}，为了不影响您的使用，请及时充值。<br/>充值链接：<a href='{{value}}'>{{value}}</a>"
				values = []interface{}{prompt, logger.FormatQuota(plan.remainingQuota), topUpLink, topUpLink}
			}

			err = NotifyUserForSite(relayInfo.UserId, relayInfo.UserEmail, relayInfo.UserSetting, dto.NewNotify(plan.notifyType, prompt, content, values), emailSiteURLForRelay(relayInfo))
			if err != nil {
				common.SysError(fmt.Sprintf("failed to send quota notify to user %d: %s", relayInfo.UserId, err.Error()))
				continue
			}
		}
	})
}

func checkAndSendSubscriptionQuotaNotify(relayInfo *relaycommon.RelayInfo) {
	gopool.Go(func() {
		if relayInfo == nil {
			return
		}
		usage := relayInfo.SubscriptionUsage()
		if relayInfo.SubscriptionId == 0 || usage.Total <= 0 {
			return
		}

		remaining := usage.Total - usage.Used
		userSetting := relayInfo.UserSetting
		if userSetting.QuotaNotifyState == nil {
			userSetting.QuotaNotifyState = map[string]int{}
		}
		stateChanged := normalizeQuotaNotifyState(userSetting.QuotaNotifyState, int(remaining))
		plans := filterQuotaNotifyPlansByState(
			quotaNotifyPlans(int(usage.Total), int(usage.Used), userSetting.QuotaWarningThreshold),
			userSetting.QuotaNotifyState,
		)
		if stateChanged && len(plans) == 0 {
			if err := persistUserQuotaNotifyState(relayInfo.UserId, userSetting.QuotaNotifyState); err != nil {
				common.SysError(fmt.Sprintf("failed to persist subscription quota notify state for user %d: %s", relayInfo.UserId, err.Error()))
			}
		}

		prompt := "您的订阅额度即将用尽"
		topUpLink := PaymentReturnURL("/wallet")

		for _, plan := range plans {
			reserved, err := reserveUserQuotaNotifyState(relayInfo.UserId, plan, int(remaining))
			if err != nil {
				common.SysError(fmt.Sprintf("failed to reserve subscription quota notify state for user %d: %s", relayInfo.UserId, err.Error()))
				continue
			}
			if !reserved {
				continue
			}
			var content string
			var values []interface{}
			notifyType := relayInfo.UserSetting.NotifyType
			if notifyType == "" {
				notifyType = dto.NotifyTypeEmail
			}

			if notifyType == dto.NotifyTypeBark {
				content = "{{value}}，剩余额度：{{value}}，请及时充值"
				values = []interface{}{prompt, logger.FormatQuota(plan.remainingQuota)}
			} else if notifyType == dto.NotifyTypeGotify {
				content = "{{value}}，当前剩余额度为 {{value}}，请及时充值。"
				values = []interface{}{prompt, logger.FormatQuota(plan.remainingQuota)}
			} else {
				content = "{{value}}，当前剩余额度为 {{value}}，为了不影响您的使用，请及时充值。<br/>充值链接：<a href='{{value}}'>{{value}}</a>"
				values = []interface{}{prompt, logger.FormatQuota(plan.remainingQuota), topUpLink, topUpLink}
			}

			if err := NotifyUserForSite(relayInfo.UserId, relayInfo.UserEmail, relayInfo.UserSetting, dto.NewNotify(plan.notifyType, prompt, content, values), emailSiteURLForRelay(relayInfo)); err != nil {
				common.SysError(fmt.Sprintf("failed to send subscription quota notify to user %d: %s", relayInfo.UserId, err.Error()))
				continue
			}
		}
	})
}

func checkAndSendInsufficientQuotaNotify(relayInfo *relaycommon.RelayInfo, remainingQuota int) {
	if relayInfo == nil {
		return
	}
	gopool.Go(func() {
		userSetting := relayInfo.UserSetting
		if userSetting.QuotaNotifyState == nil {
			userSetting.QuotaNotifyState = map[string]int{}
		}
		plan := quotaNotifyPlan{
			threshold:      0,
			notifyType:     dto.NotifyTypeQuotaExceed + "_insufficient",
			remainingQuota: remainingQuota,
		}
		if len(filterQuotaNotifyPlansByState([]quotaNotifyPlan{plan}, userSetting.QuotaNotifyState)) == 0 {
			return
		}
		reserved, err := reserveUserQuotaNotifyState(relayInfo.UserId, plan, remainingQuota)
		if err != nil {
			common.SysError(fmt.Sprintf("failed to reserve insufficient quota notify state for user %d: %s", relayInfo.UserId, err.Error()))
			return
		}
		if !reserved {
			return
		}

		prompt := "您的额度不足"
		topUpLink := PaymentReturnURL("/console/topup")
		var content string
		var values []interface{}
		notifyType := userSetting.NotifyType
		if notifyType == "" {
			notifyType = dto.NotifyTypeEmail
		}
		if notifyType == dto.NotifyTypeBark {
			content = "{{value}}，剩余额度：{{value}}，请及时充值"
			values = []interface{}{prompt, logger.FormatQuota(remainingQuota)}
		} else if notifyType == dto.NotifyTypeGotify {
			content = "{{value}}，当前剩余额度为 {{value}}，请及时充值。"
			values = []interface{}{prompt, logger.FormatQuota(remainingQuota)}
		} else {
			content = "{{value}}，当前剩余额度为 {{value}}，为了不影响您的使用，请及时充值。<br/>充值链接：<a href='{{value}}'>{{value}}</a>"
			values = []interface{}{prompt, logger.FormatQuota(remainingQuota), topUpLink, topUpLink}
		}

		if err := NotifyUserForSite(relayInfo.UserId, relayInfo.UserEmail, relayInfo.UserSetting, dto.NewNotify(plan.notifyType, prompt, content, values), emailSiteURLForRelay(relayInfo)); err != nil {
			common.SysError(fmt.Sprintf("failed to send insufficient quota notify to user %d: %s", relayInfo.UserId, err.Error()))
			return
		}
	})
}

func emailSiteURLForRelay(relayInfo *relaycommon.RelayInfo) string {
	if relayInfo == nil || relayInfo.AgentContext == nil {
		return ""
	}
	return AgentEmailSiteURL(relayInfo.AgentContext.Domain)
}
