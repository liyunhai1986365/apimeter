package model

import (
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func useUserCacheMiniRedis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	server := miniredis.RunT(t)
	oldRedisEnabled := common.RedisEnabled
	oldRDB := common.RDB
	oldSyncFrequency := common.SyncFrequency
	common.RedisEnabled = true
	common.SyncFrequency = 2
	common.RDB = redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() {
		_ = common.RDB.Close()
		common.RedisEnabled = oldRedisEnabled
		common.RDB = oldRDB
		common.SyncFrequency = oldSyncFrequency
	})
	return server
}

func TestUserCachePreservesSubaccountMetadata(t *testing.T) {
	useUserCacheMiniRedis(t)
	user := &UserBase{Id: 4203, ParentUserId: 42, MustChangePassword: true, AuthVersion: 1, Quota: 100}
	require.NoError(t, writeUserCache(user, true))
	cached, err := cacheGetUserBase(user.Id)
	require.NoError(t, err)
	assert.Equal(t, user.ParentUserId, cached.ParentUserId)
	assert.True(t, cached.MustChangePassword)

	// A password change refreshes metadata without undoing quota reservations.
	require.NoError(t, common.RDB.HSet(t.Context(), getUserCacheKey(user.Id), "Quota", 70).Err())
	user.MustChangePassword = false
	user.AuthVersion++
	require.NoError(t, writeUserMetadataCache(user))
	cached, err = cacheGetUserBase(user.Id)
	require.NoError(t, err)
	assert.Equal(t, user.ParentUserId, cached.ParentUserId)
	assert.False(t, cached.MustChangePassword)
	assert.Equal(t, 70, cached.Quota)
	assert.Equal(t, user.AuthVersion, cached.AuthVersion)
}

func TestUserCacheRepairsOldSubaccountSchemaWithoutResettingQuota(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)
	user := User{Username: "old-subaccount-cache", Password: "password", Group: "default",
		Role: common.RoleCommonUser, Status: common.UserStatusEnabled, AuthVersion: 1,
		ParentUserId: 42, MustChangePassword: true, Quota: 100}
	require.NoError(t, DB.Create(&user).Error)
	require.NoError(t, populateUserCache(user))
	key := getUserCacheKey(user.Id)
	require.NoError(t, common.RDB.HDel(t.Context(), key, "ParentUserId", "MustChangePassword", "SubaccountAuthVersion").Err())
	require.NoError(t, common.RDB.HSet(t.Context(), key, "CacheSchema", 2, "Quota", 70).Err())

	// Profile/group updates must not mark an incomplete hash as current.
	require.NoError(t, updateUserSettingCache(user.Id, user.Setting))
	_, err := cacheGetUserBase(user.Id)
	require.ErrorContains(t, err, "schema is stale")
	cached, err := GetUserCache(user.Id)
	require.NoError(t, err)
	assert.Equal(t, 70, cached.Quota)
	assert.Equal(t, user.ParentUserId, cached.ParentUserId)
	assert.True(t, cached.MustChangePassword)
	cached, err = cacheGetUserBase(user.Id)
	require.NoError(t, err)
	assert.Equal(t, user.ParentUserId, cached.ParentUserId)
	assert.True(t, cached.MustChangePassword)
	assert.Equal(t, 70, cached.Quota)
}

func TestCreditBeforeFirstUserCacheUpgrade(t *testing.T) {
	for _, schema := range []int{2, 3} {
		t.Run("v"+strconv.Itoa(schema), func(t *testing.T) { testCreditBeforeFirstUserCacheUpgrade(t, schema) })
	}
}

