package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

// TaskPollingAdaptor 定义轮询所需的最小适配器接口，避免 service -> relay 的循环依赖
type TaskPollingAdaptor interface {
	Init(info *relaycommon.RelayInfo)
	FetchTask(baseURL string, key string, body map[string]any, proxy string) (*http.Response, error)
	ParseTaskResult(body []byte) (*relaycommon.TaskInfo, error)
	// AdjustBillingOnComplete 在任务到达终态（成功/失败）时由轮询循环调用。
	// 返回正数触发差额结算（补扣/退还），返回 0 保持预扣费金额不变。
	AdjustBillingOnComplete(task *model.Task, taskResult *relaycommon.TaskInfo) int
}

type taskUsageEnvelope struct {
	Usage    *dto.Usage         `json:"usage"`
	Task     *taskUsageEnvelope `json:"task"`
	Data     *taskUsageEnvelope `json:"data"`
	Metadata json.RawMessage    `json:"metadata"`
}

func taskInfoFromNewAPIResponse(task *model.Task) *relaycommon.TaskInfo {
	if task == nil {
		return &relaycommon.TaskInfo{}
	}

	info := &relaycommon.TaskInfo{
		TaskID:   task.TaskID,
		Status:   string(task.Status),
		Url:      task.GetResultURL(),
		Progress: task.Progress,
		Reason:   task.FailReason,
	}
	populateTaskInfoUsage(info, task.Data)
	return info
}

func populateTaskInfoUsage(info *relaycommon.TaskInfo, data []byte) {
	if info == nil || len(data) == 0 {
		return
	}

	var envelope taskUsageEnvelope
	if err := common.Unmarshal(data, &envelope); err != nil {
		return
	}
	usage := firstTaskUsage(&envelope)
	if usage == nil {
		return
	}

	info.PromptTokens = usage.PromptTokens
	if info.PromptTokens <= 0 {
		info.PromptTokens = max(0, usage.InputTokens)
	}
	info.CompletionTokens = usage.CompletionTokens
	if info.CompletionTokens <= 0 {
		info.CompletionTokens = max(0, usage.OutputTokens)
	}
	info.TotalTokens = usage.TotalTokens
	if info.TotalTokens <= 0 {
		info.TotalTokens = info.PromptTokens + info.CompletionTokens
	}
}

func firstTaskUsage(envelope *taskUsageEnvelope) *dto.Usage {
	if envelope == nil {
		return nil
	}
	if taskUsageHasTokens(envelope.Usage) {
		return envelope.Usage
	}
	if usage := firstTaskUsage(envelope.Task); usage != nil {
		return usage
	}
	if usage := firstTaskUsage(envelope.Data); usage != nil {
		return usage
	}
	if len(envelope.Metadata) == 0 {
		return nil
	}
	var metadata taskUsageEnvelope
	if err := common.Unmarshal(envelope.Metadata, &metadata); err != nil {
		return nil
	}
	return firstTaskUsage(&metadata)
}

func taskUsageHasTokens(usage *dto.Usage) bool {
	return usage != nil && (usage.TotalTokens > 0 ||
		usage.CompletionTokens > 0 ||
		usage.OutputTokens > 0 ||
		usage.PromptTokens > 0 ||
		usage.InputTokens > 0)
}

// GetTaskAdaptorFunc 由 main 包注入，用于获取指定平台的任务适配器。
// 打破 service -> relay -> relay/channel -> service 的循环依赖。
var GetTaskAdaptorFunc func(platform constant.TaskPlatform) TaskPollingAdaptor

// ConfigurableImageTaskFetcher is injected by relay at startup so service can
// poll configurable image profiles without importing relay/channel/configurable.
var ConfigurableImageTaskFetcher func(ch *model.Channel, task *model.Task, taskID, key, proxy string) ([]byte, int, bool, error)

// sweepTimedOutTasks 在主轮询之前独立清理超时任务。
// 每次最多处理 100 条，剩余的下个周期继续处理。
// 使用 per-task CAS (UpdateWithStatus) 防止覆盖被正常轮询已推进的任务。
func sweepTimedOutTasks(ctx context.Context) {
	if constant.TaskTimeoutMinutes <= 0 {
		return
	}
	cutoff := time.Now().Unix() - int64(constant.TaskTimeoutMinutes)*60
	tasks := model.GetTimedOutUnfinishedTasks(cutoff, 100)
	if len(tasks) == 0 {
		return
	}

	reason := fmt.Sprintf("任务超时（%d分钟）", constant.TaskTimeoutMinutes)
	legacyReason := "任务超时（旧系统遗留任务，不进行退款，请联系管理员）"
	now := time.Now().Unix()
	timedOutCount := 0

	for _, task := range tasks {
		if task.PrivateData.PendingImageSettlement != nil {
			// The upstream already delivered this task. Its result must be
			// settled, never replaced by a timeout refund.
			continue
		}
		isLegacy := task.SubmitTime > 0 && task.SubmitTime < model.TaskRefundLegacyCutoff

		oldStatus := task.Status
		task.Status = model.TaskStatusFailure
		task.Progress = "100%"
		task.FinishTime = now
		if isLegacy {
			task.FailReason = legacyReason
			// 旧系统任务明确不退款，随终态 CAS 一并清掉 quota，
			// 避免留下可再次退款的计费状态。
			task.Quota = 0
		} else {
			task.FailReason = reason
		}

		won, err := PersistPolledTask(ctx, task, oldStatus)
		if err != nil {
			logger.LogError(ctx, fmt.Sprintf("sweepTimedOutTasks CAS update error for task %s: %v", task.TaskID, err))
			continue
		}
		if !won {
			logger.LogInfo(ctx, fmt.Sprintf("sweepTimedOutTasks: task %s already transitioned, skip", task.TaskID))
			continue
		}
		timedOutCount++
	}

	if timedOutCount > 0 {
		logger.LogInfo(ctx, fmt.Sprintf("sweepTimedOutTasks: timed out %d tasks", timedOutCount))
	}
}

