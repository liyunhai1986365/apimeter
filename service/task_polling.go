package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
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

	"github.com/samber/lo"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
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
	Usage    *taskTokenUsage    `json:"usage"`
	Task     *taskUsageEnvelope `json:"task"`
	Data     *taskUsageEnvelope `json:"data"`
	Metadata json.RawMessage    `json:"metadata"`
}

type taskTokenUsage struct {
	Prompt     *int `json:"prompt_tokens"`
	Input      *int `json:"input_tokens"`
	Completion *int `json:"completion_tokens"`
	Output     *int `json:"output_tokens"`
	Total      *int `json:"total_tokens"`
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
	firstTaskUsage(&envelope, info)
}

// Prefer an actual positive count inside a wrapped provider response over a
// zero-filled outer usage object. An explicit zero alone still settles at zero.
func firstTaskUsage(envelope *taskUsageEnvelope, info *relaycommon.TaskInfo) {
	if envelope == nil || info.TotalTokens > 0 {
		return
	}
	if u := envelope.Usage; u != nil {
		count := func(v *int) int {
			if v == nil || *v < 0 {
				return 0
			}
			info.TokenUsageReported = true
			return *v
		}
		info.PromptTokens = count(u.Prompt)
		if info.PromptTokens == 0 {
			info.PromptTokens = count(u.Input)
		}
		info.CompletionTokens = count(u.Completion)
		if info.CompletionTokens == 0 {
			info.CompletionTokens = count(u.Output)
		}
		info.TotalTokens = count(u.Total)
		if info.TotalTokens == 0 {
			info.TotalTokens = info.PromptTokens + info.CompletionTokens
		}
	}
	firstTaskUsage(envelope.Task, info)
	firstTaskUsage(envelope.Data, info)
	if info.TotalTokens == 0 && len(envelope.Metadata) > 0 {
		var metadata taskUsageEnvelope
		if common.Unmarshal(envelope.Metadata, &metadata) == nil {
			firstTaskUsage(&metadata, info)
		}
	}
}

// GetTaskAdaptorFunc 由 main 包注入，用于获取指定平台的任务适配器。
// 打破 service -> relay -> relay/channel -> service 的循环依赖。
var GetTaskAdaptorFunc func(platform constant.TaskPlatform) TaskPollingAdaptor

// ConfigurableImageTaskFetcher is injected by relay at startup so service can
// poll configurable image profiles without importing relay/channel/configurable.
var ConfigurableImageTaskFetcher func(ctx context.Context, ch *model.Channel, task *model.Task, taskID, key, proxy string) ([]byte, int, bool, error)

// Only the synchronous background poll records timeout evidence. Keep IDs
// and versions, never task payloads, and never reuse evidence across runs.
type pollCheckKey struct{}
type checkedPoll struct {
	version int64
	status  model.TaskStatus
}

func recordRunningPoll(ctx context.Context, task *model.Task) {
	checked, _ := ctx.Value(pollCheckKey{}).(map[int64]checkedPoll)
	if checked == nil {
		return
	}
	switch task.Status {
	case model.TaskStatusNotStart, model.TaskStatusSubmitted, model.TaskStatusQueued, model.TaskStatusInProgress:
		checked[task.ID] = checkedPoll{task.ImageBase64Version, task.Status}
	}
}

func sweepTimedOutTasks(ctx context.Context, page model.TaskPollPage, checked map[int64]checkedPoll) error {
	if constant.TaskTimeoutMinutes <= 0 || ctx.Err() != nil {
		return ctx.Err()
	}
	cutoff := time.Now().Unix() - int64(constant.TaskTimeoutMinutes)*60
	var candidates model.TaskPollPage
	for _, ref := range page {
		if ref.SubmitTime >= cutoff {
			continue
		}
		if _, ok := checked[ref.ID]; !ok && !ref.LocalOnly {
			continue
		}
		ref.LocalOnly = false // load local jobs only when actually expired
		candidates = append(candidates, ref)
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].SubmitTime < candidates[j].SubmitTime })

	reason := fmt.Sprintf("任务超时（%d分钟）", constant.TaskTimeoutMinutes)
	legacyReason := "任务超时（旧系统遗留任务，不进行退款，请联系管理员）"
	now := time.Now().Unix()
	timedOutCount := 0
	visit := func(tasks []*model.Task) {
		for _, task := range tasks {
			if ctx.Err() != nil || timedOutCount >= 100 {
				return
			}
			if evidence, ok := checked[task.ID]; ok {
				if task.ImageBase64Version != evidence.version || task.Status != evidence.status {
					continue
				}
			} else if !task.PrivateData.AsyncImage || task.PrivateData.UpstreamTaskID != "" {
				// A local worker may have published an upstream ID since the scan.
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

	}
	var err error
	for chunk := range slices.Chunk(candidates, 100) {
		if timedOutCount >= 100 || ctx.Err() != nil {
			break
		}
		if loadErr := chunk.WalkCheckedTimeouts(ctx, cutoff, visit); err == nil {
			err = loadErr
		}
	}
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("load timed out tasks: %v", err))
	}
	if timedOutCount > 0 {
		logger.LogInfo(ctx, fmt.Sprintf("sweepTimedOutTasks: timed out %d tasks", timedOutCount))
	}
	return err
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

