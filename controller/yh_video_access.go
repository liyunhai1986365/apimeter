package controller

import (
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func lockSeedanceDraftVideoChannel(c *gin.Context, info *relaycommon.RelayInfo, body []byte) error {
	if info == nil {
		return nil
	}
	content := gjson.GetBytes(body, "content")
	if !content.Exists() {
		metadata := gjson.GetBytes(body, "metadata")
		if metadata.Type == gjson.String {
			metadata = gjson.Parse(metadata.String())
		}
		content = metadata.Get("content")
	}
	var id string
	for _, item := range content.Array() {
		if item.Get("type").String() != "draft_task" {
			continue
		}
		value := item.Get("draft_task.id")
		if value.Type != gjson.String || !validAssetHandle(value.String()) || id != "" {
			return fmt.Errorf("one valid draft task ID is required")
		}
		id = value.String()
	}
	if id == "" {
		return nil
	}
	// ChannelMeta is initialized later by RelayTaskSubmit. The distributor's
	// context already identifies its candidate, so resolve it only for drafts.
	selectedManaged := false
	if channelID := common.GetContextKeyInt(c, constant.ContextKeyChannelId); channelID > 0 {
		selected, err := assetChannelForRequest(c, channelID)
		if err != nil {
			return err
		}
		p := selected.GetSetting().Protocol
		selectedManaged = p != nil && (p.ProfileID == "seedance-yh" || p.ProfileID == relaycommon.TokenStackProfileID)
	}
	task, exists, err := model.GetByTaskIDOrUpstreamID(info.UserId, id)
	if err != nil {
		return err
	}
	if !exists {
		if !selectedManaged {
			return nil
		}
		return model.ErrAssetNotOwned
	}
	// Other providers can reuse native Ark drafts after a channel change.
	if !selectedManaged && !task.PrivateData.SeedanceDraft {
		return nil
	}
	ch, err := assetChannelForRequest(c, task.ChannelId)
	if err != nil {
		return err
	}
	origin := ch.GetSetting().Protocol
	expectedProfile := "seedance-yh"
	if task.PrivateData.TokenStack != nil {
		expectedProfile = relaycommon.TokenStackProfileID
	}
	if task.Status != model.TaskStatusSuccess || !task.PrivateData.SeedanceDraft || ch.Status != common.ChannelStatusEnabled ||
		origin == nil || origin.ProfileID != expectedProfile || task.PrivateData.Key == "" || !task.MatchesTokenStackChannel(ch) {
		return model.ErrAssetNotOwned
	}
	if expectedProfile == "seedance-yh" && ch.ChannelInfo.IsMultiKey {
		return model.ErrAssetNotOwned
	}
	if raw, ok := common.GetContextKey(c, constant.ContextKeyTokenSpecificChannelId); ok {
		selected, err := parseSpecificChannelID(raw)
		if err != nil || selected != ch.Id {
			return model.ErrAssetNotOwned
		}
	}
	filter := service.BuildProtocolChannelFilter(&service.RetryParam{Ctx: c, ModelName: info.OriginModelName})
	if filter != nil && !filter(ch) {
		return model.ErrAssetNotOwned
	}
	group := assetVideoChannelGroup(ch, service.ResourceRoutingGroups(c), info.OriginModelName)
	if group == "" {
		return model.ErrAssetNotOwned
	}
	if locked, ok := info.LockedChannel.(*model.Channel); ok && locked != nil && locked.Id != ch.Id {
		return model.ErrAssetNotOwned
	}
	service.SetResourceRoutingGroup(c, group)
	if err := middleware.SetupContextForSelectedChannelWithIndependentAuth(c, ch, info.OriginModelName); err != nil {
		return err.Err
	}
	key, index, selectErr := ch.GetNextEnabledKeyMatching(func(key string, _ int) bool {
		return key == task.PrivateData.Key && service.ChannelRetryKeyAllowed(c, ch, info.OriginModelName, key)
	})
	if selectErr != nil {
		return model.ErrAssetNotOwned
	}
	common.SetContextKey(c, constant.ContextKeyChannelKey, key)
	common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, index)
	common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, ch.ChannelInfo.IsMultiKey)
	if expectedProfile == relaycommon.TokenStackProfileID {
		c.Set(configurable.TokenStackDraftKey, task)
	}
	info.InitChannelMeta(c)
	info.UsingGroup = group
	info.LockedChannel = ch
	return nil
}