// TaskPollingLoop 主轮询循环，每 15 秒检查一次未完成的任务
func TaskPollingLoop() {
	for {
		time.Sleep(time.Duration(15) * time.Second)
		common.SysLog("任务进度轮询开始")
		RunTaskPollingOnce(context.Background(), nil)
		common.SysLog("任务进度轮询完成")
	}
}

func splitTaskUpstreamIDs(upstreamID string) []string {
	ids := strings.Split(upstreamID, ",")
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" {
			result = append(result, id)
		}
	}
	return result
}

// DispatchPlatformUpdate 按平台分发轮询更新
func DispatchPlatformUpdate(platform constant.TaskPlatform, taskChannelM map[int][]string, taskM map[string]*model.Task) {
	switch platform {
	case constant.TaskPlatformMidjourney:
		// MJ 轮询由其自身处理，这里预留入口
	case constant.TaskPlatformSuno:
		_ = UpdateSunoTasks(context.Background(), taskChannelM, taskM)
	default:
		if err := UpdateVideoTasks(context.Background(), platform, taskChannelM, taskM); err != nil {
			common.SysLog(fmt.Sprintf("UpdateVideoTasks fail: %s", err))
		}
	}
}

// UpdateSunoTasks 按渠道更新所有 Suno 任务
func UpdateSunoTasks(ctx context.Context, taskChannelM map[int][]string, taskM map[string]*model.Task) error {
	for channelId, taskIds := range taskChannelM {
		err := updateSunoTasks(ctx, channelId, taskIds, taskM)
		if err != nil {
			logger.LogError(ctx, fmt.Sprintf("渠道 #%d 更新异步任务失败: %s", channelId, err.Error()))
		}
	}
	return nil
}

// IsImageAsyncTask recognizes both tagged tasks and legacy OpenAI image tasks.
func IsImageAsyncTask(task *model.Task) bool {
	if task == nil {
		return false
	}
	if task.PrivateData.AsyncImage {
		return true
	}
	if task.TaskID == "" || task.Action != constant.TaskActionGenerate {
		return false
	}
	if task.TaskID != task.GetUpstreamTaskID() {
		return false
	}
	openAIPlatform := constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeOpenAI))
	openAIMaxPlatform := constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeOpenAIMax))
	if task.Platform != openAIPlatform && task.Platform != openAIMaxPlatform {
		return false
	}
	return isImageModelHint(task.Properties.OriginModelName) ||
		isImageModelHint(task.Properties.UpstreamModelName) ||
		(task.PrivateData.BillingContext != nil && isImageModelHint(task.PrivateData.BillingContext.OriginModelName))
}

func isImageModelHint(modelName string) bool {
	modelName = strings.ToLower(strings.TrimSpace(modelName))
	return strings.Contains(modelName, "image") || strings.HasPrefix(modelName, "dall-e")
}

func updateSunoTasks(ctx context.Context, channelId int, taskIds []string, taskM map[string]*model.Task) error {
	logger.LogInfo(ctx, fmt.Sprintf("渠道 #%d 未完成的任务有: %d", channelId, len(taskIds)))
	if len(taskIds) == 0 {
		return nil
	}
	ch, err := model.RequirePlatformChannel(model.CacheGetChannel(channelId))
	if errors.Is(err, model.ErrPlatformChannelRequired) {
		return err
	}
	if err != nil {
		common.SysLog(fmt.Sprintf("CacheGetChannel: %v", err))
		// Collect DB primary key IDs for bulk update (taskIds are upstream IDs, not task_id column values)
		var failedIDs []int64
		for _, upstreamID := range taskIds {
			if t, ok := taskM[upstreamID]; ok {
				failedIDs = append(failedIDs, t.ID)
			}
		}
		err = model.TaskBulkUpdateByID(failedIDs, map[string]any{
			"fail_reason": fmt.Sprintf("获取渠道信息失败，请联系管理员，渠道ID：%d", channelId),
			"status":      "FAILURE",
			"progress":    "100%",
		})
		if err != nil {
			common.SysLog(fmt.Sprintf("UpdateSunoTask error: %v", err))
		}
		return err
	}
	adaptor := GetTaskAdaptorFunc(constant.TaskPlatformSuno)
	if adaptor == nil {
		return errors.New("adaptor not found")
	}
	proxy := ch.GetSetting().Proxy
	resp, err := adaptor.FetchTask(*ch.BaseURL, ch.Key, map[string]any{
		"ids": taskIds,
	}, proxy)
	if err != nil {
		common.SysLog(fmt.Sprintf("Get Task Do req error: %v", err))
		return err
	}
	if resp.StatusCode != http.StatusOK {
		logger.LogError(ctx, fmt.Sprintf("Get Task status code: %d", resp.StatusCode))
		return fmt.Errorf("Get Task status code: %d", resp.StatusCode)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		common.SysLog(fmt.Sprintf("Get Suno Task parse body error: %v", err))
		return err
	}
	var responseItems taskdto.TaskResponse[[]taskdto.SunoDataResponse]
	err = common.Unmarshal(responseBody, &responseItems)
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("Get Suno Task parse body error2: %v, body: %s", err, string(responseBody)))
		return err
	}
	if !responseItems.IsSuccess() {
		common.SysLog(fmt.Sprintf("渠道 #%d 未完成的任务有: %d, 成功获取到任务数: %s", channelId, len(taskIds), string(responseBody)))
		return err
	}

	for task, responseItem := range aggregateSunoTaskResponses(taskM, responseItems.Data) {
		if task == nil {
			continue
		}
		if !taskNeedsUpdate(task, responseItem) {
			continue
		}

		prevStatus := task.Status
		task.Status = lo.If(model.TaskStatus(responseItem.Status) != "", model.TaskStatus(responseItem.Status)).Else(task.Status)
		task.FailReason = lo.If(responseItem.FailReason != "", responseItem.FailReason).Else(task.FailReason)
		task.SubmitTime = lo.If(responseItem.SubmitTime != 0, responseItem.SubmitTime).Else(task.SubmitTime)
		task.StartTime = lo.If(responseItem.StartTime != 0, responseItem.StartTime).Else(task.StartTime)
		task.FinishTime = lo.If(responseItem.FinishTime != 0, responseItem.FinishTime).Else(task.FinishTime)
		isFailure := responseItem.FailReason != "" || task.Status == model.TaskStatusFailure
		if isFailure {
			logger.LogInfo(ctx, task.TaskID+" 构建失败，"+task.FailReason)
			task.Status = model.TaskStatusFailure
			task.Progress = "100%"
		}
		if responseItem.Status == model.TaskStatusSuccess {
			task.Progress = "100%"
		}
		if strings.Contains(task.GetUpstreamTaskID(), ",") {
			task.Data = mergeSunoTaskData(task.Data, responseItem.Data)
		} else {
			task.Data = responseItem.Data
		}

		// 持久化走 CAS，防止重叠轮询/sweep/多实例/持久化失败重试导致重复退款或覆盖终态。
		won, err := PersistPolledTask(ctx, task, prevStatus)
		if err != nil {
			logger.LogError(ctx, fmt.Sprintf("UpdateSunoTask task %s error: %v", task.TaskID, err))
		} else if !won {
			logger.LogWarn(ctx, fmt.Sprintf("Task %s CAS lost or no-op update, skip billing", task.TaskID))
		}
	}
	return nil
}

