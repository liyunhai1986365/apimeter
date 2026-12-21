package model

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

var group2model2channels map[string]map[string][]int // enabled channel
var channelsIDM map[int]*Channel                     // all channels include disabled
// channel2advancedCustomConfig caches parsed Advanced Custom configs so
// request-path filtering does not reparse JSON for every relay attempt.
var channel2advancedCustomConfig map[int]*dto.AdvancedCustomConfig
var channelSyncLock sync.RWMutex
var channelCacheGeneration atomic.Uint64

var ErrNoChannelMatchedFilter = errors.New("no channel matched filter")

type ChannelFilter func(*Channel) bool

// Each preferred priority occupies one retry level before the fallback priorities.
type channelTiers struct {
	preferred  []int
	fallback   []int
	priorities map[int64]struct{}
}

func (tiers *channelTiers) add(id int, priority int64, preferred bool) {
	if !preferred {
		tiers.fallback = append(tiers.fallback, id)
		return
	}
	tiers.preferred = append(tiers.preferred, id)
	if tiers.priorities == nil {
		tiers.priorities = make(map[int64]struct{})
	}
	tiers.priorities[priority] = struct{}{}
}

func (tiers *channelTiers) forRetry(retry int) ([]int, int) {
	if len(tiers.preferred) > 0 && (retry < len(tiers.priorities) || len(tiers.fallback) == 0) {
		return tiers.preferred, retry
	}
	return tiers.fallback, retry - len(tiers.priorities)
}

func InitChannelCache() {
	if !common.MemoryCacheEnabled {
		InvalidatePricingCache()
		return
	}
	generation := channelCacheGeneration.Add(1)
	newChannelId2channel := make(map[int]*Channel)
	newChannel2advancedCustomConfig := make(map[int]*dto.AdvancedCustomConfig)
	var channels []*Channel
	// Personal providers are selected from their owner's current database row.
	if err := DB.Where("scope IS NULL OR scope <> ?", ChannelScopeUserOwned).Find(&channels).Error; err != nil {
		common.SysError("refresh channel cache: " + err.Error())
		return
	}
	for _, channel := range channels {
		newChannelId2channel[channel.Id] = channel
		if channel.ChannelInfo.IsMultiKey {
			channel.Keys = channel.GetKeys()
		}
		if channel.Type == constant.ChannelTypeAdvancedCustom {
			if config := channel.GetOtherSettings().AdvancedCustom; config != nil {
				newChannel2advancedCustomConfig[channel.Id] = config
			}
		}
	}
	type route struct {
		Group, Model string
		ChannelId    int
	}
	// Build the index directly. Do not retain a second copy of every
	// ability while the previous routing snapshot is serving requests.
	enabled := make(map[route]struct{})
	loadRoutes := func() error {
		rows, err := sharedRoutingAbilities().Select("abilities." + commonGroupCol + ", abilities.model, abilities.channel_id").Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		var group, model sql.NullString
		var id sql.Null[int]
		for rows.Next() {
			if err := rows.Scan(&group, &model, &id); err != nil {
				return err
			}
			enabled[route{group.String, model.String, id.V}] = struct{}{}
		}
		return rows.Err()
	}
	if err := loadRoutes(); err != nil {
		common.SysError("refresh channel abilities: " + err.Error())
		return
	}
	newGroup2model2channels := make(map[string]map[string][]int)
	for _, ch := range channels {
		if ch.Status != common.ChannelStatusEnabled {
			continue
		}
		models := ch.GetModels()
		for _, group := range ch.GetGroups() {
			for _, model := range models {
				r := route{group, model, ch.Id}
				if _, ok := enabled[r]; !ok {
					continue
				}
				delete(enabled, r) // A duplicate in the channel declaration must not add weight.
				if newGroup2model2channels[group] == nil {
					newGroup2model2channels[group] = make(map[string][]int)
				}
				newGroup2model2channels[group][model] = append(newGroup2model2channels[group][model], ch.Id)
			}
		}
	}

	// sort by priority
	for group, model2channels := range newGroup2model2channels {
		for model, channels := range model2channels {
			sort.Slice(channels, func(i, j int) bool {
				return newChannelId2channel[channels[i]].GetPriority() > newChannelId2channel[channels[j]].GetPriority()
			})
			newGroup2model2channels[group][model] = channels
		}
	}

	channelSyncLock.Lock()
	if generation != channelCacheGeneration.Load() {
		channelSyncLock.Unlock()
		return
	}
	group2model2channels = newGroup2model2channels
	for i, channel := range newChannelId2channel {
		if channel.ChannelInfo.IsMultiKey {
			if channel.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
				if oldChannel, ok := channelsIDM[i]; ok {
					// 存在旧的渠道，如果是多key且轮询，保留轮询索引信息
					if oldChannel.ChannelInfo.IsMultiKey && oldChannel.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
						channel.ChannelInfo.MultiKeyPollingIndex = oldChannel.ChannelInfo.MultiKeyPollingIndex
					}
				}
			}
		}
	}
	channelsIDM = newChannelId2channel
	channel2advancedCustomConfig = newChannel2advancedCustomConfig
	channelSyncLock.Unlock()
	// Lock ordering: InvalidatePricingCache acquires updatePricingLock, and
	// GetPricing (holding updatePricingLock) nests channelSyncLock.RLock via
	// loadPricingAdvancedCustomConfigs. channelSyncLock MUST be released before
	// invalidating the pricing cache, otherwise the reversed order deadlocks.
	InvalidatePricingCache()
	common.SysLog("channels synced from database")
}

