package controller

import (
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// Consult the persistent upload record before choosing a video channel. A
// request with multiple assets must be expressible under a single account.
func lockSandVideoAssets(c *gin.Context, info *relaycommon.RelayInfo, ids []string) (bool, error) {
	aliases := map[string]string{}
	var first *model.ConfigurableResourceState
	for _, id := range ids {
		if aliases[id] != "" {
			continue
		}
		row, err := model.FindSandAsset(c.Request.Context(), id)
		if err != nil {
			return true, errAssetStateUnavailable
		}
		if row == nil {
			continue
		}
		if sandAssetOwned(c, row) != nil || row.Status != model.ConfigurableResourceStateStatusActive {
			return true, model.ErrAssetNotOwned
		}
		if first == nil {
			first = row
		}
		if row.PreRequestID != first.PreRequestID || row.ProfileID != first.ProfileID {
			return true, model.ErrAssetNotOwned
		}
		aliases[id] = row.StateValue
	}
	if first == nil {
		return false, nil
	}
	for _, id := range ids {
		if aliases[id] == "" {
			return true, model.ErrAssetNotOwned
		}
	}
	ch, err := assetChannelForRequest(c, first.ChannelID)
	if err != nil {
		return true, err
	}
	p := ch.GetSetting().Protocol
	if ch.Status != common.ChannelStatusEnabled || p == nil || p.ProfileID != first.ProfileID {
		return true, model.ErrAssetNotOwned
	}
	if filter := service.BuildProtocolChannelFilter(&service.RetryParam{Ctx: c, ModelName: info.OriginModelName}); filter != nil && !filter(ch) {
		return true, model.ErrAssetNotOwned
	}
	if locked, ok := info.LockedChannel.(*model.Channel); ok && locked != nil && locked.Id != ch.Id {
		return true, model.ErrAssetNotOwned
	}
	group := assetVideoChannelGroup(ch, service.ResourceRoutingGroups(c), info.OriginModelName)
	if group == "" {
		return true, model.ErrAssetNotOwned
	}
	key, index, keyErr := ch.GetNextEnabledKeyMatching(func(key string, _ int) bool {
		return model.SandChannelAccount(p, key) == first.PreRequestID && service.ChannelRetryKeyAllowed(c, ch, info.OriginModelName, key)
	})
	if keyErr != nil {
		return true, model.ErrAssetNotOwned
	}
	service.SetResourceRoutingGroup(c, group)
	if err := middleware.SetupContextForSelectedChannelWithIndependentAuth(c, ch, info.OriginModelName); err != nil {
		return true, err.Err
	}
	common.SetContextKey(c, constant.ContextKeyChannelKey, key)
	common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, index)
	common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, ch.ChannelInfo.IsMultiKey)
	info.InitChannelMeta(c)
	info.LockedChannel = ch
	info.UsingGroup = group
	info.AssetAliases = aliases
	return true, nil
}

func resolveSandBatchAssets(c *gin.Context, ch *model.Channel, key string, body []byte) ([]byte, error) {
	refs := configurable.SandAssetReferences(body)
	if len(refs) == 0 {
		return body, nil
	}
	p := ch.GetSetting().Protocol
	if p == nil {
		return nil, errors.New("missing Sand protocol")
	}
	account := model.SandChannelAccount(p, key)
	aliases := map[string]string{}
	for _, id := range refs {
		if aliases[id] != "" {
			continue
		}
		row, err := model.FindSandAsset(c.Request.Context(), id)
		if err != nil {
			return nil, errAssetStateUnavailable
		}
		if row == nil || row.Status != model.ConfigurableResourceStateStatusActive || row.ProfileID != p.ProfileID || row.PreRequestID != account || sandAssetOwned(c, row) != nil {
			return nil, model.ErrAssetNotOwned
		}
		aliases[id] = row.StateValue
	}
	return configurable.RewriteSandAssetReferences(body, aliases)
}