func aggregateSunoTaskResponses(taskM map[string]*model.Task, responseItems []taskdto.SunoDataResponse) map[*model.Task]taskdto.SunoDataResponse {
	grouped := make(map[*model.Task][]taskdto.SunoDataResponse)
	for _, responseItem := range responseItems {
		task := taskM[responseItem.TaskID]
		if task == nil {
			logger.LogWarn(nil, fmt.Sprintf("Suno polling returned unknown task_id %s, skip", responseItem.TaskID))
			continue
		}
		grouped[task] = append(grouped[task], responseItem)
	}

	aggregated := make(map[*model.Task]taskdto.SunoDataResponse, len(grouped))
	for task, items := range grouped {
		aggregated[task] = aggregateSunoTaskResponse(task, items)
	}
	return aggregated
}

func aggregateSunoTaskResponse(task *model.Task, items []taskdto.SunoDataResponse) taskdto.SunoDataResponse {
	result := taskdto.SunoDataResponse{
		TaskID: task.GetUpstreamTaskID(),
		Action: task.Action,
		Status: string(task.Status),
		Data:   task.Data,
	}
	if result.TaskID == "" && len(items) > 0 {
		result.TaskID = items[0].TaskID
	}
	total := len(splitTaskUpstreamIDs(task.GetUpstreamTaskID()))
	if total == 0 {
		total = len(items)
	}
	successCount := 0
	failureCount := 0
	statusRank := map[string]int{
		string(model.TaskStatusNotStart):   0,
		string(model.TaskStatusSubmitted):  1,
		string(model.TaskStatusQueued):     2,
		string(model.TaskStatusInProgress): 3,
		string(model.TaskStatusUnknown):    4,
	}
	currentRank := -1

	for _, item := range items {
		status := model.TaskStatus(item.Status)
		switch status {
		case model.TaskStatusSuccess:
			successCount++
			result.Data = mergeSunoTaskData(result.Data, item.Data)
			if item.FinishTime > result.FinishTime {
				result.FinishTime = item.FinishTime
			}
		case model.TaskStatusFailure:
			failureCount++
			result.FailReason = lo.If(item.FailReason != "", item.FailReason).Else(result.FailReason)
			if item.FinishTime > result.FinishTime {
				result.FinishTime = item.FinishTime
			}
		default:
			rank := statusRank[item.Status]
			if rank > currentRank {
				currentRank = rank
				result.Status = item.Status
			}
		}
		if item.SubmitTime != 0 && (result.SubmitTime == 0 || item.SubmitTime < result.SubmitTime) {
			result.SubmitTime = item.SubmitTime
		}
		if item.StartTime != 0 && (result.StartTime == 0 || item.StartTime < result.StartTime) {
			result.StartTime = item.StartTime
		}
	}
	if failureCount > 0 {
		result.Status = string(model.TaskStatusFailure)
		return result
	}
	if successCount >= total {
		result.Status = string(model.TaskStatusSuccess)
		return result
	}
	if result.Status == string(model.TaskStatusSuccess) || result.Status == string(model.TaskStatusFailure) {
		result.Status = string(model.TaskStatusInProgress)
	}
	result.FinishTime = 0
	return result
}

