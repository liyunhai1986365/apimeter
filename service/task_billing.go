package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	agentservice "github.com/QuantumNous/new-api/service/agent"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func taskSubmissionIssue(c *gin.Context, info *relaycommon.RelayInfo, status, upstreamID string, reserved int) *model.TaskSubmissionIssue {
	tokenQuota := reserved
	if info.IsPlayground || info.TokenId <= 0 || info.BillingSource == BillingSourceUserOwnedProvider {
		tokenQuota = 0
	}
	return &model.TaskSubmissionIssue{TokenQuota: tokenQuota, RequestID: info.RequestId, Status: status, ChannelID: info.ChannelId,
		UserID: info.UserId, TokenID: info.TokenId, ModelName: info.OriginModelName, PublicTaskID: info.PublicTaskID,
		UpstreamTaskID: upstreamID, UpstreamRequestID: c.GetString(common.UpstreamRequestIdKey),
		FundingSource: info.BillingSource, SubscriptionID: info.SubscriptionId, ReservedQuota: reserved}
}

func RecordTaskSubmissionIssue(c *gin.Context, info *relaycommon.RelayInfo, status, upstreamID string) {
	reserved := info.FinalPreConsumedQuota
	if info.Billing != nil {
		reserved = info.Billing.GetPreConsumedQuota()
	}
	issue := taskSubmissionIssue(c, info, status, upstreamID, reserved)
	// The process log remains available when the task and issue tables share
	// an unavailable database. Do not include credential material or raw bodies.
	logger.LogError(c, fmt.Sprintf("task reconciliation request=%s status=%s user=%d token=%d channel=%d public_id=%s upstream_id=%s upstream_request=%s funding=%s subscription=%d reserved=%d",
		issue.RequestID, issue.Status, issue.UserID, issue.TokenID, issue.ChannelID, issue.PublicTaskID, issue.UpstreamTaskID, issue.UpstreamRequestID, issue.FundingSource, issue.SubscriptionID, reserved))
	if err := issue.Record(); err != nil {
		logger.LogError(c, fmt.Sprintf("record task reconciliation %s: %v", issue.RequestID, err))
	}
}

// Keep the funding identity separate from the amount: a task log may describe
// a reservation, a settlement delta, or a refund from a different billing cycle.
func appendTaskFunding(other map[string]any, source string, subscriptionID int) {
	if source != "" {
		other["billing_source"] = source
	}
	if source == BillingSourceSubscription && subscriptionID > 0 {
		other["subscription_id"] = subscriptionID
	}
}

func taskConsumptionParams(c *gin.Context, info *relaycommon.RelayInfo, taskID string) model.RecordConsumeLogParams {
	tokenName := c.GetString("token_name")
	logContent := fmt.Sprintf("操作 %s", info.Action)
	// 支持任务仅按次计费
	if !DeferTaskCost(info) {
		logContent = fmt.Sprintf("%s，按次计费", logContent)
	} else if info.TieredBillingSnapshot == nil {
		if otherRatios := info.PriceData.CloneOtherRatios(); len(otherRatios) > 0 {
			var contents []string
			for key, ra := range otherRatios {
				if 1.0 != ra {
					contents = append(contents, fmt.Sprintf("%s: %.2f", key, ra))
				}
			}
			if len(contents) > 0 {
				logContent = fmt.Sprintf("%s, 计算参数：%s", logContent, strings.Join(contents, ", "))
			}
		}
	}
	other := make(map[string]interface{})
	appendTaskFunding(other, info.BillingSource, info.SubscriptionId)
	agentservice.UpdateBillingSnapshotQuota(info.AgentBillingSnapshot, info.PriceData.Quota)
	other["is_task"] = true
	if c.GetBool("task_submit_error_receipt") {
		other["task_submit_error_receipt"] = true
	}
	other["task_id"] = taskID
	other["request_path"] = c.Request.URL.Path
	other["model_price"] = info.PriceData.ModelPrice
	if info.PriceData.ModelRatio > 0 {
		other["model_ratio"] = info.PriceData.ModelRatio
	}
	other["group_ratio"] = info.PriceData.GroupRatioInfo.GroupRatio
	appendGroupRatioResolutionInfo(other, info)
	InjectTieredBillingSnapshotInfo(other, info.TieredBillingSnapshot, nil)
	if info.PriceData.GroupRatioInfo.HasSpecialRatio {
		other["user_group_ratio"] = info.PriceData.GroupRatioInfo.GroupSpecialRatio
	}
	if info.IsModelMapped {
		other["is_model_mapped"] = true
		other["upstream_model_name"] = info.UpstreamModelName
	}
	if DeferTaskCost(info) {
		other["task_cost_state"] = model.TaskCostPending
	} else {
		appendChannelCostInfo(other, info, info.PriceData.Quota)
	}
	return model.RecordConsumeLogParams{
		Force:     info.AgentBillingSnapshot != nil,
		ChannelId: info.ChannelId,
		ModelName: info.OriginModelName,
		TokenName: tokenName,
		Quota:     info.PriceData.Quota,
		Content:   logContent,
		TokenId:   info.TokenId,
		Group:     info.UsingGroup,
		Other:     other,
	}
}

// LogTaskConsumption 记录任务消费日志和统计信息（仅记录，不涉及实际扣费）。
// 实际扣费已由 BillingSession（PreConsumeBilling + SettleBilling）完成。
func LogTaskConsumption(c *gin.Context, info *relaycommon.RelayInfo, taskID string) {
	logID := model.RecordConsumeLog(c, info.UserId, taskConsumptionParams(c, info, taskID))
	if info.AgentBillingSnapshot != nil {
		if err := agentservice.SettleConsume(info.AgentBillingSnapshot, info.UserId, logID, info.PriceData.Quota); err != nil {
			logger.LogError(c, "error settling agent ledger: "+err.Error())
		}
	}
	model.UpdateUserUsedQuotaAndRequestCount(info.UserId, info.PriceData.Quota)
	model.UpdateChannelUsedQuota(info.ChannelId, info.PriceData.Quota)
}