func taskPollingIDs(task *model.Task) []string {
	if relaycommon.IsSandVideoProfile(task.PrivateData.MagiProfileID) {
		// Ark returns one opaque identifier, which may itself contain a comma.
		return []string{task.GetUpstreamTaskID()}
	}
	return splitTaskUpstreamIDs(task.GetUpstreamTaskID())
}

// DispatchPlatformUpdate 按平台分发轮询更新
func DispatchPlatformUpdate(platform constant.TaskPlatform, taskChannelM map[int][]string, taskM map[string]*model.Task) {
	dispatchPlatformUpdate(context.Background(), platform, taskChannelM, taskM)
}

func dispatchPlatformUpdate(ctx context.Context, platform constant.TaskPlatform, taskChannelM map[int][]string, taskM map[string]*model.Task) {
	switch platform {
	case constant.TaskPlatformMidjourney:
		// MJ 轮询由其自身处理，这里预留入口
	case constant.TaskPlatformSuno:
		_ = UpdateSunoTasks(ctx, taskChannelM, taskM)
	default:
		if err := UpdateVideoTasks(ctx, platform, taskChannelM, taskM); err != nil {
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
		return fmt.Errorf("get Suno task channel: %w", err)
	}
	type batchKey struct{ baseURL, credential string }
	batches := make(map[batchKey][]string)
	var failures error
	for _, id := range taskIds {
		task := taskM[id]
		if task == nil {
			continue
		}
		key, err := task.SubmissionKey(ch)
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		batch := batchKey{task.VideoBaseURL(ch.GetBaseURL()), key}
		batches[batch] = append(batches[batch], id)
	}
	for batch, ids := range batches {
		members := make(map[string]*model.Task, len(ids))
		for _, id := range ids {
			members[id] = taskM[id]
		}
		failures = errors.Join(failures, fetchSunoTaskBatch(ctx, ch, batch.baseURL, batch.credential, ids, members))
	}
	return failures
}

func fetchSunoTaskBatch(ctx context.Context, ch *model.Channel, baseURL, key string, taskIds []string, taskM map[string]*model.Task) error {
	channelId := ch.Id
	adaptor := GetTaskAdaptorFunc(constant.TaskPlatformSuno)
	if adaptor == nil {
		return errors.New("adaptor not found")
	}
	proxy := ch.GetSetting().Proxy
	resp, err := adaptor.FetchTask(baseURL, key, map[string]any{
		"ids": taskIds,
	}, proxy)
	if err != nil {
		common.SysLog(fmt.Sprintf("Get Task Do req error: %v", err))
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		logger.LogError(ctx, fmt.Sprintf("Get Task status code: %d", resp.StatusCode))
		return fmt.Errorf("Get Task status code: %d", resp.StatusCode)
	}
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

	seen := make(map[string]bool, len(responseItems.Data))
	for _, item := range responseItems.Data {
		switch model.TaskStatus(item.Status) {
		case model.TaskStatusNotStart, model.TaskStatusSubmitted, model.TaskStatusQueued, model.TaskStatusInProgress, model.TaskStatusSuccess, model.TaskStatusFailure:
			seen[item.TaskID] = true
		}
	}
	for task, responseItem := range aggregateSunoTaskResponses(taskM, responseItems.Data) {
		if task == nil {
			continue
		}
		complete := true
		for _, id := range taskPollingIDs(task) {
			complete = complete && seen[id]
		}
		if !taskNeedsUpdate(task, responseItem) {
			if complete {
				recordRunningPoll(ctx, task)
			}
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
		} else if complete {
			recordRunningPoll(ctx, task)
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
		tasks := make([]*model.Task, 0, len(taskIds))
		for _, id := range taskIds {
			if task := taskM[id]; task != nil && task.ChannelId == channelId {
				tasks = append(tasks, task)
			}
		}
		if err := updateImageTasks(ctx, channelId, tasks); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Channel #%d failed to update image async tasks: %s", channelId, err.Error()))
		}
	}
	return nil
}

func updateImageTasks(ctx context.Context, channelId int, tasks []*model.Task) error {
	logger.LogInfo(ctx, fmt.Sprintf("Channel #%d pending image tasks: %d", channelId, len(tasks)))
	if len(tasks) == 0 {
		return nil
	}
	cacheGetChannel, err := model.RequirePlatformChannel(model.CacheGetChannel(channelId))
	if err != nil {
		lookupErr := err
		if common.MemoryCacheEnabled && !errors.Is(err, model.ErrPlatformChannelRequired) {
			// A newly created channel may not be in this node's cache yet.
			_, lookupErr = model.GetChannelByIdContext(ctx, channelId, false)
		}
		for _, task := range tasks {
			// Loss of the channel cannot establish that a previously accepted
			// upstream job failed. No GET took place, so keep its last query time.
			if model.IsImageHoldCandidate(task, common.GetTimestamp()) && retainUnknownImageHold(ctx, task, 0, "原渠道不可用，无法查询上游") {
				continue
			}
			if !errors.Is(lookupErr, gorm.ErrRecordNotFound) || task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure || task.PrivateData.PendingImageSettlement != nil {
				continue
			}
			failed := *task
			failed.Status, failed.Progress = model.TaskStatusFailure, "100%"
			failed.FailReason = fmt.Sprintf("Image task channel %d no longer exists", channelId)
			failed.FinishTime = common.GetTimestamp()
			won, refundErr := refundTaskQuota(ctx, &failed, task.Status, failed.FailReason, false)
			if refundErr != nil {
				logger.LogError(ctx, fmt.Sprintf("fail image task %s: %v", task.TaskID, refundErr))
			} else if won {
				*task = failed
			}
		}
		if errors.Is(err, model.ErrPlatformChannelRequired) {
			return err
		}
		return fmt.Errorf("CacheGetChannel failed: %w", err)
	}
	for i, task := range tasks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// This group is owned by the poller. No completed response needs to
		// remain reachable through it while the next task is in flight.
		tasks[i] = nil
		if err := updateImageSingleTask(ctx, cacheGetChannel, task); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Failed to update image task %s: %s", task.TaskID, err.Error()))
		}
	}
	return nil
}

