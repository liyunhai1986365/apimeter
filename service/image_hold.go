package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/tidwall/gjson"
)

func imageHoldTerminalState(state string) model.TaskStatus {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "succeeded", "success", "done", "completed":
		return model.TaskStatusSuccess
	case "failed", "failure", "error", "cancelled", "canceled":
		return model.TaskStatusFailure
	}
	return ""
}

// One parser for automatic, customer and administrator GETs. A provider ID
// must come from the response, not from the route used to request the job.
func inspectImageHold(ctx context.Context, t *model.Task, at int64, body []byte, code int, fetchErr error) (dto.ImageTaskResponse, []byte, string) {
	if fetchErr != nil || code < http.StatusOK || code >= http.StatusMultipleChoices {
		reason := "上游查询失败"
		if fetchErr == nil {
			reason = fmt.Sprintf("上游查询异常 HTTP %d", code)
		}
		return dto.ImageTaskResponse{}, nil, reason
	}
	result, data, err := normalizeImageTaskResponseBody(ctx, t, body)
	if err != nil {
		return result, nil, "上游结果或用量无法解析"
	}
	// The normalizer can turn invalid images into a synthetic delivery
	// failure. That is not evidence of a provider-declared failure.
	seen := make(map[string]bool, 5)
	ambiguous := false
	// Some native endpoints return a task-specific ID instead of id. Read
	// each occurrence so a matching alias cannot hide another task's ID.
	terminal := imageHoldTerminalState(result.State)
	var alias, status string
	checkAlias := func(prefix string, k, v gjson.Result) {
		name := k.String()
		switch strings.ToLower(name) {
		case "task_id", "taskid":
			if (name != "task_id" && name != "taskId") || seen[prefix+name] ||
				v.Type != gjson.String || v.Str == "" || v.Str != t.PrivateData.UpstreamTaskID {
				ambiguous = true
				return
			}
			seen[prefix+name], alias = true, v.Str
		}
	}
	gjson.ParseBytes(body).ForEach(func(k, v gjson.Result) bool {
		key := strings.ToLower(k.String())
		switch key {
		case "id", "state", "error", "data", "usage", "status":
			if key == "status" && terminal == "" {
				return true
			}
			if seen[key] || key != k.String() || (key == "state" && v.String() != result.State) {
				ambiguous = true
				return false
			}
			seen[key] = true
			if terminal != "" && key == "data" && v.IsObject() {
				v.ForEach(func(n, value gjson.Result) bool {
					checkAlias("data.", n, value)
					return !ambiguous
				})
			}
			if key == "status" && v.Type == gjson.String {
				status = v.Str
			}
		default:
			if terminal != "" {
				checkAlias("", k, v)
			}
		}
		return !ambiguous
	})
	if ambiguous || !seen["state"] {
		return result, nil, "上游结果冲突或图片无效"
	}
	if result.ID != "" && result.ID != t.PrivateData.UpstreamTaskID {
		return result, nil, "上游任务 ID 不匹配"
	}
	switch strings.ToLower(strings.TrimSpace(result.State)) {
	case "in_progress":
		// Configurable image profiles normalize processing to in_progress.
		// Never promote a preview via the legacy "unknown with images" fallback,
		// or rewrite this as running (that would authorize a timeout refund).
		if result.ID == "" || len(result.Error) > 0 || len(result.Data.Images) > 0 {
			return result, nil, "上游进度缺少任务 ID 或结果冲突"
		}
		if limit := constant.TaskTimeoutMinutes; limit > 0 && at-t.SubmitTime > int64(limit)*60 &&
			t.Status == model.TaskStatusInProgress && t.Progress == imageProgress(result.Progress, "0%") {
			return result, nil, "超过任务时限，上游进度未变化"
		}
		return result, data, ""
	case "running", "processing", "queued", "submitted", "pending":
		if len(result.Error) > 0 {
			return result, nil, "上游进度与错误信息冲突"
		}
		return result, data, ""
	}
	switch terminal {
	case model.TaskStatusSuccess:
		if len(result.Error) > 0 || len(result.Data.Images) == 0 {
			return result, nil, "上游成功结果不完整"
		}
	case model.TaskStatusFailure:
		if len(result.Data.Images) > 0 {
			return result, nil, "上游失败状态与图片结果冲突"
		}
	default:
		return result, nil, "上游尚未提供可识别的任务状态"
	}
	if status != "" && imageHoldTerminalState(status) != terminal {
		return result, nil, "上游任务状态冲突"
	}
	if !seen["id"] {
		result.ID = alias
	}
	if result.ID == "" {
		return result, nil, "上游未返回任务 ID"
	}
	return result, data, ""
}

func applyOverdueImagePoll(ctx context.Context, t *model.Task, at int64, body []byte, code int, fetchErr error) error {
	result, data, reason := inspectImageHold(ctx, t, at, body, code, fetchErr)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if reason != "" {
		_ = recordImagePollCheck(ctx, t, at, reason)
		return errors.New(reason)
	}
	return applyCheckedImage(ctx, t, at, result, data)
}

func applyCheckedImage(ctx context.Context, t *model.Task, at int64, result dto.ImageTaskResponse, data []byte) error {
	before := *t
	if err := applyNormalizedImageTask(ctx, t, result, data); err != nil {
		return err
	}
	// Funds and the task CAS have already committed independently of this
	// housekeeping. A stale marker is also excluded by the versioned join.
	if held, err := model.HasImageHoldCheck(ctx, t.ID); err == nil && held {
		_ = recordImagePollCheck(ctx, &before, at, "")
	}
	return nil
}