// ---------------------------------------------------------------------------
// 异步任务计费辅助函数
// ---------------------------------------------------------------------------

// DeferTaskCost distinguishes estimated task charges from final per-call prices.
func DeferTaskCost(info *relaycommon.RelayInfo) bool {
	return info.TaskRelayInfo != nil && info.Action == model.SandBatchPlatform || info.TieredBillingSnapshot != nil || (!info.PriceData.UsePrice && !common.StringsContains(constant.TaskPricePatches, info.OriginModelName))
}

func taskCostDeferred(task *model.Task) bool {
	return task.PrivateData.BillingContext != nil && task.PrivateData.BillingContext.DeferredCost
}

// A settlement log carries the full actual cost, even when its quota is only a
// refund/supplement delta. The log marker keeps those two accounting bases apart.
func appendTaskCostInfo(ctx context.Context, other map[string]interface{}, task *model.Task, actualQuota int) {
	if !taskCostDeferred(task) {
		return
	}
	other["task_cost_state"] = model.TaskCostSettled
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{}}
	if actualQuota > 0 {
		channel, err := model.GetChannelById(task.ChannelId, false)
		if err != nil {
			logger.LogWarn(ctx, fmt.Sprintf("任务 %s 无法读取结算渠道成本: %s", task.TaskID, err.Error()))
			other["task_cost_state"] = model.TaskCostUnavailable
			return
		}
		if channel.ChannelRatio != nil {
			info.ChannelMeta.ChannelRatio = *channel.ChannelRatio
		}
	}
	appendChannelCostInfo(other, info, actualQuota)
}

func markTaskCostSettled(ctx context.Context, task *model.Task, logID int) {
	if !taskCostDeferred(task) || logID <= 0 {
		return
	}
	if err := task.MarkCostSettled(); err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("保存任务收益结算状态失败 task %s: %s", task.TaskID, err.Error()))
	}
}

// resolveTokenKey 通过 TokenId 运行时获取令牌 Key（用于 Redis 缓存操作）。
// 如果令牌已被删除或查询失败，返回空字符串。
func resolveTokenKey(ctx context.Context, tokenId int, taskID string) string {
	token, err := model.GetTokenById(tokenId)
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("获取令牌 key 失败 (tokenId=%d, task=%s): %s", tokenId, taskID, err.Error()))
		return ""
	}
	return token.Key
}

// taskIsSubscription 判断任务是否通过订阅计费。
func taskIsSubscription(task *model.Task) bool {
	return task.PrivateData.BillingSource == BillingSourceSubscription && task.PrivateData.SubscriptionId > 0
}

// taskAdjustFunding 调整任务的资金来源（钱包或订阅），delta > 0 表示扣费，delta < 0 表示退还。
func taskAdjustFunding(task *model.Task, delta int) error {
	if taskIsSubscription(task) {
		return model.PostConsumeUserSubscriptionDelta(task.PrivateData.SubscriptionId, int64(delta))
	}
	if delta > 0 {
		return model.DecreaseUserQuota(task.UserId, delta, false)
	}
	return model.IncreaseUserQuota(task.UserId, -delta, false)
}

// taskAdjustTokenQuota 调整任务的令牌额度，delta > 0 表示扣费，delta < 0 表示退还。
// 需要通过 resolveTokenKey 运行时获取 key（不从 PrivateData 中读取）。
func taskAdjustTokenQuota(ctx context.Context, task *model.Task, delta int) {
	if task.PrivateData.TokenId <= 0 || delta == 0 {
		return
	}
	tokenKey := resolveTokenKey(ctx, task.PrivateData.TokenId, task.TaskID)
	if tokenKey == "" {
		return
	}
	var err error
	if delta > 0 {
		err = model.DecreaseTokenQuota(task.PrivateData.TokenId, tokenKey, delta)
	} else {
		err = model.IncreaseTokenQuota(task.PrivateData.TokenId, tokenKey, -delta)
	}
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("调整令牌额度失败 (delta=%d, task=%s): %s", delta, task.TaskID, err.Error()))
	}
}

// taskBillingOther 从 task 的 BillingContext 构建日志 Other 字段。
func taskBillingOther(task *model.Task) map[string]interface{} {
	other := make(map[string]interface{})
	appendTaskFunding(other, task.PrivateData.BillingSource, task.PrivateData.SubscriptionId)
	if bc := task.PrivateData.BillingContext; bc != nil {
		other["model_price"] = bc.ModelPrice
		if bc.ModelRatio > 0 {
			other["model_ratio"] = bc.ModelRatio
		}
		other["group_ratio"] = bc.GroupRatio
		if priceData := taskBillingContextPriceData(bc); priceData != nil {
			for k, v := range priceData.CloneOtherRatios() {
				other[k] = v
			}
		}
		if snap := bc.TieredBillingSnapshot; snap != nil {
			InjectTieredBillingSnapshotInfo(other, snap, nil)
			other["estimated_prompt_tokens"] = snap.EstimatedPromptTokens
			other["estimated_completion_tokens"] = snap.EstimatedCompletionTokens
			other["estimated_quota_before_group"] = snap.EstimatedQuotaBeforeGroup
			other["estimated_quota_after_group"] = snap.EstimatedQuotaAfterGroup
		}
	}
	props := task.Properties
	if props.UpstreamModelName != "" && props.UpstreamModelName != props.OriginModelName {
		other["is_model_mapped"] = true
		other["upstream_model_name"] = props.UpstreamModelName
	}
	return other
}