func updateImageSingleTask(ctx context.Context, ch *model.Channel, task *model.Task) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if task.PrivateData.PendingImageSettlement != nil {
		_, err := RetryImageSettlement(ctx, task)
		return err
	}
	baseURL := constant.GetChannelBaseURL(ch.Type)
	if ch.GetBaseURL() != "" {
		baseURL = ch.GetBaseURL()
	}
	proxy := ch.GetSetting().Proxy

	key, err := task.SubmissionKey(ch)
	if err != nil {
		if model.IsImageHoldCandidate(task, common.GetTimestamp()) {
			_ = recordImagePollCheck(ctx, task, 0, "原渠道凭据不可用，无法查询上游")
		}
		return err
	}

	body, statusCode, err := fetchImageTaskResultForChannel(ctx, ch, task, task.GetUpstreamTaskID(), key, proxy, task.VideoBaseURL(baseURL))
	checkedAt := common.GetTimestamp()
	if model.IsImageHoldCandidate(task, checkedAt) {
		return applyOverdueImagePoll(ctx, task, checkedAt, body, statusCode, err)
	}
	if err != nil {
		return fmt.Errorf("fetch image task failed for task %s: %w", task.TaskID, err)
	}
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("fetch image task status code: %d, body: %s", statusCode, body[:min(len(body), 2048)])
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
	if at := common.GetTimestamp(); model.IsImageHoldCandidate(task, at) {
		return applyOverdueImagePoll(ctx, task, at, body, http.StatusOK, nil)
	}
	upstream, normalizedBody, err := normalizeImageTaskResponseBody(ctx, task, body)
	if err != nil {
		return fmt.Errorf("unmarshal image task response failed: %w", err)
	}
	return applyNormalizedImageTask(ctx, task, upstream, normalizedBody)
}

