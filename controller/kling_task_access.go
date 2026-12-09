package controller

import (
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func klingExternalTaskID(c *gin.Context) string {
	var raw json.RawMessage
	if err := common.UnmarshalBodyReusable(c, &raw); err != nil {
		return ""
	}
	for _, path := range []string{"options.external_task_id", "external_task_id", "metadata.external_task_id"} {
		if field := gjson.GetBytes(raw, path); field.Type == gjson.String {
			return field.Str
		}
	}
	return ""
}

func klingTaskHandles(values []string) []string {
	var ids []string
	for _, value := range values {
		for _, id := range strings.Split(value, ",") {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func serveKlingReadEndpoint(c *gin.Context, profileID, resourceID string) bool {
	// Public Kling task reads share a prefix, including the POST cursor.
	if profileID == "" && !strings.HasPrefix(c.Request.URL.Path, "/kling/") || profileID != "" && profileID != "kling-video" {
		return false
	}
	profile, ok := configurable.GetProfile("kling-video")
	if !ok {
		return false
	}
	var resource *configurable.ResourceConfig
	if resourceID != "" && profileID != "" {
		resource, ok = profile.ResourceByID(resourceID)
	} else {
		resource, ok = profile.ResourceForEndpoint(c.Request.Method, c.Request.URL.Path)
	}
	if !ok {
		return false
	}
	action := profile.NativeTaskReadAction(resource)
	if action == "" {
		return false
	}
	serveKlingTaskLookup(c, profile, resource, action)
	return true
}

func klingLookupChannels(c *gin.Context, resource *configurable.ResourceConfig, q *model.KlingTaskQuery) ([]model.KlingTaskChannel, error) {
	var pinnedID int
	raw, pinned := common.GetContextKey(c, constant.ContextKeyTokenSpecificChannelId)
	q.PinnedChannel = pinned
	if pinned {
		var err error
		if pinnedID, err = parseSpecificChannelID(raw); err != nil {
			return nil, err
		}
	}
	channels, err := q.Channels(c.Request.Context(), pinnedID)
	if err != nil {
		return nil, err
	}
	selected := channels[:0]
	seen := make(map[int]bool)
	q.ChannelsByGroup = make(map[string][]int)
	for i := range channels {
		row := &channels[i]
		if !configurableResourceChannelMatches(&row.Channel, "kling-video", resource.ID, row.AccessGroup) {
			continue
		}
		q.ChannelsByGroup[row.AccessGroup] = append(q.ChannelsByGroup[row.AccessGroup], row.Id)
		if !seen[row.Id] {
			seen[row.Id] = true
			q.ChannelIDs = append(q.ChannelIDs, row.Id)
		}
		if pinned {
			row.AccessGroup = pinnedResourceGroup(&row.Channel, q.Groups)
		}
		selected = append(selected, *row)
	}
	if len(selected) == 0 {
		return nil, errors.New("no available configurable channel for Kling task lookup")
	}
	// Channels() already ordered priorities within each group.
	slices.SortStableFunc(selected, func(a, b model.KlingTaskChannel) int {
		return slices.Index(q.Groups, a.AccessGroup) - slices.Index(q.Groups, b.AccessGroup)
	})
	return selected, nil
}

func klingItemID(item gjson.Result) string {
	for _, name := range []string{"task_id", "id"} {
		value := item.Get(name)
		switch value.Type {
		case gjson.String:
			return value.Str
		case gjson.Number:
			return value.Raw
		}
	}
	return ""
}

// The saved provider object is authoritative only after local settlement.
// A turbo poll may return an array, including unrelated provider objects.
func klingTaskItem(task *model.Task, turbo bool) json.RawMessage {
	id := task.GetUpstreamTaskID()
	data := gjson.GetBytes(task.Data, "data")
	if task.Status == model.TaskStatusSuccess {
		items := []gjson.Result{data}
		if data.IsArray() {
			items = data.Array()
		}
		for _, item := range items {
			if item.IsObject() && klingItemID(item) == id {
				return json.RawMessage(item.Raw)
			}
		}
	}
	idField, statusField := "task_id", "task_status"
	if turbo {
		idField, statusField = "id", "status"
	}
	status := "submitted"
	switch task.Status {
	case model.TaskStatusInProgress:
		status = "processing"
	case model.TaskStatusFailure:
		status = "failed"
	case model.TaskStatusSuccess:
		status = "succeed"
		if turbo {
			status = "succeeded"
		}
	}
	item := gin.H{idField: id, statusField: status}
	if turbo {
		item["create_time"], item["update_time"] = task.CreatedAt*1000, task.UpdatedAt*1000
		if task.PrivateData.KlingCreatedMillis > 0 {
			item["create_time"] = task.PrivateData.KlingCreatedMillis
		}
		if alias := task.PrivateData.KlingExternalID; alias != "" {
			item["external_id"] = alias
		}
	} else {
		item["created_at"], item["updated_at"] = task.CreatedAt*1000, task.UpdatedAt*1000
		if alias := task.PrivateData.KlingExternalID; alias != "" {
			item["task_info"] = gin.H{"external_task_id": alias}
		}
	}
	if task.Status == model.TaskStatusFailure {
		messageField := "task_status_msg"
		if turbo {
			messageField = "message"
		}
		item[messageField] = task.FailReason
	}
	if task.Status == model.TaskStatusSuccess && task.PrivateData.ResultURL != "" {
		if turbo {
			item["outputs"] = []gin.H{{"type": "video", "url": task.PrivateData.ResultURL}}
		} else {
			item["task_result"] = gin.H{"videos": []gin.H{{"url": task.PrivateData.ResultURL}}}
		}
	}
	raw, _ := common.Marshal(item)
	return raw
}

func setKlingTaskMetadata(c *gin.Context, task *model.Task, body []byte) {
	task.PrivateData.KlingExternalID = klingExternalTaskID(c)
	task.PrivateData.KlingCreatedMillis = time.Now().UnixMilli()
	for _, path := range []string{"data.create_time", "data.created_at"} {
		if timestamp := gjson.GetBytes(body, path).Int(); timestamp > 0 {
			task.PrivateData.KlingCreatedMillis = timestamp
			break
		}
	}
}

type klingCursor struct {
	User     int                `json:"u"`
	Token    int                `json:"t"`
	Start    int64              `json:"s"`
	End      int64              `json:"e"`
	Before   int64              `json:"b"`
	Statuses []model.TaskStatus `json:"states"`
}

type klingCursorRequest struct {
	Start   json.Number `json:"start_time"`
	End     json.Number `json:"end_time"`
	Cursor  string      `json:"cursor"`
	Limit   *int        `json:"limit"`
	Filters []struct {
		Key    string   `json:"key"`
		Values []string `json:"values"`
	} `json:"filters"`
}

func klingCursorSignature(c *gin.Context, encoded string) string {
	// A token-scoped signature remains verifiable on every gateway replica.
	return common.GenerateHMACWithKey([]byte(common.GetContextKeyString(c, constant.ContextKeyTokenKey)), "kling-tasks:"+encoded)
}

func klingCursorPage(c *gin.Context, q *model.KlingTaskQuery) (klingCursor, error) {
	var req klingCursorRequest
	if c.Request.ContentLength != 0 {
		if err := common.UnmarshalBodyReusable(c, &req); err != nil {
			return klingCursor{}, err
		}
	}
	q.Limit = 100
	if req.Limit != nil {
		q.Limit = *req.Limit
	}
	if q.Limit < 1 || q.Limit > 500 {
		return klingCursor{}, errors.New("limit must be between 1 and 500")
	}
	cursor := klingCursor{User: q.UserID, Token: c.GetInt("token_id"), End: time.Now().UnixMilli()}
	switch {
	case req.Cursor != "":
		encoded, signature, ok := strings.Cut(req.Cursor, ".")
		if !ok || len(encoded) > 5500 || !hmac.Equal([]byte(signature), []byte(klingCursorSignature(c, encoded))) {
			return cursor, errors.New("invalid task cursor")
		}
		raw, err := base64.RawURLEncoding.DecodeString(encoded)
		if err != nil || len(raw) > 4096 || common.Unmarshal(raw, &cursor) != nil || cursor.User != q.UserID || cursor.Token != c.GetInt("token_id") || cursor.Before <= 0 {
			return cursor, errors.New("invalid task cursor")
		}
	default:
		var err error
		if req.End != "" {
			cursor.End, err = req.End.Int64()
			if err != nil {
				return cursor, errors.New("invalid end_time")
			}
		}
		cursor.Start = max(int64(0), cursor.End-int64(30*24*time.Hour/time.Millisecond))
		if req.Start != "" {
			cursor.Start, err = req.Start.Int64()
			if err != nil {
				return cursor, errors.New("invalid start_time")
			}
		}
	}
	if cursor.Start < 0 || cursor.End <= cursor.Start {
		return cursor, errors.New("invalid task time range")
	}
	for _, filter := range req.Filters {
		switch filter.Key {
		case "product_type":
			if len(filter.Values) > 0 && !slices.Contains(filter.Values, "video") {
				q.Statuses = []model.TaskStatus{}
				return cursor, nil
			}
		case "status":
			if len(filter.Values) == 0 {
				continue
			}
			cursor.Statuses = []model.TaskStatus{}
			for _, v := range filter.Values {
				switch v {
				case "submitted":
					cursor.Statuses = append(cursor.Statuses, model.TaskStatusNotStart, model.TaskStatusSubmitted, model.TaskStatusQueued)
				case "processing":
					cursor.Statuses = append(cursor.Statuses, model.TaskStatusInProgress)
				case "succeeded":
					cursor.Statuses = append(cursor.Statuses, model.TaskStatusSuccess)
				case "failed":
					cursor.Statuses = append(cursor.Statuses, model.TaskStatusFailure)
				default:
					return cursor, errors.New("invalid task status")
				}
			}
		default:
			return cursor, errors.New("unsupported task filter")
		}
	}
	q.StartMillis, q.EndMillis, q.BeforeID, q.Statuses = cursor.Start, cursor.End, cursor.Before, cursor.Statuses
	return cursor, nil
}

func serveKlingTaskLookup(c *gin.Context, profile *configurable.Profile, resource *configurable.ResourceConfig, action string) {
	q := model.KlingTaskQuery{UserID: c.GetInt("id"), Action: action, Groups: service.ResourceRoutingGroups(c), Model: configurableResourceRequestModel(c, resource)}
	if q.Model != "" && !authorizeConfigurableResourceModel(c, resource) {
		return
	}
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		allowed, _ := common.GetContextKeyType[map[string]bool](c, constant.ContextKeyTokenModelLimit)
		q.AllowedModels = make([]string, 0, len(allowed))
		for name := range allowed {
			if name != "" {
				q.AllowedModels = append(q.AllowedModels, name)
			}
		}
	}
	var cursor klingCursor
	var err error
	detail := strings.HasSuffix(resource.Public.Path, "/{id}")
	switch {
	case detail:
		q.IDs = []string{c.Param("id")}
		q.ExternalIDs = q.IDs
		q.Limit = 2
	case resource.ID == "turbo_tasks_query":
		query := c.Request.URL.Query()
		q.IDs, q.ExternalIDs = klingTaskHandles(query["task_ids"]), klingTaskHandles(query["external_task_ids"])
		if (len(q.IDs) == 0) == (len(q.ExternalIDs) == 0) || len(q.IDs)+len(q.ExternalIDs) > 500 {
			err = errors.New("provide either task_ids or external_task_ids, up to 500 IDs")
		}
		q.Limit = 500
	case resource.ID == "turbo_tasks_cursor":
		cursor, err = klingCursorPage(c, &q)
	default:
		page, e := strconv.Atoi(c.DefaultQuery("pageNum", "1"))
		size, e2 := strconv.Atoi(c.DefaultQuery("pageSize", "30"))
		if e != nil || e2 != nil || page < 1 || page > 1000 || size < 1 || size > 500 {
			err = errors.New("invalid task page")
		}
		q.Offset, q.Limit = (page-1)*size, size
	}
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}
	channels, err := klingLookupChannels(c, resource, &q)
	if err != nil {
		apiErr := types.NewErrorWithStatusCode(err, types.ErrorCodeGetChannelFailed, http.StatusServiceUnavailable)
		c.JSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
		return
	}
	size := q.Limit
	if resource.ID == "turbo_tasks_cursor" {
		q.Limit++
	}
	rows, err := q.Find(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"message": "task lookup failed"})
		return
	}
	more := len(rows) > size
	if more {
		rows = rows[:size]
	}
	items := make([]json.RawMessage, 0, len(rows))
	for i := range rows {
		items = append(items, klingTaskItem(&rows[i], action == "kling-turbo"))
	}
	var data any = items
	if detail {
		if len(items) == 0 {
			c.JSON(http.StatusNotFound, gin.H{"message": "task not found"})
			return
		}
		if len(items) > 1 {
			c.JSON(http.StatusConflict, gin.H{"message": "ambiguous task ID"})
			return
		}
		data = items[0]
	} else if resource.ID == "turbo_tasks_cursor" {
		next := ""
		if more {
			cursor.Before = rows[len(rows)-1].ID
			raw, _ := common.Marshal(cursor)
			encoded := base64.RawURLEncoding.EncodeToString(raw)
			next = encoded + "." + klingCursorSignature(c, encoded)
		}
		data = gin.H{"result": items, "count": len(items), "next_cursor": next, "has_more": more}
	}
	selected := &channels[0]
	taskID := ""
	if detail {
		taskID = rows[0].TaskID
		for i := range channels {
			if channels[i].Id == rows[0].ChannelId {
				selected = &channels[i]
				break
			}
		}
	}
	service.SetResourceRoutingGroup(c, selected.AccessGroup)
	if apiErr := middleware.SetupContextForSelectedChannelWithIndependentAuth(c, &selected.Channel, q.Model); apiErr != nil {
		c.JSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
		return
	}
	info, apiErr := beginConfigurableResourceBilling(c, profile, resource, q.Model, nil)
	if apiErr != nil {
		service.RecordFinalLocalRelayError(c, apiErr)
		c.JSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
		return
	}
	if info != nil && info.Billing != nil {
		defer info.Billing.Refund(c)
	}
	if info != nil {
		if err := service.SettleResourceConsumption(c, info, taskID); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"message": "task query billing failed"})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "message": "SUCCEED", "request_id": c.GetString(common.RequestIdKey), "data": data})
}
