package service

import (
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	agentservice "github.com/QuantumNous/new-api/service/agent"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

const (
	TokenGroupPolicyTypeOrdered         = "ordered"
	TokenGroupPolicyTypeRoutingStrategy = "routing_strategy"
	AutoGroupName                       = "auto"
)

type TokenGroupPolicy struct {
	Type           string   `json:"type"`
	Groups         []string `json:"groups,omitempty"`
	Strategy       string   `json:"strategy,omitempty"`
	ExcludedGroups []string `json:"excluded_groups,omitempty"`
}

func NormalizeTokenGroupPolicy(raw string, userGroup string) (string, string, error) {
	return NormalizeTokenGroupPolicyForUser(raw, userGroup, 0)
}

func NormalizeTokenGroupPolicyForUser(raw string, userGroup string, userID int) (string, string, error) {
	return NormalizeTokenGroupPolicyForUserWithAgent(raw, userGroup, userID, nil)
}

func NormalizeTokenGroupPolicyForUserWithAgent(raw string, userGroup string, userID int, agentCtx *types.AgentContext) (string, string, error) {
	policy, ok, err := parseTokenGroupPolicy(raw)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return strings.TrimSpace(raw), "", nil
	}
	if policy.Type == TokenGroupPolicyTypeRoutingStrategy {
		strategy := strings.TrimSpace(policy.Strategy)
		if !model.ValidRoutingStrategy(strategy) {
			return "", "", errors.New("unsupported routing strategy")
		}
		excludedGroups, err := normalizePolicyGroups(policy.ExcludedGroups, userGroup, userID, agentCtx)
		if err != nil {
			return "", "", err
		}
		if len(excludedGroups) == 1 && excludedGroups[0] == AutoGroupName {
			excludedGroups = nil
		}
		normalizedPolicy := TokenGroupPolicy{
			Type:           TokenGroupPolicyTypeRoutingStrategy,
			Strategy:       strategy,
			ExcludedGroups: excludedGroups,
		}
		data, err := common.Marshal(normalizedPolicy)
		if err != nil {
			return "", "", err
		}
		return AutoGroupName, string(data), nil
	}
	if policy.Type != TokenGroupPolicyTypeOrdered {
		return "", "", errors.New("unsupported group policy type")
	}

	groups, err := normalizePolicyGroups(policy.Groups, userGroup, userID, agentCtx)
	if err != nil {
		return "", "", err
	}
	if len(groups) == 1 && groups[0] == AutoGroupName {
		return AutoGroupName, "", nil
	}

	normalizedPolicy := TokenGroupPolicy{
		Type:   TokenGroupPolicyTypeOrdered,
		Groups: groups,
	}
	data, err := common.Marshal(normalizedPolicy)
	if err != nil {
		return "", "", err
	}
	return groups[0], string(data), nil
}

func ResolveTokenGroupChain(ctx *gin.Context, tokenGroup string) []string {
	if groups, ok := common.GetContextKeyType[[]string](ctx, authorizedOrderedGroupsKey); ok {
		return groups
	}
	raw := common.GetContextKeyString(ctx, constant.ContextKeyTokenGroupPolicy)
	policy, ok, err := parseTokenGroupPolicy(raw)
	if err != nil || !ok {
		return nil
	}

	userGroup := common.GetContextKeyString(ctx, constant.ContextKeyUserGroup)
	if policy.Type == TokenGroupPolicyTypeRoutingStrategy {
		cacheKey := "relay_smart_groups:" + userGroup + ":" + raw
		if cached, exists := ctx.Get(cacheKey); exists {
			return append([]string(nil), cached.([]string)...)
		}
		allowed := GetRequestAutoGroups(ctx, userGroup)
		rankingGroup := userGroup
		if group, ok := agentservice.ResolveGroupFromRequest(ctx, userGroup); ok {
			rankingGroup = group.SystemGroupName
		}
		exclusions := make([]string, 0, len(policy.ExcludedGroups))
		for _, name := range policy.ExcludedGroups {
			if group, ok := agentservice.ResolveGroupFromRequest(ctx, name); ok {
				name = group.SystemGroupName
			}
			exclusions = append(exclusions, name)
		}
		groups := excludePolicyGroups(ResolveRoutingStrategyGroups(policy.Strategy, rankingGroup, allowed), exclusions)
		ctx.Set(cacheKey, append([]string(nil), groups...))
		return groups
	}
	if policy.Type != TokenGroupPolicyTypeOrdered {
		return nil
	}
	return orderedPolicyGroups(ctx, policy.Groups, userGroup, false)
}

func orderedPolicyGroups(ctx *gin.Context, names []string, userGroup string, authorize bool) []string {
	agent, _ := common.GetContextKeyType[*types.AgentContext](ctx, constant.ContextKeyAgentContext)
	chain := make([]string, 0, len(names))
	seen := make(map[string]bool)
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if name == AutoGroupName {
			for _, group := range GetRequestAutoGroups(ctx, userGroup) {
				if !seen[group] {
					chain = append(chain, group)
					seen[group] = true
				}
			}
			continue
		}
		if authorize && ValidateExplicitTokenGroupForUserWithAgent(name, userGroup, ctx.GetInt("id"), agent) != nil {
			continue
		}
		system := name
		group, alias := agentservice.ResolveGroup(agent, name)
		if alias && group.SystemGroupName != "" {
			system = group.SystemGroupName
		}
		if !seen[system] {
			chain = append(chain, system)
			seen[system] = true
			if alias {
				common.SetContextKey(ctx, agentPolicyGroupContextKey(system), name)
			}
		}
	}
	return chain
}