func SyncChannelCache(frequency int) {
	for {
		time.Sleep(time.Duration(frequency) * time.Second)
		common.SysLog("syncing channels from database")
		InitChannelCache()
	}
}

func GetRandomSatisfiedChannel(group string, model string, retry int) (*Channel, error) {
	return GetRandomSatisfiedChannelWithFilter(group, model, retry, nil)
}

func GetRandomSatisfiedChannelWithFilter(group string, model string, retry int, filter ChannelFilter) (*Channel, error) {
	return GetRandomSatisfiedChannelWithPreference(group, model, retry, filter, nil)
}

func GetRandomSatisfiedChannelWithPreference(group string, model string, retry int, filter, prefer ChannelFilter) (*Channel, error) {
	// if memory cache is disabled, get channel directly from database
	// Personal groups require an authenticated owner; callers use
	// GetUserOwnedProviderChannelForGroup before entering shared routing.
	if IsUserOwnedProviderGroup(group) {
		return nil, nil
	}
	if !common.MemoryCacheEnabled {
		return getChannelWithPreference(group, model, retry, filter, prefer)
	}

	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	// First, try to find channels with the exact model name.
	channels := group2model2channels[group][model]

	// If no channels found, try to find channels with the normalized model name.
	if len(channels) == 0 {
		normalizedModel := ratio_setting.FormatMatchingModelName(model)
		channels = group2model2channels[group][normalizedModel]
	}

	if len(channels) == 0 {
		return nil, nil
	}

	channels, retry, err := filterChannelIDs(channels, retry, filter, prefer)
	if err != nil {
		return nil, err
	}
	if len(channels) == 0 {
		return nil, ErrNoChannelMatchedFilter
	}

	if len(channels) == 1 {
		if channel, ok := channelsIDM[channels[0]]; ok {
			return channel, nil
		}
		return nil, fmt.Errorf("数据库一致性错误，渠道# %d 不存在，请联系管理员修复", channels[0])
	}

	uniquePriorities := make(map[int]bool)
	for _, channelId := range channels {
		if channel, ok := channelsIDM[channelId]; ok {
			uniquePriorities[int(channel.GetPriority())] = true
		} else {
			return nil, fmt.Errorf("数据库一致性错误，渠道# %d 不存在，请联系管理员修复", channelId)
		}
	}
	var sortedUniquePriorities []int
	for priority := range uniquePriorities {
		sortedUniquePriorities = append(sortedUniquePriorities, priority)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(sortedUniquePriorities)))

	if retry >= len(uniquePriorities) {
		retry = len(uniquePriorities) - 1
	}
	targetPriority := int64(sortedUniquePriorities[retry])

	// get the priority for the given retry number
	var sumWeight = 0
	var targetChannels []*Channel
	for _, channelId := range channels {
		if channel, ok := channelsIDM[channelId]; ok {
			if channel.GetPriority() == targetPriority {
				sumWeight += channel.GetWeight()
				targetChannels = append(targetChannels, channel)
			}
		} else {
			return nil, fmt.Errorf("数据库一致性错误，渠道# %d 不存在，请联系管理员修复", channelId)
		}
	}

	if len(targetChannels) == 0 {
		return nil, errors.New(fmt.Sprintf("no channel found, group: %s, model: %s, priority: %d", group, model, targetPriority))
	}

	// smoothing factor and adjustment
	smoothingFactor := 1
	smoothingAdjustment := 0

	if sumWeight == 0 {
		// when all channels have weight 0, set sumWeight to the number of channels and set smoothing adjustment to 100
		// each channel's effective weight = 100
		sumWeight = len(targetChannels) * 100
		smoothingAdjustment = 100
	} else if sumWeight/len(targetChannels) < 10 {
		// when the average weight is less than 10, set smoothing factor to 100
		smoothingFactor = 100
	}

	// Calculate the total weight of all channels up to endIdx
	totalWeight := sumWeight * smoothingFactor

	// Generate a random value in the range [0, totalWeight)
	randomWeight := rand.Intn(totalWeight)

	// Find a channel based on its weight
	for _, channel := range targetChannels {
		randomWeight -= channel.GetWeight()*smoothingFactor + smoothingAdjustment
		if randomWeight < 0 {
			return channel, nil
		}
	}
	// return null if no channel is not found
	return nil, errors.New("channel not found")
}

