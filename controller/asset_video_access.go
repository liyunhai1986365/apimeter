package controller

import (
	"errors"
	"fmt"
	"slices"
	"strings"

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

// Try the groups authorized for this key in routing order on the owner's channel.
func assetVideoChannelGroup(ch *model.Channel, groups []string, modelName string) string {
	channelGroups := ch.GetGroups()
	for _, group := range groups {
		if slices.Contains(channelGroups, group) && configurableResourceChannelAbilityEnabled(ch, group, modelName) {
			return group
		}
	}
	return ""
}

// Asset URIs must use their owner's original channel even when video model
// routing would otherwise select a different provider or retry another account.
func lockAssetVideoChannel(c *gin.Context, info *relaycommon.RelayInfo) error {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return err
	}
	body, err := storage.Bytes()
	if err != nil {
		return err
	}
	if !gjson.ValidBytes(body) {
		// Match the relay's reusable form parser so multipart and URL-encoded
		// requests cannot bypass the same ownership check applied to JSON.
		var fields map[string]any
		if err := common.UnmarshalBodyReusable(c, &fields); err != nil {
			return err
		}
		body, err = common.Marshal(fields)
		if err != nil {
			return err
		}
	}
	var ids []string
	var visit func(gjson.Result, int, bool)
	tooDeep := false
	visit = func(value gjson.Result, depth int, media bool) {
		if depth > 128 {
			tooDeep = true
			return
		}
		if value.Type == gjson.String {
			if !media {
				return
			}
			uri := strings.TrimSpace(value.String())
			if strings.HasPrefix(strings.ToLower(uri), "asset://") {
				ids = append(ids, uri[len("asset://"):])
			} else if nested := gjson.Parse(value.String()); nested.IsObject() || nested.IsArray() {
				// Form metadata/images may themselves be JSON-encoded strings.
				visit(nested, depth+1, media)
			}
			return
		}
		if !value.IsArray() && !value.IsObject() {
			return
		}
		value.ForEach(func(key, item gjson.Result) bool {
			if value.IsArray() {
				visit(item, depth+1, media)
				return true
			}
			// Native Sand references support the decimal ID directly as well as asset:// URLs.
			if media && key.String() == "assetId" && c.Request.URL.Path == relaycommon.SandGenerationsPath {
				ids = append(ids, item.String())
			}
			// Inspect media fields, including nested/form metadata. Ordinary
			// labels and negative prompts can legitimately contain URI text.
			childMedia := false
			switch strings.ToLower(key.String()) {
			case "image", "images", "image_url", "image_urls", "end_image_url", "video", "videos", "video_url", "video_urls", "audio", "audio_url", "audio_urls", "url", "input_reference", "reference_images", "content", "metadata":
				childMedia = true
			}
			if key.String() != "prompt" && key.String() != "text" {
				visit(item, depth+1, childMedia)
			}
			return true
		})
	}
	visit(gjson.ParseBytes(body), 0, false)
	if tooDeep {
		return fmt.Errorf("asset reference nesting exceeds 128 levels")
	}
	if err := lockSeedanceDraftVideoChannel(c, info, body); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	if handled, err := lockSandVideoAssets(c, info, ids); handled {
		return err
	}
	input := gjson.ParseBytes(body)
	projects := []gjson.Result{input}
	input.ForEach(func(key, value gjson.Result) bool {
		if strings.EqualFold(key.String(), "metadata") {
			if value.Type == gjson.String {
				value = gjson.Parse(value.String())
			}
			projects = append(projects, value)
		}
		return true
	})
	requestedProject, err := assetRequestProject(nil, projects...)
	if err != nil {
		return err
	}
	var selected *model.Channel
	selectedGroup := ""
	project := requestedProject
	aliases := map[string]string{}
	protocolFilter := service.BuildProtocolChannelFilter(&service.RetryParam{Ctx: c, ModelName: info.OriginModelName})
	groups := service.ResourceRoutingGroups(c)
	if len(groups) == 0 {
		return model.ErrAssetNotOwned
	}
	// Every reference uses the same model. Resolve the group's ability once per channel.
	byChannel := make(map[int]string)
	groupFor := func(ch *model.Channel) string {
		if group, ok := byChannel[ch.Id]; ok {
			return group
		}
		group := assetVideoChannelGroup(ch, groups, info.OriginModelName)
		byChannel[ch.Id] = group
		return group
	}
	// Resolve known handles first, regardless of media order. A legacy handle
	// in the same request must be verified on that original channel.
	known := map[string][]model.AssetBinding{}
	var ordered, pending []string
	for _, id := range ids {
		if _, seen := known[id]; seen {
			continue
		}
		bindings, registered, err := model.FindAssetAccessBindingsContext(c.Request.Context(), info.UserId, "asset", id, false)
		if err != nil {
			common.SysError("read video asset binding: " + err.Error())
			return errAssetStateUnavailable
		}
		known[id] = bindings
		if len(bindings) == 0 {
			if err := canClaimLegacyAsset(assetReference{"asset", id}, registered); err != nil {
				return err
			}
			pending = append(pending, id)
		} else {
			ordered = append(ordered, id)
		}
	}
	for _, id := range append(ordered, pending...) {
		bindings := known[id]
		if len(bindings) == 0 {
			ch := selected
			if ch == nil {
				if locked, ok := info.LockedChannel.(*model.Channel); ok && locked != nil {
					ch = locked
				} else {
					var err error
					ch, err = assetChannelForRequest(c, common.GetContextKeyInt(c, constant.ContextKeyChannelId))
					if err != nil {
						return err
					}
				}
			}
			if ch.Status != common.ChannelStatusEnabled || (protocolFilter != nil && !protocolFilter(ch)) ||
				groupFor(ch) == "" {
				return model.ErrAssetNotOwned
			}
			profile, ok := configurable.AssetProfile(ch.GetSetting().Protocol)
			if !ok {
				return model.ErrAssetNotOwned
			}
			binding, err := claimLegacyAsset(c, ch, profile, nil, assetReference{"asset", id}, project)
			if err != nil {
				return err
			}
			bindings = []model.AssetBinding{binding}
		}
		matches := 0
		var candidate *model.Channel
		candidateGroup := ""
		candidateProject := ""
		canonicalID := ""
		for _, binding := range bindings {
			if selected != nil && binding.ChannelID != selected.Id {
				continue
			}
			if raw, ok := common.GetContextKey(c, constant.ContextKeyTokenSpecificChannelId); ok {
				requested, err := parseSpecificChannelID(raw)
				if err != nil || requested != binding.ChannelID {
					continue
				}
			}
			ch, err := assetChannelForRequest(c, binding.ChannelID)
			if err != nil {
				if errors.Is(err, model.ErrAssetNotOwned) {
					continue
				}
				return err
			}
			if ch.Status != common.ChannelStatusEnabled {
				continue
			}
			if protocolFilter != nil && !protocolFilter(ch) {
				continue
			}
			profile, ok := configurable.AssetProfile(ch.GetSetting().Protocol)
			if !ok {
				continue
			}
			scope, err := assetAccountScopeForRequest(c, ch, profile)
			if errors.Is(err, errAssetStateUnavailable) {
				return err
			}
			if err != nil || scope != binding.Scope {
				continue
			}
			if binding.Project != "" && ((requestedProject != "" && requestedProject != binding.Project) || (project != "" && project != binding.Project)) {
				continue
			}
			group := groupFor(ch)
			if group == "" {
				continue
			}
			matches++
			candidate, candidateGroup = ch, group
			candidateProject = binding.Project
			if profile.ID == "seedance-tgxmaas" || configurable.IsYHProfile(profile.ID) {
				canonicalID = binding.CanonicalID
			}
			videoProtocol := ch.GetSetting().Protocol
			if configurable.IsYHProfile(profile.ID) || (videoProtocol != nil && videoProtocol.ProfileID == relaycommon.TokenStackProfileID) {
				assetURL, videoURL := strings.TrimRight(assetBaseURL(ch), "/"), strings.TrimRight(ch.GetBaseURL(), "/")
				if configurable.IsYHProfile(profile.ID) {
					assetURL, videoURL = configurable.YHURL(assetURL, "/v1/"), configurable.YHURL(videoURL, "/v1/")
				}
				if assetURL != videoURL {
					return fmt.Errorf("video and asset references require the same upstream endpoint")
				}
				if ch.ChannelInfo.IsMultiKey {
					return fmt.Errorf("video asset references require a single upstream key")
				}
				if cfg := assetLibrary(ch); cfg != nil && cfg.AuthMode == "api_key" {
					credentials, err := ch.GetAssetCredentials()
					if err != nil {
						return err
					}
					if credentials.APIKey != ch.Key {
						return fmt.Errorf("video and asset references require the same API key")
					}
				}
			}
		}
		if matches != 1 {
			return model.ErrAssetNotOwned
		}
		selected, selectedGroup = candidate, candidateGroup
		if canonicalID != "" {
			aliases[id] = canonicalID
		}
		if candidateProject != "" {
			project = candidateProject
		}
	}
	if selected == nil {
		return nil
	}
	if locked, ok := info.LockedChannel.(*model.Channel); ok && locked != nil && locked.Id != selected.Id {
		return fmt.Errorf("task and asset belong to different channels")
	}
	service.SetResourceRoutingGroup(c, selectedGroup)
	if apiErr := middleware.SetupContextForSelectedChannel(c, selected, info.OriginModelName); apiErr != nil {
		return apiErr.Err
	}
	info.InitChannelMeta(c)
	info.UsingGroup = selectedGroup
	info.LockedChannel = selected
	info.AssetAliases = aliases
	if project != "" {
		info.AssetProject = common.GetPointer(project)
	}
	return nil
}