// taskNeedsUpdate 检查 Suno 任务是否需要更新
func taskNeedsUpdate(oldTask *model.Task, newTask taskdto.SunoDataResponse) bool {
	if oldTask.SubmitTime != newTask.SubmitTime {
		return true
	}
	if oldTask.StartTime != newTask.StartTime {
		return true
	}
	if oldTask.FinishTime != newTask.FinishTime {
		return true
	}
	if string(oldTask.Status) != newTask.Status {
		return true
	}
	if oldTask.FailReason != newTask.FailReason {
		return true
	}

	if (oldTask.Status == model.TaskStatusFailure || oldTask.Status == model.TaskStatusSuccess) && oldTask.Progress != "100%" {
		return true
	}

	oldData, _ := common.Marshal(oldTask.Data)
	newData, _ := common.Marshal(newTask.Data)

	sort.Slice(oldData, func(i, j int) bool {
		return oldData[i] < oldData[j]
	})
	sort.Slice(newData, func(i, j int) bool {
		return newData[i] < newData[j]
	})

	if string(oldData) != string(newData) {
		return true
	}
	return false
}

func mergeSunoTaskData(oldData, newData []byte) []byte {
	if len(oldData) == 0 || string(oldData) == "null" {
		return newData
	}
	var oldSongs []taskdto.SunoSong
	var newSongs []taskdto.SunoSong
	if err := common.Unmarshal(oldData, &oldSongs); err != nil {
		return newData
	}
	if err := common.Unmarshal(newData, &newSongs); err != nil {
		return newData
	}
	seen := make(map[string]bool, len(oldSongs)+len(newSongs))
	merged := make([]taskdto.SunoSong, 0, len(oldSongs)+len(newSongs))
	for _, song := range append(oldSongs, newSongs...) {
		key := song.ID
		if key == "" {
			key = song.AudioURL
		}
		if key != "" && seen[key] {
			continue
		}
		if key != "" {
			seen[key] = true
		}
		merged = append(merged, song)
	}
	raw, err := common.Marshal(merged)
	if err != nil {
		return newData
	}
	return raw
}

// UpdateVideoTasks 按渠道更新所有视频任务
func UpdateVideoTasks(ctx context.Context, platform constant.TaskPlatform, taskChannelM map[int][]string, taskM map[string]*model.Task) error {
	for channelId, taskIds := range taskChannelM {
		if err := updateVideoTasks(ctx, platform, channelId, taskIds, taskM); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Channel #%d failed to update video async tasks: %s", channelId, err.Error()))
		}
	}
	return nil
}

// UpdateImageTasks 按渠道更新所有异步图片任务
func UpdateImageTasks(ctx context.Context, taskChannelM map[int][]string, taskM map[string]*model.Task) error {
	for channelId, taskIds := range taskChannelM {
		if err := updateImageTasks(ctx, channelId, taskIds, taskM); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Channel #%d failed to update image async tasks: %s", channelId, err.Error()))
		}
	}
	return nil
}

func updateImageTasks(ctx context.Context, channelId int, taskIds []string, taskM map[string]*model.Task) error {
	logger.LogInfo(ctx, fmt.Sprintf("Channel #%d pending image tasks: %d", channelId, len(taskIds)))
	if len(taskIds) == 0 {
		return nil
	}
	cacheGetChannel, err := model.RequirePlatformChannel(model.CacheGetChannel(channelId))
	if errors.Is(err, model.ErrPlatformChannelRequired) {
		return err
	}
	if err != nil {
		lookupErr := err
		if common.MemoryCacheEnabled {
			// A newly created channel may not be in this node's cache yet.
			_, lookupErr = model.GetChannelByIdContext(ctx, channelId, false)
		}
		if errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			for _, id := range taskIds {
				task := taskM[id]
				if task == nil || task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure || task.PrivateData.PendingImageSettlement != nil {
					continue
				}
				failed := *task
				failed.Status, failed.Progress = model.TaskStatusFailure, "100%"
				failed.FailReason = fmt.Sprintf("Image task channel %d no longer exists", channelId)
				failed.FinishTime = common.GetTimestamp()
				won, refundErr := refundTaskQuota(ctx, &failed, task.Status, failed.FailReason, false)
				if refundErr != nil {
					logger.LogError(ctx, fmt.Sprintf("fail image task %s: %v", id, refundErr))
				} else if won {
					*task = failed
				}
			}
		}
		return fmt.Errorf("CacheGetChannel failed: %w", err)
	}
	for _, taskId := range taskIds {
		if err := updateImageSingleTask(ctx, cacheGetChannel, taskId, taskM); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Failed to update image task %s: %s", taskId, err.Error()))
		}
	}
	return nil
}

func updateImageSingleTask(ctx context.Context, ch *model.Channel, taskId string, taskM map[string]*model.Task) error {
	if t := taskM[taskId]; t != nil && t.PrivateData.PendingImageSettlement != nil {
		_, err := RetryImageSettlement(ctx, t)
		return err
	}
	baseURL := constant.GetChannelBaseURL(ch.Type)
	if ch.GetBaseURL() != "" {
		baseURL = ch.GetBaseURL()
	}
	proxy := ch.GetSetting().Proxy

	task := taskM[taskId]
	if task == nil {
		logger.LogError(ctx, fmt.Sprintf("Task %s not found in taskM", taskId))
		return fmt.Errorf("task %s not found", taskId)
	}

	key := ch.Key
	if privateKey := strings.TrimSpace(task.PrivateData.Key); privateKey != "" {
		key = privateKey
	}

	body, statusCode, err := fetchImageTaskResultForChannel(ch, task, task.GetUpstreamTaskID(), key, proxy, baseURL)
	if err != nil {
		return fmt.Errorf("fetch image task failed for task %s: %w", taskId, err)
	}
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("fetch image task status code: %d, body: %s", statusCode, string(body))
	}
	return ApplyFetchedImageTask(ctx, task, body)
}