func taskBillingContextPriceData(bc *model.TaskBillingContext) *types.PriceData {
	if bc == nil || len(bc.OtherRatios) == 0 {
		return nil
	}
	priceData := &types.PriceData{}
	if !priceData.ReplaceOtherRatios(bc.OtherRatios) {
		return nil
	}
	return priceData
}

// taskModelName 从 BillingContext 或 Properties 中获取模型名称。
func taskModelName(task *model.Task) string {
	if bc := task.PrivateData.BillingContext; bc != nil && bc.OriginModelName != "" {
		return bc.OriginModelName
	}
	return task.Properties.OriginModelName
}

// RefundTaskQuota 统一的任务失败退款逻辑。
// 当异步任务失败时，退还资金与令牌额度，并回减用户和渠道用量。
// 返回资金来源是否已成功退还；失败时保留 quota，供显式重试或人工对账。
func RefundTaskQuota(ctx context.Context, task *model.Task, reason string) bool {
	if task.Quota == 0 {
		return true
	}
	won, err := refundTaskQuota(ctx, task, task.Status, reason, true)
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("退还任务额度失败 task %s: %s", task.TaskID, err.Error()))
		return false
	}
	return won
}

// PersistPolledTask publishes a failure and releases its reservation in the
// same transaction. A failed refund leaves the task eligible for the next poll.
func PersistPolledTask(ctx context.Context, task *model.Task, from model.TaskStatus) (bool, error) {
	if task.AwaitingBilling() || from == model.TaskStatusSuccess || from == model.TaskStatusFailure {
		return false, nil
	}
	if task.Status == model.TaskStatusFailure && task.Quota != 0 {
		return refundTaskQuota(ctx, task, from, task.FailReason, false)
	}
	return task.UpdateWithStatus(from)
}

func refundTaskQuota(ctx context.Context, task *model.Task, from model.TaskStatus, reason string, previouslyPublished bool) (bool, error) {
	quota := task.Quota
	if quota == 0 {
		return commitTaskQuota(task, from, 0, previouslyPublished)
	}
	bc := task.PrivateData.BillingContext
	withAgent := !task.PrivateData.AsyncImage && bc != nil && bc.AgentBillingSnapshot != nil
	params := taskRefundLogParams(ctx, task, quota, reason, withAgent)
	return commitTerminalTaskAccounting(ctx, task, from, 0, previouslyPublished, params)
}

func taskRefundLogParams(ctx context.Context, task *model.Task, quota int, reason string, force bool) model.RecordTaskBillingLogParams {
	other := taskBillingOther(task)
	other["task_id"] = task.TaskID
	other["reason"] = reason
	if task.PrivateData.AsyncImage {
		other["reservation_only"] = true
	}
	other["refund_quota"] = quota
	other["pre_consumed_quota"] = quota
	other["actual_quota"] = 0
	other["actual_total_tokens"] = 0
	other["actual_completion_tokens"] = 0
	appendTaskCostInfo(ctx, other, task, 0)
	return model.RecordTaskBillingLogParams{
		Force: force, UserId: task.UserId, LogType: model.LogTypeRefund, ChannelId: task.ChannelId,
		ModelName: taskModelName(task), Quota: quota, TokenId: task.PrivateData.TokenId, Group: task.Group, Other: other,
	}
}

func RecalculateTaskQuotaByTieredExpr(ctx context.Context, task *model.Task, taskResult *relaycommon.TaskInfo) bool {
	adjustment := tieredVideoTaskAdjustment(ctx, task, taskResult)
	if adjustment == nil {
		return false
	}
	recalculateTaskQuota(ctx, task, adjustment.quota, adjustment.reason, adjustment.other)
	return true
}

type videoTaskAdjustment struct {
	quota  int
	reason string
	other  map[string]interface{}
}

func tieredVideoTaskAdjustment(ctx context.Context, task *model.Task, taskResult *relaycommon.TaskInfo) *videoTaskAdjustment {
	if task == nil || taskResult == nil || task.PrivateData.BillingContext == nil {
		return nil
	}
	bc := task.PrivateData.BillingContext
	snap := bc.TieredBillingSnapshot
	if snap == nil || snap.BillingMode != "tiered_expr" {
		return nil
	}
	prompt, completion, total := max(0, taskResult.PromptTokens), max(0, taskResult.CompletionTokens), taskResult.TotalTokens
	if total <= 0 {
		total = prompt + completion
	} else if completion == 0 {
		// Video providers that report only a total count generated output.
		completion = max(0, total-prompt)
	} else if prompt == 0 {
		prompt = max(0, total-completion)
	}
	if total <= 0 && !taskResult.TokenUsageReported {
		if len(taskResult.BillingResponse) == 0 {
			return nil
		}
		used := billingexpr.UsedVars(snap.ExprString)
		if used == nil || !used["response"] || billingexpr.UsesTokenVariables(used) {
			return nil
		}
	}
	requestInput := billingexpr.RequestInput{}
	if bc.BillingRequestInput != nil {
		requestInput = *bc.BillingRequestInput
	}
	if len(taskResult.BillingResponse) > 0 {
		requestInput.ResponseBody = taskResult.BillingResponse
	}
	result, err := billingexpr.ComputeTieredQuotaWithRequest(snap, billingexpr.TokenParams{
		P: float64(prompt), C: float64(completion), Len: float64(prompt),
	}, requestInput)
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("任务 %s 表达式计费结算失败: %s", task.TaskID, err.Error()))
		return nil
	}
	reason := "tiered_expr"
	if result.MatchedTier != "" {
		reason = fmt.Sprintf("tiered_expr：tier=%s", result.MatchedTier)
	}
	extraOther := map[string]interface{}{
		"actual_total_tokens": total, "actual_prompt_tokens": prompt, "actual_completion_tokens": completion,
	}
	InjectTieredBillingSnapshotInfo(extraOther, snap, &result)
	if result.Clamp != nil {
		attachQuotaSaturationToOther(extraOther, result.Clamp)
	}
	return &videoTaskAdjustment{quota: result.ActualQuotaAfterGroup, reason: reason, other: extraOther}
}

