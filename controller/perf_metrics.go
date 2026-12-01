package controller

import (
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/service"
	agentservice "github.com/QuantumNous/new-api/service/agent"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

func GetPerfMetricsSummary(c *gin.Context) {
	groups, err := getVisiblePerfMetricGroups(c)
	if err != nil {
		pricingVisibilityError(c, err)
		return
	}
	getPerfMetricsSummary(c, groups)
}

func GetDashboardPerfMetricsSummary(c *gin.Context) {
	getPerfMetricsSummary(c, append(lo.Keys(ratio_setting.GetGroupRatioCopy()), "auto"))
}

func getPerfMetricsSummary(c *gin.Context, groups []string) {
	hours := 24
	if rawHours := c.Query("hours"); rawHours != "" {
		if parsed, err := strconv.Atoi(rawHours); err == nil {
			hours = parsed
		}
	}

	result, err := perfmetrics.QuerySummaryAll(hours, groups)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    result,
	})
}

func GetPerfMetricsGroups(c *gin.Context) {
	hours := 24
	if rawHours := c.Query("hours"); rawHours != "" {
		if parsed, err := strconv.Atoi(rawHours); err == nil {
			hours = parsed
		}
	}

	groups, err := getVisiblePerfMetricGroups(c)
	if err != nil {
		pricingVisibilityError(c, err)
		return
	}
	result, err := perfmetrics.QueryGroupSummary(hours, groups)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    result,
	})
}

func GetPerfMetrics(c *gin.Context) {
	modelName := c.Query("model")
	if modelName == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "model is required",
		})
		return
	}

	hours := 24
	if rawHours := c.Query("hours"); rawHours != "" {
		if parsed, err := strconv.Atoi(rawHours); err == nil {
			hours = parsed
		}
	}

	groups, err := getVisiblePerfMetricGroups(c)
	if err != nil {
		pricingVisibilityError(c, err)
		return
	}
	result, err := perfmetrics.Query(perfmetrics.QueryParams{
		Model:         modelName,
		Group:         c.Query("group"),
		Hours:         hours,
		AllowedGroups: groups,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    result,
	})
}

func getVisiblePerfMetricGroups(c *gin.Context) ([]string, error) {
	groupSet := map[string]struct{}{}
	userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	userID := c.GetInt("id")

	if agentCtx, ok := common.GetContextKeyType[*types.AgentContext](c, constant.ContextKeyAgentContext); ok && agentCtx != nil {
		agentUserGroup, memberID, err := agentPricingViewer(c, agentCtx)
		if err != nil {
			return nil, err
		}
		userID = memberID
		for _, group := range agentservice.VisibleGroupsForUser(agentCtx, agentUserGroup) {
			if group.Available {
				groupSet[group.GroupName] = struct{}{}
			}
		}
	} else {
		for group := range service.GetUserUsableGroups(userGroup) {
			if group == "auto" || ratio_setting.ContainsGroupRatio(group) {
				groupSet[group] = struct{}{}
			}
		}
	}

	if userID > 0 {
		owned, err := model.ListUserOwnedProviderGroups(userID)
		if err != nil {
			return nil, err
		}
		for _, group := range owned {
			groupSet[group] = struct{}{}
		}
	}

	groups := make([]string, 0, len(groupSet))
	for group := range groupSet {
		groups = append(groups, group)
	}
	return groups, nil
}
