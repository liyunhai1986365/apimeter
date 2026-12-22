package service

import (
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/shopspring/decimal"
	"github.com/tidwall/gjson"

	"github.com/gin-gonic/gin"
)

const (
	ViolationFeeCodePrefix     = "violation_fee."
	CSAMViolationMarker        = "Failed check: SAFETY_CHECK_TYPE"
	ContentViolatesUsageMarker = "Content violates usage guidelines"
)

func IsViolationFeeCode(code types.ErrorCode) bool {
	return strings.HasPrefix(string(code), ViolationFeeCodePrefix)
}

func HasCSAMViolationMarker(err *types.NewAPIError) bool {
	if err == nil {
		return false
	}
	return hasViolationMarker(err.Error()) || hasViolationMarker(err.ToOpenAIError().Message)
}

func hasViolationMarker(message string) bool {
	return strings.Contains(message, CSAMViolationMarker) || strings.Contains(message, ContentViolatesUsageMarker)
}

func WrapAsViolationFeeGrokCSAM(err *types.NewAPIError) *types.NewAPIError {
	if err == nil {
		return nil
	}
	oai := err.ToOpenAIError()
	oai.Type = string(types.ErrorCodeViolationFeeGrokCSAM)
	oai.Code = string(types.ErrorCodeViolationFeeGrokCSAM)
	return types.WithOpenAIError(oai, err.StatusCode, types.ErrOptionWithSkipRetry())
}

// NormalizeViolationFeeError ensures:
// - if the CSAM marker is present, error.code is set to a stable violation-fee code and skip-retry is enabled.
// - if error.code already has the violation-fee prefix, skip-retry is enabled.
//
// It must be called before retry decision logic.
func NormalizeViolationFeeError(err *types.NewAPIError) *types.NewAPIError {
	if err == nil {
		return nil
	}

	if HasCSAMViolationMarker(err) {
		return WrapAsViolationFeeGrokCSAM(err)
	}

	if IsViolationFeeCode(err.GetErrorCode()) {
		oai := err.ToOpenAIError()
		return types.WithOpenAIError(oai, err.StatusCode, types.ErrOptionWithSkipRetry())
	}

	return err
}

func shouldChargeViolationFee(err *types.NewAPIError) bool {
	if err == nil {
		return false
	}
	if err.GetErrorCode() == types.ErrorCodeViolationFeeGrokCSAM {
		return true
	}
	// In case some callers didn't normalize, keep a safety net.
	return HasCSAMViolationMarker(err)
}

func calcViolationFeeQuota(amount, groupRatio float64) int {
	if amount <= 0 {
		return 0
	}
	if groupRatio <= 0 {
		return 0
	}
	quota := decimal.NewFromFloat(amount).
		Mul(decimal.NewFromFloat(common.QuotaPerUnit)).
		Mul(decimal.NewFromFloat(groupRatio)).
		Round(0)
	if quota.LessThanOrEqual(decimal.Zero) {
		return 0
	}
	return common.QuotaFromDecimal(quota)
}

func grokViolationFee(groupRatio float64) (int, float64) {
	settings := model_setting.GetGrokSettings()
	if !settings.ViolationDeductionEnabled {
		return 0, 0
	}
	return calcViolationFeeQuota(settings.ViolationDeductionAmount, groupRatio), settings.ViolationDeductionAmount
}

func xaiVideoFailureFee(task *model.Task) *videoTaskAdjustment {
	bc := task.PrivateData.BillingContext
	if task.Status != model.TaskStatusFailure || !task.IsNativeXAIVideo() || bc == nil ||
		task.PrivateData.BillingSource == BillingSourceUserOwnedProvider || !hasViolationMarker(task.FailReason) {
		return nil
	}
	ticks := gjson.GetBytes(task.Data, "usage.cost_in_usd_ticks")
	if gjson.GetBytes(task.Data, "status").Str != "failed" || !(ticks.Float() > 0) {
		return nil
	}
	quota, amount := grokViolationFee(bc.GroupRatio)
	if quota == 0 {
		return nil
	}
	return &videoTaskAdjustment{
		quota: quota, reason: task.FailReason,
		other: map[string]any{"violation_fee": true, "violation_fee_code": string(types.ErrorCodeViolationFeeGrokCSAM), "fee_quota": quota, "base_amount": amount},
	}
}