// RecalculateTaskQuota 通用的异步差额结算。
// actualQuota 是任务完成后的实际应扣额度，与预扣额度 (task.Quota) 做差额结算。
// reason 用于日志记录（例如 "token重算" 或 "adaptor调整"）。
func RecalculateTaskQuota(ctx context.Context, task *model.Task, actualQuota int, reason string) {
	if actualQuota == 0 && !taskCostDeferred(task) {
		return
	}
	recalculateTaskQuota(ctx, task, actualQuota, reason, nil)
}

// CompleteImageTask publishes the delivered count with the result under the
// task's version check. Only the winner settles; settlement never writes the
// private snapshot back over a subsequent image-retention cleanup.
func CompleteImageTask(ctx context.Context, task *model.Task, from model.TaskStatus, result dto.ImageTaskResponse, responseBody []byte) (bool, error) {
	if from == model.TaskStatusSuccess || from == model.TaskStatusFailure {
		return false, nil
	}
	if task.PrivateData.PendingImageSettlement != nil {
		return RetryImageSettlement(ctx, task)
	}
	plan := imageSettlementPlan(task, result, responseBody)
	plan.Data, plan.ResultURL = task.Data, task.PrivateData.ResultURL
	if task.Status == model.TaskStatusFailure {
		plan.DeliveryFailure = task.FailReason
		if plan.DeliveryFailure == "" {
			plan.DeliveryFailure = "image delivery failed"
		}
	}
	// A polling provider can be fetched again, but local workers only have
	// the result in memory. Persist it privately before relinquishing it.
	if task.PrivateData.UpstreamTaskID == "" || plan.Quota != task.Quota || taskIsSubscription(task) {
		pending := *task
		pending.Status, pending.Progress, pending.Data = from, "100%", nil
		pending.PrivateData.ResultURL = ""
		pending.PrivateData.PendingImageSettlement = plan
		won, err := pending.UpdateWithStatus(from)
		if err != nil || !won {
			return won, err
		}
		*task = pending
		return RetryImageSettlement(ctx, task)
	}
	return finishImageSettlement(ctx, task, from, plan)
}

// Persist the local failure first. The poller can finish the refund even when
// the worker exits or an account write fails. No new upstream call is needed.
func FailLocalImageTask(ctx context.Context, task *model.Task, from model.TaskStatus) (bool, error) {
	if from == model.TaskStatusSuccess || from == model.TaskStatusFailure || task.PrivateData.PendingImageSettlement != nil {
		return false, nil
	}
	pending := *task
	reason := task.FailReason
	if reason == "" {
		reason = "local image delivery failed"
	}
	pending.Status, pending.Data = from, nil
	pending.PrivateData.PendingImageSettlement = &model.ImageSettlement{DeliveryFailure: reason, Data: task.Data}
	won, err := pending.UpdateWithStatus(from)
	if err != nil || !won {
		return won, err
	}
	*task = pending
	return RetryImageSettlement(ctx, task)
}

func RetryImageSettlement(ctx context.Context, task *model.Task) (bool, error) {
	plan := task.PrivateData.PendingImageSettlement
	if plan == nil {
		return false, nil
	}
	return finishImageSettlement(ctx, task, task.Status, plan)
}

func finishImageSettlement(ctx context.Context, task *model.Task, from model.TaskStatus, plan *model.ImageSettlement) (bool, error) {
	updated := *task
	updated.Status, updated.Progress, updated.Data = model.TaskStatusSuccess, "100%", plan.Data
	if plan.DeliveryFailure != "" {
		updated.Status, updated.FailReason = model.TaskStatusFailure, plan.DeliveryFailure
	}
	updated.PrivateData.ResultURL = plan.ResultURL
	updated.PrivateData.PendingImageSettlement = nil
	if plan.DeliveryFailure != "" && plan.Quota == 0 && plan.Usage == nil {
		won, err := refundTaskQuota(ctx, &updated, from, plan.DeliveryFailure, false)
		if won && err == nil {
			*task = updated
		}
		return won, err
	}
	won, err := publishImageSettlement(ctx, &updated, from, plan, false)
	var reason, code string
	switch {
	case errors.Is(err, model.ErrImageTaskSubscriptionLimit):
		reason, code = "insufficient subscription quota for the delivered images", "insufficient_subscription_quota"
	case errors.Is(err, model.ErrImageTaskSubscriptionDeleted):
		reason, code = "the subscription for this image task no longer exists", "subscription_deleted"
	case errors.Is(err, model.ErrImageTaskWalletDeleted):
		reason, code = "the wallet for this image task no longer exists", "wallet_deleted"
	}
	if code != "" {
		updated = *task
		updated.Status, updated.Progress, updated.FailReason = model.TaskStatusFailure, "100%", reason
		updated.FinishTime = common.GetTimestamp()
		updated.PrivateData.PendingImageSettlement, updated.PrivateData.ResultURL = nil, ""
		updated.Data, err = common.Marshal(dto.ImageTaskResponse{
			ID: task.TaskID, State: "failed", Progress: 100, Action: task.Action,
			CreateTime: task.CreatedAt, UpdateTime: updated.FinishTime,
			Error: map[string]any{"code": code, "message": reason},
		})
		if err != nil {
			return false, err
		}
		won, err = refundTaskQuota(ctx, &updated, from, reason, false)
	}
	if won && err == nil {
		*task = updated
	}
	return won, err
}