// ApplyFetchedImageTask applies the same versioned transition for client and
// background polls. The caller must reload after a competing transition.
func ApplyFetchedImageTask(ctx context.Context, task *model.Task, body []byte) error {
	if task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
		return nil
	}
	if task.PrivateData.PendingImageSettlement != nil {
		_, err := RetryImageSettlement(ctx, task)
		return err
	}
	upstream, normalizedBody, err := normalizeImageTaskResponseBody(task, body)
	if err != nil {
		return fmt.Errorf("unmarshal image task response failed: %w", err)
	}

	newStatus, newProgress, failReason, resultURL := normalizeImageTaskResult(upstream)
	original := task
	if newStatus == model.TaskStatusFailure {
		staged := *task
		task = &staged
	}
	snap := task.Snapshot()
	task.Status = newStatus
	task.Progress = newProgress
	task.FailReason = failReason
	task.Data = normalizedBody
	if resultURL != "" {
		task.PrivateData.ResultURL = resultURL
	}
	if upstream.CreateTime != 0 {
		task.CreatedAt = upstream.CreateTime
	}
	if upstream.UpdateTime != 0 {
		task.UpdatedAt = upstream.UpdateTime
	}

	if snap.Equal(task.Snapshot()) {
		logger.LogDebug(ctx, fmt.Sprintf("No image task update needed for %s", task.TaskID))
		return nil
	}

	var won bool
	if newStatus == model.TaskStatusSuccess && snap.Status != newStatus {
		won, err = CompleteImageTask(ctx, task, snap.Status, upstream, body)
	} else if newStatus == model.TaskStatusFailure {
		won, err = refundTaskQuota(ctx, task, snap.Status, task.FailReason, false)
	} else {
		won, err = task.UpdateWithStatus(snap.Status)
	}
	if err != nil {
		return fmt.Errorf("update image task failed: %w", err)
	}
	if !won {
		logger.LogWarn(ctx, fmt.Sprintf("Image task %s already transitioned, skip billing", task.TaskID))
		return nil
	}
	*original = *task
	return nil
}

func fetchImageTaskResultForChannel(ch *model.Channel, task *model.Task, upstreamTaskID, key, proxy, baseURL string) ([]byte, int, error) {
	if ConfigurableImageTaskFetcher != nil {
		body, statusCode, handled, err := ConfigurableImageTaskFetcher(ch, task, upstreamTaskID, key, proxy)
		if handled {
			return body, statusCode, err
		}
	}
	return fetchImageTaskResult(baseURL, key, upstreamTaskID, proxy)
}

func fetchImageTaskResult(baseURL, key, upstreamTaskID, proxy string) ([]byte, int, error) {
	taskPath := "/v1/tasks/" + upstreamTaskID
	requestURL := relaycommon.GetFullRequestURL(baseURL, taskPath, constant.ChannelTypeOpenAI)
	req, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)

	client, err := GetHttpClientWithProxy(proxy)
	if err != nil {
		return nil, 0, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, err
	}
	return body, resp.StatusCode, nil
}

func normalizeImageTaskResponseBody(task *model.Task, body []byte) (taskdto.ImageTaskResponse, []byte, error) {
	var upstream taskdto.ImageTaskResponse
	if err := common.Unmarshal(body, &upstream); err != nil {
		return upstream, nil, err
	}
	return upstream, body, nil
}

func normalizeImageTaskResult(resp taskdto.ImageTaskResponse) (model.TaskStatus, string, string, string) {
	state := strings.ToLower(strings.TrimSpace(resp.State))
	switch state {
	case "running", "processing":
		return model.TaskStatusInProgress, imageProgress(resp.Progress, "0%"), "", firstImageURL(resp.Data.Images)
	case "queued", "submitted", "pending":
		return model.TaskStatusQueued, imageProgress(resp.Progress, "0%"), "", firstImageURL(resp.Data.Images)
	case "succeeded", "success", "done":
		return model.TaskStatusSuccess, imageProgress(resp.Progress, "100%"), "", firstImageURL(resp.Data.Images)
	case "failed", "failure", "error", "cancelled", "canceled":
		return model.TaskStatusFailure, imageProgress(resp.Progress, "100%"), imageTaskFailReason(resp.Error), firstImageURL(resp.Data.Images)
	default:
		if len(resp.Data.Images) > 0 {
			return model.TaskStatusSuccess, imageProgress(resp.Progress, "100%"), "", firstImageURL(resp.Data.Images)
		}
		return model.TaskStatusInProgress, imageProgress(resp.Progress, "0%"), "", ""
	}
}

func imageProgress(progress int, fallback string) string {
	if progress <= 0 {
		return fallback
	}
	return fmt.Sprintf("%d%%", progress)
}

func firstImageURL(images []taskdto.ImageTaskImage) string {
	if len(images) == 0 {
		return ""
	}
	return strings.TrimSpace(images[0].URL)
}

func imageTaskFailReason(errData map[string]interface{}) string {
	if len(errData) == 0 {
		return ""
	}
	if msg, ok := errData["message"].(string); ok && strings.TrimSpace(msg) != "" {
		return msg
	}
	if msg, ok := errData["msg"].(string); ok && strings.TrimSpace(msg) != "" {
		return msg
	}
	return ""
}

