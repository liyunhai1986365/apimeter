package controller

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

const securityProofScopeImageHoldRecheck = "image.hold.recheck"

func GetImageHolds(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	page := common.GetPageQuery(c)
	f := model.ImageHoldFilter{Page: page.Page, PageSize: page.PageSize, TaskID: strings.TrimSpace(c.Query("task_id"))}
	for name, dst := range map[string]*int{"user_id": &f.UserID, "channel_id": &f.ChannelID} {
		if s := c.Query(name); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "无效的筛选条件"})
				return
			}
			*dst = n
		}
	}
	data, err := model.ListImageHolds(c.Request.Context(), f)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "读取未决预扣失败"})
		return
	}
	common.ApiSuccess(c, data)
}

func RecheckImageHold(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if c.GetInt("role") != common.RoleRootUser {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"success": false, "message": "需要超级管理员权限"})
		return
	}
	if !middleware.RequireSecurityProof(c, securityProofScopeImageHoldRecheck, []string{secureVerificationMethod2FA, secureVerificationMethodPasskey}) {
		return
	}
	var req struct {
		TaskID    string `json:"task_id"`
		Reason    string `json:"reason"`
		Confirmed bool   `json:"confirmed"`
	}
	var fields map[string]any
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	body, readErr := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
	if err != nil || id <= 0 || readErr != nil || common.Unmarshal(body, &req) != nil || common.Unmarshal(body, &fields) != nil ||
		len(fields) != 3 || fields["confirmed"] != true || fields["reason"] != req.Reason || fields["task_id"] != req.TaskID ||
		!req.Confirmed || strings.TrimSpace(req.TaskID) == "" || utf8.RuneCountInString(req.TaskID) > 191 || !service.ValidImageHoldReason(strings.TrimSpace(req.Reason)) {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "请确认任务并填写有效的核查原因"})
		return
	}
	data, err := service.RecheckImageHold(c.Request.Context(), c.GetInt("id"), id, req.TaskID, strings.TrimSpace(req.Reason))
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"success": false, "message": "核查中断或任务已变化，请刷新后核对审计和资金状态", "data": data})
		return
	}
	common.ApiSuccess(c, data)
}
