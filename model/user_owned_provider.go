package model

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const userOwnedProviderGroupPrefix = "user_owned"

var ErrPlatformChannelRequired = errors.New("this operation is not supported for user-owned channels")

// RequirePlatformChannel guards jobs and adapters that use operator-trusted
// SDKs or transports. Management reads intentionally retain the original row.
func RequirePlatformChannel(ch *Channel, err error) (*Channel, error) {
	if err == nil && ch != nil && ch.Scope == ChannelScopeUserOwned {
		return nil, ErrPlatformChannelRequired
	}
	return ch, err
}

func BuildUserOwnedProviderGroup(userID int, channelID int) string {
	return fmt.Sprintf("%s:%d:%d", userOwnedProviderGroupPrefix, userID, channelID)
}

func InsertUserOwnedProvider(channel *Channel) error {
	if channel.Id != 0 || channel.OwnerUserId <= 0 || channel.Scope != ChannelScopeUserOwned {
		return errors.New("invalid personal channel")
	}
	channel.Group = ""
	return DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(channel).Error; err != nil {
			return err
		}
		channel.Group = BuildUserOwnedProviderGroup(channel.OwnerUserId, channel.Id)
		if err := tx.Model(channel).Update("group", channel.Group).Error; err != nil {
			return err
		}
		return channel.AddAbilities(tx)
	})
}

func DeleteUserOwnedProvider(ownerID, channelID int) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		deleted := tx.Where("id = ? AND owner_user_id = ? AND scope = ?", channelID, ownerID, ChannelScopeUserOwned).Delete(&Channel{})
		if deleted.Error != nil {
			return deleted.Error
		}
		if deleted.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return tx.Where("channel_id = ?", channelID).Delete(&Ability{}).Error
	})
}

func ParseUserOwnedProviderGroup(group string) (int, int, bool) {
	parts := strings.Split(strings.TrimSpace(group), ":")
	if len(parts) != 3 || parts[0] != userOwnedProviderGroupPrefix {
		return 0, 0, false
	}
	userID, err := strconv.Atoi(parts[1])
	if err != nil || userID <= 0 {
		return 0, 0, false
	}
	channelID, err := strconv.Atoi(parts[2])
	if err != nil || channelID <= 0 {
		return 0, 0, false
	}
	return userID, channelID, true
}

func IsUserOwnedProviderGroup(group string) bool {
	_, _, ok := ParseUserOwnedProviderGroup(group)
	return ok
}

func UserOwnsProviderGroup(userID int, group string) (bool, error) {
	groupUserID, channelID, ok := ParseUserOwnedProviderGroup(group)
	if !ok || groupUserID != userID {
		return false, nil
	}

	var count int64
	err := DB.Model(&Channel{}).
		Where("id = ? AND scope = ? AND owner_user_id = ? AND "+commonGroupCol+" = ?", channelID, ChannelScopeUserOwned, userID, group).
		Count(&count).Error
	return count > 0, err
}

func GetUserOwnedProviderChannelForGroup(userID int, group string, modelName string) (*Channel, error) {
	groupUserID, channelID, ok := ParseUserOwnedProviderGroup(group)
	if !ok || groupUserID != userID {
		return nil, errors.New("无权访问自有供应商分组")
	}

	channel := &Channel{}
	err := DB.Where("id = ? AND scope = ? AND owner_user_id = ? AND "+commonGroupCol+" = ? AND status = ?",
		channelID, ChannelScopeUserOwned, userID, group, common.ChannelStatusEnabled).
		First(channel).Error
	if err != nil {
		return nil, err
	}

	if strings.TrimSpace(modelName) == "" {
		return channel, nil
	}
	for _, item := range channel.GetModels() {
		if item == modelName {
			return channel, nil
		}
	}
	return nil, fmt.Errorf("自有供应商分组不支持模型 %s", modelName)
}

func ListUserOwnedProviderChannels(userID int) ([]Channel, error) {
	channels := make([]Channel, 0)
	err := DB.Omit("key").
		Where("scope = ? AND owner_user_id = ?", ChannelScopeUserOwned, userID).
		Order("id DESC").
		Find(&channels).Error
	return channels, err
}

func ListUserOwnedProviderGroups(userID int) ([]string, error) {
	var groups []string
	err := DB.Model(&Channel{}).Distinct().
		Where("scope = ? AND owner_user_id = ?", ChannelScopeUserOwned, userID).
		Where(commonGroupCol+" <> ?", "").Pluck("group", &groups).Error
	return groups, err
}

type UserOwnedProviderStats struct {
	ChannelId        int   `json:"channel_id" gorm:"column:channel_id"`
	RequestCount     int64 `json:"request_count" gorm:"column:request_count"`
	PromptTokens     int   `json:"prompt_tokens" gorm:"column:prompt_tokens"`
	CompletionTokens int   `json:"completion_tokens" gorm:"column:completion_tokens"`
	Quota            int   `json:"quota" gorm:"column:quota"`
}

func GetUserOwnedProviderStats(userID int, channelIDs []int) (map[int]UserOwnedProviderStats, error) {
	statsByChannel := make(map[int]UserOwnedProviderStats, len(channelIDs))
	if userID <= 0 || len(channelIDs) == 0 {
		return statsByChannel, nil
	}

	var rows []UserOwnedProviderStats
	err := LOG_DB.Model(&Log{}).
		Select(`channel_id,
COUNT(*) AS request_count,
COALESCE(SUM(prompt_tokens), 0) AS prompt_tokens,
COALESCE(SUM(completion_tokens), 0) AS completion_tokens,
COALESCE(SUM(quota), 0) AS quota`).
		Where("user_id = ? AND type = ? AND channel_id IN ?", userID, LogTypeConsume, channelIDs).
		Group("channel_id").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}

	for _, row := range rows {
		statsByChannel[row.ChannelId] = row
	}
	return statsByChannel, nil
}
