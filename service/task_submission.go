package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	agentservice "github.com/QuantumNous/new-api/service/agent"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// SetTaskDispatch transfers a paid reservation across the network boundary.
func SetTaskDispatch(info *relaycommon.RelayInfo, dispatched bool) error {
	if !info.IsDurableTaskSubmission() {
		return nil
	}
	var snapshot *model.SandDispatch
	if info.SandQueryPath != "" && info.ChannelMeta != nil && info.ChannelSetting.Protocol != nil {
		snapshot = &model.SandDispatch{Profile: relaycommon.CanonicalTaskProfile(info.ChannelSetting.Protocol.ProfileID), Account: model.SandChannelAccount(info.ChannelSetting.Protocol, info.ApiKey), BaseURL: info.ChannelBaseUrl, QueryPath: info.SandQueryPath, Ark: info.SandArk}
	}
	if info.Billing == nil || info.Billing.GetPreConsumedQuota() == 0 {
		if snapshot != nil && dispatched {
			return (&model.TaskSubmissionIssue{RequestID: info.RequestId, UserID: info.UserId, TokenID: info.TokenId, ChannelID: info.ChannelId, ModelName: info.OriginModelName, PublicTaskID: info.PublicTaskID, FundingSource: info.BillingSource, Status: model.TaskSubmissionUnconfirmed, SandDispatch: snapshot}).Record()
		}
		if snapshot != nil {
			return model.DiscardFreeSandDispatch(info.RequestId)
		}

		return nil
	}
	return model.SetTaskDispatch(info.RequestId, info.ChannelId, info.OriginModelName, dispatched, snapshot)
}

// StageInlineVideoResult freezes a terminal response received during creation.
// The poller can finish the local accounting even if the gateway exits immediately after INSERT.
func StageInlineVideoResult(ctx context.Context, task *model.Task, result *relaycommon.TaskInfo) {
	plan := &model.VideoSettlement{Data: task.Data, ResultURL: result.Url}
	switch task.Status {
	case model.TaskStatusFailure:
		plan.Failed, plan.Reason, plan.Data, plan.ResultURL = true, result.Reason, nil, ""
	case model.TaskStatusSuccess:
		task.PrivateData.ResultURL = result.Url
		adjustment := videoTaskBillingAdjustment(ctx, nil, task, result)
		if adjustment == nil {
			return
		}
		plan.Quota, plan.Reason, plan.Other = adjustment.quota, adjustment.reason, adjustment.other
	default:
		return
	}
	task.PrivateData.PendingVideoSettlement, task.PrivateData.ResultURL = plan, ""
	task.Status, task.Progress, task.Data, task.FailReason = model.TaskStatusInProgress, "90%", nil, ""
}

// PersistTaskSubmission transfers the request's reservation to a persisted task.
// The accepted receipt and its accounting work commit before logging or updating usage.
func PersistTaskSubmission(c *gin.Context, info *relaycommon.RelayInfo, task *model.Task) (*model.Task, error) {
	log := model.PrepareConsumeLog(c, info.UserId, taskConsumptionParams(c, info, task.TaskID))
	charge := &model.TaskSubmissionCharge{Status: task.Status, Quota: task.Quota, Log: log, Agent: info.AgentBillingSnapshot, SkipToken: info.IsPlayground || info.TokenId <= 0}
	reserved := info.FinalPreConsumedQuota
	if info.Billing != nil {
		reserved = info.Billing.GetPreConsumedQuota()
	}
	issue := taskSubmissionIssue(c, info, model.TaskChargePending, task.GetUpstreamTaskID(), reserved)
	issue.PublicTaskID = task.TaskID
	task.PrivateData.SubmissionPending = true
	task.Status = model.TaskStatusInProgress
	existing, err := model.InsertSubmittedTask(task, func(tx *gorm.DB) error {
		charge.TaskRowID = task.ID
		return issue.RecordChargeTx(tx, charge)
	})
	if err != nil || existing != nil {
		return existing, err
	}
	if session, ok := info.Billing.(*BillingSession); ok {
		session.mu.Lock()
		session.settled = true
		session.mu.Unlock()
	}
	charged, err := completeTaskSubmission(c, issue.RequestID, c)
	if err != nil {
		logger.LogError(c, fmt.Sprintf("task %s charge pending request=%s: %v", task.TaskID, issue.RequestID, err))
		return nil, nil
	}
	if charged == nil {
		// A worker may already have completed the charge or refunded an
		// unavailable account. Only publish the state actually committed.
		var current model.Task
		if err := model.DB.First(&current, task.ID).Error; err == nil {
			*task = current
		}
		return nil, nil
	}
	task.Status = charge.Status
	task.PrivateData.SubmissionPending = false
	task.ImageBase64Version++ // The initial charge advanced the stored task revision.
	task.PrivateData.SubscriptionHold = charged.SubscriptionHold
	if info.BillingSource == BillingSourceSubscription {
		info.SubscriptionPostDelta += int64(task.Quota - reserved)
	}
	notifyBillingSettlement(info, task.Quota, reserved)
	if task.PrivateData.PendingVideoSettlement != nil {
		if _, err := finishPendingVideoSettlement(c, task); err != nil {
			logger.LogError(c, fmt.Sprintf("task %s terminal charge pending: %v", task.TaskID, err))
		}
	}
	return nil, nil
}