// SettleImageTaskUsage settles a previously published result. Keep the
// original reservation for legacy fixed-price results with no image list.
func SettleImageTaskUsage(ctx context.Context, task *model.Task, usage *dto.Usage, responseBody []byte) {
	if task == nil {
		return
	}
	var result dto.ImageTaskResponse
	if bc := task.PrivateData.BillingContext; bc != nil && (bc.PerCallBilling || bc.TieredBillingSnapshot != nil) {
		if err := common.Unmarshal(task.Data, &result); err != nil {
			result = dto.ImageTaskResponse{}
		}
	}
	result.Usage = usage
	plan := imageSettlementPlan(task, result, responseBody)
	if _, err := publishImageSettlement(ctx, task, task.Status, plan, true); err != nil {
		logger.LogError(ctx, fmt.Sprintf("settle published image task %s: %v", task.TaskID, err))
	}
}

func deliveredImageTaskCount(result dto.ImageTaskResponse) int {
	// A local worker can have a verified upstream result even when storage
	// failed, or return a non-billable preview alongside an original.
	if billable := result.BillingImageCount; billable != nil && *billable > 0 {
		return *billable
	}
	count := 0
	for _, image := range result.Data.Images {
		if strings.TrimSpace(image.URL) != "" || strings.TrimSpace(image.B64Json) != "" {
			count++
		}
	}
	return count
}

func deliveredImageTaskQuota(task *model.Task, result dto.ImageTaskResponse) int {
	bc := task.PrivateData.BillingContext
	count := deliveredImageTaskCount(result)
	if bc == nil || !bc.PerCallBilling || task.PrivateData.BillingSource == BillingSourceUserOwnedProvider || count == 0 {
		return task.Quota
	}
	price := types.PriceData{OtherRatios: bc.OtherRatios}
	price.OtherRatios = price.CloneOtherRatios()
	price.AddOtherRatio("n", float64(count))
	bc.OtherRatios = price.OtherRatios
	unit := bc.FixedQuotaPerUnit
	if unit == nil { // Tasks submitted before the unit was snapshotted.
		unit = &common.QuotaPerUnit
	}
	quota := decimal.NewFromFloat(bc.ModelPrice).
		Mul(decimal.NewFromFloat(*unit)).
		Mul(decimal.NewFromFloat(bc.GroupRatio))
	return common.QuotaFromDecimal(price.ApplyOtherRatiosToDecimal(quota))
}

func imageSettlementPlan(task *model.Task, imageResult dto.ImageTaskResponse, responseBody []byte) *model.ImageSettlement {
	usage := normalizeImageTaskUsage(imageResult.Usage, responseBody)
	plan := &model.ImageSettlement{Quota: task.Quota}
	bc := task.PrivateData.BillingContext
	if bc == nil {
		return plan
	}
	var tieredUsedVars map[string]bool
	if snap := bc.TieredBillingSnapshot; snap != nil && snap.BillingMode == "tiered_expr" {
		tieredUsedVars = billingexpr.UsedVars(snap.ExprString)
	}
	if !bc.PerCallBilling && !imageTaskUsageHasTokens(usage) {
		// A size- or request-based expression can settle without a token report.
		if tieredUsedVars == nil || billingexpr.UsesTokenVariables(tieredUsedVars) {
			return plan
		}
	}
	if usage == nil {
		usage = &dto.Usage{}
	}
	plan.Usage = usage
	if task.PrivateData.BillingSource == BillingSourceUserOwnedProvider {
		plan.Quota = 0
		return plan
	}
	if bc.PerCallBilling {
		plan.Quota = deliveredImageTaskQuota(task, imageResult)
		return plan
	}
	relaycommon.EstimateUnclassifiedUsage(usage)
	relayInfo := imageTaskSettlementRelayInfo(task, responseBody)
	relayInfo.BillingImageCount = imageResult.BillingImageCount
	relayInfo.SetImageSettlementCount(deliveredImageTaskCount(imageResult))
	ginContext := &gin.Context{}
	summary := calculateTextQuotaSummary(ginContext, relayInfo, usage)
	var tieredResult *billingexpr.TieredResult
	if ok, quota, result := TryTieredSettle(relayInfo, BuildTieredTokenParams(usage, usage.UsageSemantic == "anthropic", tieredUsedVars)); ok {
		summary.Quota = composeTieredTextQuota(relayInfo, summary, quota, result)
		tieredResult = result
	}
	if summary.Quota < 0 {
		return &model.ImageSettlement{Quota: task.Quota}
	}
	plan.Quota, plan.Tiered = summary.Quota, tieredResult
	return plan
}

func normalizeImageTaskUsage(usage *dto.Usage, responseBody []byte) *dto.Usage {
	if usage == nil {
		return nil
	}
	normalized := *usage
	if normalized.PromptTokens == 0 {
		normalized.PromptTokens = normalized.InputTokens
	}
	if normalized.CompletionTokens == 0 {
		normalized.CompletionTokens = normalized.OutputTokens
	}
	if normalized.InputTokensDetails != nil {
		normalized.PromptTokensDetails = *normalized.InputTokensDetails
	}
	if normalized.OutputTokensDetails != nil {
		normalized.CompletionTokenDetails = *normalized.OutputTokensDetails
	}
	relaycommon.CompleteStoredImageUsage(&normalized, responseBody)
	return &normalized
}