func applyNormalizedImageTask(ctx context.Context, task *model.Task, upstream taskdto.ImageTaskResponse, normalizedBody []byte) error {
	var err error
	if err := ctx.Err(); err != nil {
		return err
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
	if resultURL != "" || newStatus == model.TaskStatusSuccess || newStatus == model.TaskStatusFailure {
		task.PrivateData.ResultURL = resultURL
	}
	if upstream.CreateTime != 0 {
		task.CreatedAt = upstream.CreateTime
	}
	if upstream.UpdateTime != 0 {
		task.UpdatedAt = upstream.UpdateTime
	}

	markRunning := func() {
		switch strings.ToLower(strings.TrimSpace(upstream.State)) {
		case "running", "processing", "queued", "submitted", "pending":
			recordRunningPoll(ctx, task)
		}
	}
	if snap.Equal(task.Snapshot()) {
		markRunning()
		logger.LogDebug(ctx, fmt.Sprintf("No image task update needed for %s", task.TaskID))
		return nil
	}

	var won bool
	if newStatus == model.TaskStatusSuccess && snap.Status != newStatus {
		won, err = CompleteImageTask(ctx, task, snap.Status, upstream, normalizedBody)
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
	markRunning()
	return nil
}

func fetchImageTaskResultForChannel(ctx context.Context, ch *model.Channel, task *model.Task, upstreamTaskID, key, proxy, baseURL string) ([]byte, int, error) {
	if ConfigurableImageTaskFetcher != nil {
		body, statusCode, handled, err := ConfigurableImageTaskFetcher(ctx, ch, task, upstreamTaskID, key, proxy)
		if handled {
			return body, statusCode, err
		}
	}
	return fetchImageTaskResult(ctx, baseURL, key, upstreamTaskID, proxy)
}

func fetchImageTaskResult(ctx context.Context, baseURL, key, upstreamTaskID, proxy string) ([]byte, int, error) {
	taskPath := "/v1/tasks/" + upstreamTaskID
	requestURL := relaycommon.GetFullRequestURL(baseURL, taskPath, constant.ChannelTypeOpenAI)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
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
	resp, err := WithoutRedirects(client).Do(req)
	if err != nil {
		return nil, 0, err
	}
	body, err := common.ReadImageResponse(resp)
	if err != nil {
		return nil, 0, err
	}
	return body, resp.StatusCode, nil
}

// A repeated array can reuse a previous struct element for a JSON null while
// the raw map becomes nil. Reject ambiguous reports before pricing any image.
type polledImageList struct {
	seen   bool
	images []taskdto.ImageTaskImage
}

func (list *polledImageList) UnmarshalJSON(raw []byte) error {
	if list.seen {
		return errors.New("duplicate image task data.images")
	}
	list.seen = true
	return common.Unmarshal(raw, &list.images)
}

func normalizeImageTaskResponseBody(ctx context.Context, task *model.Task, body []byte) (taskdto.ImageTaskResponse, []byte, error) {
	var report struct {
		taskdto.ImageTaskResponse
		Data struct {
			Images polledImageList `json:"images"`
		} `json:"data"`
	}
	if err := common.Unmarshal(body, &report); err != nil {
		return taskdto.ImageTaskResponse{}, nil, err
	}
	upstream := report.ImageTaskResponse
	upstream.Data.Images = report.Data.Images.images
	if err := relaycommon.NormalizeImageUsage(upstream.Usage, body); err != nil {
		return upstream, nil, err
	}
	// SQL exports read the stored usage, including its provider-specific aliases.
	body, err := relaycommon.CorrectImageUsageDetails(body, upstream.Usage)
	if err != nil {
		return upstream, nil, err
	}
	status, _, _, _ := normalizeImageTaskResult(upstream)
	// Legacy providers may return a terminal state without an image list.
	if status != model.TaskStatusSuccess || len(upstream.Data.Images) == 0 {
		return upstream, body, nil
	}
	images := upstream.Data.Images
	changed := false
	for i := range images {
		if err := ctx.Err(); err != nil {
			return upstream, nil, err
		}
		image := &images[i]
		if ref := strings.TrimSpace(image.URL); ref != "" && !IsGeneratedImageURL(ref) {
			if resolved, ok := ResolveImageResultPath(task.PrivateData.SubmissionBaseURL, ref); ok {
				changed = changed || image.URL != resolved
				image.URL = resolved
			} else if _, _, err := DecodeGeneratedImageBase64Context(ctx, ref); err != nil {
				if ctx.Err() != nil {
					return upstream, nil, ctx.Err()
				}
				image.URL, changed = "", true
			}
		}
		if data := strings.TrimSpace(image.B64Json); data != "" {
			if _, _, err := DecodeGeneratedImageBase64Context(ctx, data); err != nil {
				if ctx.Err() != nil {
					return upstream, nil, ctx.Err()
				}
				image.B64Json, changed = "", true
			}
		}
		if strings.TrimSpace(image.URL) == "" && strings.TrimSpace(image.B64Json) == "" {
			changed = true
		}
	}
	if !changed {
		return upstream, body, nil
	}
	// Rebuild only changed lists, retaining provider extensions and exact numbers.
	var wire struct {
		Data struct {
			Images []map[string]json.RawMessage `json:"images"`
		} `json:"data"`
	}
	if err := common.Unmarshal(body, &wire); err != nil {
		return upstream, nil, err
	}
	if len(wire.Data.Images) != len(images) {
		return upstream, nil, errors.New("inconsistent image task list length")
	}
	kept := wire.Data.Images[:0]
	for i, image := range images {
		item := wire.Data.Images[i]
		if item == nil {
			continue
		}
		if strings.TrimSpace(image.URL) == "" {
			delete(item, "url")
		} else {
			item["url"], err = common.Marshal(image.URL)
			if err != nil {
				return upstream, nil, err
			}
		}
		if strings.TrimSpace(image.B64Json) == "" {
			delete(item, "b64_json")
		}
		if len(item["url"]) == 0 && len(item["b64_json"]) == 0 {
			continue
		}
		images[len(kept)] = image
		kept = append(kept, item)
	}
	upstream.Data.Images = images[:len(kept)]
	if len(kept) == 0 {
		upstream.State = "failed"
		upstream.ID = task.TaskID
		upstream.Usage = nil
		upstream.Error = map[string]any{"code": "invalid_image", "message": "image task returned no valid images"}
		data, err := common.Marshal(upstream)
		return upstream, data, err
	}
	data, err := sjson.SetBytes(body, "data.images", kept)
	return upstream, data, err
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
		return fmt.Errorf("get video task channel: %w", err)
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
		ChannelSetting:       cacheGetChannel.GetSetting(),
		ChannelOtherSettings: cacheGetChannel.GetOtherSettings(),
	}
	for _, taskId := range taskIds {
		task := taskM[taskId]
		if task == nil {
			continue
		}
		key, err := task.SubmissionKey(cacheGetChannel)
		if err != nil {
			logger.LogError(ctx, fmt.Sprintf("task %s: %v", taskId, err))
			continue
		}
		info.ApiKey = key
		info.ChannelSetting = task.SandReadSettings(cacheGetChannel)
		info.ChannelBaseUrl = task.VideoBaseURL(cacheGetChannel.GetBaseURL())
		adaptor.Init(info)
		if err := updateVideoSingleTask(ctx, adaptor, cacheGetChannel, taskId, taskM); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Failed to update video task %s: %s", taskId, err.Error()))
		}
		// sleep 1 second between each task to avoid hitting rate limits of upstream platforms
		time.Sleep(1 * time.Second)
	}
	return nil
}