func testCreditBeforeFirstUserCacheUpgrade(t *testing.T, schema int) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true
	previousUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 25
	t.Cleanup(func() { common.QuotaPerUnit = previousUnit })
	user := createReserveTestUser(t, 100)
	require.NoError(t, populateUserCache(user))
	key := getUserCacheKey(user.Id)
	require.NoError(t, common.RDB.HSet(t.Context(), key, "CacheSchema", schema).Err())
	require.NoError(t, common.RDB.HDel(t.Context(), key, "ParentUserId", "MustChangePassword", "SubaccountAuthVersion").Err())

	ok, err := TryReserveUserQuota(user.Id, 30)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, strconv.Itoa(schema), common.RDB.HGet(t.Context(), key, "CacheSchema").Val())
	order := createEpayTestOrder(t, user.Id, "EPAYV2CREDIT", PaymentProviderEpay, common.TopUpStatusPending)
	done, err := RechargeEpay(order.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, 120, getUserQuotaFromDB(t, user.Id), "the 30 debit is durable")

	cached, err := GetUserCache(user.Id)
	require.NoError(t, err)
	require.Equal(t, userCacheSchemaVersion, cached.CacheSchema)
	require.Equal(t, cached.AuthVersion, cached.SubaccountAuthVersion)
	require.Equal(t, 120, cached.Quota, "first upgraded read includes both the credit and the durable debit")
	batchUpdate()
	require.Equal(t, cached.Quota, getUserQuotaFromDB(t, user.Id))
}

func TestUserAuthFenceRollbackExpiresAndRecovers(t *testing.T) {
	truncateTables(t)
	server := useUserCacheMiniRedis(t)

	user := User{
		Username:    "auth-fence-rollback",
		Password:    "password",
		Role:        common.RoleCommonUser,
		Status:      common.UserStatusEnabled,
		Group:       "default",
		AuthVersion: 1,
	}
	require.NoError(t, DB.Create(&user).Error)
	require.NoError(t, populateUserCache(user))

	tx := DB.Begin()
	require.NoError(t, tx.Error)
	next, err := IncrementUserAuthVersionWithTx(tx, user.Id)
	require.NoError(t, err)
	assert.EqualValues(t, 2, next)

	_, err = cacheGetUserBase(user.Id)
	assert.ErrorIs(t, err, ErrUserAuthCachePending)
	cacheTTL, err := common.RDB.TTL(t.Context(), getUserCacheKey(user.Id)).Result()
	require.NoError(t, err)
	fenceTTL, err := common.RDB.TTL(t.Context(), getUserAuthFenceKey(user.Id)).Result()
	require.NoError(t, err)
	assert.Greater(t, fenceTTL, cacheTTL)
	require.NoError(t, tx.Rollback().Error)

	server.FastForward(time.Duration(userAuthFenceTTLSeconds()+1) * time.Second)
	assert.False(t, server.Exists(getUserAuthFenceKey(user.Id)))
	committed, err := common.RDB.Get(t.Context(), getUserAuthVersionKey(user.Id)).Result()
	require.NoError(t, err)
	assert.Equal(t, "1", committed)

	cached, err := GetUserCache(user.Id)
	require.NoError(t, err)
	assert.EqualValues(t, 1, cached.AuthVersion)
}

func TestPendingUserAuthFenceRejectsStaleCacheWrite(t *testing.T) {
	server := useUserCacheMiniRedis(t)
	const userID = 4201
	require.NoError(t, SetUserAuthVersionFence(userID, 2))

	err := writeUserCache(&UserBase{
		Id: userID, Group: "default", Username: "stale", AuthVersion: 1,
	}, true)

	assert.ErrorIs(t, err, ErrUserAuthCachePending)
	assert.False(t, server.Exists(getUserCacheKey(userID)))
}

func TestUserAuthFieldUpdateRejectsVersionMismatch(t *testing.T) {
	useUserCacheMiniRedis(t)
	const userID = 4202
	require.NoError(t, writeUserCache(&UserBase{
		Id: userID, Group: "current", Username: "cached", AuthVersion: 3,
	}, true))

	err := updateUserCacheFieldAtVersion(userID, "Group", "stale", 2, "old", "new")

	assert.ErrorIs(t, err, ErrUserAuthCachePending)
	group, err := common.RDB.HGet(t.Context(), getUserCacheKey(userID), "Group").Result()
	require.NoError(t, err)
	assert.Equal(t, "current", group)
}