func updateVideoTasks(ctx context.Context, platform constant.TaskPlatform, channelId int, taskIds []string, taskM map[string]*model.Task) error {
	logger.LogInfo(ctx, fmt.Sprintf("Channel #%d pending video tasks: %d", channelId, len(taskIds)))
	if len(taskIds) == 0 {
		return nil
	}
	cacheGetChannel, err := model.RequirePlatformChannel(model.CacheGetChannel(channelId))
	if errors.Is(err, model.ErrPlatformChannelRequired) {
		return err
	}
	if err != nil {
		// Collect DB primary key IDs for bulk update (taskIds are upstream IDs, not task_id column values)
		var failedIDs []int64
		for _, upstreamID := range taskIds {
			if t, ok := taskM[upstreamID]; ok {
				failedIDs = append(failedIDs, t.ID)
			}
		}
		errUpdate := model.TaskBulkUpdateByID(failedIDs, map[string]any{
			"fail_reason": fmt.Sprintf("Failed to get channel info, channel ID: %d", channelId),
			"status":      "FAILURE",
			"progress":    "100%",
		})
		if errUpdate != nil {
			common.SysLog(fmt.Sprintf("UpdateVideoTask error: %v", errUpdate))
		}
		return fmt.Errorf("CacheGetChannel failed: %w", err)
	}
	adaptor := GetTaskAdaptorFunc(platform)
	if adaptor == nil {
		return fmt.Errorf("video adaptor not found")
	}
	info := &relaycommon.RelayInfo{}
	info.ChannelMeta = &relaycommon.ChannelMeta{
		ChannelType:          cacheGetChannel.Type,
		ChannelId:            cacheGetChannel.Id,
		ChannelBaseUrl:       cacheGetChannel.GetBaseURL(),
		ApiKey:               cacheGetChannel.Key,
		ChannelSetting:       cacheGetChannel.GetSetting(),
		ChannelOtherSettings: cacheGetChannel.GetOtherSettings(),
	}
	info.ApiKey = cacheGetChannel.Key
	adaptor.Init(info)
	for _, taskId := range taskIds {
		if err := updateVideoSingleTask(ctx, adaptor, cacheGetChannel, taskId, taskM); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Failed to update video task %s: %s", taskId, err.Error()))
		}
		// sleep 1 second between each task to avoid hitting rate limits of upstream platforms
		time.Sleep(1 * time.Second)
	}
	return nil
}

func updateVideoSingleTask(ctx context.Context, adaptor TaskPollingAdaptor, ch *model.Channel, taskId string, taskM map[string]*model.Task) error {
	baseURL := constant.GetChannelBaseURL(ch.Type)
	if ch.GetBaseURL() != "" {
		baseURL = ch.GetBaseURL()
	}
	proxy := ch.GetSetting().Proxy

	task := taskM[taskId]
	if task == nil {
		logger.LogError(ctx, fmt.Sprintf("Task %s not found in taskM", taskId))
		return fmt.Errorf("task %s not found", taskId)
	}
	if task.ChannelId != ch.Id {
		return fmt.Errorf("task %s does not belong to channel %d", taskId, ch.Id)
	}
	settings := ch.GetSetting()
	sand := task.PrivateData.MagiProfileID == relaycommon.OfficialMagiProfileID
	if sand && (ch.Type != constant.ChannelTypeConfigurable || settings.Protocol == nil || settings.Protocol.ProfileID != relaycommon.OfficialMagiProfileID) {
		return fmt.Errorf("original Sand AI channel unavailable")
	}
	seedance := ch.Type == constant.ChannelTypeVolcEngine || ch.Type == constant.ChannelTypeDoubaoVideo ||
		(ch.Type == constant.ChannelTypeConfigurable && settings.Protocol != nil && relaycommon.IsSeedanceVideoProfile(settings.Protocol.ProfileID))
	if (seedance || sand) && (task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure) {
		return nil
	}
	key := ch.Key

	privateData := task.PrivateData
	if privateData.Key != "" {
		key = privateData.Key
	}
	resp, err := adaptor.FetchTask(baseURL, key, map[string]any{
		"task_id":  task.GetUpstreamTaskID(),
		"action":   task.Action,
		"sand_ark": task.PrivateData.SandArk,
	}, proxy)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return fmt.Errorf("fetchTask failed for task %s: %w", taskId, err)
	}
	if resp == nil || resp.Body == nil {
		return fmt.Errorf("empty upstream response for task %s", taskId)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("readAll failed for task %s: %w", taskId, err)
	}

	logger.LogDebug(ctx, "updateVideoSingleTask response: %s", responseBody)

	snap := task.Snapshot()

	taskResult := &relaycommon.TaskInfo{}
	// try parse as New API response format
	var responseItems taskdto.TaskResponse[model.Task]
	if seedance || sand {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 || !gjson.ValidBytes(responseBody) {
			return fmt.Errorf("Seedance upstream query unavailable (HTTP %d)", resp.StatusCode)
		}
		if statusErr := relaycommon.ValidateSeedanceTaskStatusForAdaptor(adaptor, responseBody); statusErr != nil {
			return statusErr
		}
		taskResult, err = adaptor.ParseTaskResult(responseBody)
		if err != nil || taskResult == nil {
			return fmt.Errorf("invalid Seedance task response")
		}
		if err := relaycommon.ValidateSeedanceTaskIdentityForAdaptor(adaptor, responseBody, taskResult, task.GetUpstreamTaskID(), task.PrivateData.OfficialTaskID); err != nil {
			return err
		}
		switch taskResult.Status {
		case model.TaskStatusSubmitted, model.TaskStatusQueued, model.TaskStatusInProgress, model.TaskStatusSuccess, model.TaskStatusFailure:
		default:
			return fmt.Errorf("unknown Seedance task status %q", taskResult.Status)
		}
	} else if err = common.Unmarshal(responseBody, &responseItems); err == nil && responseItems.IsSuccess() {
		logger.LogDebug(ctx, "updateVideoSingleTask parsed as new api response format: %+v", responseItems)
		t := responseItems.Data
		taskResult = taskInfoFromNewAPIResponse(&t)
		task.Data = t.Data
	} else if taskResult, err = adaptor.ParseTaskResult(responseBody); err != nil {
		return fmt.Errorf("parseTaskResult failed for task %s: %w", taskId, err)
	}

	if seedance || sand {
		task.Data = responseBody
	} else {
		task.Data = redactVideoResponseBody(responseBody)
	}

	logger.LogDebug(ctx, "updateVideoSingleTask taskResult: %+v", taskResult)

	now := time.Now().Unix()
	if taskResult.Status == "" {
		//taskResult = relaycommon.FailTaskInfo("upstream returned empty status")
		errorResult := &dto.GeneralErrorResponse{}
		if err = common.Unmarshal(responseBody, &errorResult); err == nil {
			openaiError := errorResult.TryToOpenAIError()
			if openaiError != nil {
				// 返回规范的 OpenAI 错误格式，提取错误信息，判断错误是否为任务失败
				if openaiError.Code == "429" {
					// 429 错误通常表示请求过多或速率限制，暂时不认为是任务失败，保持原状态等待下一轮轮询
					return nil
				}

				// 其他错误认为是任务失败，记录错误信息并更新任务状态
				taskResult = relaycommon.FailTaskInfo("upstream returned error")
			} else {
				// unknown error format, log original response
				logger.LogError(ctx, fmt.Sprintf("Task %s returned empty status with unrecognized error format, response: %s", taskId, string(responseBody)))
				taskResult = relaycommon.FailTaskInfo("upstream returned unrecognized message")
			}
		}
	}

	shouldSettle := false

	task.Status = model.TaskStatus(taskResult.Status)
	switch taskResult.Status {
	case model.TaskStatusSubmitted:
		task.Progress = taskcommon.ProgressSubmitted
	case model.TaskStatusQueued:
		task.Progress = taskcommon.ProgressQueued
	case model.TaskStatusInProgress:
		task.Progress = taskcommon.ProgressInProgress
		if task.StartTime == 0 {
			task.StartTime = now
		}
	case model.TaskStatusSuccess:
		task.Progress = taskcommon.ProgressComplete
		if task.FinishTime == 0 {
			task.FinishTime = now
		}
		if strings.HasPrefix(taskResult.Url, "data:") {
			// data: URI (e.g. Vertex base64 encoded video) — keep in Data, not in ResultURL
			task.PrivateData.ResultURL = taskcommon.BuildProxyURL(task.TaskID)
		} else if taskResult.Url != "" {
			// Direct upstream URL (e.g. Kling, Ali, Doubao, etc.)
			task.PrivateData.ResultURL = taskResult.Url
		} else {
			// No URL from adaptor — construct proxy URL using public task ID
			task.PrivateData.ResultURL = taskcommon.BuildProxyURL(task.TaskID)
		}
		shouldSettle = true
	case model.TaskStatusFailure:
		logger.LogJson(ctx, fmt.Sprintf("Task %s failed", taskId), task)
		task.Status = model.TaskStatusFailure
		task.Progress = taskcommon.ProgressComplete
		if task.FinishTime == 0 {
			task.FinishTime = now
		}
		task.FailReason = taskResult.Reason
		logger.LogInfo(ctx, fmt.Sprintf("Task %s failed: %s", task.TaskID, task.FailReason))
		taskResult.Progress = taskcommon.ProgressComplete
	default:
		return fmt.Errorf("unknown task status %s for task %s", taskResult.Status, task.TaskID)
	}
	if taskResult.Progress != "" {
		task.Progress = taskResult.Progress
	}

	isDone := task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure
	if isDone && snap.Status != task.Status {
		won, err := PersistPolledTask(ctx, task, snap.Status)
		if err != nil {
			return err
		} else if !won {
			logger.LogWarn(ctx, fmt.Sprintf("Task %s CAS lost or no-op update, skip billing", task.TaskID))
			shouldSettle = false
		}
	} else if !snap.Equal(task.Snapshot()) {
		if _, err := task.UpdateWithStatus(snap.Status); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Failed to update task %s: %s", task.TaskID, err.Error()))
		}
	} else {
		// No changes, skip update
		logger.LogDebug(ctx, "No update needed for task %s", task.TaskID)
	}

	if shouldSettle {
		settleTaskBillingOnComplete(ctx, adaptor, task, taskResult)
	}

	return nil
}

