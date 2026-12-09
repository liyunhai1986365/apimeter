package model

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"gorm.io/gorm"
)

const (
	TokenImageFormatFollowRequest = dto.TokenImageFormatFollowRequest
	TokenImageFormatURL           = dto.TokenImageFormatURL
	TokenImageFormatB64JSON       = dto.TokenImageFormatB64JSON

	TokenImageStoreDefault                = dto.TokenImageStoreDefault
	TokenImageStoreOnlyStoreBase64        = dto.TokenImageStoreOnlyStoreBase64
	TokenImageStoreForceStoreURLAndBase64 = dto.TokenImageStoreForceStoreURLAndBase64
)

type TokenImageSettings = dto.TokenImageSettings

type Token struct {
	ImageQuotaPending  int                `json:"-" gorm:"-"`
	Id                 int                `json:"id"`
	UserId             int                `json:"user_id" gorm:"index"`
	WorkspaceId        int                `json:"workspace_id" gorm:"index;default:0"`
	WorkspaceName      string             `json:"workspace_name" gorm:"-"`
	Key                string             `json:"key" gorm:"type:varchar(128);uniqueIndex"`
	Status             int                `json:"status" gorm:"default:1"`
	Name               string             `json:"name" gorm:"index" `
	CreatedTime        int64              `json:"created_time" gorm:"bigint"`
	AccessedTime       int64              `json:"accessed_time" gorm:"bigint"`
	ExpiredTime        int64              `json:"expired_time" gorm:"bigint;default:-1"` // -1 means never expired
	RemainQuota        int                `json:"remain_quota" gorm:"default:0"`
	UnlimitedQuota     bool               `json:"unlimited_quota"`
	ModelLimitsEnabled bool               `json:"model_limits_enabled"`
	ModelLimits        string             `json:"model_limits" gorm:"type:text"`
	AllowIps           *string            `json:"allow_ips" gorm:"default:''"`
	UsedQuota          int                `json:"used_quota" gorm:"default:0"` // used quota
	TodayUsedQuota     int                `json:"today_used_quota" gorm:"-"`
	Group              string             `json:"group" gorm:"default:''"`
	GroupPolicy        string             `json:"group_policy" gorm:"type:text"`
	CrossGroupRetry    bool               `json:"cross_group_retry"` // 自动/策略分组的跨分组重试；手动多分组天然启用
	AutoGroups         string             `json:"-" gorm:"type:text"`
	ImageSettings      TokenImageSettings `json:"image_settings" gorm:"type:text"`                   // 图片返回格式与转存策略
	BillingSource      string             `json:"billing_source" gorm:"type:varchar(32);default:''"` // subscription 表示订阅专属Key
	SubscriptionPlanId int                `json:"subscription_plan_id" gorm:"index;default:0"`
	UserSubscriptionId int                `json:"user_subscription_id" gorm:"index;default:0"`
	DeletedAt          gorm.DeletedAt     `gorm:"index"`
}

type TokenFilterOption struct {
	Id          int    `json:"id"`
	Name        string `json:"name"`
	WorkspaceId int    `json:"workspace_id"`
}

func (token *Token) GetAutoGroups() ([]string, error) {
	if token.AutoGroups == "" {
		return nil, nil
	}
	var groups []string
	if err := common.UnmarshalJsonStr(token.AutoGroups, &groups); err != nil {
		return nil, err
	}
	return groups, nil
}

func (token *Token) SetAutoGroups(groups []string) error {
	if len(groups) == 0 {
		token.AutoGroups = ""
		return nil
	}
	data, err := common.Marshal(groups)
	if err != nil {
		return err
	}
	token.AutoGroups = string(data)
	return nil
}

func (token *Token) Clean() {
	token.Key = ""
}

func MaskTokenKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 4 {
		return strings.Repeat("*", len(key))
	}
	if len(key) <= 8 {
		return key[:2] + "****" + key[len(key)-2:]
	}
	return key[:4] + "**********" + key[len(key)-4:]
}

func (token *Token) GetFullKey() string {
	return token.Key
}