func filterChannelIDs(channelIDs []int, retry int, filter, prefer ChannelFilter) ([]int, int, error) {
	if filter == nil && prefer == nil {
		return channelIDs, retry, nil
	}
	var tiers channelTiers
	for _, channelID := range channelIDs {
		channel, ok := channelsIDM[channelID]
		if !ok {
			return nil, 0, fmt.Errorf("数据库一致性错误，渠道# %d 不存在，请联系管理员修复", channelID)
		}
		if filter == nil || filter(channel) {
			tiers.add(channelID, channel.GetPriority(), prefer != nil && prefer(channel))
		}
	}
	ids, retry := tiers.forRetry(retry)
	return ids, retry, nil
}

func CacheGetChannel(id int) (*Channel, error) {
	if !common.MemoryCacheEnabled {
		return GetChannelById(id, true)
	}
	channelSyncLock.RLock()
	c, ok := channelsIDM[id]
	channelSyncLock.RUnlock()
	if ok {
		return c, nil
	}
	var personal Channel
	if err := DB.Where("id = ? AND scope = ?", id, ChannelScopeUserOwned).First(&personal).Error; err != nil {
		return nil, err
	}
	return &personal, nil
}

func CacheGetChannelInfo(id int) (*ChannelInfo, error) {
	c, err := CacheGetChannel(id)
	if err != nil {
		return nil, err
	}
	return &c.ChannelInfo, nil
}

func CacheUpdateChannelStatus(id int, status int) {
	if !common.MemoryCacheEnabled {
		return
	}
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	channelCacheGeneration.Add(1)
	channel, ok := channelsIDM[id]
	if !ok {
		return
	}
	channel.Status = status
	if status != common.ChannelStatusEnabled {
		// delete the channel from group2model2channels
		for group, model2channels := range group2model2channels {
			for model, channels := range model2channels {
				for i, channelId := range channels {
					if channelId == id {
						// remove the channel from the slice
						group2model2channels[group][model] = append(channels[:i], channels[i+1:]...)
						break
					}
				}
			}
		}
	}
}

func CacheUpdateChannel(channel *Channel) {
	if !common.MemoryCacheEnabled || channel == nil || channel.Scope == ChannelScopeUserOwned {
		return
	}
	channelSyncLock.Lock()

	channelCacheGeneration.Add(1)

	if channelsIDM == nil {
		channelsIDM = make(map[int]*Channel)
	}
	if oldChannel, ok := channelsIDM[channel.Id]; ok {
		logger.LogDebug(nil, "CacheUpdateChannel before: id=%d, name=%s, status=%d, polling_index=%d", channel.Id, channel.Name, channel.Status, oldChannel.ChannelInfo.MultiKeyPollingIndex)
	}
	channelsIDM[channel.Id] = channel
	if channel2advancedCustomConfig == nil {
		channel2advancedCustomConfig = make(map[int]*dto.AdvancedCustomConfig)
	}
	delete(channel2advancedCustomConfig, channel.Id)
	if channel.Type == constant.ChannelTypeAdvancedCustom {
		if config := channel.GetOtherSettings().AdvancedCustom; config != nil {
			channel2advancedCustomConfig[channel.Id] = config
		}
	}
	logger.LogDebug(nil, "CacheUpdateChannel after: id=%d, name=%s, status=%d, polling_index=%d", channel.Id, channel.Name, channel.Status, channel.ChannelInfo.MultiKeyPollingIndex)
	// Lock ordering: do NOT hold channelSyncLock while calling
	// InvalidatePricingCache. GetPricing acquires updatePricingLock first and then
	// channelSyncLock.RLock (via loadPricingAdvancedCustomConfigs); acquiring
	// updatePricingLock while holding channelSyncLock would be an AB-BA deadlock.
	channelSyncLock.Unlock()
	InvalidatePricingCache()
}
