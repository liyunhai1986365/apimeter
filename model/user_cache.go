package model

import (
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/gin-gonic/gin"
)

// The wallet format did not change. Old binaries require this exact version
// to apply top-ups and debits while a rolling upgrade is in progress.
const userCacheSchemaVersion = 2

type UserBase struct {
	Id                    int    `json:"id"`
	Group                 string `json:"group"`
	Email                 string `json:"email"`
	Quota                 int    `json:"quota"`
	Status                int    `json:"status"`
	Role                  int    `json:"role"`
	Username              string `json:"username"`
	Setting               string `json:"setting"`
	ParentUserId          int    `json:"parent_user_id"`
	MustChangePassword    bool   `json:"must_change_password"`
	AuthVersion           int64  `json:"-"`
	CacheSchema           int    `json:"-"`
	SubaccountAuthVersion int64  `json:"-"`
	ImageQuotaPending     int    `json:"-"`
	CacheExpiresAt        int64  `json:"-"`
	CacheMAC              string `json:"-"`
}

func (user *UserBase) WriteContext(c *gin.Context) {
	common.SetContextKey(c, constant.ContextKeyUserGroup, user.Group)
	common.SetContextKey(c, constant.ContextKeyUserQuota, user.Quota)
	common.SetContextKey(c, constant.ContextKeyUserStatus, user.Status)
	common.SetContextKey(c, constant.ContextKeyUserEmail, user.Email)
	common.SetContextKey(c, constant.ContextKeyUserName, user.Username)
	common.SetContextKey(c, constant.ContextKeyUserSetting, user.GetSetting())
}

func (user *UserBase) GetSetting() dto.UserSetting {
	setting := dto.UserSetting{}
	if user.Setting != "" {
		err := common.Unmarshal([]byte(user.Setting), &setting)
		if err != nil {
			common.SysLog("failed to unmarshal setting: " + err.Error())
		}
	}
	return setting
}

// getUserCacheKey returns the key for user cache
func getUserCacheKey(userId int) string {
	return fmt.Sprintf("user:%d", userId)
}

func userCacheTTLSeconds() int {
	ttl := common.RedisKeyCacheSeconds()
	if ttl <= 0 {
		return 60
	}
	return ttl
}

// invalidateUserCache clears user cache
func invalidateUserCache(userId int) error {
	if !common.RedisEnabled {
		return nil
	}
	return common.RedisDelKey(getUserCacheKey(userId))
}

// InvalidateUserCache clears cached user state for callers outside the core
// user model lifecycle.
func InvalidateUserCache(userId int) error {
	return invalidateUserCache(userId)
}

// updateUserCache refreshes non-quota user cache fields.
// Quota is maintained by atomic quota delta paths and must not be overwritten
// by stale user snapshots from profile/settings updates.
func updateUserCache(user User) error {
	if !common.RedisEnabled {
		return nil
	}
	return writeUserMetadataCache(user.ToBaseUser())
}

// GetUserCache gets complete user cache from hash
func GetUserCache(userId int) (*UserBase, error) {
	// Try getting from Redis first
	userCache, err := cacheGetUserBase(userId)
	if err == nil {
		return userCache, nil
	}

	// Redis misses and read failures both fall back to the shared database. A
	// version fence newer than the database is the one exception: allowing that
	// snapshot would re-authorize a user while a restrictive update is pending.
	var epoch string
	var epochErr error
	if common.RedisEnabled {
		epoch, epochErr = quotaCacheHydrationEpoch(getUserCacheKey(userId))
	}
	user, err := GetUserById(userId, false)
	if err != nil {
		return nil, err
	}

	base := user.ToBaseUser()
	if common.RedisEnabled {
		floor, floorErr := getUserAuthVersionFloor(userId)
		if floorErr == nil && floor > user.AuthVersion {
			return nil, ErrUserAuthCachePending
		}
		if epochErr == nil {
			if cacheErr := writeUserCacheAtEpoch(base, true, epoch); cacheErr != nil {
				if errors.Is(cacheErr, ErrUserAuthCachePending) {
					return nil, cacheErr
				}
				common.SysLog("failed to synchronously populate user cache: " + cacheErr.Error())
			}
		}
	}
	return base, nil
}

func cacheGetUserBase(userId int) (*UserBase, error) {
	if !common.RedisEnabled {
		return nil, fmt.Errorf("redis is not enabled")
	}
	var userCache UserBase
	// Try getting from Redis first
	err := common.RedisHGetObj(getUserCacheKey(userId), &userCache)
	if err != nil {
		return nil, err
	}
	if userCache.ImageQuotaPending > 0 {
		recoverImageQuota(getUserCacheKey(userId), "wallet")
		userCache = UserBase{}
		if err := common.RedisHGetObj(getUserCacheKey(userId), &userCache); err != nil {
			return nil, err
		}
	}
	if userCache.Id != userId || userCache.CacheSchema != userCacheSchemaVersion || userCache.AuthVersion <= 0 ||
		userCache.SubaccountAuthVersion != userCache.AuthVersion {
		return nil, fmt.Errorf("user cache schema is stale")
	}
	mac, err := userCache.cacheMAC()
	if err != nil || !validAuthCacheMAC(mac, userCache.CacheMAC, userCache.CacheExpiresAt) {
		return nil, errAuthCacheIntegrity
	}
	floor, err := getUserAuthVersionFloor(userId)
	if err != nil {
		return nil, err
	}
	if floor > userCache.AuthVersion {
		return nil, ErrUserAuthCachePending
	}
	return &userCache, nil
}