func (token *Token) GetMaskedKey() string {
	if token.BillingSource == "subscription" || token.UserSubscriptionId > 0 {
		return common.FormatSubscriptionKey(MaskTokenKey(token.Key))
	}
	return MaskTokenKey(token.Key)
}

func (token *Token) GetIpLimits() []string {
	// delete empty spaces
	//split with \n
	ipLimits := make([]string, 0)
	if token.AllowIps == nil {
		return ipLimits
	}
	cleanIps := strings.ReplaceAll(*token.AllowIps, " ", "")
	if cleanIps == "" {
		return ipLimits
	}
	ips := strings.Split(cleanIps, "\n")
	for _, ip := range ips {
		ip = strings.TrimSpace(ip)
		ip = strings.ReplaceAll(ip, ",", "")
		if ip != "" {
			ipLimits = append(ipLimits, ip)
		}
	}
	return ipLimits
}

// GetAllUserTokens lists the owner's tokens. allowedWorkspaceIds is the caller's
// workspace restriction: nil means unrestricted (see applyTokenWorkspaceScope).
func GetAllUserTokens(userId int, startIdx int, num int, workspaceId int, allowedWorkspaceIds []int) ([]*Token, error) {
	var tokens []*Token
	var err error
	query := DB.Where("user_id = ? AND (billing_source IS NULL OR billing_source <> ?)", userId, "subscription")
	query = applyTokenWorkspaceScope(query, allowedWorkspaceIds)
	if workspaceId > 0 {
		query = query.Where("workspace_id = ?", workspaceId)
	}
	err = query.
		Order("id desc").Limit(num).Offset(startIdx).Find(&tokens).Error
	return tokens, err
}

func GetUserTokenFilterOptions(userId int, allowedWorkspaceIds []int) ([]TokenFilterOption, error) {
	var options []TokenFilterOption
	query := DB.Model(&Token{}).
		Select("id", "name", "workspace_id").
		Where("user_id = ? AND (billing_source IS NULL OR billing_source <> ?)", userId, "subscription")
	query = applyTokenWorkspaceScope(query, allowedWorkspaceIds)
	err := query.
		Order("id desc").
		Scan(&options).Error
	return options, err
}

// sanitizeLikePattern 校验并清洗用户输入的 LIKE 搜索模式。
// 规则：
//  1. 转义 ! 和 _（使用 ! 作为 ESCAPE 字符，兼容 MySQL/PostgreSQL/SQLite）
//  2. 连续的 % 合并为单个 %
//  3. 最多允许 2 个 %
//  4. 含 % 时（模糊搜索），去掉 % 后关键词长度必须 >= 2
//  5. 不含 % 时按精确匹配
func sanitizeLikePattern(input string) (string, error) {
	// 1. 先转义 ESCAPE 字符 ! 自身，再转义 _
	//    使用 ! 而非 \ 作为 ESCAPE 字符，避免 MySQL 中反斜杠的字符串转义问题
	input = strings.ReplaceAll(input, "!", "!!")
	input = strings.ReplaceAll(input, `_`, `!_`)

	if err := validateLikePattern(input); err != nil {
		return "", err
	}

	// 5. 无 % 时，精确全匹配
	return input, nil
}

func validateLikePattern(input string) error {
	// 1. 连续的 % 直接拒绝
	if strings.Contains(input, "%%") {
		return errors.New("搜索模式中不允许包含连续的 % 通配符")
	}

	// 2. 统计 % 数量，不得超过 2
	count := strings.Count(input, "%")
	if count > 2 {
		return errors.New("搜索模式中最多允许包含 2 个 % 通配符")
	}

	// 3. 含 % 时，去掉 % 后关键词长度必须 >= 2
	if count > 0 {
		stripped := strings.ReplaceAll(input, "%", "")
		if len(stripped) < 2 {
			return errors.New("使用模糊搜索时，关键词长度至少为 2 个字符")
		}
	}

	return nil
}

const searchHardLimit = 100