// Kling channels return their native envelope both directly and through another gateway.
func IsKlingVideoPollingChannel(ch *model.Channel) bool {
	if ch.Type == constant.ChannelTypeKling {
		return true
	}
	protocol := ch.GetSetting().Protocol
	return ch.Type == constant.ChannelTypeConfigurable && protocol != nil && protocol.ProfileID == "kling-video"
}

func ValidateKlingVideoPoll(ch *model.Channel, task *model.Task, body []byte) error {
	id := task.GetUpstreamTaskID()
	turbo := task.Action == "kling-turbo"
	if ch.Type == constant.ChannelTypeKling {
		id, turbo = strings.CutPrefix(id, "k4:")
	}
	return relaycommon.ValidateKlingQueryReceipt(body, id, turbo)
}

func UsesNativeVideoReceipt(channelType int, upstreamTaskID string) bool {
	return channelType == constant.ChannelTypeGemini || channelType == constant.ChannelTypeVertexAi ||
		(channelType == constant.ChannelTypeMiniMax && strings.HasPrefix(upstreamTaskID, "h3:"))
}

// ReadVideoTaskResponse checks the original receipt before a caller can publish
// media, persist a provider state or settle the task.
func ReadVideoTaskResponse(reader io.Reader, channelType int, upstreamTaskID string) ([]byte, error) {
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	switch channelType {
	case constant.ChannelTypeVertexAi:
		err = taskcommon.ValidateVertexVideoReceipt(upstreamTaskID, body)
	case constant.ChannelTypeGemini:
		err = taskcommon.ValidateGeminiVideoReceipt(upstreamTaskID, body)
	case constant.ChannelTypeMiniMax:
		if expected, ok := strings.CutPrefix(upstreamTaskID, "h3:"); ok {
			err = taskcommon.ValidateH3VideoReceipt(expected, body)
		}
	}
	if err != nil {
		return nil, err
	}
	return body, nil
}

// Older workers could persist another task's query response and media URL.
// A create receipt can remain in Data after a foreground poll.
func StoredVideoReceiptMismatch(task *model.Task) bool {
	if len(task.Data) == 0 || task.PrivateData.AsyncImage {
		return false
	}
	id := task.GetUpstreamTaskID()
	switch string(task.Platform) {
	case strconv.Itoa(constant.ChannelTypeMiniMax):
		expected, h3 := strings.CutPrefix(id, "h3:")
		if !h3 {
			return false
		}
		if created := gjson.GetBytes(task.Data, "task_id"); created.Exists() && !gjson.GetBytes(task.Data, "task").Exists() && !gjson.GetBytes(task.Data, "status").Exists() {
			return created.Type != gjson.String || created.Str != expected
		}
		return taskcommon.ValidateH3VideoReceipt(expected, task.Data) != nil
	case strconv.Itoa(constant.ChannelTypeGemini):
		return taskcommon.ValidateGeminiVideoReceipt(id, task.Data) != nil
	default:
		return false
	}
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
	baseURL = task.VideoBaseURL(baseURL)
	settings := task.SandReadSettings(ch)
	sand := relaycommon.IsSandVideoProfile(task.PrivateData.MagiProfileID)
	if !task.MatchesTokenStackChannel(ch) {
		return fmt.Errorf("original TokenStack channel unavailable")
	}
	if sand && (ch.Type != constant.ChannelTypeConfigurable || settings.Protocol == nil || relaycommon.CanonicalTaskProfile(settings.Protocol.ProfileID) != task.PrivateData.MagiProfileID) {
		return fmt.Errorf("original Sand AI channel unavailable")
	}
	seedance := ch.Type == constant.ChannelTypeVolcEngine || ch.Type == constant.ChannelTypeDoubaoVideo ||
		(ch.Type == constant.ChannelTypeConfigurable && settings.Protocol != nil && relaycommon.IsSeedanceVideoProfile(settings.Protocol.ProfileID))
	if (seedance || sand) && (task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure) {
		return nil
	}
	key, err := task.SubmissionKey(ch)
	if err != nil {
		return err
	}
	resp, err := adaptor.FetchTask(baseURL, key, map[string]any{
		"task_id":         task.GetUpstreamTaskID(),
		"action":          task.Action,
		"sand_ark":        task.PrivateData.SandArk,
		"sand_query_path": task.PrivateData.SandQueryPath,
		"sand_account":    task.PrivateData.SandAccount,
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
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("upstream task query unavailable (HTTP %d)", resp.StatusCode)
	}
	responseBody, err := ReadVideoTaskResponse(resp.Body, ch.Type, task.GetUpstreamTaskID())
	if err != nil {
		return fmt.Errorf("read video task response for %s: %w", taskId, err)
	}

	logger.LogDebug(ctx, "updateVideoSingleTask response: %s", responseBody)

	snap := task.Snapshot()

	taskResult := &relaycommon.TaskInfo{}
	// try parse as New API response format
	var responseItems taskdto.TaskResponse[model.Task]
	if seedance || sand {
		if !gjson.ValidBytes(responseBody) {
			return errors.New("invalid upstream task query response")
		}
		if statusErr := relaycommon.ValidateSeedanceTaskStatusForAdaptor(adaptor, responseBody); statusErr != nil {
			return statusErr
		}
		taskResult, err = adaptor.ParseTaskResult(responseBody)
		if err != nil || taskResult == nil {
			return fmt.Errorf("invalid Seedance task response")
		}
		if err := task.ValidateVideoIdentity(adaptor, responseBody, taskResult); err != nil {
			return err
		}
		switch taskResult.Status {
		case model.TaskStatusSubmitted, model.TaskStatusQueued, model.TaskStatusInProgress, model.TaskStatusSuccess, model.TaskStatusFailure:
		default:
			return fmt.Errorf("unknown Seedance task status %q", taskResult.Status)
		}
	} else if IsKlingVideoPollingChannel(ch) {
		if err := ValidateKlingVideoPoll(ch, task, responseBody); err != nil {
			return err
		}
		if taskResult, err = adaptor.ParseTaskResult(responseBody); err != nil {
			return err
		}
	} else if !UsesNativeVideoReceipt(ch.Type, task.GetUpstreamTaskID()) && common.Unmarshal(responseBody, &responseItems) == nil && responseItems.IsSuccess() {
		logger.LogDebug(ctx, "updateVideoSingleTask parsed as new api response format: %+v", responseItems)
		t := responseItems.Data
		taskResult = taskInfoFromNewAPIResponse(&t)
		task.Data = t.Data
	} else if taskResult, err = adaptor.ParseTaskResult(responseBody); err != nil {
		return fmt.Errorf("parseTaskResult failed for task %s: %w", taskId, err)
	}

	if seedance || sand {
		task.Data = task.ApplyVideoIdentity(taskResult, responseBody)
	} else {
		task.Data = redactVideoResponseBody(responseBody)
	}

	logger.LogDebug(ctx, "updateVideoSingleTask taskResult: %+v", taskResult)

	now := time.Now().Unix()
	if taskResult == nil || taskResult.Status == "" {
		return fmt.Errorf("missing upstream status for task %s", taskId)
	}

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
		won, err := PersistVideoTaskResult(ctx, adaptor, task, snap.Status, taskResult)
		if err != nil {
			return err
		} else if !won {
			logger.LogWarn(ctx, fmt.Sprintf("Task %s CAS lost or no-op update, skip billing", task.TaskID))
		}
	} else if !snap.Equal(task.Snapshot()) {
		if won, err := task.UpdateWithStatus(snap.Status); err != nil || !won {
			return err
		}
	} else {
		// No changes, skip update
		logger.LogDebug(ctx, "No update needed for task %s", task.TaskID)
	}

	recordRunningPoll(ctx, task)
	return nil
}