func imageTaskUsageHasTokens(usage *dto.Usage) bool {
	return usage != nil && (usage.PromptTokens != 0 || usage.CompletionTokens != 0 ||
		usage.TotalTokens != 0 || usage.InputTokens != 0 || usage.OutputTokens != 0)
}

func imageTaskUsageOther(usage *dto.Usage) map[string]interface{} {
	promptTokens := usage.PromptTokens
	completionTokens := usage.CompletionTokens
	if promptTokens == 0 {
		promptTokens = usage.InputTokens
	}
	if completionTokens == 0 {
		completionTokens = usage.OutputTokens
	}
	totalTokens := usage.TotalTokens
	if totalTokens == 0 {
		totalTokens = promptTokens + completionTokens
	}
	return map[string]interface{}{
		"actual_prompt_tokens":     promptTokens,
		"actual_completion_tokens": completionTokens,
		"actual_total_tokens":      totalTokens,
	}
}

func imageTaskSettlementRelayInfo(task *model.Task, responseBody []byte) *relaycommon.RelayInfo {
	bc := task.PrivateData.BillingContext
	requestInput := &billingexpr.RequestInput{}
	if bc.BillingRequestInput != nil {
		*requestInput = *bc.BillingRequestInput
		requestInput.Headers = cloneTaskBillingHeaders(bc.BillingRequestInput.Headers)
		requestInput.Body = append([]byte(nil), bc.BillingRequestInput.Body...)
	}
	// Expression evaluation is synchronous and read-only. The durable plan
	// still owns the original result in task.Data until its CAS commits.
	requestInput.ResponseBody = responseBody[:len(responseBody):len(responseBody)]
	return &relaycommon.RelayInfo{
		UserId:                task.UserId,
		UserGroup:             bc.UserGroup,
		UsingGroup:            task.Group,
		OriginModelName:       taskModelName(task),
		StartTime:             time.Unix(task.SubmitTime, 0),
		BillingRequestInput:   requestInput,
		TieredBillingSnapshot: bc.TieredBillingSnapshot,
		PriceData: types.PriceData{
			ModelPrice: bc.ModelPrice, ModelRatio: bc.ModelRatio,
			CompletionRatio: bc.CompletionRatio, CacheRatio: bc.CacheRatio,
			CacheCreationRatio: bc.CacheCreationRatio, CacheCreation5mRatio: bc.CacheCreation5mRatio,
			CacheCreation1hRatio: bc.CacheCreation1hRatio, ImageRatio: bc.ImageRatio,
			AudioRatio: bc.AudioRatio, AudioCompletionRatio: bc.AudioCompletionRatio,
			OtherRatios: bc.OtherRatios, UsePrice: bc.PerCallBilling,
			GroupRatioInfo: types.GroupRatioInfo{GroupRatio: bc.GroupRatio, Source: bc.GroupRatioSource},
		},
	}
}

func cloneTaskBillingHeaders(source map[string]string) map[string]string {
	if len(source) == 0 {
		return nil
	}
	clone := make(map[string]string, len(source))
	for key, value := range source {
		clone[key] = value
	}
	return clone
}

func publishImageSettlement(ctx context.Context, task *model.Task, from model.TaskStatus, plan *model.ImageSettlement, previouslyPublished bool) (bool, error) {
	before := task.Quota
	won, err := commitTaskQuota(task, from, plan.Quota, previouslyPublished)
	if won && err == nil && plan.Usage != nil {
		recordImageSettlement(ctx, task, before, plan)
	}
	return won, err
}

// Commit the task revision, funding adjustment and token adjustment together.
func commitTaskQuota(task *model.Task, from model.TaskStatus, finalQuota int, previouslyPublished bool) (bool, error) {
	return commitTaskQuotaWithAccounting(task, from, finalQuota, previouslyPublished, nil)
}

func commitTaskQuotaWithAccounting(task *model.Task, from model.TaskStatus, finalQuota int, previouslyPublished bool, post func(*gorm.DB, model.TaskQuotaAdjustment) error) (bool, error) {
	before := task.Quota
	delta := finalQuota - before
	accounts := model.ImageTaskQuotaReservation{
		UserID: task.UserId, TokenID: task.PrivateData.TokenId, SkipToken: true, AfterSettlement: post,
	}
	if taskIsSubscription(task) {
		accounts.SubscriptionID = task.PrivateData.SubscriptionId
		accounts.SubscriptionHold = task.SubscriptionReservation()
	} else {
		accounts.WalletReserved = before > 0 && !previouslyPublished
	}
	// A missing subscription must not block publishing a failure and refunding its token.
	// Preserve pending refunds on already-published non-image tasks for reconciliation.
	accounts.RefundUndelivered = task.Status == model.TaskStatusFailure && finalQuota == 0 &&
		(task.PrivateData.AsyncImage || !previouslyPublished)
	if delta != 0 && accounts.TokenID > 0 {
		token, err := model.GetTokenById(accounts.TokenID)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return false, err
		}
		if err == nil {
			accounts.TokenKey, accounts.SkipToken = token.Key, false
		}
	}
	staged := *task
	lost := errors.New("image settlement already processed")
	err := model.SettleImageTaskQuota(accounts, delta, func(tx *gorm.DB) error {
		if previouslyPublished {
			// Preserve the current result and its retention metadata.
			var current model.Task
			if err := tx.First(&current, task.ID).Error; err != nil {
				return err
			}
			if current.Quota != before || current.Status != from || current.ImageQuotaSettled() {
				return lost
			}
			if src, dst := task.PrivateData.BillingContext, current.PrivateData.BillingContext; src != nil && dst != nil && src.PerCallBilling {
				dst.OtherRatios = src.OtherRatios
			}
			staged = current
		}
		if post != nil && taskCostDeferred(&staged) {
			bc := *staged.PrivateData.BillingContext
			bc.CostSettled = true
			staged.PrivateData.BillingContext = &bc
		}
		staged.Quota = finalQuota
		won, err := staged.UpdateWithStatusTx(tx, from)
		if !won && err == nil {
			return lost
		}
		return err
	})
	if errors.Is(err, lost) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	*task = staged
	return true, nil
}

