package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/tidwall/gjson"
)

func UpdateVideoTaskAll(ctx context.Context, platform constant.TaskPlatform, taskChannelM map[int][]string, taskM map[string]*model.Task) error {
	for channelId, taskIds := range taskChannelM {
		if err := updateVideoTaskAll(ctx, platform, channelId, taskIds, taskM); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Channel #%d failed to update video async tasks: %s", channelId, err.Error()))
		}
	}
	return nil
}

func updateVideoTaskAll(ctx context.Context, platform constant.TaskPlatform, channelId int, taskIds []string, taskM map[string]*model.Task) error {
	logger.LogInfo(ctx, fmt.Sprintf("Channel #%d pending video tasks: %d", channelId, len(taskIds)))
	if len(taskIds) == 0 {
		return nil
	}
	cacheGetChannel, err := model.RequirePlatformChannel(model.CacheGetChannel(channelId))
	if errors.Is(err, model.ErrPlatformChannelRequired) {
		return err
	}
	if err != nil {
		errUpdate := model.TaskBulkUpdate(taskIds, map[string]any{
			"fail_reason": fmt.Sprintf("Failed to get channel info, channel ID: %d", channelId),
			"status":      "FAILURE",
			"progress":    "100%",
		})
		if errUpdate != nil {
			common.SysLog(fmt.Sprintf("UpdateVideoTask error: %v", errUpdate))
		}
		return fmt.Errorf("CacheGetChannel failed: %w", err)
	}
	adaptor := relay.GetTaskAdaptor(platform)
	if adaptor == nil {
		return fmt.Errorf("video adaptor not found")
	}
	info := &relaycommon.RelayInfo{}
	info.ChannelMeta = &relaycommon.ChannelMeta{
		ChannelBaseUrl: cacheGetChannel.GetBaseURL(),
		ChannelType:    cacheGetChannel.Type,
		ChannelSetting: cacheGetChannel.GetSetting(),
	}
	info.ApiKey = cacheGetChannel.Key
	adaptor.Init(info)
	for _, taskId := range taskIds {
		if err := updateVideoSingleTask(ctx, adaptor, cacheGetChannel, taskId, taskM); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Failed to update video task %s: %s", taskId, err.Error()))
		}
	}
	return nil
}

func updateVideoSingleTask(ctx context.Context, adaptor channel.TaskAdaptor, channel *model.Channel, taskId string, taskM map[string]*model.Task) error {
	baseURL := constant.GetChannelBaseURL(channel.Type)
	if channel.GetBaseURL() != "" {
		baseURL = channel.GetBaseURL()
	}
	proxy := channel.GetSetting().Proxy

	task := taskM[taskId]
	if task == nil {
		logger.LogError(ctx, fmt.Sprintf("Task %s not found in taskM", taskId))
		return fmt.Errorf("task %s not found", taskId)
	}
	if task.ChannelId != channel.Id || !task.MatchesTokenStackChannel(channel) {
		return fmt.Errorf("original video channel unavailable")
	}
	if task.AwaitingBilling() || task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
		return nil
	}
	baseURL = task.VideoBaseURL(baseURL)
	key, err := task.SubmissionKey(channel)
	if err != nil {
		return err
	}
	resp, err := adaptor.FetchTask(baseURL, key, map[string]any{
		"task_id": task.GetUpstreamTaskID(),
		"action":  task.Action,
	}, proxy)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return fmt.Errorf("fetchTask failed for task %s: %w", taskId, err)
	}
	if resp == nil || resp.Body == nil {
		return fmt.Errorf("empty upstream video response")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("upstream video query unavailable (HTTP %d)", resp.StatusCode)
	}
	responseBody, err := service.ReadVideoTaskResponse(resp.Body, channel.Type, task.GetUpstreamTaskID())
	if err != nil {
		return fmt.Errorf("read video task response for %s: %w", taskId, err)
	}

	if isSeedanceTaskChannel(channel) {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 || !gjson.ValidBytes(responseBody) {
			return fmt.Errorf("Seedance upstream query unavailable (HTTP %d)", resp.StatusCode)
		}
		if statusErr := relaycommon.ValidateSeedanceTaskStatusForAdaptor(adaptor, responseBody); statusErr != nil {
			return statusErr
		}
		result, parseErr := adaptor.ParseTaskResult(responseBody)
		if parseErr != nil || result == nil {
			return fmt.Errorf("invalid Seedance task response")
		}
		if identityErr := task.ValidateVideoIdentity(adaptor, responseBody, result); identityErr != nil {
			return identityErr
		}
		task.Data = task.ApplyVideoIdentity(result, responseBody)
		return updateSeedanceVideoTask(ctx, adaptor, task, result)
	}

	logger.LogDebug(ctx, "UpdateVideoSingleTask response: %s", responseBody)

	taskResult := &relaycommon.TaskInfo{}
	// try parse as New API response format
	var responseItems dto.TaskResponse[model.Task]
	if service.IsKlingVideoPollingChannel(channel) {
		if err := service.ValidateKlingVideoPoll(channel, task, responseBody); err != nil {
			return err
		}
		if taskResult, err = adaptor.ParseTaskResult(responseBody); err != nil {
			return err
		}
		task.Data = redactVideoResponseBody(responseBody)
	} else if !service.UsesNativeVideoReceipt(channel.Type, task.GetUpstreamTaskID()) && common.Unmarshal(responseBody, &responseItems) == nil && responseItems.IsSuccess() {
		logger.LogDebug(ctx, "UpdateVideoSingleTask parsed as new api response format: %+v", responseItems)
		t := responseItems.Data
		taskResult.TaskID = t.TaskID
		taskResult.Status = string(t.Status)
		taskResult.Url = t.FailReason
		taskResult.Progress = t.Progress
		taskResult.Reason = t.FailReason
		task.Data = t.Data
	} else if taskResult, err = adaptor.ParseTaskResult(responseBody); err != nil {
		return fmt.Errorf("parseTaskResult failed for task %s: %w", taskId, err)
	} else {
		task.Data = redactVideoResponseBody(responseBody)
	}

	logger.LogDebug(ctx, "UpdateVideoSingleTask taskResult: %+v", taskResult)

	now := time.Now().Unix()
	if taskResult.Status == "" {
		//return fmt.Errorf("task %s status is empty", taskId)
		taskResult = relaycommon.FailTaskInfo("upstream returned empty status")
	}

	// 记录原本的状态，防止重复退款
	preStatus := task.Status

	task.Status = model.TaskStatus(taskResult.Status)
	switch taskResult.Status {
	case model.TaskStatusSubmitted:
		task.Progress = "10%"
	case model.TaskStatusQueued:
		task.Progress = "20%"
	case model.TaskStatusInProgress:
		task.Progress = "30%"
		if task.StartTime == 0 {
			task.StartTime = now
		}
	case model.TaskStatusSuccess:
		task.Progress = "100%"
		if task.FinishTime == 0 {
			task.FinishTime = now
		}
		if !(len(taskResult.Url) > 5 && taskResult.Url[:5] == "data:") {
			task.PrivateData.ResultURL = taskResult.Url
		}

	case model.TaskStatusFailure:
		logger.LogJson(ctx, fmt.Sprintf("Task %s failed", taskId), task)
		task.Status = model.TaskStatusFailure
		task.Progress = "100%"
		if task.FinishTime == 0 {
			task.FinishTime = now
		}
		task.FailReason = taskResult.Reason
		logger.LogInfo(ctx, fmt.Sprintf("Task %s failed: %s", task.TaskID, task.FailReason))
		taskResult.Progress = "100%"
	default:
		return fmt.Errorf("unknown task status %s for task %s", taskResult.Status, taskId)
	}
	if taskResult.Progress != "" {
		task.Progress = taskResult.Progress
	}
	_, err = service.PersistVideoTaskResult(ctx, adaptor, task, preStatus, taskResult)
	return err
}

