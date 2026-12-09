package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	"gorm.io/gorm"
)

// PrepareLegacyRollback runs with admission stopped. It resolves outstanding
// work that the v1.0.33 worker cannot read, using the original task and key.
func PrepareLegacyRollback(ctx context.Context) error {
	if err := RetryTaskSubmissionAccounting(ctx, 100); err != nil {
		return err
	}
	var page []model.Task
	pending := 0
	firstID := ""
	db := model.DB.WithContext(ctx)
	err := db.Where("status IS NULL OR status NOT IN ?", []string{model.TaskStatusSuccess, model.TaskStatusFailure}).
		Select("id", "task_id", "platform", "status", "private_data").FindInBatches(&page, 100, func(_ *gorm.DB, _ int) error {
		for _, row := range page {
			if !requiresLegacyHandoff(&row) {
				continue
			}
			var task model.Task
			if err := db.First(&task, row.ID).Error; err != nil {
				return err
			}
			switch {
			case task.PrivateData.SubmissionPending:
				// Its durable receipt may still be waiting for an upstream acknowledgement.
			case task.PrivateData.PendingVideoSettlement != nil:
				if _, err := RetryPendingVideoSettlement(ctx, &task); err != nil {
					return err
				}
			default:
				upstreamID := task.GetUpstreamTaskID()
				if err := updateVideoTasks(ctx, task.Platform, task.ChannelId, []string{upstreamID}, map[string]*model.Task{upstreamID: &task}); err != nil {
					return err
				}
			}
			var state model.Task
			if err := db.Select("status").First(&state, row.ID).Error; err != nil {
				return err
			}
			if state.Status != model.TaskStatusSuccess && state.Status != model.TaskStatusFailure {
				if pending == 0 {
					firstID = task.TaskID
				}
				pending++
			}
		}
		return nil
	}).Error
	if err != nil {
		return err
	}
	var receipts int64
	err = db.Model(&model.SystemTask{}).Where("type = ? AND (status IS NULL OR status NOT IN ?)", model.SystemTaskTypeSubmissionRecovery,
		[]string{model.TaskRefunded, model.TaskChargeSettled}).Count(&receipts).Error
	if err != nil {
		return err
	}
	if pending != 0 || receipts != 0 {
		return fmt.Errorf("legacy rollback pending: %d tasks (first %q), %d accounting receipts; retry with the current release", pending, firstID, receipts)
	}
	return nil
}

func requiresLegacyHandoff(task *model.Task) bool {
	if task.AwaitingBilling() || task.PrivateData.TokenStack != nil {
		return true
	}
	receipt := task.GetUpstreamTaskID()
	switch string(task.Platform) {
	case strconv.Itoa(constant.ChannelTypeKling):
		return strings.HasPrefix(receipt, "k4:")
	case strconv.Itoa(constant.ChannelTypeMiniMax):
		return strings.HasPrefix(receipt, "h3:")
	case strconv.Itoa(constant.ChannelTypeVertexAi):
		id, err := taskcommon.DecodeLocalTaskID(receipt)
		return err == nil && strings.HasPrefix(id, "interaction:")
	}
	return false
}
