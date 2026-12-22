package controller

import (
	"bytes"
	"context"

	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/system_setting"

	"github.com/gin-gonic/gin"
)

func UpdateMidjourneyTaskBulk() {
	for {
		time.Sleep(15 * time.Second)
		runMidjourneyTaskUpdateOnce(context.Background(), func(int, int) {})
	}
}

func checkMjTaskNeedUpdate(oldTask *model.Midjourney, newTask dto.MidjourneyDto) bool {
	if oldTask.Code != 1 {
		return true
	}
	if oldTask.Progress != newTask.Progress {
		return true
	}
	if oldTask.PromptEn != newTask.PromptEn {
		return true
	}
	if oldTask.State != newTask.State {
		return true
	}
	if oldTask.SubmitTime != newTask.SubmitTime {
		return true
	}
	if oldTask.StartTime != newTask.StartTime {
		return true
	}
	if oldTask.FinishTime != newTask.FinishTime {
		return true
	}
	if oldTask.ImageUrl != newTask.ImageUrl {
		return true
	}
	if oldTask.Status != newTask.Status {
		return true
	}
	if oldTask.FailReason != newTask.FailReason {
		return true
	}
	if oldTask.FinishTime != newTask.FinishTime {
		return true
	}
	if oldTask.Progress != "100%" && newTask.FailReason != "" {
		return true
	}
	// 检查 VideoUrl 是否需要更新
	if oldTask.VideoUrl != newTask.VideoUrl {
		return true
	}
	// 检查 VideoUrls 是否需要更新
	if newTask.VideoUrls != nil && len(newTask.VideoUrls) > 0 {
		newVideoUrlsStr, _ := common.Marshal(newTask.VideoUrls)
		if oldTask.VideoUrls != string(newVideoUrlsStr) {
			return true
		}
	} else if oldTask.VideoUrls != "" {
		// 如果新数据没有 VideoUrls 但旧数据有，需要更新（清空）
		return true
	}

	return false
}

func GetAllMidjourney(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)

	// 解析其他查询参数
	queryParams := model.TaskQueryParams{
		ChannelID:      c.Query("channel_id"),
		MjID:           c.Query("mj_id"),
		StartTimestamp: c.Query("start_timestamp"),
		EndTimestamp:   c.Query("end_timestamp"),
	}

	items := model.GetAllTasks(pageInfo.GetStartIdx(), pageInfo.GetPageSize(), queryParams)
	total := model.CountAllTasks(queryParams)

	if setting.MjForwardUrlEnabled {
		for i, midjourney := range items {
			midjourney.ImageUrl = system_setting.ServerAddress + "/mj/image/" + midjourney.MjId
			items[i] = midjourney
		}
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(items)
	common.ApiSuccess(c, pageInfo)
}

func GetUserMidjourney(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)

	userId := c.GetInt("id")

	queryParams := model.TaskQueryParams{
		MjID:           c.Query("mj_id"),
		StartTimestamp: c.Query("start_timestamp"),
		EndTimestamp:   c.Query("end_timestamp"),
	}

	items := model.GetAllUserTask(userId, pageInfo.GetStartIdx(), pageInfo.GetPageSize(), queryParams)
	total := model.CountAllUserTask(userId, queryParams)

	if setting.MjForwardUrlEnabled {
		for i, midjourney := range items {
			midjourney.ImageUrl = system_setting.ServerAddress + "/mj/image/" + midjourney.MjId
			items[i] = midjourney
		}
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(items)
	common.ApiSuccess(c, pageInfo)
}