func redactVideoResponseBody(body []byte) []byte {
	var m map[string]any
	if err := common.Unmarshal(body, &m); err != nil {
		return body
	}
	resp, _ := m["response"].(map[string]any)
	if m["object"] == "interaction" {
		steps, _ := m["steps"].([]any)
		for _, step := range steps {
			item, _ := step.(map[string]any)
			parts, _ := item["content"].([]any)
			for _, part := range parts {
				media, _ := part.(map[string]any)
				if media["type"] == "video" || media["type"] == "image" {
					delete(media, "data")
				}
			}
		}
	}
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

// settleTaskBillingOnComplete 任务完成时的统一计费调整。
// 优先级：1. adaptor.AdjustBillingOnComplete 返回正数 → 使用 adaptor 计算的额度
//
//  2. taskResult.TotalTokens > 0 → 按 token 重算
//  3. 都不满足 → 保持预扣额度不变
func settleTaskBillingOnComplete(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, taskResult *relaycommon.TaskInfo) {
	// 0. 按次计费的任务不做差额结算
	if bc := task.PrivateData.BillingContext; bc != nil && bc.PerCallBilling {
		logger.LogInfo(ctx, fmt.Sprintf("任务 %s 按次计费，跳过差额结算", task.TaskID))
		return
	}
	if RecalculateTaskQuotaByTieredExpr(ctx, task, taskResult) {
		return
	}
	// 1. 优先让 adaptor 决定最终额度
	if actualQuota := adaptor.AdjustBillingOnComplete(task, taskResult); actualQuota > 0 {
		RecalculateTaskQuota(ctx, task, actualQuota, "adaptor计费调整")
		return
	}
	// 2. 回退到 token 重算
	if taskResult.TotalTokens > 0 {
		RecalculateTaskQuotaByTokens(ctx, task, taskResult.TotalTokens)
		return
	}
	// 3. 无调整，保持预扣额度
	RecalculateTaskQuota(ctx, task, task.Quota, "任务完成，按预扣额度结算")
}

// SettleTaskBillingOnComplete lets non-polling task fetch paths reuse the
// same terminal-state billing lifecycle as the async polling loop.
func SettleTaskBillingOnComplete(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, taskResult *relaycommon.TaskInfo) {
	settleTaskBillingOnComplete(ctx, adaptor, task, taskResult)
}

// RunTaskPollingOnce runs one iteration of async task polling with context and progress reporting
func RunTaskPollingOnce(ctx context.Context, reportProgress func(processed, total int)) map[string]interface{} {
	if reportProgress == nil {
		reportProgress = func(int, int) {}
	}
	allTasks := model.GetAllUnFinishSyncTasks(constant.TaskQueryLimit)
	totalTasks := len(allTasks)

	if totalTasks == 0 {
		return map[string]interface{}{
			"total_tasks": 0,
			"processed":   0,
		}
	}

	platformTask := make(map[constant.TaskPlatform][]*model.Task)
	imageTaskChannelM := make(map[int][]string)
	imageTaskM := make(map[string]*model.Task)

	for _, t := range allTasks {
		if ctx.Err() != nil {
			return map[string]interface{}{
				"total_tasks": totalTasks,
				"processed":   0,
				"cancelled":   true,
			}
		}

		if t.PrivateData.PendingImageSettlement != nil {
			if _, err := RetryImageSettlement(ctx, t); err != nil {
				logger.LogError(ctx, fmt.Sprintf("retry image task settlement %s: %v", t.TaskID, err))
			}
			continue
		}
		if IsImageAsyncTask(t) {
			upstreamID := strings.TrimSpace(t.PrivateData.UpstreamTaskID)
			if upstreamID != "" {
				imageTaskM[upstreamID] = t
				imageTaskChannelM[t.ChannelId] = append(imageTaskChannelM[t.ChannelId], upstreamID)
				continue
			}
			continue
		}
		platformTask[t.Platform] = append(platformTask[t.Platform], t)
	}

	processedChannels := 0
	totalChannels := 0
	for _, tasks := range platformTask {
		for channelId := range groupTasksByChannel(tasks) {
			totalChannels++
			_ = channelId
		}
	}
	totalChannels += len(imageTaskChannelM)

	for platform, tasks := range platformTask {
		if len(tasks) == 0 {
			continue
		}
		reportedChannels := make(map[int]bool)
		for _, tasks := range groupTasksForPolling(tasks) {
			taskChannelM := make(map[int][]string)
			taskM := make(map[string]*model.Task)
			nullTaskIds := make([]int64, 0)

			for _, task := range tasks {
				upstreamID := task.GetUpstreamTaskID()
				if upstreamID == "" {
					nullTaskIds = append(nullTaskIds, task.ID)
					continue
				}
				for _, id := range splitTaskUpstreamIDs(upstreamID) {
					taskM[id] = task
					taskChannelM[task.ChannelId] = append(taskChannelM[task.ChannelId], id)
				}
			}

			if len(nullTaskIds) > 0 {
				err := model.TaskBulkUpdateByID(nullTaskIds, map[string]any{
					"status":   "FAILURE",
					"progress": "100%",
				})
				if err != nil {
					logger.LogError(ctx, fmt.Sprintf("Fix null task_id task error: %v", err))
				}
			}

			if len(taskChannelM) == 0 {
				continue
			}

			for channelID := range taskChannelM {
				if reportedChannels[channelID] {
					continue
				}
				reportedChannels[channelID] = true
				if ctx.Err() != nil {
					break
				}
				processedChannels++
				reportProgress(processedChannels, totalChannels)
			}

			DispatchPlatformUpdate(platform, taskChannelM, taskM)
		}
	}

	if len(imageTaskChannelM) > 0 {
		for _ = range imageTaskChannelM {
			if ctx.Err() != nil {
				break
			}
			processedChannels++
			reportProgress(processedChannels, totalChannels)
		}

		if err := UpdateImageTasks(ctx, imageTaskChannelM, imageTaskM); err != nil {
			common.SysLog(fmt.Sprintf("UpdateImageTasks fail: %s", err))
		}
	}

	sweepTimedOutTasks(ctx)

	return map[string]interface{}{
		"total_tasks":        totalTasks,
		"processed_channels": processedChannels,
		"total_channels":     totalChannels,
	}
}

func groupTasksByChannel(tasks []*model.Task) map[int][]*model.Task {
	result := make(map[int][]*model.Task)
	for _, task := range tasks {
		result[task.ChannelId] = append(result[task.ChannelId], task)
	}
	return result
}

// The downstream batch API indexes tasks by upstream ID. Split collisions even
// within one channel so each local task retains its own saved credentials.
func groupTasksForPolling(tasks []*model.Task) [][]*model.Task {
	var batches [][]*model.Task
	for _, channelTasks := range groupTasksByChannel(tasks) {
		var batch []*model.Task
		seen := make(map[string]bool)
		for _, task := range channelTasks {
			ids := splitTaskUpstreamIDs(task.GetUpstreamTaskID())
			collision := false
			for _, id := range ids {
				if seen[id] {
					collision = true
					break
				}
			}
			if collision {
				batches = append(batches, batch)
				batch = nil
				seen = make(map[string]bool)
			}
			batch = append(batch, task)
			for _, id := range ids {
				seen[id] = true
			}
		}
		if len(batch) > 0 {
			batches = append(batches, batch)
		}
	}
	return batches
}
