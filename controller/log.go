package controller

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
)

func parseLogQueryInt(value string) int {
	value = strings.TrimSpace(value)
	value = strings.Trim(value, `"'`)
	if value == "" {
		return 0
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0
	}
	return parsed
}

func isLogCursorQuery(c *gin.Context) bool {
	return c.Query("cursor_mode") == "1"
}

func logCursorPage(pageInfo *common.PageInfo, logs []*model.Log, nextCursor int, hasMore bool) gin.H {
	return gin.H{
		"items":       logs,
		"page":        pageInfo.GetPage(),
		"page_size":   pageInfo.GetPageSize(),
		"has_more":    hasMore,
		"next_cursor": nextCursor,
	}
}

func GetAllLogs(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)
	logType, _ := strconv.Atoi(c.Query("type"))
	startTimestamp, _ := strconv.ParseInt(c.Query("start_timestamp"), 10, 64)
	endTimestamp, _ := strconv.ParseInt(c.Query("end_timestamp"), 10, 64)
	username := c.Query("username")
	tokenName := c.Query("token_name")
	workspaceName := c.Query("workspace_name")
	modelName := c.Query("model_name")
	channel := parseLogQueryInt(c.Query("channel"))
	group := c.Query("group")
	requestId := c.Query("request_id")
	upstreamRequestId := c.Query("upstream_request_id")
	if isLogCursorQuery(c) {
		cursor := parseLogQueryInt(c.Query("cursor"))
		logs, nextCursor, hasMore, err := model.GetAllLogsByCursor(logType, startTimestamp, endTimestamp, modelName, username, tokenName, cursor, pageInfo.GetPageSize(), channel, group, requestId, upstreamRequestId, workspaceName)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		if c.GetInt("role") < common.RoleRootUser {
			model.StripChannelCostFieldsFromLogs(logs)
		}
		common.ApiSuccess(c, logCursorPage(pageInfo, logs, nextCursor, hasMore))
		return
	}
	logs, total, err := model.GetAllLogs(logType, startTimestamp, endTimestamp, modelName, username, tokenName, pageInfo.GetStartIdx(), pageInfo.GetPageSize(), channel, group, requestId, upstreamRequestId, workspaceName)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if c.GetInt("role") < common.RoleRootUser {
		model.StripChannelCostFieldsFromLogs(logs)
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(logs)
	common.ApiSuccess(c, pageInfo)
	return
}

func GetUserLogs(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)
	scope, err := workspaceAccessScope(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	logType, _ := strconv.Atoi(c.Query("type"))
	startTimestamp, _ := strconv.ParseInt(c.Query("start_timestamp"), 10, 64)
	endTimestamp, _ := strconv.ParseInt(c.Query("end_timestamp"), 10, 64)
	tokenName := c.Query("token_name")
	workspaceName := c.Query("workspace_name")
	modelName := c.Query("model_name")
	group := c.Query("group")
	requestId := c.Query("request_id")
	upstreamRequestId := c.Query("upstream_request_id")
	if isLogCursorQuery(c) {
		cursor := parseLogQueryInt(c.Query("cursor"))
		logs, nextCursor, hasMore, err := model.GetUserLogsByCursor(scope.OwnerUserId, logType, startTimestamp, endTimestamp, modelName, tokenName, cursor, pageInfo.GetPageSize(), group, requestId, upstreamRequestId, workspaceName, scope.WorkspaceFilter())
		if err != nil {
			common.ApiError(c, err)
			return
		}
		if scope.IsSubaccount {
			model.StripChannelCostFieldsFromLogs(logs)
		}
		common.ApiSuccess(c, logCursorPage(pageInfo, logs, nextCursor, hasMore))
		return
	}
	logs, total, err := model.GetUserLogs(scope.OwnerUserId, logType, startTimestamp, endTimestamp, modelName, tokenName, pageInfo.GetStartIdx(), pageInfo.GetPageSize(), group, requestId, upstreamRequestId, workspaceName, scope.WorkspaceFilter())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if scope.IsSubaccount {
		model.StripChannelCostFieldsFromLogs(logs)
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(logs)
	common.ApiSuccess(c, pageInfo)
	return
}

// Deprecated: SearchAllLogs 已废弃，前端未使用该接口。
func SearchAllLogs(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"success": false,
		"message": "该接口已废弃",
	})
}

// Deprecated: SearchUserLogs 已废弃，前端未使用该接口。
func SearchUserLogs(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"success": false,
		"message": "该接口已废弃",
	})
}