func redactVideoResponseBody(body []byte) []byte {
	// Only rewrite the fields containing inline media. Provider task IDs,
	// output arrays and usage counters must keep their original JSON types.
	root := gjson.ParseBytes(body)
	if root.Get("object").Str == "interaction" {
		for i, step := range root.Get("steps").Array() {
			for j, media := range step.Get("content").Array() {
				kind := media.Get("type").Str
				if (kind == "video" || kind == "image") && media.Get("data").Exists() {
					body, _ = sjson.DeleteBytes(body, fmt.Sprintf("steps.%d.content.%d.data", i, j))
				}
			}
		}
	}
	resp := root.Get("response")
	if resp.Get("bytesBase64Encoded").Exists() {
		body, _ = sjson.DeleteBytes(body, "response.bytesBase64Encoded")
	}
	if video := resp.Get("video"); video.Type == gjson.String {
		if truncated := truncateBase64(video.Str); truncated != video.Str {
			body, _ = sjson.SetBytes(body, "response.video", truncated)
		}
	}
	for i, video := range resp.Get("videos").Array() {
		if video.Get("bytesBase64Encoded").Exists() {
			body, _ = sjson.DeleteBytes(body, fmt.Sprintf("response.videos.%d.bytesBase64Encoded", i))
		}
	}
	return body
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
	if a := videoTaskBillingAdjustment(ctx, adaptor, task, taskResult); a != nil {
		recalculateTaskQuota(ctx, task, a.quota, a.reason, a.other)
	}
}

// The polling worker and synchronous fetch share one terminal CAS. A failed
// account update rolls the success transition back so polling can retry.
func PersistVideoTaskResult(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, from model.TaskStatus, result *relaycommon.TaskInfo) (bool, error) {
	if from == model.TaskStatusSuccess || from == model.TaskStatusFailure || task.AwaitingBilling() {
		return false, nil
	}
	var a *videoTaskAdjustment
	if task.Status == model.TaskStatusSuccess {
		task.HideModeratedVideo()
		a = videoTaskBillingAdjustment(ctx, adaptor, task, result)
		if a == nil || a.quota < 0 || (!taskCostDeferred(task) && a.quota == task.Quota) ||
			(taskCostDeferred(task) && task.PrivateData.BillingContext.CostSettled) {
			return task.UpdateWithStatus(from)
		}
	} else {
		a = xaiVideoFailureFee(task)
		if a == nil {
			return PersistPolledTask(ctx, task, from)
		}
	}
	if taskIsSubscription(task) && a.quota > task.Quota {
		// Claim the delivery before trying a debit that the subscription cap
		// can reject. A stale timeout can no longer refund this reservation.
		pending := *task
		pending.PrivateData.PendingVideoSettlement = &model.VideoSettlement{
			Failed: task.Status == model.TaskStatusFailure, Quota: a.quota, Reason: a.reason, Other: a.other,
			Data: task.Data, ResultURL: task.PrivateData.ResultURL,
		}
		pending.Status, pending.Data, pending.PrivateData.ResultURL = model.TaskStatusInProgress, nil, ""
		pending.FailReason = ""
		pending.UpdatedAt = common.GetTimestamp()
		if pending.FinishTime == 0 {
			pending.FinishTime = pending.UpdatedAt
		}
		won, err := pending.UpdateWithStatus(from)
		if err != nil || !won {
			return won, err
		}
		*task = pending
		return finishPendingVideoSettlement(ctx, task)
	}
	return commitVideoAdjustment(ctx, task, from, a)
}