// SettleResourceConsumption transfers the exact per-call reservation to durable
// accounting before publishing a successful synchronous resource response.
func SettleResourceConsumption(c *gin.Context, info *relaycommon.RelayInfo, taskID string) error {
	quota := info.PriceData.Quota
	if quota == 0 || info.BillingSource == BillingSourceUserOwnedProvider {
		return SettleBilling(c, info, quota)
	}
	if info.Billing == nil || info.Billing.GetPreConsumedQuota() != quota {
		return fmt.Errorf("resource price does not match its reservation")
	}
	params := taskConsumptionParams(c, info, taskID)
	if taskID == "" {
		delete(params.Other, "task_id")
	}
	if DeferTaskCost(info) {
		delete(params.Other, "task_cost_state")
		appendChannelCostInfo(params.Other, info, quota)
	}
	log := model.PrepareConsumeLog(c, info.UserId, params)
	charge := model.TaskSubmissionCharge{Quota: quota, Log: log, Agent: info.AgentBillingSnapshot}
	payload, err := common.Marshal(charge)
	if err != nil {
		return err
	}
	issue := taskSubmissionIssue(c, info, model.ResourceChargePending, "", quota)
	issue.PublicTaskID, issue.ChargeData = taskID, string(payload)
	if err := issue.Record(); err != nil {
		return err
	}
	if err := SettleBilling(c, info, quota); err != nil {
		return err
	}
	if _, err := completeTaskSubmission(c, issue.RequestID, c); err != nil {
		logger.LogError(c, fmt.Sprintf("resource %s accounting pending request=%s: %v", info.Action, issue.RequestID, err))
	}
	return nil
}

func postTaskCharge(tx *gorm.DB, issue *model.TaskSubmissionIssue, charge *model.TaskSubmissionCharge) error {
	if task := charge.Midjourney; task != nil {
		if task.Quota != charge.Quota {
			return fmt.Errorf("Midjourney quote mismatch")
		}
		if err := issue.PublishMidjourney(tx, task); err != nil {
			return err
		}
	}
	if log := charge.Log; log != nil {
		if charge.ViolationFee {
			// Keep the original request ID visible while the fee uses its own
			// idempotency key, including on a separate log database.
			if issue.Status != model.WalletUsagePending || log.UserId != issue.UserID || log.TokenId != issue.TokenID ||
				log.Quota != charge.Quota || log.RequestId == "" || issue.RequestID != violationFeeReceipt(log.RequestId) {
				return fmt.Errorf("violation fee log does not match receipt")
			}
			if err := model.WriteFundingLogTx(tx, issue.RequestID, log); err != nil {
				return err
			}
		} else if err := issue.WriteChargeLog(tx, log); err != nil {
			return err
		}
		if err := agentservice.SettleConsumeAdjustmentTx(tx, charge.Agent, issue.UserID, log.Id, 0, charge.Quota); err != nil {
			return err
		}
	}
	if issue.Status == model.WalletUsagePending && !charge.TrackUsage {
		return nil
	}
	return model.RecordUsageStatsTx(tx, issue.UserID, issue.ChannelID, charge.Quota)
}

func completeTaskSubmission(ctx context.Context, requestID string, c *gin.Context) (*model.TaskSubmissionCharge, error) {
	var charged *model.TaskSubmissionCharge
	err := model.ApplyTaskSubmission(ctx, requestID, func(tx *gorm.DB, issue *model.TaskSubmissionIssue, charge *model.TaskSubmissionCharge) error {
		if issue.Status == model.TaskTerminalPending {
			return postTerminalTaskAccounting(tx, issue, charge)
		}
		if issue.Status == model.SubscriptionUsagePending {
			log, err := model.PostSubscriptionUsageTx(tx, issue, charge, func(tx *gorm.DB, log *model.Log) error {
				if !charge.TrackUsage {
					return nil
				}
				quota, channelID := charge.Quota, issue.ChannelID
				if log != nil {
					quota, channelID = log.Quota, log.ChannelId
					if err := agentservice.SettleConsumeAdjustmentTx(tx, charge.Agent, issue.UserID, log.Id, 0, quota); err != nil {
						return err
					}
				}
				return model.RecordUsageStatsTx(tx, issue.UserID, channelID, quota)
			})
			charge.Log = log
			charged = charge
			return err
		}
		charged = charge
		return postTaskCharge(tx, issue, charge)
	})
	if err != nil {
		return nil, err
	}
	if charged != nil {
		model.ConsumeLogCommitted(c, charged.Log)
	}
	return charged, nil
}