// ChargeViolationFeeIfNeeded charges an additional fee after the normal flow finishes (including refund).
// It uses Grok fee settings as the fee policy.
func ChargeViolationFeeIfNeeded(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, apiErr *types.NewAPIError) bool {
	if ctx == nil || relayInfo == nil || apiErr == nil {
		return false
	}
	if relayInfo.BillingSource == BillingSourceUserOwnedProvider || !shouldChargeViolationFee(apiErr) {
		return false
	}

	groupRatio := relayInfo.PriceData.GroupRatioInfo.GroupRatio
	feeQuota, amount := grokViolationFee(groupRatio)
	if feeQuota <= 0 {
		return false
	}

	useTimeSeconds := time.Now().Unix() - relayInfo.StartTime.Unix()
	tokenName := ctx.GetString("token_name")
	oai := apiErr.ToOpenAIError()

	other := map[string]any{
		"violation_fee":        true,
		"violation_fee_code":   string(types.ErrorCodeViolationFeeGrokCSAM),
		"fee_quota":            feeQuota,
		"base_amount":          amount,
		"group_ratio":          groupRatio,
		"status_code":          apiErr.StatusCode,
		"upstream_error_type":  oai.Type,
		"upstream_error_code":  fmt.Sprintf("%v", oai.Code),
		"violation_fee_marker": CSAMViolationMarker,
	}

	params := model.RecordConsumeLogParams{
		ChannelId:      relayInfo.ChannelId,
		ModelName:      relayInfo.OriginModelName,
		TokenName:      tokenName,
		Quota:          feeQuota,
		Content:        "Violation fee charged",
		TokenId:        relayInfo.TokenId,
		UseTimeSeconds: int(useTimeSeconds),
		IsStream:       relayInfo.IsStream,
		Group:          relayInfo.UsingGroup,
		Other:          other,
	}

	// In batch mode the balance writes now run synchronously. A fee is a
	// separate charge from the original request's reservation/refund.
	if common.BatchUpdateEnabled && relayInfo.BillingSource != BillingSourceSubscription && !relayInfo.IsPlayground && relayInfo.TokenId > 0 {
		return chargeBatchWalletFee(ctx, relayInfo, params)
	}
	if err := PostConsumeQuota(relayInfo, feeQuota, 0, true); err != nil {
		logger.LogError(ctx, fmt.Sprintf("failed to charge violation fee: %s", err.Error()))
		return false
	}

	model.UpdateUserUsedQuotaAndRequestCount(relayInfo.UserId, feeQuota)
	model.UpdateChannelUsedQuota(relayInfo.ChannelId, feeQuota)

	model.RecordConsumeLog(ctx, relayInfo.UserId, params)
	return true
}

func violationFeeReceipt(requestID string) string {
	return fmt.Sprintf("fee-%x", common.Sha256Raw([]byte(requestID)))
}

func chargeBatchWalletFee(ctx *gin.Context, info *relaycommon.RelayInfo, params model.RecordConsumeLogParams) bool {
	requestID := ctx.GetString(common.RequestIdKey)
	if requestID == "" {
		requestID = info.RequestId
	}
	if requestID == "" {
		logger.LogError(ctx, "cannot charge violation fee without request ID")
		return false
	}
	log := model.PrepareConsumeLog(ctx, info.UserId, params)
	if log != nil {
		log.RequestId = requestID
	}
	issue := model.TaskSubmissionIssue{
		RequestID: violationFeeReceipt(requestID), UserID: info.UserId, TokenID: info.TokenId,
		ChannelID: params.ChannelId, ModelName: params.ModelName, FundingSource: BillingSourceWallet,
		Status: model.WalletUsagePending,
	}
	work, err := common.Marshal(model.TaskSubmissionCharge{Quota: params.Quota, Log: log, TrackUsage: true, ViolationFee: true})
	if err == nil {
		issue.ChargeData = string(work)
		err = issue.Record()
	}
	if err != nil {
		logger.LogError(ctx, "stage violation fee: "+err.Error())
		return false
	}
	posted, err := completeTaskSubmission(ctx, issue.RequestID, ctx)
	if err != nil {
		logger.LogError(ctx, "violation fee pending "+requestID+": "+err.Error())
		return false
	}
	if posted != nil {
		checkAndSendQuotaNotify(info, posted.Quota, 0)
	}
	return true
}
