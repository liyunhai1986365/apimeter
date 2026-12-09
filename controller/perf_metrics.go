package controller

import (
	"net/http"
	"sort"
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
	groups, err := getVisiblePerfMetricGroups(c, "")
	if err != nil {
		pricingVisibilityError(c, err)
		return
	}
	getPerfMetricsSummary(c, lo.Keys(groups))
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

	groups, err := getVisiblePerfMetricGroups(c, "")
	if err != nil {
		pricingVisibilityError(c, err)
		return
	}
	result, err := queryVisibleGroupSummary(hours, groups)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}

func queryVisibleGroupSummary(hours int, groups map[string][]string) (perfmetrics.GroupSummaryResult, error) {
	result, err := perfmetrics.QueryGroupSummary(hours, lo.Keys(groups))
	if err != nil {
		return result, err
	}
	public := make([]perfmetrics.GroupSummary, 0, len(result.Groups))
	for _, row := range result.Groups {
		for _, alias := range groups[row.Group] {
			row.Group = alias
			public = append(public, row)
		}
	}
	sort.Slice(public, func(i, j int) bool {
		if public[i].RequestCount != public[j].RequestCount {
			return public[i].RequestCount > public[j].RequestCount
		}
		return public[i].Group < public[j].Group
	})
	result.Groups = public
	return result, nil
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

	groups, err := getVisiblePerfMetricGroups(c, c.Query("group"))
	if err != nil {
		pricingVisibilityError(c, err)
		return
	}
	result, err := perfmetrics.Query(perfmetrics.QueryParams{
		Model:         modelName,
		Hours:         hours,
		AllowedGroups: lo.Keys(groups),
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	public := make([]perfmetrics.GroupResult, 0, len(result.Groups))
	for _, row := range result.Groups {
		for _, alias := range groups[row.Group] {
			row.Group = alias
			public = append(public, row)
		}
	}
	sort.Slice(public, func(i, j int) bool { return public[i].Group < public[j].Group })
	result.Groups = public
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    result,
	})
}

// Metrics are aggregated under the routing group. A viewer can see that
// series under each of its authorized public names, including in group filters.
func getVisiblePerfMetricGroups(c *gin.Context, requested string) (map[string][]string, error) {
	publicGroups := map[string]string{}
	userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	userID := c.GetInt("id")

	if agentCtx, ok := common.GetContextKeyType[*types.AgentContext](c, constant.ContextKeyAgentContext); ok && agentCtx != nil {
		agentUserGroup, memberID, err := agentPricingViewer(c, agentCtx)
		if err != nil {
			return nil, err
		}
		userID = memberID
		for _, group := range agentservice.VisibleGroupsForUser(agentCtx, agentUserGroup) {
			if group.Available && group.SystemGroupName != "" {
				publicGroups[group.GroupName] = group.SystemGroupName
			}
		}
	} else {
		for group := range service.GetUserUsableGroups(userGroup) {
			if group == "auto" || ratio_setting.ContainsGroupRatio(group) {
				publicGroups[group] = group
			}
		}
	}

	if userID > 0 {
		owned, err := model.ListUserOwnedProviderGroups(userID)
		if err != nil {
			return nil, err
		}
		for _, group := range owned {
			publicGroups[group] = group
		}
	}

	groups := make(map[string][]string, len(publicGroups))
	for name, system := range publicGroups {
		if requested == "" || name == requested {
			groups[system] = append(groups[system], name)
		}
	}
	return groups, nil
}