func SearchUserTokens(userId int, keyword string, token string, offset int, limit int, workspaceId int, allowedWorkspaceIds []int) (tokens []*Token, total int64, err error) {
	// model 层强制截断
	if limit <= 0 || limit > searchHardLimit {
		limit = searchHardLimit
	}
	if offset < 0 {
		offset = 0
	}

	if token != "" {
		token = common.NormalizeTokenKey(token)
	}

	// 超量用户（令牌数超过上限）只允许精确搜索，禁止模糊搜索
	maxTokens := operation_setting.GetMaxUserTokens()
	hasFuzzy := strings.Contains(keyword, "%") || strings.Contains(token, "%")
	if hasFuzzy {
		count, err := CountUserTokens(userId, 0, allowedWorkspaceIds)
		if err != nil {
			common.SysLog("failed to count user tokens: " + err.Error())
			return nil, 0, errors.New("获取令牌数量失败")
		}
		if int(count) > maxTokens {
			return nil, 0, errors.New("令牌数量超过上限，仅允许精确搜索，请勿使用 % 通配符")
		}
	}

	baseQuery := DB.Model(&Token{}).Where("user_id = ? AND (billing_source IS NULL OR billing_source <> ?)", userId, "subscription")
	baseQuery = applyTokenWorkspaceScope(baseQuery, allowedWorkspaceIds)
	if workspaceId > 0 {
		baseQuery = baseQuery.Where("workspace_id = ?", workspaceId)
	}

	// 非空才加 LIKE 条件，空则跳过（不过滤该字段）
	if keyword != "" {
		keywordPattern, err := sanitizeLikePattern(keyword)
		if err != nil {
			return nil, 0, err
		}
		baseQuery = baseQuery.Where("name LIKE ? ESCAPE '!'", keywordPattern)
	}
	if token != "" {
		tokenPattern, err := sanitizeLikePattern(token)
		if err != nil {
			return nil, 0, err
		}
		baseQuery = baseQuery.Where(commonKeyCol+" LIKE ? ESCAPE '!'", tokenPattern)
	}

	// 先查匹配总数（用于分页，受 maxTokens 上限保护，避免全表 COUNT）
	err = baseQuery.Limit(maxTokens).Count(&total).Error
	if err != nil {
		common.SysError("failed to count search tokens: " + err.Error())
		return nil, 0, errors.New("搜索令牌失败")
	}

	// 再分页查数据
	err = baseQuery.Order("id desc").Offset(offset).Limit(limit).Find(&tokens).Error
	if err != nil {
		common.SysError("failed to search tokens: " + err.Error())
		return nil, 0, errors.New("搜索令牌失败")
	}
	return tokens, total, nil
}

func AttachTokenTodayUsedQuota(tokens []*Token, now time.Time) error {
	if len(tokens) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	tokenIDs := make([]int, 0, len(tokens))
	seen := make(map[int]struct{}, len(tokens))
	for _, token := range tokens {
		if token == nil || token.Id <= 0 {
			continue
		}
		if _, ok := seen[token.Id]; ok {
			continue
		}
		seen[token.Id] = struct{}{}
		tokenIDs = append(tokenIDs, token.Id)
	}
	if len(tokenIDs) == 0 {
		return nil
	}

	startOfToday := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	var rows []struct {
		TokenId        int `gorm:"column:token_id"`
		TodayUsedQuota int `gorm:"column:today_used_quota"`
	}
	if err := LOG_DB.Model(&Log{}).
		Select("token_id, COALESCE(SUM(quota), 0) AS today_used_quota").
		Where("token_id IN ? AND type = ? AND created_at >= ? AND created_at <= ?", tokenIDs, LogTypeConsume, startOfToday.Unix(), now.Unix()).
		Group("token_id").
		Scan(&rows).Error; err != nil {
		return err
	}
	quotaByTokenID := make(map[int]int, len(rows))
	for _, row := range rows {
		quotaByTokenID[row.TokenId] = row.TodayUsedQuota
	}
	for _, token := range tokens {
		if token != nil {
			token.TodayUsedQuota = quotaByTokenID[token.Id]
		}
	}
	return nil
}