func agentPolicyGroupContextKey(systemGroup string) constant.ContextKey {
	return constant.ContextKey("agent_policy_group:" + strings.TrimSpace(systemGroup))
}

const authorizedOrderedGroupsKey constant.ContextKey = "authorized_ordered_token_groups"

// TokenModelListPolicyGroups resolves explicit policies before model discovery
// falls back to the legacy single group or a token's Auto snapshot.
func TokenModelListPolicyGroups(ctx *gin.Context, tokenGroup, userGroup string) ([]string, bool) {
	if IsRoutingStrategyTokenPolicy(ctx) {
		return ResolveTokenGroupChain(ctx, tokenGroup), true
	}
	return AuthorizedOrderedTokenGroups(ctx, tokenGroup, userGroup)
}

// ResourceRoutingGroups resolves the same authorized group names used for model
// discovery, including an Auto key's snapshot and the agent's public aliases.
func ResourceRoutingGroups(c *gin.Context) []string {
	userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	if group == "" {
		group = userGroup
	}
	if groups, ok := TokenModelListPolicyGroups(c, group, userGroup); ok {
		return groups
	}
	if group == "" {
		group = "default"
	}
	if group == AutoGroupName {
		return GetRequestAutoGroups(c, userGroup)
	}
	return []string{FixedRoutingGroup(c, group)}
}

func FixedRoutingGroup(c *gin.Context, group string) string {
	if alias, ok := agentservice.ResolveGroupFromRequest(c, group); ok && alias.SystemGroupName != "" {
		common.SetContextKey(c, agentPolicyGroupContextKey(alias.SystemGroupName), alias.GroupName)
		return alias.SystemGroupName
	}
	return group
}

func SetResourceRoutingGroup(c *gin.Context, systemGroup string) {
	if systemGroup != "" {
		SetSelectedAutoGroup(c, systemGroup)
		common.SetContextKey(c, constant.ContextKeyUsingGroup, systemGroup)
	}
}

func SetSelectedAutoGroup(c *gin.Context, systemGroup string) {
	alias := agentPolicyGroupName(c, systemGroup, nil)
	if alias == "" {
		if agent, ok := common.GetContextKeyType[*types.AgentContext](c, constant.ContextKeyAgentContext); ok && agent != nil {
			_, aliases := agentAutoGroups(agent, common.GetContextKeyString(c, constant.ContextKeyUserGroup))
			alias = aliases[systemGroup]
		}
	}
	setSelectedGroupContext(c, systemGroup, alias)
}

// AuthorizedOrderedTokenGroups takes one permission snapshot per authenticated
// request. Discovery, affinity and relay retries all use the same ordered list.
func AuthorizedOrderedTokenGroups(ctx *gin.Context, tokenGroup, userGroup string) ([]string, bool) {
	if groups, ok := common.GetContextKeyType[[]string](ctx, authorizedOrderedGroupsKey); ok {
		return groups, true
	}
	policy, ok, err := parseTokenGroupPolicy(common.GetContextKeyString(ctx, constant.ContextKeyTokenGroupPolicy))
	if err != nil || !ok || policy.Type != TokenGroupPolicyTypeOrdered || len(policy.Groups) == 0 ||
		(len(policy.Groups) == 1 && policy.Groups[0] == AutoGroupName) {
		return nil, false
	}
	visible := orderedPolicyGroups(ctx, policy.Groups, userGroup, true)
	common.SetContextKey(ctx, authorizedOrderedGroupsKey, visible)
	return visible, true
}

func excludePolicyGroups(groups []string, excludedGroups []string) []string {
	excluded := make(map[string]bool, len(excludedGroups))
	for _, group := range excludedGroups {
		group = strings.TrimSpace(group)
		if group != "" {
			excluded[group] = true
		}
	}
	if len(excluded) == 0 {
		return groups
	}
	result := make([]string, 0, len(groups))
	for _, group := range groups {
		group = strings.TrimSpace(group)
		if group == "" || excluded[group] {
			continue
		}
		result = append(result, group)
	}
	return result
}

func IsRoutingStrategyTokenPolicy(ctx *gin.Context) bool {
	if ctx == nil {
		return false
	}
	raw := common.GetContextKeyString(ctx, constant.ContextKeyTokenGroupPolicy)
	policy, ok, err := parseTokenGroupPolicy(raw)
	return err == nil && ok && policy.Type == TokenGroupPolicyTypeRoutingStrategy
}

func HasMultipleOrderedTokenGroups(raw string) bool {
	policy, ok, err := parseTokenGroupPolicy(raw)
	return err == nil && ok && policy.Type == TokenGroupPolicyTypeOrdered && len(policy.Groups) > 1
}