func GetLogByKey(c *gin.Context) {
	tokenId := c.GetInt("token_id")
	if tokenId == 0 {
		c.JSON(200, gin.H{
			"success": false,
			"message": "无效的令牌",
		})
		return
	}
	logs, err := model.GetLogByTokenId(tokenId)
	if err != nil {
		c.JSON(200, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	c.JSON(200, gin.H{
		"success": true,
		"message": "",
		"data":    logs,
	})
}

// Statistics cover all matching rows. p and page_size only paginate the list.
// Parse errors must not turn a filtered request into an unrestricted scan.
func parseLogStatFilter(c *gin.Context) (model.LogStatFilter, error) {
	var f model.LogStatFilter
	v, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		return f, errors.New("日志统计查询参数无效")
	}
	for _, key := range []string{"request_id", "upstream_request_id", "start_timestamp", "end_timestamp", "type", "channel", "username", "model_name", "token_name", "workspace_name", "group"} {
		if len(v[key]) > 1 {
			return f, errors.New("日志统计查询参数重复: " + key)
		}
	}
	f.RequestID = v.Get("request_id")
	f.UpstreamRequestID = v.Get("upstream_request_id")
	if (v.Has("request_id") && strings.TrimSpace(f.RequestID) == "") ||
		(v.Has("upstream_request_id") && strings.TrimSpace(f.UpstreamRequestID) == "") {
		return f, errors.New("请求 ID 不能为空")
	}
	f.TokenName = v.Get("token_name")
	f.Workspace = v.Get("workspace_name")
	f.Username = v.Get("username")
	f.ModelName = v.Get("model_name")
	f.Group = v.Get("group")
	if raw := v.Get("type"); raw != "" {
		f.LogType, err = strconv.Atoi(raw)
		if err != nil || f.LogType < 0 {
			return f, errors.New("日志类型无效")
		}
	}
	if raw := v.Get("channel"); raw != "" {
		f.Channel, err = strconv.Atoi(strings.Trim(strings.TrimSpace(raw), `"'`))
		if err != nil || f.Channel < 0 {
			return f, errors.New("渠道 ID 无效")
		}
	}
	if v.Has("start_timestamp") {
		f.StartTimestamp, err = strconv.ParseInt(v.Get("start_timestamp"), 10, 64)
		if err != nil || f.StartTimestamp < 0 {
			return f, errors.New("日志统计开始时间无效")
		}
	}
	if v.Has("end_timestamp") {
		f.EndTimestamp, err = strconv.ParseInt(v.Get("end_timestamp"), 10, 64)
		if err != nil || f.EndTimestamp < 0 || (f.EndTimestamp != 0 && f.EndTimestamp < f.StartTimestamp) {
			return f, errors.New("日志统计结束时间无效")
		}
	}
	return f, nil
}

// Keep dashboard lifetime totals available. Bound concurrent open-ended or
// multi-day scans across all three endpoints, without queueing unlimited callers.
var (
	largeLogStatSlots   = make(chan struct{}, 2)
	largeLogStatWaiters = make(chan struct{}, 8)
	errLogStatBusy      = errors.New("日志统计查询繁忙，请稍后重试")
)

func acquireLogStatSlot(ctx context.Context, f model.LogStatFilter) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.RequestID != "" || f.UpstreamRequestID != "" ||
		(f.StartTimestamp > 0 && f.EndTimestamp > 0 && f.EndTimestamp-f.StartTimestamp <= 86400) {
		return func() {}, nil
	}
	release := func() { <-largeLogStatSlots }
	select {
	case largeLogStatSlots <- struct{}{}:
		return release, nil
	default:
	}
	select {
	case largeLogStatWaiters <- struct{}{}:
		defer func() { <-largeLogStatWaiters }()
	default:
		return nil, errLogStatBusy
	}
	select {
	case largeLogStatSlots <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(2 * time.Second):
		return nil, errLogStatBusy
	}
}

func beginLogStat(c *gin.Context) (model.LogStatFilter, func(), error) {
	f, err := parseLogStatFilter(c)
	if err != nil {
		return f, nil, err
	}
	release, err := acquireLogStatSlot(c.Request.Context(), f)
	return f, release, err
}

func GetLogsStat(c *gin.Context) {
	f, release, err := beginLogStat(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	defer release()
	stat, err := f.SumUsedQuota(c.Request.Context())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, buildLogsStatData(stat, c.GetInt("role")))
}

func GetLogsModelProfitStats(c *gin.Context) {
	f, release, err := beginLogStat(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	defer release()
	stat, err := f.SumModelProfitStats(c.Request.Context())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, stat)
}

func buildLogsStatData(stat model.Stat, role int) gin.H {
	data := gin.H{
		"quota": stat.Quota,
		"rpm":   stat.Rpm,
		"tpm":   stat.Tpm,
	}
	if role >= common.RoleRootUser {
		data["base_quota"] = stat.BaseQuota
		data["cost_quota"] = stat.CostQuota
		data["profit_quota"] = stat.ProfitQuota
	}
	return data
}

func GetLogsSelfStat(c *gin.Context) {
	scope, err := workspaceAccessScope(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if scope.OwnerUserId <= 0 {
		common.ApiError(c, ErrWorkspaceScopeMissing)
		return
	}
	f, release, err := beginLogStat(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	defer release()
	f.Username = ""
	f.OwnerUserID = scope.OwnerUserId
	f.AllowedWorkspaceIDs = scope.WorkspaceFilter()
	stat, err := f.SumUsedQuota(c.Request.Context())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, buildLogsStatData(stat, common.RoleCommonUser))
}

func DeleteHistoryLogs(c *gin.Context) {
	targetTimestamp, _ := strconv.ParseInt(c.Query("target_timestamp"), 10, 64)
	if targetTimestamp == 0 {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"message": "target timestamp is required",
		})
		return
	}
	count, err := model.DeleteOldLog(c.Request.Context(), targetTimestamp, 100)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    count,
	})
	return
}