func ValidateUserToken(key string) (token *Token, err error) {
	key = common.NormalizeTokenKey(key)
	if key == "" {
		return nil, ErrTokenNotProvided
	}
	token, err = GetTokenByKey(key, false)
	if err == nil {
		if token.Status == common.TokenStatusExhausted ||
			token.Status == common.TokenStatusExpired ||
			token.Status != common.TokenStatusEnabled {
			return token, ErrTokenInvalid
		}
		if token.ExpiredTime != -1 && token.ExpiredTime < common.GetTimestamp() {
			if !common.RedisEnabled {
				token.Status = common.TokenStatusExpired
				err := token.SelectUpdate()
				if err != nil {
					common.SysLog("failed to update token status" + err.Error())
				}
			}
			return token, ErrTokenInvalid
		}
		if !token.UnlimitedQuota && token.RemainQuota <= 0 && token.BillingSource != "subscription" && token.UserSubscriptionId <= 0 {
			if !common.RedisEnabled {
				token.Status = common.TokenStatusExhausted
				err := token.SelectUpdate()
				if err != nil {
					common.SysLog("failed to update token status" + err.Error())
				}
			}
			return token, ErrTokenInvalid
		}
		return token, nil
	}
	common.SysLog("ValidateUserToken: failed to get token: " + err.Error())
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrTokenInvalid
	}
	return nil, fmt.Errorf("%w: %v", ErrDatabase, err)
}

func GetTokenByIds(id int, userId int, allowedWorkspaceIds []int) (*Token, error) {
	if id == 0 || userId == 0 {
		return nil, errors.New("id 或 userId 为空！")
	}
	var token Token
	query := DB.Where("id = ? AND user_id = ?", id, userId)
	if allowedWorkspaceIds != nil {
		// Workspace accounts may never reach subscription keys.
		query = query.Where("billing_source IS NULL OR billing_source <> ?", "subscription")
	}
	query = applyTokenWorkspaceScope(query, allowedWorkspaceIds)
	err := query.First(&token).Error
	return &token, err
}

func GetTokenById(id int) (*Token, error) {
	if id == 0 {
		return nil, errors.New("id 为空！")
	}
	token := Token{Id: id}
	var err error = nil
	err = DB.First(&token, "id = ?", id).Error
	return &token, err
}

func GetTokenByKey(key string, fromDB bool) (token *Token, err error) {
	if !fromDB && common.RedisEnabled {
		// Try Redis first
		token, err := cacheGetTokenByKey(key)
		if err == nil {
			return token, nil
		}
		if marker, ok := err.(subscriptionResetCacheMarker); ok {
			return readTokenAfterSubscriptionReset(key, marker)
		}
		// Don't return error - fall through to DB
	}
	var epoch string
	var epochErr error
	if common.RedisEnabled {
		cacheKey := getTokenCacheKey(key)
		epoch, epochErr = quotaCacheEpoch(cacheKey, "")
		if epochErr == nil && epoch == "" {
			// Only known tokens need an epoch. Capture it before reading
			// the balance below so a concurrent debit cannot be overwritten.
			var id int
			if err := DB.Model(&Token{}).Select("id").Where(commonKeyCol+" = ?", key).Take(&id).Error; err != nil {
				return nil, err
			}
			epoch, epochErr = quotaCacheHydrationEpoch(cacheKey)
		}
	}
	token = &Token{}
	if err = DB.Where(commonKeyCol+" = ?", key).First(token).Error; err != nil {
		return nil, err
	}
	if common.RedisEnabled && epochErr == nil {
		result, cacheErr := cacheInitTokenAtEpoch(*token, epoch)
		if cacheErr != nil {
			common.SysLog("failed to init token cache: " + cacheErr.Error())
		} else if !fromDB && result == 2 {
			// A legacy hash or a concurrent fill may already hold live debits.
			if cached, err := cacheGetTokenByKey(key); err == nil && cached.Id == token.Id {
				token.RemainQuota = cached.RemainQuota
				token.UsedQuota = cached.UsedQuota
			}
		}
	}
	return token, nil
}

func (token *Token) Insert() error {
	var err error
	err = DB.Create(token).Error
	return err
}