func TestRefreshUserGroupCacheRepairsDelayedSameVersionWrite(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)

	user := User{
		Username:    "delayed-group-refresh",
		Password:    "password",
		Role:        common.RoleCommonUser,
		Status:      common.UserStatusEnabled,
		Group:       "default",
		AuthVersion: 1,
	}
	require.NoError(t, DB.Create(&user).Error)
	require.NoError(t, populateUserCache(user))

	firstSnapshotRead := make(chan struct{})
	releaseDelayedRefresh := make(chan struct{})
	var intercepted atomic.Bool
	const callbackName = "test:block_delayed_group_refresh"
	require.NoError(t, DB.Callback().Query().After("gorm:query").Register(callbackName, func(*gorm.DB) {
		if intercepted.CompareAndSwap(false, true) {
			close(firstSnapshotRead)
			<-releaseDelayedRefresh
		}
	}))
	t.Cleanup(func() {
		_ = DB.Callback().Query().Remove(callbackName)
	})

	delayedResult := make(chan error, 1)
	go func() {
		delayedResult <- RefreshUserGroupCache(user.Id)
	}()
	<-firstSnapshotRead

	require.NoError(t, DB.Model(&User{}).Where("id = ?", user.Id).Update("group", "pro").Error)
	require.NoError(t, RefreshUserGroupCache(user.Id))
	cached, err := cacheGetUserBase(user.Id)
	require.NoError(t, err)
	assert.Equal(t, "pro", cached.Group)
	assert.EqualValues(t, 1, cached.AuthVersion)

	close(releaseDelayedRefresh)
	require.NoError(t, <-delayedResult)
	cached, err = cacheGetUserBase(user.Id)
	require.NoError(t, err)
	assert.Equal(t, "pro", cached.Group)
	assert.EqualValues(t, 1, cached.AuthVersion)
}

func TestCommittedUserAuthVersionPermanentlyRejectsDelayedCacheFill(t *testing.T) {
	truncateTables(t)
	server := useUserCacheMiniRedis(t)

	user := User{
		Username:    "auth-fence-commit",
		Password:    "password",
		Role:        common.RoleCommonUser,
		Status:      common.UserStatusEnabled,
		Group:       "default",
		AuthVersion: 1,
	}
	require.NoError(t, DB.Create(&user).Error)
	require.NoError(t, populateUserCache(user))
	stale := *user.ToBaseUser()

	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		_, err := IncrementUserAuthVersionWithTx(tx, user.Id)
		return err
	}))
	require.NoError(t, PublishUserAuthCache(user.Id))
	assert.False(t, server.Exists(getUserAuthFenceKey(user.Id)))
	committed, err := common.RDB.Get(t.Context(), getUserAuthVersionKey(user.Id)).Result()
	require.NoError(t, err)
	assert.Equal(t, "2", committed)

	server.FastForward(time.Duration(userAuthFenceTTLSeconds()+1) * time.Second)
	require.NoError(t, common.RedisDelKey(getUserCacheKey(user.Id)))
	err = writeUserCache(&stale, true)
	assert.True(t, errors.Is(err, ErrUserAuthCachePending))
	committed, err = common.RDB.Get(t.Context(), getUserAuthVersionKey(user.Id)).Result()
	require.NoError(t, err)
	assert.Equal(t, "2", committed)
}