func redactVideoResponseBody(body []byte) []byte {
	var m map[string]any
	if err := common.Unmarshal(body, &m); err != nil {
		return body
	}
	resp, _ := m["response"].(map[string]any)
	if resp != nil {
		delete(resp, "bytesBase64Encoded")
		if v, ok := resp["video"].(string); ok {
			resp["video"] = truncateBase64(v)
		}
		if vs, ok := resp["videos"].([]any); ok {
			for i := range vs {
				if vm, ok := vs[i].(map[string]any); ok {
					delete(vm, "bytesBase64Encoded")
				}
			}
		}
	}
	b, err := common.Marshal(m)
	if err != nil {
		return body
	}
	return b
}

func truncateBase64(s string) string {
	const maxKeep = 256
	if len(s) <= maxKeep {
		return s
	}
	return s[:maxKeep] + "..."
}

// Seedance foreground queries and background polling must claim the same
// transition before billing. Stale workers cannot overwrite a completed task.
func isSeedanceTaskChannel(ch *model.Channel) bool {
	if ch.Type == constant.ChannelTypeVolcEngine || ch.Type == constant.ChannelTypeDoubaoVideo {
		return true
	}
	settings := ch.GetSetting()
	return ch.Type == constant.ChannelTypeConfigurable && settings.Protocol != nil && relaycommon.IsSeedanceVideoProfile(settings.Protocol.ProfileID)
}

func updateSeedanceVideoTask(ctx context.Context, adaptor channel.TaskAdaptor, task *model.Task, result *relaycommon.TaskInfo) error {
	previous := task.Status
	if previous == model.TaskStatusSuccess || previous == model.TaskStatusFailure {
		return nil
	}
	switch result.Status {
	case model.TaskStatusSubmitted, model.TaskStatusQueued, model.TaskStatusInProgress, model.TaskStatusSuccess, model.TaskStatusFailure:
	default:
		return fmt.Errorf("unknown Seedance task status %q", result.Status)
	}
	task.Status = model.TaskStatus(result.Status)
	task.Progress = result.Progress
	if result.Url != "" {
		task.PrivateData.ResultURL = result.Url
	}
	now := time.Now().Unix()
	if task.Status == model.TaskStatusInProgress && task.StartTime == 0 {
		task.StartTime = now
	}
	terminal := task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure
	if terminal {
		task.Progress = "100%"
		if task.FinishTime == 0 {
			task.FinishTime = now
		}
	}
	if task.Status == model.TaskStatusFailure {
		task.FailReason = result.Reason
	}
	_, err := service.PersistVideoTaskResult(ctx, adaptor, task, previous, result)
	return err
}