func parseTokenGroupPolicy(raw string) (TokenGroupPolicy, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return TokenGroupPolicy{}, false, nil
	}
	var policy TokenGroupPolicy
	if err := common.UnmarshalJsonStr(raw, &policy); err != nil {
		return TokenGroupPolicy{}, false, err
	}
	return policy, true, nil
}

func normalizePolicyGroups(groups []string, userGroup string, userID int, agentCtx *types.AgentContext) ([]string, error) {
	cleanGroups := make([]string, 0, len(groups))
	seen := make(map[string]bool)
	userUsableGroups := GetUserUsableGroups(userGroup)
	for _, group := range groups {
		group = strings.TrimSpace(group)
		if group == "" {
			continue
		}
		if group == AutoGroupName {
			return []string{AutoGroupName}, nil
		}
		if seen[group] {
			continue
		}
		if agentGroup, ok := agentservice.ResolveGroup(agentCtx, group); ok {
			if !agentservice.UserCanSeeGroup(agentCtx, userGroup, agentGroup.GroupName) {
				return nil, errors.New("无权访问 " + group + " 分组")
			}
			systemGroup := strings.TrimSpace(agentGroup.SystemGroupName)
			if systemGroup == "" {
				systemGroup = group
			}
			if !ratio_setting.ContainsGroupRatio(systemGroup) {
				return nil, errors.New("分组 " + group + " 已被弃用")
			}
			seen[group] = true
			cleanGroups = append(cleanGroups, group)
			continue
		}
		if model.IsUserOwnedProviderGroup(group) {
			if userID <= 0 {
				return nil, errors.New("无权访问 " + group + " 分组")
			}
			ok, err := model.UserOwnsProviderGroup(userID, group)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, errors.New("无权访问 " + group + " 分组")
			}
			seen[group] = true
			cleanGroups = append(cleanGroups, group)
			continue
		}
		if agentCtx != nil {
			if !agentservice.UserCanSeeGroup(agentCtx, userGroup, group) {
				return nil, errors.New("无权访问 " + group + " 分组")
			}
		} else if _, ok := userUsableGroups[group]; !ok {
			return nil, errors.New("无权访问 " + group + " 分组")
		}
		if !ratio_setting.ContainsGroupRatio(group) {
			return nil, errors.New("分组 " + group + " 已被弃用")
		}
		seen[group] = true
		cleanGroups = append(cleanGroups, group)
	}
	if len(cleanGroups) == 0 {
		cleanGroups = append(cleanGroups, AutoGroupName)
	}
	return cleanGroups, nil
}

func ValidateExplicitTokenGroup(group string, userGroup string) error {
	return ValidateExplicitTokenGroupForUser(group, userGroup, 0)
}

func ValidateExplicitTokenGroupForUser(group string, userGroup string, userID int) error {
	return ValidateExplicitTokenGroupForUserWithAgent(group, userGroup, userID, nil)
}

func ValidateExplicitTokenGroupForUserWithAgent(group string, userGroup string, userID int, agentCtx *types.AgentContext) error {
	group = strings.TrimSpace(group)
	if group == "" || group == AutoGroupName {
		return nil
	}
	if agentGroup, ok := agentservice.ResolveGroup(agentCtx, group); ok {
		if !agentservice.UserCanSeeGroup(agentCtx, userGroup, agentGroup.GroupName) {
			return errors.New("无权访问 " + group + " 分组")
		}
		systemGroup := strings.TrimSpace(agentGroup.SystemGroupName)
		if systemGroup == "" {
			systemGroup = group
		}
		if !ratio_setting.ContainsGroupRatio(systemGroup) {
			return errors.New("分组 " + group + " 已被弃用")
		}
		return nil
	}
	if model.IsUserOwnedProviderGroup(group) {
		if userID <= 0 {
			return errors.New("无权访问 " + group + " 分组")
		}
		ok, err := model.UserOwnsProviderGroup(userID, group)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("无权访问 " + group + " 分组")
		}
		return nil
	}
	if agentCtx != nil {
		if !agentservice.UserCanSeeGroup(agentCtx, userGroup, group) {
			return errors.New("无权访问 " + group + " 分组")
		}
	} else if _, ok := GetUserUsableGroups(userGroup)[group]; !ok {
		return errors.New("无权访问 " + group + " 分组")
	}
	if !ratio_setting.ContainsGroupRatio(group) {
		return errors.New("分组 " + group + " 已被弃用")
	}
	return nil
}

func DefaultTokenGroupPolicy() string {
	data, err := common.Marshal(TokenGroupPolicy{
		Type:   TokenGroupPolicyTypeOrdered,
		Groups: []string{AutoGroupName},
	})
	if err != nil {
		return ""
	}
	return string(data)
}

// IsRoutingStrategyGroupPolicy covers all four smart routing strategies.
func IsRoutingStrategyGroupPolicy(raw string) bool {
	policy, ok, err := parseTokenGroupPolicy(raw)
	return err == nil && ok && policy.Type == TokenGroupPolicyTypeRoutingStrategy
}