func recordImageSettlement(ctx context.Context, task *model.Task, preConsumedQuota int, plan *model.ImageSettlement) {
	actualQuota, usage, tieredResult := plan.Quota, plan.Usage, plan.Tiered
	model.UpdateUserUsedQuotaAndRequestCount(task.UserId, actualQuota)
	model.UpdateChannelUsedQuota(task.ChannelId, actualQuota)
	other := taskBillingOther(task)
	for key, value := range imageTaskUsageOther(usage) {
		other[key] = value
	}
	appendImageUsageBreakdown(other, usage)
	if usage.UsageSource == "estimated" {
		other["usage_source"] = usage.UsageSource
		appendUsageBillingPathForLog(other, true, usage)
	}
	other["task_id"] = task.TaskID
	other["pre_consumed_quota"] = preConsumedQuota
	other["actual_quota"] = actualQuota
	var snapshot *types.AgentBillingSnapshot
	if bc := task.PrivateData.BillingContext; bc != nil {
		if tieredResult != nil && bc.TieredBillingSnapshot != nil {
			InjectTieredBillingSnapshotInfo(other, bc.TieredBillingSnapshot, tieredResult)
		}
		appendChannelCostInfo(other, imageTaskSettlementRelayInfo(task, nil), actualQuota)
		snapshot = bc.AgentBillingSnapshot
	} else {
		// The pending plan still carries the committed charge and usage.
		other["task_cost_state"] = model.TaskCostUnavailable
		logger.LogWarn(ctx, fmt.Sprintf("图片任务 %s 缺少计费上下文，无法还原成本和代理分账", task.TaskID))
	}
	logID := model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		Force:  snapshot != nil,
		UserId: task.UserId, LogType: model.LogTypeConsume, Content: "image usage",
		ChannelId: task.ChannelId, ModelName: taskModelName(task), Quota: actualQuota,
		PromptTokens:     intFromMap(other, "actual_prompt_tokens"),
		CompletionTokens: intFromMap(other, "actual_completion_tokens"),
		TokenId:          task.PrivateData.TokenId, Group: task.Group, Other: other,
	})
	if snapshot != nil {
		if err := agentservice.SettleConsume(snapshot, task.UserId, logID, actualQuota); err != nil {
			logger.LogError(ctx, fmt.Sprintf("图片任务代理计费结算失败 task %s: %s", task.TaskID, err.Error()))
		}
	}
}

func recalculateTaskQuota(ctx context.Context, task *model.Task, actualQuota int, reason string, extraOther map[string]interface{}) {
	if actualQuota < 0 {
		return
	}
	if taskCostDeferred(task) && task.PrivateData.BillingContext.CostSettled {
		return
	}
	preConsumedQuota := task.Quota
	quotaDelta := actualQuota - preConsumedQuota

	if quotaDelta == 0 {
		logger.LogInfo(ctx, fmt.Sprintf("任务 %s 预扣费准确（%s，%s）",
			task.TaskID, logger.LogQuota(actualQuota), reason))
		if !taskCostDeferred(task) {
			return
		}
	}

	logger.LogInfo(ctx, fmt.Sprintf("任务 %s 差额结算：delta=%s（实际：%s，预扣：%s，%s）",
		task.TaskID,
		logger.LogQuota(quotaDelta),
		logger.LogQuota(actualQuota),
		logger.LogQuota(preConsumedQuota),
		reason,
	))

	if task.ID > 0 {
		final := *task
		final.Quota = actualQuota
		params := videoAdjustmentLogParams(ctx, &final, preConsumedQuota, reason, extraOther)
		if _, err := commitTerminalTaskAccounting(ctx, task, task.Status, actualQuota, true, params); err != nil {
			logger.LogError(ctx, fmt.Sprintf("settle task %s: %v", task.TaskID, err))
		}
		return
	}
	// 调整资金来源
	if quotaDelta != 0 {
		if err := taskAdjustFunding(task, quotaDelta); err != nil {
			logger.LogError(ctx, fmt.Sprintf("差额结算资金调整失败 task %s: %s", task.TaskID, err.Error()))
			return
		}

		// 调整令牌额度
		taskAdjustTokenQuota(ctx, task, quotaDelta)

	}

	task.Quota = actualQuota

	recordVideoTaskAdjustment(ctx, task, preConsumedQuota, reason, extraOther)
}