func RetryPendingVideoSettlement(ctx context.Context, task *model.Task) (bool, error) {
	won, err := task.ClaimVideoSettlementRetry(ctx)
	if err != nil || !won {
		return false, err
	}
	return finishPendingVideoSettlement(ctx, task)
}

func finishPendingVideoSettlement(ctx context.Context, task *model.Task) (bool, error) {
	plan := task.PrivateData.PendingVideoSettlement
	if plan == nil {
		return false, errors.New("missing video settlement")
	}
	delivered := *task
	delivered.Status, delivered.Progress, delivered.Data = model.TaskStatusSuccess, "100%", plan.Data
	delivered.PrivateData.PendingVideoSettlement, delivered.PrivateData.ResultURL = nil, plan.ResultURL
	delivered.HideModeratedVideo()
	var won bool
	var err error
	if plan.Failed && plan.Quota == 0 {
		delivered.Status, delivered.FailReason = model.TaskStatusFailure, plan.Reason
		won, err = refundTaskQuota(ctx, &delivered, task.Status, plan.Reason, false)
	} else {
		if plan.Failed {
			delivered.Status, delivered.FailReason = model.TaskStatusFailure, plan.Reason
		}
		quota := plan.Quota
		// A pre-upgrade settlement may have frozen the adaptor-multiplied
		// hold when the provider returned no usage. Actual quotes stay frozen.
		if bc := task.PrivateData.BillingContext; plan.Reason == videoReservedQuotaReason && bc != nil && bc.TieredBillingSnapshot != nil {
			quota = bc.TieredBillingSnapshot.EstimatedQuotaAfterGroup
		}
		won, err = commitVideoAdjustment(ctx, &delivered, task.Status, &videoTaskAdjustment{
			quota: quota, reason: plan.Reason, other: plan.Other,
		})
	}
	if won && err == nil {
		*task = delivered
	}
	return won, err
}

func commitVideoAdjustment(ctx context.Context, task *model.Task, from model.TaskStatus, a *videoTaskAdjustment) (bool, error) {
	delivered := *task
	delivered.Quota = a.quota
	params := videoAdjustmentLogParams(ctx, &delivered, task.Quota, a.reason, a.other)
	won, err := commitTerminalTaskAccounting(ctx, task, from, a.quota, false, params)
	if !errors.Is(err, model.ErrImageTaskSubscriptionDeleted) && !errors.Is(err, model.ErrImageTaskWalletDeleted) {
		return won, err
	}
	failed := *task
	failed.FailVideoBilling()
	won, err = refundTaskQuota(ctx, &failed, from, failed.FailReason, false)
	if won && err == nil {
		*task = failed
	}
	return won, err
}

const videoReservedQuotaReason = "任务完成，按预扣额度结算"

func videoTaskBillingAdjustment(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, taskResult *relaycommon.TaskInfo) *videoTaskAdjustment {
	bc := task.PrivateData.BillingContext
	if bc != nil && bc.TieredBillingSnapshot != nil {
		if a := tieredVideoTaskAdjustment(ctx, task, taskResult); a != nil {
			return a
		}
		// Use the original expression estimate when the provider supplies no
		// billable usage. This also settles outstanding older multiplied quotes.
		snap := bc.TieredBillingSnapshot
		return &videoTaskAdjustment{quota: snap.EstimatedQuotaAfterGroup, reason: "按表达式预估额度结算"}
	}
	if bc != nil && bc.PerCallBilling {
		logger.LogInfo(ctx, fmt.Sprintf("任务 %s 按次计费，跳过差额结算", task.TaskID))
		return nil
	}
	// 1. 优先让 adaptor 决定最终额度
	if adaptor != nil {
		if actualQuota := adaptor.AdjustBillingOnComplete(task, taskResult); actualQuota > 0 {
			return &videoTaskAdjustment{quota: actualQuota, reason: "adaptor计费调整"}
		}
	}
	// 2. 回退到 token 重算
	if taskResult.TotalTokens > 0 || taskResult.TokenUsageReported {
		return tokenVideoTaskAdjustment(task, max(taskResult.TotalTokens, taskResult.CompletionTokens+taskResult.PromptTokens))
	}
	// 3. 无调整，保持预扣额度
	return &videoTaskAdjustment{quota: task.Quota, reason: videoReservedQuotaReason}
}

// SettleTaskBillingOnComplete lets non-polling task fetch paths reuse the
// same terminal-state billing lifecycle as the async polling loop.
func SettleTaskBillingOnComplete(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, taskResult *relaycommon.TaskInfo) {
	settleTaskBillingOnComplete(ctx, adaptor, task, taskResult)
}

