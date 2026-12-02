package service

import (
	"errors"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

const videoTaskLookupKey = "video_task_lookup"

type videoTaskLookup struct {
	userID int
	taskID string
	native bool
	task   *model.Task
}

// LookupVideoTask shares a single user-scoped task snapshot between model
// authorization and result handling. The cache lives only in this request.
func LookupVideoTask(c *gin.Context) (*model.Task, bool, error) {
	userID := c.GetInt("id")
	taskID := c.Param("task_id")
	if taskID == "" {
		taskID = c.GetString("task_id")
	}
	native := IsVolcengineVideoTaskQueryRequest(c)
	if raw, ok := c.Get(videoTaskLookupKey); ok {
		if cached, ok := raw.(videoTaskLookup); ok && cached.userID == userID && cached.taskID == taskID && cached.native == native {
			return cached.task, true, nil
		}
	}
	lookup := model.GetByTaskId
	if native {
		lookup = model.GetByTaskIDOrUpstreamID
	}
	task, exists, err := lookup(userID, taskID)
	if err != nil || !exists {
		return nil, false, err
	}
	c.Set(videoTaskLookupKey, videoTaskLookup{userID: userID, taskID: taskID, native: native, task: task})
	return task, true, nil
}

// CheckVideoTaskAccess runs before model authorization and before any polling.
func CheckVideoTaskAccess(c *gin.Context, task *model.Task) *dto.TaskError {
	profile := c.GetString("configurable_native_profile_id")
	if profile == relaycommon.OfficialMagiProfileID && (task == nil || task.PrivateData.MagiProfileID != profile) ||
		task != nil && !task.AllowsVideoToken(c.GetInt("token_id")) {
		return TaskErrorWrapperLocal(errors.New("generation not found"), "generation_not_found", http.StatusNotFound)
	}
	if task == nil {
		return TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
	}
	if task.PrivateData.MagiProfileID == relaycommon.OfficialMagiProfileID && profile != "" && profile != task.PrivateData.MagiProfileID {
		return TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusNotFound)
	}
	return nil
}

func IsVolcengineVideoTaskQueryRequest(c *gin.Context) bool {
	return c != nil && c.Request != nil && c.Request.URL != nil &&
		c.Request.Method == http.MethodGet && strings.HasPrefix(c.Request.URL.Path, "/api/v3/contents/generations/tasks/")
}
