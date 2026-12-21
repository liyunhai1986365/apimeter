package model

import (
	"fmt"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// QuotaData 柱状图数据
type QuotaData struct {
	Id               int    `json:"id"`
	UserID           int    `json:"user_id" gorm:"index"`
	Username         string `json:"username" gorm:"index:idx_qdt_model_user_name,priority:2;size:64;default:''"`
	NodeName         string `json:"node_name" gorm:"size:128;default:''"`
	TokenID          int    `json:"token_id" gorm:"default:0;index"`
	UseGroup         string `json:"use_group" gorm:"size:64;default:'';index"`
	ChannelID        int    `json:"channel_id" gorm:"default:0;index"`
	ModelName        string `json:"model_name" gorm:"index:idx_qdt_model_user_name,priority:1;size:64;default:''"`
	CreatedAt        int64  `json:"created_at" gorm:"bigint;index:idx_qdt_created_at,priority:2"`
	TokenUsed        int    `json:"token_used" gorm:"default:0"`
	CacheReadTokens  int    `json:"cache_read_tokens" gorm:"default:0"`
	CacheWriteTokens int    `json:"cache_write_tokens" gorm:"default:0"`
	CacheTokenUsed   int    `json:"cache_token_used" gorm:"default:0"`
	Count            int    `json:"count" gorm:"default:0"`
	Quota            int    `json:"quota" gorm:"default:0"`
}

type UsageDimensionTrendData struct {
	CreatedAt        int64  `json:"created_at"`
	TokenId          int    `json:"token_id"`
	TokenName        string `json:"token_name"`
	WorkspaceId      int    `json:"workspace_id"`
	WorkspaceName    string `json:"workspace_name"`
	Count            int    `json:"count"`
	TokenUsed        int    `json:"token_used"`
	CacheReadTokens  int    `json:"cache_read_tokens"`
	CacheWriteTokens int    `json:"cache_write_tokens"`
	CacheTokenUsed   int    `json:"cache_token_used"`
	Quota            int    `json:"quota"`
}

func UpdateQuotaData() {
	for {
		if common.DataExportEnabled {
			common.SysLog("正在更新数据看板数据...")
			SaveQuotaDataCache()
		}
		time.Sleep(time.Duration(common.DataExportInterval) * time.Minute)
	}
}

type QuotaDataLogParams struct {
	UserID           int
	Username         string
	ModelName        string
	Quota            int
	CreatedAt        int64
	TokenUsed        int
	CacheReadTokens  int
	CacheWriteTokens int
	TokenID          int
	UseGroup         string
	ChannelID        int
	NodeName         string
}

var CacheQuotaData = make(map[string]*QuotaData)
var CacheQuotaDataLock = sync.Mutex{}

// Shutdown and timer flushes may overlap. Serialize them without blocking
// new deltas on the database. No caller takes these locks in reverse order.
var quotaFlushLock sync.Mutex

func mergeQuotaDelta(key string, delta *QuotaData) {
	CacheQuotaDataLock.Lock()
	defer CacheQuotaDataLock.Unlock()
	if current := CacheQuotaData[key]; current != nil {
		current.Count += delta.Count
		current.Quota += delta.Quota
		current.TokenUsed += delta.TokenUsed
		current.CacheReadTokens += delta.CacheReadTokens
		current.CacheWriteTokens += delta.CacheWriteTokens
		current.CacheTokenUsed += delta.CacheTokenUsed
	} else {
		CacheQuotaData[key] = delta
	}
}

func LogQuotaData(params QuotaDataLogParams) {
	params.CreatedAt -= params.CreatedAt % 3600
	key := fmt.Sprintf("%d-%q-%q-%d-%d-%q-%d-%q", params.UserID, params.Username, params.ModelName, params.CreatedAt, params.TokenID, params.UseGroup, params.ChannelID, params.NodeName)
	mergeQuotaDelta(key, &QuotaData{
		UserID: params.UserID, Username: params.Username, NodeName: params.NodeName, TokenID: params.TokenID, UseGroup: params.UseGroup,
		ChannelID: params.ChannelID, ModelName: params.ModelName, CreatedAt: params.CreatedAt,
		Count: 1, Quota: params.Quota, TokenUsed: params.TokenUsed, CacheReadTokens: params.CacheReadTokens, CacheWriteTokens: params.CacheWriteTokens,
		CacheTokenUsed: params.CacheReadTokens + params.CacheWriteTokens,
	})
}

func SaveQuotaDataCache() {
	quotaFlushLock.Lock()
	defer quotaFlushLock.Unlock()
	CacheQuotaDataLock.Lock()
	batch := CacheQuotaData
	CacheQuotaData = make(map[string]*QuotaData)
	CacheQuotaDataLock.Unlock()

	size, failed := len(batch), 0
	for key, delta := range batch {
		delete(batch, key)
		if err := saveQuotaDelta(delta); err != nil {
			// Return only failed deltas. New events for the same hour may
			// already be present in the next batch.
			mergeQuotaDelta(key, delta)
			if failed == 0 {
				common.SysError("save dashboard usage: " + err.Error())
			}
			failed++
		}
	}
	common.SysLog(fmt.Sprintf("数据看板已保存 %d 条，待重试 %d 条", size-failed, failed))
}

func saveQuotaDelta(delta *QuotaData) error {
	var row QuotaData
	err := DB.Model(&QuotaData{}).Select("id").Where(
		"user_id = ? AND username = ? AND node_name = ? AND token_id = ? AND use_group = ? AND channel_id = ? AND model_name = ? AND created_at = ?",
		delta.UserID, delta.Username, delta.NodeName, delta.TokenID, delta.UseGroup, delta.ChannelID, delta.ModelName, delta.CreatedAt,
	).Order("id").Limit(1).Find(&row).Error
	if err != nil {
		return err
	}
	if row.Id == 0 {
		// GORM may populate the primary key even if a later hook fails.
		copy := *delta
		return DB.Create(&copy).Error
	}
	result := DB.Model(&row).Updates(map[string]any{
		"count":              gorm.Expr("count + ?", delta.Count),
		"quota":              gorm.Expr("quota + ?", delta.Quota),
		"token_used":         gorm.Expr("token_used + ?", delta.TokenUsed),
		"cache_read_tokens":  gorm.Expr("cache_read_tokens + ?", delta.CacheReadTokens),
		"cache_write_tokens": gorm.Expr("cache_write_tokens + ?", delta.CacheWriteTokens),
		"cache_token_used":   gorm.Expr("cache_token_used + ?", delta.CacheTokenUsed),
	})
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

func GetQuotaDataByUsername(username string, startTime int64, endTime int64) (quotaData []*QuotaData, err error) {
	var quotaDatas []*QuotaData
	// 从quota_data表中查询数据
	err = DB.Table("quota_data").Where("username = ? and created_at >= ? and created_at <= ?", username, startTime, endTime).Find(&quotaDatas).Error
	return quotaDatas, err
}

func GetQuotaDataByUserId(userId int, startTime int64, endTime int64) (quotaData []*QuotaData, err error) {
	var quotaDatas []*QuotaData
	// 从quota_data表中查询数据
	err = DB.Table("quota_data").Where("user_id = ? and created_at >= ? and created_at <= ?", userId, startTime, endTime).Find(&quotaDatas).Error
	return quotaDatas, err
}

func GetQuotaDataGroupByUser(startTime int64, endTime int64) (quotaData []*QuotaData, err error) {
	var quotaDatas []*QuotaData
	err = DB.Table("quota_data").
		Select("username, created_at, sum(count) as count, sum(quota) as quota, sum(token_used) as token_used").
		Where("created_at >= ? and created_at <= ?", startTime, endTime).
		Group("username, created_at").
		Find(&quotaDatas).Error
	return quotaDatas, err
}

// applyQuotaDataWorkspaceScope restricts a quota_data query to the caller's workspaces.
// nil means unrestricted; a non-nil empty slice means nothing is visible. quota_data
// lives in the main DB, so the token set is expressed as a subquery instead of an
// unbounded id list.
func applyQuotaDataWorkspaceScope(query *gorm.DB, allowedWorkspaceIds []int) *gorm.DB {
	if allowedWorkspaceIds == nil {
		return query
	}
	if len(allowedWorkspaceIds) == 0 {
		return query.Where("1 = 0")
	}
	return query.Where("quota_data.token_id IN (?)",
		DB.Table("tokens").Select("id").Where("workspace_id IN ?", allowedWorkspaceIds))
}

func GetSelfTokenQuotaData(startTime int64, endTime int64, userId int, allowedWorkspaceIds []int) (trendData []*UsageDimensionTrendData, err error) {
	var rows []*UsageDimensionTrendData
	tx := DB.Table("quota_data").
		Select("token_id, created_at, sum(count) as count, sum(quota) as quota, sum(token_used) as token_used").
		Where("user_id = ?", userId)
	tx = applyQuotaDataWorkspaceScope(tx, allowedWorkspaceIds)
	if startTime != 0 {
		tx = tx.Where("created_at >= ?", startTime)
	}
	if endTime != 0 {
		tx = tx.Where("created_at <= ?", endTime)
	}
	if err = tx.Group("token_id, created_at").Order("created_at asc, token_id asc").Find(&rows).Error; err != nil {
		return nil, err
	}
	enrichUsageDimensionTrendTokenNames(rows)
	return rows, nil
}

func enrichUsageDimensionTrendTokenNames(trendData []*UsageDimensionTrendData) {
	if len(trendData) == 0 {
		return
	}
	tokenIdSet := make(map[int]struct{})
	for _, item := range trendData {
		if item != nil && item.TokenId > 0 {
			tokenIdSet[item.TokenId] = struct{}{}
		}
	}
	if len(tokenIdSet) == 0 {
		return
	}
	tokenIds := make([]int, 0, len(tokenIdSet))
	for tokenId := range tokenIdSet {
		tokenIds = append(tokenIds, tokenId)
	}
	var tokens []Token
	if err := DB.Select("id", "name").Where("id IN ?", tokenIds).Find(&tokens).Error; err != nil {
		common.SysError("failed to query usage trend token names: " + err.Error())
		return
	}
	tokenNames := make(map[int]string, len(tokens))
	for _, token := range tokens {
		tokenNames[token.Id] = token.Name
	}
	for _, item := range trendData {
		if item == nil {
			continue
		}
		item.TokenName = tokenNames[item.TokenId]
	}
}

func GetAllQuotaDates(startTime int64, endTime int64, username string) (quotaData []*QuotaData, err error) {
	if username != "" {
		return GetQuotaDataByUsername(username, startTime, endTime)
	}
	var quotaDatas []*QuotaData
	// 从quota_data表中查询数据
	// only select model_name, sum(count) as count, sum(quota) as quota, model_name, created_at from quota_data group by model_name, created_at;
	//err = DB.Table("quota_data").Where("created_at >= ? and created_at <= ?", startTime, endTime).Find(&quotaDatas).Error
	err = DB.Table("quota_data").Select("model_name, sum(count) as count, sum(quota) as quota, sum(token_used) as token_used, created_at").Where("created_at >= ? and created_at <= ?", startTime, endTime).Group("model_name, created_at").Find(&quotaDatas).Error
	return quotaDatas, err
}
