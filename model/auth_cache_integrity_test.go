package model

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func TestAuthCacheIntegrityPreservesBalances(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)
	ctx := t.Context()
	user := User{Username: "signed-cache", Role: common.RoleCommonUser, AuthVersion: 1, Quota: 100}
	require.NoError(t, DB.Create(&user).Error)
	require.NoError(t, populateUserCache(user))
	uk := getUserCacheKey(user.Id)
	require.NoError(t, common.RDB.HSet(ctx, uk, "Quota", 70, "Role", common.RoleAdminUser).Err())
	_, err := cacheGetUserBase(user.Id)
	require.ErrorIs(t, err, errAuthCacheIntegrity)
	got, err := GetUserCache(user.Id)
	require.NoError(t, err)
	require.Equal(t, user.Role, got.Role)
	require.Equal(t, 70, got.Quota)
	_, err = cacheGetUserBase(user.Id)
	require.NoError(t, err)

	token := createReserveTestToken(t, 100)
	require.NoError(t, cacheSetTokenForTest(token))
	tk := getTokenCacheKey(token.Key)
	require.NoError(t, common.RDB.HSet(ctx, tk, "RemainQuota", 60, "UsedQuota", 40).Err())
	for _, change := range []string{"Group", "AutoGroups", "WorkspaceId", "SubscriptionPlanId", "CacheExpiresAt", "CacheMAC"} {
		if change == "CacheMAC" {
			require.NoError(t, common.RDB.HDel(ctx, tk, change).Err())
		} else {
			require.NoError(t, common.RDB.HSet(ctx, tk, change, "999").Err())
		}
		_, err := cacheGetTokenByKey(token.Key)
		require.ErrorIs(t, err, errAuthCacheIntegrity, change)
		got, err := GetTokenByKey(token.Key, false)
		require.NoError(t, err)
		require.Equal(t, token.Group, got.Group)
		require.Equal(t, 60, got.RemainQuota)
		require.Equal(t, 40, got.UsedQuota)
		_, err = cacheGetTokenByKey(token.Key)
		require.NoError(t, err)
	}
}

func TestAuthCacheIntegritySession(t *testing.T) {
	setupUserSessionTest(t)
	useUserCacheMiniRedis(t)
	session := newTestUserSession("signed-session", 100, time.Now().Unix())
	require.NoError(t, CreateUserSession(session))
	key := userSessionCacheKey(session.SID)
	require.NoError(t, common.RDB.HSet(t.Context(), key, "UserID", 101).Err())
	_, err := getUserSessionCache(session.SID)
	require.ErrorIs(t, err, errAuthCacheIntegrity)
	got, err := GetUserSessionCached(session.SID)
	require.NoError(t, err)
	require.Equal(t, session.UserID, got.UserID)
	_, err = getUserSessionCache(session.SID)
	require.NoError(t, err)
	revoked, err := RevokeUserSession(session.UserID, session.SID, "test")
	require.NoError(t, err)
	require.True(t, revoked)
	_, err = GetUserSessionCached(session.SID)
	require.ErrorIs(t, err, ErrUserSessionInactive)
}

func TestTwoFAExpiredLockStartsNewWindow(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&TwoFA{}))
	past := time.Now().Add(-time.Minute)
	factor := TwoFA{UserId: 94012, FailedAttempts: common.MaxFailAttempts, LockedUntil: &past}
	require.NoError(t, DB.Create(&factor).Error)
	t.Cleanup(func() { DB.Unscoped().Delete(&factor) })
	require.NoError(t, factor.IncrementFailedAttempts())
	require.Equal(t, 1, factor.FailedAttempts)
	require.Nil(t, factor.LockedUntil)
	for i := 1; i < common.MaxFailAttempts; i++ {
		require.NoError(t, factor.IncrementFailedAttempts())
	}
	require.True(t, factor.IsLocked())
	require.NoError(t, factor.IncrementFailedAttempts())
	require.Equal(t, common.MaxFailAttempts, factor.FailedAttempts)
}
