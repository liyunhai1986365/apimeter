package service

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

const videoTaskLookupKey = "video_task_lookup"

type videoTaskLookup struct {
	userID  int
	tokenID int
	taskID  string
	native  bool
	task    *model.Task
}

// LookupVideoTask shares a single user-scoped task snapshot between model
// authorization and result handling. The cache lives only in this request.
func LookupVideoTask(c *gin.Context) (*model.Task, bool, error) {
	userID := c.GetInt("id")
	taskID := c.Param("task_id")
	if taskID == "" {
		taskID = c.Param("video_id")
	}
	if taskID == "" {
		taskID = c.GetString("task_id")
	}
	native := IsVolcengineVideoTaskQueryRequest(c)
	tokenID := c.GetInt("token_id")
	if raw, ok := c.Get(videoTaskLookupKey); ok {
		if cached, ok := raw.(videoTaskLookup); ok && cached.userID == userID && cached.tokenID == tokenID && cached.taskID == taskID && cached.native == native {
			return cached.task, true, nil
		}
	}
	task, exists, err := FindVideoTask(userID, tokenID, taskID, native)
	if err != nil || !exists {
		return nil, false, err
	}
	c.Set(videoTaskLookupKey, videoTaskLookup{userID: userID, tokenID: tokenID, taskID: taskID, native: native, task: task})
	return task, true, nil
}

func numericVideoID(id string) bool {
	n, err := strconv.ParseInt(id, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == id
}

func FindVideoTask(userID, tokenID int, taskID string, native bool) (task *model.Task, found bool, err error) {
	// Batch tasks have a separate access contract and result representation.
	defer func() {
		if task != nil && task.Platform == model.SandBatchPlatform {
			task, found = nil, false
		}
	}()

	if numericVideoID(taskID) {
		return model.GetNumericVideoTask(userID, tokenID, taskID, native)
	}
	if native {
		return model.GetByTaskIDOrUpstreamID(userID, taskID)
	}
	return model.GetByTaskId(userID, taskID)
}

func VideoTaskLookupError(err error) *dto.TaskError {
	if errors.Is(err, model.ErrAmbiguousVideoTask) {
		return TaskErrorWrapperLocal(err, "ambiguous_task_id", http.StatusConflict)
	}
	return TaskErrorWrapper(err, "get_task_failed", http.StatusInternalServerError)
}

// CheckVideoTaskAccess runs before model authorization and before any polling.
func CheckVideoTaskAccess(c *gin.Context, task *model.Task) *dto.TaskError {
	profile := c.GetString("configurable_native_profile_id")
	if relaycommon.IsSandVideoProfile(profile) && (task == nil || !relaycommon.IsSandVideoProfile(task.PrivateData.MagiProfileID)) ||
		task != nil && !task.AllowsVideoToken(c.GetInt("token_id")) {
		return TaskErrorWrapperLocal(errors.New("generation not found"), "generation_not_found", http.StatusNotFound)
	}
	if task == nil && numericVideoID(c.Param("task_id")) {
		return TaskErrorWrapperLocal(errors.New("generation not found"), "generation_not_found", http.StatusNotFound)
	}
	if task == nil {
		return TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
	}
	if relaycommon.IsSandVideoProfile(task.PrivateData.MagiProfileID) && profile != "" && !relaycommon.IsSandVideoProfile(profile) && !IsVolcengineVideoTaskQueryRequest(c) {
		return TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusNotFound)
	}
	return nil
}

func IsVolcengineVideoTaskQueryRequest(c *gin.Context) bool {
	return c != nil && c.Request != nil && c.Request.URL != nil &&
		c.Request.Method == http.MethodGet && strings.HasPrefix(c.Request.URL.Path, "/api/v3/contents/generations/tasks/")
}

func VideoSettlementPendingError(c *gin.Context) *dto.TaskError {
	c.Header("Retry-After", strconv.Itoa(model.VideoSettlementRetrySeconds))
	return TaskErrorWrapperLocal(errors.New("video is awaiting billing settlement"), "task_settlement_pending", http.StatusServiceUnavailable)
}