func TestUserAuthVersionFenceAndCommittedFloorAreMonotonic(t *testing.T) {
	truncateTables(t)
	server := useUserCacheMiniRedis(t)

	const userID = 4101
	require.NoError(t, SetUserAuthVersionFence(userID, 5))
	require.NoError(t, SetUserAuthVersionFence(userID, 3))
	pending, err := common.RDB.Get(t.Context(), getUserAuthFenceKey(userID)).Result()
	require.NoError(t, err)
	assert.Equal(t, "5", pending)
	floor, err := getUserAuthVersionFloor(userID)
	require.NoError(t, err)
	assert.EqualValues(t, 5, floor)

	// Committing an older transaction must neither clear a newer pending fence
	// nor lower the effective deny floor.
	require.NoError(t, publishCommittedUserAuthVersion(userID, 3))
	pending, err = common.RDB.Get(t.Context(), getUserAuthFenceKey(userID)).Result()
	require.NoError(t, err)
	assert.Equal(t, "5", pending)
	floor, err = getUserAuthVersionFloor(userID)
	require.NoError(t, err)
	assert.EqualValues(t, 5, floor)

	require.NoError(t, publishCommittedUserAuthVersion(userID, 5))
	assert.False(t, server.Exists(getUserAuthFenceKey(userID)))
	committed, err := common.RDB.Get(t.Context(), getUserAuthVersionKey(userID)).Result()
	require.NoError(t, err)
	assert.Equal(t, "5", committed)

	require.NoError(t, publishCommittedUserAuthVersion(userID, 4))
	committed, err = common.RDB.Get(t.Context(), getUserAuthVersionKey(userID)).Result()
	require.NoError(t, err)
	assert.Equal(t, "5", committed)
}

func TestSignedUserSettingPreservesLiveBalance(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)
	user := createReserveTestUser(t, 100)
	require.NoError(t, populateUserCache(user))
	key := getUserCacheKey(user.Id)
	require.NoError(t, common.RDB.HSet(t.Context(), key, "Quota", 70).Err())
	before, err := cacheGetUserBase(user.Id)
	require.NoError(t, err)
	require.NoError(t, UpdateUserSetting(user.Id, dto.UserSetting{Language: "zh"}))
	// A delayed async refresh must not publish a superseded preference.
	require.NoError(t, updateUserSettingCache(user.Id, before.Setting))
	cached, err := cacheGetUserBase(user.Id)
	require.NoError(t, err)
	require.Equal(t, "zh", cached.GetSetting().Language)
	require.Equal(t, 70, cached.Quota)
	require.Equal(t, before.CacheExpiresAt, cached.CacheExpiresAt)
	require.NotEqual(t, before.CacheMAC, cached.CacheMAC)
	require.NoError(t, common.RDB.HSet(t.Context(), key, "Role", common.RoleAdminUser).Err())
	require.NoError(t, UpdateUserSetting(user.Id, dto.UserSetting{Language: "en"}))
	_, err = cacheGetUserBase(user.Id)
	require.ErrorIs(t, err, errAuthCacheIntegrity)
	repaired, err := GetUserCache(user.Id)
	require.NoError(t, err)
	require.Equal(t, user.Role, repaired.Role)
	require.Equal(t, "en", repaired.GetSetting().Language)
	require.Equal(t, 70, repaired.Quota)
}

func TestSignedUserFieldRejectsReplacedSnapshot(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)
	user := createReserveTestUser(t, 100)
	require.NoError(t, populateUserCache(user))
	old, err := cacheGetUserBase(user.Id)
	require.NoError(t, err)
	require.NoError(t, UpdateUserSetting(user.Id, dto.UserSetting{Language: "zh"}))
	old.Setting = "stale"
	mac, err := old.cacheMAC()
	require.NoError(t, err)
	require.ErrorIs(t, updateUserCacheFieldAtVersion(user.Id, "Setting", old.Setting, user.AuthVersion, old.CacheMAC, mac), ErrUserAuthVersionConflict)
	latest, err := cacheGetUserBase(user.Id)
	require.NoError(t, err)
	require.Equal(t, "zh", latest.GetSetting().Language)
}
