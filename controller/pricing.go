package controller

import (
	"errors"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/service"
	agentservice "github.com/QuantumNous/new-api/service/agent"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func filterPricingByUsableGroups(pricing []model.Pricing, usableGroup map[string]string) []model.Pricing {
	if len(pricing) == 0 {
		return pricing
	}
	if len(usableGroup) == 0 {
		return []model.Pricing{}
	}

	filtered := make([]model.Pricing, 0, len(pricing))
	for _, item := range pricing {
		// The cached slice is shared across visitors.
		groups := make([]string, 0, len(item.EnableGroup))
		for _, group := range item.EnableGroup {
			if _, ok := usableGroup[group]; ok || group == "all" {
				groups = append(groups, group)
			}
		}
		if len(groups) > 0 {
			item.EnableGroup = groups
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func visiblePricingGroupDisplay(config setting.GroupDisplayConfig, visible map[string]string) setting.GroupDisplayConfig {
	display := setting.GroupDisplayConfig{Groups: []setting.GroupDisplayGroup{}, Categories: []setting.GroupDisplayCategory{}}
	categories := make(map[string]bool)
	for _, group := range config.Groups {
		if _, ok := visible[group.Group]; ok {
			display.Groups = append(display.Groups, group)
			categories[group.CategoryID] = true
		}
	}
	for _, category := range config.Categories {
		if categories[category.ID] {
			display.Categories = append(display.Categories, category)
		}
	}
	return display
}

type pricingGroupRatioResolver func(modelName, group string) float64

func buildPricingGroupModelRatios(pricing []model.Pricing, groupRatios map[string]float64, resolve pricingGroupRatioResolver) map[string]map[string]float64 {
	overrides := make(map[string]map[string]float64)
	if resolve == nil {
		return overrides
	}
	for _, item := range pricing {
		groups := item.EnableGroup
		if common.StringsContains(groups, "all") {
			groups = make([]string, 0, len(groupRatios))
			for group := range groupRatios {
				groups = append(groups, group)
			}
		}
		for _, group := range groups {
			fallback, ok := groupRatios[group]
			if !ok {
				continue
			}
			effective := resolve(item.ModelName, group)
			if effective == fallback {
				continue
			}
			if overrides[group] == nil {
				overrides[group] = make(map[string]float64)
			}
			overrides[group][item.ModelName] = effective
		}
	}
	return overrides
}

func GetPricing(c *gin.Context) {
	getPricingForUserGroup(c, "", false)
}

// Only an active agent membership may add groups to the site's public view.
func agentPricingViewer(c *gin.Context, agent *types.AgentContext) (group string, memberID int, err error) {
	id := c.GetInt("id")
	if id == 0 || agent.AgentID == 0 {
		return "", 0, nil
	}
	group, err = agentservice.GetUserGroup(agent, id, common.GetContextKeyString(c, constant.ContextKeyUserGroup))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", 0, nil
		}
		return "", 0, err
	}
	return group, id, nil
}

func pricingVisibilityError(c *gin.Context, err error) {
	common.SysError("pricing group lookup failed: " + err.Error())
	c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": common.TranslateMessage(c, i18n.MsgDatabaseError)})
}

func GetPricingQuotation(c *gin.Context) {
	userGroup := strings.TrimSpace(c.Query("user_group"))
	if userGroup == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "user_group is required",
		})
		return
	}
	if !isConfiguredUserGroup(userGroup) {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "invalid user_group",
		})
		return
	}

	getPricingForUserGroup(c, userGroup, true)
}