func RetryTaskSubmissionAccounting(ctx context.Context, limit int) error {
	restoreErr := model.RestoreWalletOutcomes(ctx, limit)
	reviewErr := model.ReviewUnconfirmedUsage(ctx, limit)
	realtimeErr := model.RetryDueSubmissionIssues(ctx, limit, []string{model.RealtimeActive}, func(ctx context.Context, id string) error {
		return model.RecoverRealtimeUsage(ctx, id, finalizeRecoveredRealtimeSubscription)
	})
	postErr := model.RetryDueSubmissionIssues(ctx, limit, model.RecoverableTaskIssueStatuses(), func(ctx context.Context, id string) error {
		_, err := completeTaskSubmission(ctx, id, nil)
		return err
	})
	return errors.Join(restoreErr, reviewErr, realtimeErr, postErr, model.RetryBalanceInvalidations(ctx, limit))
}

// The balance change and its frozen accounting work share the task CAS. A
// temporary log database outage therefore cannot lose a refund or agent reversal.
func commitTerminalTaskAccounting(ctx context.Context, task *model.Task, from model.TaskStatus, final int, published bool, params model.RecordTaskBillingLogParams) (bool, error) {
	return commitTaskAccounting(ctx, task, from, final, published, params, false)
}

func commitTaskAccounting(ctx context.Context, task *model.Task, from model.TaskStatus, final int, published bool, params model.RecordTaskBillingLogParams, imageConsumption bool) (bool, error) {
	work := &model.TaskSubmissionCharge{TaskRowID: task.ID, PreviousQuota: task.Quota, Quota: final,
		Log: model.PrepareTaskBillingLog(params), TrackUsage: !task.PrivateData.AsyncImage}
	if imageConsumption {
		// The precharge has never been reported as usage. Only the balance
		// adjustment uses a delta. Logs, counters and commission use the full price.
		work.ImageConsumption, work.TrackUsage, work.PreviousQuota = true, true, 0
	}
	if bc := task.PrivateData.BillingContext; bc != nil && work.TrackUsage {
		work.Agent = bc.AgentBillingSnapshot
	}
	issue := &model.TaskSubmissionIssue{RequestID: "terminal-" + common.GetUUID(), Status: model.TaskTerminalPending, PublicTaskID: task.TaskID,
		UserID: task.UserId, ChannelID: task.ChannelId}
	won, err := commitTaskQuotaWithAccounting(task, from, final, published, func(tx *gorm.DB, adjustment model.TaskQuotaAdjustment) error {
		if work.Log != nil && params.LogType == model.LogTypeRefund && taskIsSubscription(task) {
			// Log.Quota offsets the original charge, even when that cycle has
			// expired. Store each balance's actual credit with that same receipt.
			params.Other["refund_quota"] = -adjustment.FundingDelta
			params.Other["subscription_refunded"] = -adjustment.FundingDelta
			params.Other["token_refunded"] = -adjustment.TokenDelta
			params.Other["subscription_period"] = adjustment.SubscriptionPeriod
			params.Other["reservation_period"] = task.SubscriptionReservation().Period
			work.Log.Other = common.MapToJsonStr(params.Other)
		}
		payload, err := common.Marshal(work)
		if err != nil {
			return err
		}
		issue.ChargeData = string(payload)
		return model.CreateTaskSubmissionTx(tx, issue)
	})
	if err != nil || !won {
		return won, err
	}
	if _, err := completeTaskSubmission(ctx, issue.RequestID, nil); err != nil {
		logger.LogError(ctx, fmt.Sprintf("task %s terminal accounting pending: %v", task.TaskID, err))
	}
	return true, nil
}

func postTerminalTaskAccounting(tx *gorm.DB, issue *model.TaskSubmissionIssue, work *model.TaskSubmissionCharge) error {
	if work.ReverseLogRequestID != "" {
		submission, err := model.GetTaskSubmission(tx, work.ReverseLogRequestID)
		if err != nil {
			return err
		}
		if submission.UserID != issue.UserID {
			return fmt.Errorf("terminal reversal funding owner mismatch")
		}
		return submission.ReverseUnsettledLog(issue.RequestID, issue.PublicTaskID, work.Log)
	}
	if work.Log != nil {
		err := model.WriteFundingLogTx(tx, issue.RequestID, work.Log)
		if err != nil {
			return err
		}
		if err := agentservice.SettleConsumeAdjustmentTx(tx, work.Agent, issue.UserID, work.Log.Id, work.PreviousQuota, work.Quota); err != nil {
			return err
		}
	}
	if work.ImageConsumption {
		return model.RecordUsageStatsTx(tx, issue.UserID, issue.ChannelID, work.Quota)
	}
	delta := work.Quota - work.PreviousQuota
	if !work.TrackUsage || delta == 0 {
		return nil
	}
	if err := tx.Model(&model.User{}).Where("id = ?", issue.UserID).UpdateColumn("used_quota", gorm.Expr("used_quota + ?", delta)).Error; err != nil {
		return err
	}
	return tx.Model(&model.Channel{}).Where("id = ?", issue.ChannelID).UpdateColumn("used_quota", gorm.Expr("used_quota + ?", delta)).Error
}