var taskPollCursor model.TaskPollCursor

// RunTaskPollingOnce runs one iteration of async task polling with context and progress reporting
func RunTaskPollingOnce(ctx context.Context, reportProgress func(processed, total int)) map[string]interface{} {
	summary, _ := RunTaskPollingOnceWithError(ctx, reportProgress)
	return summary
}

func RunTaskPollingOnceWithError(ctx context.Context, reportProgress func(processed, total int)) (map[string]interface{}, error) {
	return runTaskPollPage(ctx, &taskPollCursor, reportProgress)
}

func runTaskPollPage(ctx context.Context, cursor *model.TaskPollCursor, reportProgress func(processed, total int)) (map[string]interface{}, error) {
	if reportProgress == nil {
		reportProgress = func(int, int) {}
	}
	if err := RetryTaskSubmissionAccounting(ctx, 100); err != nil {
		logger.LogError(ctx, fmt.Sprintf("retry task submission accounting: %v", err))
	}
	channels := make(map[pollChannel]bool)
	processed, total := 0, 0
	checked := make(map[int64]checkedPoll)
	ctx = context.WithValue(ctx, pollCheckKey{}, checked)
	err := cursor.VisitPage(ctx, constant.TaskQueryLimit, func(page model.TaskPollPage) error {
		total = len(page)
		readErr := page.WalkSettlementsFirst(ctx, func(tasks []*model.Task) {
			pollTaskBatch(ctx, tasks, channels)
			processed += len(tasks)
			if ctx.Err() == nil && len(tasks) > 0 {
				reportProgress(processed, total)
			}
		})
		return errors.Join(readErr, sweepTimedOutTasks(ctx, page, checked))
	})
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("walk task polling page: %v", err))
		return map[string]interface{}{"total_tasks": total, "processed": processed, "cancelled": ctx.Err() != nil}, err
	}
	if total == 0 {
		return map[string]interface{}{"total_tasks": 0, "processed": 0}, nil
	}
	if processed < total {
		reportProgress(total, total)
	}
	processedChannels := 0
	for _, dispatched := range channels {
		if dispatched {
			processedChannels++
		}
	}
	return map[string]interface{}{"total_tasks": total, "processed_channels": processedChannels, "total_channels": len(channels)}, nil
}

type pollChannel struct {
	platform constant.TaskPlatform
	channel  int
	image    bool
}

func pollTaskBatch(ctx context.Context, allTasks []*model.Task, channels map[pollChannel]bool) {
	platformTask := make(map[constant.TaskPlatform][]*model.Task)
	imageTasks := make(map[int][]*model.Task)

	for i, t := range allTasks {
		if ctx.Err() != nil {
			return
		}
		allTasks[i] = nil
		if t.PrivateData.PendingVideoSettlement != nil {
			if _, err := RetryPendingVideoSettlement(ctx, t); err != nil {
				logger.LogError(ctx, fmt.Sprintf("retry video task settlement %s: %v", t.TaskID, err))
			}
			continue
		}
		if t.PrivateData.PendingImageSettlement != nil {
			if _, err := RetryImageSettlement(ctx, t); err != nil {
				logger.LogError(ctx, fmt.Sprintf("retry image task settlement %s: %v", t.TaskID, err))
			}
			continue
		}
		if t.Platform == model.SandBatchPlatform {
			if PollSandBatch != nil {
				if err := PollSandBatch(ctx, t); err != nil {
					logger.LogError(ctx, fmt.Sprintf("poll batch %s: %v", t.TaskID, err))
				}
			}
			continue
		}
		if IsImageAsyncTask(t) {
			if strings.TrimSpace(t.PrivateData.UpstreamTaskID) != "" {
				imageTasks[t.ChannelId] = append(imageTasks[t.ChannelId], t)
			}
			continue
		}
		platformTask[t.Platform] = append(platformTask[t.Platform], t)
	}

	for platform, tasks := range platformTask {
		if len(tasks) == 0 {
			continue
		}
		for _, tasks := range groupTasksForPolling(tasks) {
			taskChannelM := make(map[int][]string)
			taskM := make(map[string]*model.Task)
			nullTaskIds := make([]int64, 0)

			if ctx.Err() != nil {
				return
			}
			for _, task := range tasks {
				key := pollChannel{platform: platform, channel: task.ChannelId}
				if _, seen := channels[key]; !seen {
					channels[key] = false
				}
				upstreamID := task.GetUpstreamTaskID()
				if upstreamID == "" {
					nullTaskIds = append(nullTaskIds, task.ID)
					continue
				}
				for _, id := range taskPollingIDs(task) {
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
				channels[pollChannel{platform: platform, channel: channelID}] = true
			}
			dispatchPlatformUpdate(ctx, platform, taskChannelM, taskM)
		}
	}

	for channelID, tasks := range imageTasks {
		if ctx.Err() != nil {
			break
		}
		channels[pollChannel{channel: channelID, image: true}] = true
		if err := updateImageTasks(ctx, channelID, tasks); err != nil {
			logger.LogError(ctx, fmt.Sprintf("Channel #%d failed to update image async tasks: %s", channelID, err))
		}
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
			ids := taskPollingIDs(task)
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