// Add atomic quota operations using hash fields.
// 通过守卫式 Lua 脚本执行：哈希不存在时直接跳过（下次读取会从数据库水合），
// 不会像裸 HINCRBY 那样创建只含 Quota 字段的残缺哈希。
func cacheIncrUserQuota(userId int, delta int64) error {
	if !common.RedisEnabled {
		return nil
	}
	_, err := cacheApplyUserQuotaDelta(userId, delta)
	return err
}

func cacheDecrUserQuota(userId int, delta int64) error {
	return cacheIncrUserQuota(userId, -delta)
}

// syncCreditUserQuotaCache 在授信事务（充值/兑换等）提交后同步把增量补进缓存
// 余额。预扣以缓存值为准（存在期间），授信不能绕过它，否则新到账的额度在
// 缓存过期前不可用；缓存未命中无需处理，下次读取会从已提交的数据库余额水合。
func syncCreditUserQuotaCache(userId int, quota int, operation string) {
	if quota <= 0 {
		return
	}
	if err := cacheIncrUserQuota(userId, int64(quota)); err != nil {
		common.SysLog(fmt.Sprintf("failed to sync %s credit to user quota cache: %s", operation, err.Error()))
	}
}

// Helper functions to get individual fields if needed
func getUserGroupCache(userId int) (string, error) {
	cache, err := GetUserCache(userId)
	if err != nil {
		return "", err
	}
	return cache.Group, nil
}

func getUserQuotaCache(userId int) (int, error) {
	cache, err := GetUserCache(userId)
	if err != nil {
		return 0, err
	}
	return cache.Quota, nil
}

func getUserNameCache(userId int) (string, error) {
	cache, err := GetUserCache(userId)
	if err != nil {
		return "", err
	}
	return cache.Username, nil
}

func getUserSettingCache(userId int) (dto.UserSetting, error) {
	cache, err := GetUserCache(userId)
	if err != nil {
		return dto.UserSetting{}, err
	}
	return cache.GetSetting(), nil
}

// RefreshUserGroupCache writes the database-authoritative group into an
// existing user hash without changing the user's authentication version.
func RefreshUserGroupCache(userId int) error {
	if !common.RedisEnabled {
		return nil
	}
	if userId <= 0 {
		return fmt.Errorf("invalid user id")
	}
	var authoritative User
	if err := DB.Where("id = ?", userId).First(&authoritative).Error; err != nil {
		return err
	}
	// Group transitions intentionally keep the same authentication version. A
	// refresh that read the previous group can therefore arrive after a newer
	// refresh and still pass the auth-version fence. Re-read after every write
	// and repair the cache when the authoritative group changed in between.
	for range 3 {
		if err := updateUserCache(authoritative); err != nil {
			return err
		}

		var verified User
		if err := DB.Where("id = ?", userId).First(&verified).Error; err != nil {
			return err
		}
		if verified.AuthVersion == authoritative.AuthVersion && verified.Group == authoritative.Group {
			return nil
		}
		authoritative = verified
	}

	// Preserve the freshest snapshot observed even when the row was too busy to
	// stabilize within the bounded retries. Returning an error lets best-effort
	// callers emit an operation-specific warning.
	if err := updateUserCache(authoritative); err != nil {
		return err
	}
	return fmt.Errorf("user group changed repeatedly during cache refresh")
}

func updateUserEmailCache(userId int, email string) error {
	return updateUserCacheField(userId, "Email", email)
}

func updateUserNameCache(userId int, username string) error {
	return updateUserCacheField(userId, "Username", username)
}

func updateUserSettingCache(userId int, setting string) error {
	return updateUserCacheField(userId, "Setting", setting)
}

// updateUserCacheField prevents individual cache refreshes from bypassing the
// auth-version fence. It intentionally does nothing when the complete hash is
// absent; the next GetUserCache call will repopulate it from the database.
func updateUserCacheField(userId int, field, value string) error {
	if !common.RedisEnabled {
		return nil
	}
	for range 3 {
		// Read SQL after observing the signed snapshot. A delayed refresh must
		// not re-publish a former preference at the same auth version.
		cached, cacheErr := cacheGetUserBase(userId)
		var user User
		if err := DB.Select("id", "auth_version", field).Where("id = ?", userId).First(&user).Error; err != nil {
			return err
		}
		var before, after string
		if cacheErr == nil && cached.AuthVersion == user.AuthVersion {
			before = cached.CacheMAC
			switch field {
			case "Setting":
				cached.Setting, value = user.Setting, user.Setting
			case "Username":
				cached.Username, value = user.Username, user.Username
			case "Email":
				cached.Email, value = user.Email, user.Email
			default:
				return fmt.Errorf("unsupported user metadata field %q", field)
			}
			var err error
			after, err = cached.cacheMAC()
			if err != nil {
				return err
			}
		}
		err := updateUserCacheFieldAtVersion(userId, field, value, user.AuthVersion, before, after)
		if !errors.Is(err, ErrUserAuthVersionConflict) {
			return err
		}
	}
	return ErrUserAuthVersionConflict
}

// GetUserLanguage returns the user's language preference from cache
// Uses the existing GetUserCache mechanism for efficiency
func GetUserLanguage(userId int) string {
	userCache, err := GetUserCache(userId)
	if err != nil {
		return ""
	}
	return userCache.GetSetting().Language
}