// Update Make sure your token's fields is completed, because this will update non-zero values
func (token *Token) Update() (err error) {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog("failed to invalidate token cache before update: " + cacheErr.Error())
	}
	return DB.Model(token).Select("name", "status", "expired_time", "remain_quota", "unlimited_quota",
		"model_limits_enabled", "model_limits", "allow_ips", "group", "group_policy", "cross_group_retry",
		"auto_groups", "image_settings", "workspace_id", "billing_source", "subscription_plan_id", "user_subscription_id").Updates(token).Error
}

func (token *Token) SelectUpdate() (err error) {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog("failed to invalidate token cache before status update: " + cacheErr.Error())
	}
	// This can update zero values
	return DB.Model(token).Select("accessed_time", "status").Updates(token).Error
}

func (token *Token) Delete() (err error) {
	if cacheErr := invalidateTokenCacheForMutation(token.Key); cacheErr != nil {
		common.SysLog("failed to invalidate token cache before delete: " + cacheErr.Error())
	}
	return DB.Delete(token).Error
}

func (token *Token) IsModelLimitsEnabled() bool {
	return token.ModelLimitsEnabled
}

func (token *Token) GetModelLimits() []string {
	if token.ModelLimits == "" {
		return []string{}
	}
	return strings.Split(token.ModelLimits, ",")
}

func (token *Token) GetModelLimitsMap() map[string]bool {
	limits := token.GetModelLimits()
	limitsMap := make(map[string]bool)
	for _, limit := range limits {
		limitsMap[limit] = true
	}
	return limitsMap
}

func DisableModelLimits(tokenId int) error {
	token, err := GetTokenById(tokenId)
	if err != nil {
		return err
	}
	token.ModelLimitsEnabled = false
	token.ModelLimits = ""
	return token.Update()
}

func DeleteTokenById(id int, userId int) (err error) {
	// Why we need userId here? In case user want to delete other's token.
	if id == 0 || userId == 0 {
		return errors.New("id 或 userId 为空！")
	}
	token := Token{Id: id, UserId: userId}
	err = DB.Where(token).First(&token).Error
	if err != nil {
		return err
	}
	return token.Delete()
}

func IncreaseTokenQuota(tokenId int, key string, quota int) error {
	if quota < 0 {
		return errors.New("quota 不能为负数！")
	}
	return changeTokenQuota(tokenId, key, quota)
}

func changeTokenQuota(id int, key string, delta int) error {
	if delta == 0 {
		return nil
	}
	batch := common.BatchUpdateEnabled
	cached := false
	if common.RedisEnabled {
		change := func() (cacheQuotaResult, error) {
			return changeTokenQuotaCache(tokenQuotaDeltaScript, id, key, int64(delta), batch)
		}
		result, err := change()
		if err == nil && result == cacheQuotaMiss {
			result, err = reserveColdQuota(getTokenCacheKey(key), "token", id, -delta, change, debitTokenQuotaDB)
			if err != nil {
				return err
			}
			if result == quotaReservedInDB {
				return nil
			}
			if result == cacheQuotaInsufficient {
				return gorm.ErrRecordNotFound
			}
		}
		if err != nil {
			common.SysLog("failed to update token quota cache: " + err.Error())
		}
		cached = err == nil && (result == cacheQuotaOK || result == cacheQuotaWriteThrough)
		batch = batch && result == cacheQuotaOK
	} else if batch {
		var token Token
		if err := DB.Select("billing_source").First(&token, id).Error; err != nil {
			return err
		}
		batch = token.BillingSource != "subscription"
	}
	err := persistTokenQuotaDelta(id, delta, !batch)
	if err != nil && cached {
		result, undoErr := cacheApplyTokenQuotaDelta(id, key, -int64(delta))
		if undoErr != nil || result != cacheQuotaOK {
			common.SysError(fmt.Sprintf("failed to compensate token quota change: result=%d error=%v", result, undoErr))
		}
	}
	return err
}

func increaseTokenQuota(id int, quota int) (err error) {
	err = DB.Model(&Token{}).Where("id = ?", id).Updates(
		map[string]interface{}{
			"remain_quota":  gorm.Expr("remain_quota + ?", quota),
			"used_quota":    gorm.Expr("used_quota - ?", quota),
			"accessed_time": common.GetTimestamp(),
		},
	).Error
	return err
}