func getPricingForUserGroup(c *gin.Context, requestedUserGroup string, hasRequestedUserGroup bool) {
	group := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	if hasRequestedUserGroup {
		group = requestedUserGroup
	}
	if agentCtx, ok := common.GetContextKeyType[*types.AgentContext](c, constant.ContextKeyAgentContext); ok && agentCtx != nil {
		if !hasRequestedUserGroup {
			var err error
			group, _, err = agentPricingViewer(c, agentCtx)
			if err != nil {
				pricingVisibilityError(c, err)
				return
			}
		}
		agentUsableGroup := map[string]string{}
		agentGroupRatio := map[string]float64{}
		agentSystemGroups := make(map[string]struct{})
		visibleGroups := agentservice.VisibleGroupsForUser(agentCtx, group)
		groupDisplay := setting.GetGroupDisplayConfig()
		displayBySystemGroup := make(map[string]setting.GroupDisplayGroup, len(groupDisplay.Groups))
		for _, displayGroup := range groupDisplay.Groups {
			displayBySystemGroup[displayGroup.Group] = displayGroup
		}
		groupDisplay.Groups = nil
		for _, agentGroup := range visibleGroups {
			desc := strings.TrimSpace(agentGroup.Description)
			if desc == "" {
				desc = setting.GetUsableGroupDescription(agentGroup.SystemGroupName)
			}
			agentUsableGroup[agentGroup.GroupName] = desc
			agentGroupRatio[agentGroup.GroupName] = agentGroup.EffectiveRatio
			agentSystemGroups[agentGroup.SystemGroupName] = struct{}{}
			if displayGroup, ok := displayBySystemGroup[agentGroup.SystemGroupName]; ok {
				displayGroup.Group = agentGroup.GroupName
				groupDisplay.Groups = append(groupDisplay.Groups, displayGroup)
			}
		}
		systemUsableGroup := make(map[string]string, len(agentSystemGroups))
		for systemGroup := range agentSystemGroups {
			systemUsableGroup[systemGroup] = setting.GetUsableGroupDescription(systemGroup)
		}
		pricing := filterPricingByUsableGroups(model.GetPricing(), systemUsableGroup)
		for i := range pricing {
			if common.StringsContains(pricing[i].EnableGroup, "all") {
				keys := make([]string, 0, len(agentUsableGroup))
				for groupName := range agentUsableGroup {
					keys = append(keys, groupName)
				}
				pricing[i].EnableGroup = keys
				continue
			}
			enableGroups := make([]string, 0, len(pricing[i].EnableGroup))
			for _, systemGroup := range pricing[i].EnableGroup {
				if _, ok := agentSystemGroups[systemGroup]; !ok {
					continue
				}
				for _, agentGroup := range visibleGroups {
					if agentGroup.SystemGroupName == systemGroup && agentGroup.Available {
						enableGroups = append(enableGroups, agentGroup.GroupName)
					}
				}
			}
			pricing[i].EnableGroup = enableGroups
		}
		visibleGroupByName := make(map[string]types.AgentGroup, len(visibleGroups))
		for _, visibleGroup := range visibleGroups {
			visibleGroupByName[visibleGroup.GroupName] = visibleGroup
		}
		groupModelRatio := buildPricingGroupModelRatios(pricing, agentGroupRatio, func(modelName, displayGroup string) float64 {
			visibleGroup, ok := visibleGroupByName[displayGroup]
			if !ok {
				return agentGroupRatio[displayGroup]
			}
			return agentservice.ResolveGroupRatio(c, agentCtx, group, displayGroup, visibleGroup.SystemGroupName, modelName).GroupRatio
		})
		c.JSON(200, gin.H{
			"success":            true,
			"data":               pricing,
			"vendors":            model.GetVendors(),
			"user_group":         group,
			"group_ratio":        agentGroupRatio,
			"group_model_ratio":  groupModelRatio,
			"group_perf":         getPricingGroupPerformance(agentUsableGroup),
			"usable_group":       agentUsableGroup,
			"group_display":      visiblePricingGroupDisplay(groupDisplay, agentUsableGroup),
			"supported_endpoint": model.GetSupportedEndpointMap(),
			"auto_groups":        []string{},
			"pricing_version":    "a42d372ccf0b5dd13ecf71203521f9d2",
		})
		return
	}
	usableGroup := service.GetUserUsableGroups(group)
	pricing := filterPricingByUsableGroups(model.GetPricing(), usableGroup)
	groupRatio := ratio_setting.GetGroupRatioCopy()
	for name := range groupRatio {
		if _, ok := usableGroup[name]; !ok {
			delete(groupRatio, name)
		} else if ratio, ok := ratio_setting.GetGroupGroupRatio(group, name); ok {
			groupRatio[name] = ratio
		}
	}
	groupModelRatio := buildPricingGroupModelRatios(pricing, groupRatio, func(modelName, usingGroup string) float64 {
		return service.GetUserGroupRatioForModel(group, usingGroup, modelName).Ratio
	})

	c.JSON(200, gin.H{
		"success":            true,
		"data":               pricing,
		"vendors":            model.GetVendors(),
		"user_group":         group,
		"group_ratio":        groupRatio,
		"group_model_ratio":  groupModelRatio,
		"group_perf":         getPricingGroupPerformance(usableGroup),
		"usable_group":       usableGroup,
		"group_display":      visiblePricingGroupDisplay(setting.GetGroupDisplayConfig(), usableGroup),
		"supported_endpoint": model.GetSupportedEndpointMap(),
		"auto_groups":        service.GetUserAutoGroup(group),
		"pricing_version":    "a42d372ccf0b5dd13ecf71203521f9d2",
	})
}

func getPricingGroupPerformance[T any](usableGroup map[string]T) map[string]perfmetrics.GroupSummary {
	groups := make([]string, 0, len(usableGroup))
	for group := range usableGroup {
		if group != "" && group != "auto" {
			groups = append(groups, group)
		}
	}
	result, err := perfmetrics.QueryGroupSummary(24, groups)
	if err != nil {
		return map[string]perfmetrics.GroupSummary{}
	}
	perfByGroup := make(map[string]perfmetrics.GroupSummary, len(result.Groups))
	for _, item := range result.Groups {
		perfByGroup[item.Group] = item
	}
	return perfByGroup
}

func ResetModelRatio(c *gin.Context) {
	defaultStr := ratio_setting.DefaultModelRatio2JSONString()
	err := model.UpdateOption("ModelRatio", defaultStr)
	if err != nil {
		c.JSON(200, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	err = ratio_setting.UpdateModelRatioByJSONString(defaultStr)
	if err != nil {
		c.JSON(200, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	c.JSON(200, gin.H{
		"success": true,
		"message": "重置模型倍率成功",
	})
}