// runMidjourneyTaskUpdateOnce runs one iteration of Midjourney task polling with context and progress reporting
func runMidjourneyTaskUpdateOnce(ctx context.Context, reportProgress func(processed, total int)) map[string]interface{} {
	tasks := model.GetAllUnFinishTasks()
	totalTasks := len(tasks)

	if totalTasks == 0 {
		return map[string]interface{}{
			"total_tasks": 0,
			"processed":   0,
		}
	}

	logger.LogInfo(ctx, fmt.Sprintf("检测到未完成的任务数有: %v", totalTasks))

	taskChannelM := make(map[int][]string)
	taskM := make(map[int]map[string][]*model.Midjourney)
	for _, task := range tasks {
		if task.MjId == "" {
			continue
		}
		byID := taskM[task.ChannelId]
		if byID == nil {
			byID = make(map[string][]*model.Midjourney)
			taskM[task.ChannelId] = byID
		}
		if len(byID[task.MjId]) == 0 {
			taskChannelM[task.ChannelId] = append(taskChannelM[task.ChannelId], task.MjId)
		}
		byID[task.MjId] = append(byID[task.MjId], task)
	}
	processedChannels := 0
	totalChannels := len(taskChannelM)
	updatedTasks := 0
	failedChannels := 0

	for channelId, taskIds := range taskChannelM {
		if ctx.Err() != nil {
			return map[string]interface{}{
				"total_tasks":        totalTasks,
				"processed_channels": processedChannels,
				"total_channels":     totalChannels,
				"updated_tasks":      updatedTasks,
				"cancelled":          true,
			}
		}

		logger.LogInfo(ctx, fmt.Sprintf("渠道 #%d 未完成的任务有: %d", channelId, len(taskIds)))

		midjourneyChannel, err := model.RequirePlatformChannel(model.CacheGetChannel(channelId))
		if err != nil || midjourneyChannel == nil || midjourneyChannel.BaseURL == nil {
			logger.LogError(ctx, fmt.Sprintf("Midjourney channel %d unavailable, retry later: %v", channelId, err))
			failedChannels++
			processedChannels++
			reportProgress(processedChannels, totalChannels)
			continue
		}

		requestUrl := fmt.Sprintf("%s/mj/task/list-by-condition", *midjourneyChannel.BaseURL)
		body, _ := common.Marshal(map[string]any{
			"ids": taskIds,
		})

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, requestUrl, bytes.NewBuffer(body))
		if err != nil {
			logger.LogError(ctx, fmt.Sprintf("NewRequest error: %v", err))
			failedChannels++
			processedChannels++
			reportProgress(processedChannels, totalChannels)
			continue
		}

		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("mj-api-secret", midjourneyChannel.Key)

		client := &http.Client{Timeout: 30 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			logger.LogError(ctx, fmt.Sprintf("HTTP request error: %v", err))
			failedChannels++
			processedChannels++
			reportProgress(processedChannels, totalChannels)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			logger.LogError(ctx, fmt.Sprintf("HTTP status error: %d", resp.StatusCode))
			failedChannels++
			processedChannels++
			reportProgress(processedChannels, totalChannels)
			continue
		}

		responseBody, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			logger.LogError(ctx, fmt.Sprintf("ReadAll error: %v", err))
			failedChannels++
			processedChannels++
			reportProgress(processedChannels, totalChannels)
			continue
		}

		var responseItems []dto.MidjourneyDto
		err = common.Unmarshal(responseBody, &responseItems)
		if err != nil {
			logger.LogError(ctx, fmt.Sprintf("Unmarshal error: %v", err))
			failedChannels++
			processedChannels++
			reportProgress(processedChannels, totalChannels)
			continue
		}

		// Conflicting statuses are not proof of failure. Keep these rows open.
		unique := make(map[string]dto.MidjourneyDto)
		conflict := make(map[string]bool)
		for _, item := range responseItems {
			if prev, ok := unique[item.MjId]; ok && prev.Status != item.Status {
				conflict[item.MjId] = true
			}
			unique[item.MjId] = item
		}
		for id, responseItem := range unique {
			if conflict[id] || responseItem.Status == "" || (responseItem.Progress == "100%" && responseItem.Status != "SUCCESS" && responseItem.Status != "FAILURE") {
				continue
			}
			for _, task := range taskM[channelId][id] {
				if !checkMjTaskNeedUpdate(task, responseItem) {
					continue
				}
				preStatus := task.Status
				task.Code = 1
				task.Progress = responseItem.Progress
				task.PromptEn = responseItem.PromptEn
				task.State = responseItem.State
				task.SubmitTime = responseItem.SubmitTime
				task.StartTime = responseItem.StartTime
				task.FinishTime = responseItem.FinishTime
				task.ImageUrl = responseItem.ImageUrl
				task.Status = responseItem.Status
				task.FailReason = responseItem.FailReason
				if responseItem.Properties != nil {
					propertiesStr, _ := common.Marshal(responseItem.Properties)
					task.Properties = string(propertiesStr)
				}
				if responseItem.Buttons != nil {
					buttonStr, _ := common.Marshal(responseItem.Buttons)
					task.Buttons = string(buttonStr)
				}
				task.VideoUrl = responseItem.VideoUrl

				if responseItem.VideoUrls != nil && len(responseItem.VideoUrls) > 0 {
					videoUrlsStr, err := common.Marshal(responseItem.VideoUrls)
					if err != nil {
						logger.LogError(ctx, fmt.Sprintf("序列化 VideoUrls 失败: %v", err))
						task.VideoUrls = "[]"
					} else {
						task.VideoUrls = string(videoUrlsStr)
					}
				} else {
					task.VideoUrls = ""
				}

				won, err := service.ApplyMidjourneyResult(ctx, task, preStatus)
				if err != nil {
					logger.LogError(ctx, fmt.Sprintf("Midjourney task %d: %v", task.Id, err))
				}
				if won {
					updatedTasks++
				}
			}
		}

		processedChannels++
		reportProgress(processedChannels, totalChannels)
	}

	return map[string]interface{}{
		"total_tasks":        totalTasks,
		"null_tasks_fixed":   0,
		"processed_channels": processedChannels,
		"total_channels":     totalChannels,
		"updated_tasks":      updatedTasks,
		"failed_channels":    failedChannels,
	}
}