func recordVideoTaskAdjustment(ctx context.Context, task *model.Task, preConsumedQuota int, reason string, extraOther map[string]interface{}) {
	actualQuota := task.Quota
	quotaDelta := actualQuota - preConsumedQuota
	if quotaDelta != 0 {
		model.UpdateUserUsedQuota(task.UserId, quotaDelta)
		model.UpdateChannelUsedQuota(task.ChannelId, quotaDelta)
	}
	params := videoAdjustmentLogParams(ctx, task, preConsumedQuota, reason, extraOther)
	logID := model.RecordTaskBillingLog(params)
	bc := task.PrivateData.BillingContext
	settlesAgentAdjustment := bc != nil && bc.AgentBillingSnapshot != nil
	markTaskCostSettled(ctx, task, logID)
	if settlesAgentAdjustment {
		if err := agentservice.SettleConsumeAdjustment(bc.AgentBillingSnapshot, task.UserId, logID, preConsumedQuota, actualQuota); err != nil {
			logger.LogError(ctx, fmt.Sprintf("任务差额代理收益结算失败 task %s: %s", task.TaskID, err.Error()))
		}
	}
}

func videoAdjustmentLogParams(ctx context.Context, task *model.Task, preConsumedQuota int, reason string, extraOther map[string]any) model.RecordTaskBillingLogParams {
	actualQuota := task.Quota
	quotaDelta := actualQuota - preConsumedQuota
	var logType int
	var logQuota int
	if quotaDelta >= 0 {
		logType = model.LogTypeConsume
		logQuota = quotaDelta
	} else {
		logType = model.LogTypeRefund
		logQuota = -quotaDelta
	}
	other := taskBillingOther(task)
	other["task_id"] = task.TaskID
	other["pre_consumed_quota"] = preConsumedQuota
	other["actual_quota"] = actualQuota
	for key, value := range extraOther {
		other[key] = value
	}
	appendTaskCostInfo(ctx, other, task, actualQuota)
	bc := task.PrivateData.BillingContext
	settlesAgentAdjustment := bc != nil && bc.AgentBillingSnapshot != nil
	return model.RecordTaskBillingLogParams{
		Force:            settlesAgentAdjustment,
		UserId:           task.UserId,
		LogType:          logType,
		Content:          reason,
		ChannelId:        task.ChannelId,
		ModelName:        taskModelName(task),
		Quota:            logQuota,
		PromptTokens:     intFromMap(other, "actual_prompt_tokens"),
		CompletionTokens: intFromMap(other, "actual_completion_tokens"),
		TokenId:          task.PrivateData.TokenId,
		Group:            task.Group,
		Other:            other,
	}
}

func intFromMap(values map[string]interface{}, key string) int {
	if values == nil {
		return 0
	}
	switch value := values[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	case float32:
		return int(value)
	default:
		return 0
	}
}

// RecalculateTaskQuotaByTokens 根据实际 token 消耗重新计费（异步差额结算）。
// 当任务成功且返回了 totalTokens 时，根据模型倍率和分组倍率重新计算实际扣费额度，
// 与预扣费的差额进行补扣或退还。支持钱包和订阅计费来源。
func RecalculateTaskQuotaByTokens(ctx context.Context, task *model.Task, totalTokens int) {
	if totalTokens <= 0 {
		return
	}
	if adjustment := tokenVideoTaskAdjustment(task, totalTokens); adjustment != nil {
		recalculateTaskQuota(ctx, task, adjustment.quota, adjustment.reason, adjustment.other)
	}
}

func tokenVideoTaskAdjustment(task *model.Task, totalTokens int) *videoTaskAdjustment {
	if totalTokens < 0 {
		return nil
	}

	modelName := taskModelName(task)

	// 获取模型价格和倍率
	modelRatio, hasRatioSetting := taskBillingModelRatio(task, modelName)
	// 只有配置了倍率(非固定价格)时才按 token 重新计费
	if !hasRatioSetting || modelRatio <= 0 {
		return &videoTaskAdjustment{quota: task.Quota, reason: "任务完成，按预扣额度结算"}
	}

	finalGroupRatio := taskBillingGroupRatio(task, modelName)
	if finalGroupRatio < 0 {
		return nil
	}

	// 计算 OtherRatios 乘积（视频折扣、时长等）
	otherMultiplier := 1.0
	if priceData := taskBillingContextPriceData(task.PrivateData.BillingContext); priceData != nil {
		otherMultiplier = priceData.OtherRatioMultiplier()
	}

	// 计算实际应扣费额度: totalTokens * modelRatio * groupRatio * otherMultiplier
	actualQuota, clamp := common.QuotaFromFloatChecked(float64(totalTokens) * modelRatio * finalGroupRatio * otherMultiplier)

	reason := fmt.Sprintf("token重算：tokens=%d, modelRatio=%.2f, groupRatio=%.2f, otherMultiplier=%.4f", totalTokens, modelRatio, finalGroupRatio, otherMultiplier)
	extraOther := map[string]interface{}{}
	if clamp != nil {
		attachQuotaSaturationToOther(extraOther, clamp)
	}
	return &videoTaskAdjustment{quota: actualQuota, reason: reason, other: extraOther}
}

func taskBillingGroupRatio(task *model.Task, modelName string) float64 {
	if task == nil {
		return -1
	}
	if bc := task.PrivateData.BillingContext; bc != nil && bc.GroupRatio >= 0 {
		return bc.GroupRatio
	}
	usingGroup := task.Group
	if usingGroup == "" {
		return -1
	}
	userGroup := ""
	user, err := model.GetUserById(task.UserId, false)
	if err == nil {
		userGroup = user.Group
	}
	return ratio_setting.ResolveEffectiveGroupRatio(userGroup, usingGroup, modelName).Ratio
}

func taskBillingModelRatio(task *model.Task, modelName string) (float64, bool) {
	if task != nil {
		if bc := task.PrivateData.BillingContext; bc != nil && bc.ModelRatio > 0 {
			return bc.ModelRatio, true
		}
	}
	modelRatio, ok, _ := ratio_setting.GetModelRatio(modelName)
	return modelRatio, ok
}
