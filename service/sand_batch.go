package service

import (
	"context"
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// The provider-facing controller installs the protocol parser used by the worker.
var PollSandBatch func(context.Context, *model.Task) error

func SettleSandBatch(ctx context.Context, task *model.Task, body []byte, charge, seconds int) error {
	if task.AwaitingBilling() || task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
		return nil
	}
	from := task.Status
	task.Data = body
	task.Status = model.TaskStatusSuccess
	if seconds == 0 {
		task.Status = model.TaskStatusFailure
		task.FailReason = "batch finished without billable rows"
	}
	task.Progress = "100%"
	task.FinishTime = common.GetTimestamp()
	won, err := commitVideoAdjustment(ctx, task, from, &videoTaskAdjustment{quota: charge, reason: "批量视频按成功行结算", other: map[string]any{"succeeded_seconds": seconds}})
	if err != nil || won {
		return err
	}
	// A concurrent route migration also advances the task revision. Only a
	// committed terminal task can authorize publishing its result.
	latest, ok, err := task.ReloadByID()
	if err != nil {
		return err
	}
	if !ok || (latest.Status != model.TaskStatusSuccess && latest.Status != model.TaskStatusFailure) {
		return errors.New("batch settlement pending; retry query")
	}
	*task = *latest
	return nil
}