func DecreaseTokenQuota(id int, key string, quota int) error {
	if quota < 0 {
		return errors.New("quota 不能为负数！")
	}
	return changeTokenQuota(id, key, -quota)
}

// CountUserTokens returns total number of tokens for the given user, used for pagination
func CountUserTokens(userId int, workspaceId int, allowedWorkspaceIds []int) (int64, error) {
	var total int64
	query := DB.Model(&Token{}).Where("user_id = ? AND (billing_source IS NULL OR billing_source <> ?)", userId, "subscription")
	query = applyTokenWorkspaceScope(query, allowedWorkspaceIds)
	if workspaceId > 0 {
		query = query.Where("workspace_id = ?", workspaceId)
	}
	err := query.Count(&total).Error
	return total, err
}

// applyTokenWorkspaceScope restricts a token query to the caller's workspaces.
// nil means "no restriction" (main account); a non-nil but empty slice means the
// caller can reach nothing and must never fall back to the owner's full set.
func applyTokenWorkspaceScope(query *gorm.DB, allowedWorkspaceIds []int) *gorm.DB {
	if allowedWorkspaceIds == nil {
		return query
	}
	if len(allowedWorkspaceIds) == 0 {
		return query.Where("1 = 0")
	}
	return query.Where("workspace_id IN ?", allowedWorkspaceIds)
}

// BatchDeleteTokens 删除指定用户的一组令牌，返回成功删除数量
func BatchDeleteTokens(ids []int, userId int, allowedWorkspaceIds []int) (int, error) {
	if len(ids) == 0 {
		return 0, errors.New("ids 不能为空！")
	}

	tx := DB.Begin()

	var tokens []Token
	query := tx.Where("user_id = ? AND id IN (?)", userId, ids)
	query = applyTokenWorkspaceScope(query, allowedWorkspaceIds)
	if err := query.Find(&tokens).Error; err != nil {
		tx.Rollback()
		return 0, err
	}
	// Restricted callers get all-or-nothing: a batch touching an out-of-scope token fails.
	if allowedWorkspaceIds != nil && len(tokens) != len(ids) {
		tx.Rollback()
		return 0, errors.New("one or more tokens are unavailable")
	}

	deleteQuery := tx.Where("user_id = ? AND id IN (?)", userId, ids)
	deleteQuery = applyTokenWorkspaceScope(deleteQuery, allowedWorkspaceIds)
	if err := deleteQuery.Delete(&Token{}).Error; err != nil {
		tx.Rollback()
		return 0, err
	}

	if err := tx.Commit().Error; err != nil {
		return 0, err
	}

	return len(tokens), nil
}

func GetTokenKeysByIds(ids []int, userId int, allowedWorkspaceIds []int) ([]Token, error) {
	var tokens []Token
	query := DB.Select("id", commonKeyCol, "workspace_id").Where("user_id = ? AND id IN (?)", userId, ids)
	query = applyTokenWorkspaceScope(query, allowedWorkspaceIds)
	err := query.Find(&tokens).Error
	if err == nil && allowedWorkspaceIds != nil && len(tokens) != len(ids) {
		return nil, errors.New("one or more tokens are unavailable")
	}
	return tokens, err
}

// InvalidateUserTokensCache 清理指定用户所有令牌在 Redis 中的缓存，
// 配合 InvalidateUserCache 使用，可在用户被禁用/删除时立即阻断其令牌的请求。
// 下一次请求将从数据库重新加载令牌及用户状态，从而立即识别出被禁用的用户。
func InvalidateUserTokensCache(userId int) error {
	if !common.RedisEnabled {
		return nil
	}
	if userId <= 0 {
		return errors.New("userId 无效")
	}
	var tokens []Token
	if err := DB.Unscoped().
		Select("id", commonKeyCol).
		Where("user_id = ?", userId).
		Find(&tokens).Error; err != nil {
		return err
	}
	return invalidateTokensCache(tokens)
}

func invalidateTokensCache(tokens []Token) error {
	if !common.RedisEnabled {
		return nil
	}
	var firstErr error
	for _, t := range tokens {
		if t.Key == "" {
			continue
		}
		if err := invalidateTokenCacheForMutation(t.Key); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
