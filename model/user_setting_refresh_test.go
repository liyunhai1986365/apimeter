package model

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type settingReadFailure struct {
	imageQuotaCacheInterleave
	deny     atomic.Bool
	failures atomic.Int32
}

func (h *settingReadFailure) BeforeProcess(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
	if cmd.Name() == "hgetall" && h.deny.Load() {
		h.failures.Add(1)
		return ctx, errors.New("injected HGETALL failure")
	}
	return ctx, nil
}

// Use a dedicated empty test DB when the integration fixture is supplied.
// Only remove the keys belonging to this test account.
func setupSettingRefresh(t *testing.T) User {
	t.Helper()
	truncateTables(t)
	user := createReserveTestUser(t, 100)
	if addr := os.Getenv("TASK_TEST_REDIS_ADDR"); addr != "" {
		client := redis.NewClient(&redis.Options{Addr: addr, DB: 13})
		t.Cleanup(func() { _ = client.Close() })
		size, err := client.DBSize(t.Context()).Result()
		require.NoError(t, err)
		require.Zero(t, size, "Redis DB 13 must be an empty test database")
		old, enabled, frequency := common.RDB, common.RedisEnabled, common.SyncFrequency
		common.RDB, common.RedisEnabled, common.SyncFrequency = client, true, 60
		t.Cleanup(func() {
			common.RDB, common.RedisEnabled, common.SyncFrequency = old, enabled, frequency
			key := getUserCacheKey(user.Id)
			require.NoError(t, client.Del(context.Background(), key, quotaCacheEpochKey(key), getUserAuthFenceKey(user.Id), getUserAuthVersionKey(user.Id)).Err())
		})
	} else {
		useUserCacheMiniRedis(t)
	}
	require.NoError(t, UpdateUserSetting(user.Id, dto.UserSetting{Language: "zh"}))
	stored, err := GetUserById(user.Id, false)
	require.NoError(t, err)
	return *stored
}

func TestUserSettingRefreshAcrossReadFailure(t *testing.T) {
	user := setupSettingRefresh(t)
	key := getUserCacheKey(user.Id)
	require.NoError(t, populateUserCache(user))
	require.NoError(t, common.RDB.HSet(t.Context(), key, "Quota", 70, "__image_reservation:test", "30").Err())
	hook := new(settingReadFailure)
	common.RDB.AddHook(hook)
	hook.deny.Store(true)
	err := UpdateUserSetting(user.Id, dto.UserSetting{Language: "en"})
	hook.deny.Store(false)
	require.NoError(t, err)
	require.Positive(t, hook.failures.Load())
	require.Equal(t, "70", common.RDB.HGet(t.Context(), key, "Quota").Val())
	stored, err := GetUserById(user.Id, false)
	require.NoError(t, err)
	require.Equal(t, "en", stored.GetSetting().Language)
	hit, err := GetUserCache(user.Id)
	require.NoError(t, err)
	require.Equal(t, "en", hit.GetSetting().Language)
	require.Equal(t, 70, hit.Quota)
	valid, err := cacheGetUserBase(user.Id)
	require.NoError(t, err)
	require.Equal(t, "en", valid.GetSetting().Language)
	require.Equal(t, user.Role, valid.Role)
	require.Equal(t, user.AuthVersion, valid.AuthVersion)
	require.Equal(t, "30", common.RDB.HGet(t.Context(), key, "__image_reservation:test").Val())
}

func TestUserSettingRefreshRejectsDelayedRefill(t *testing.T) {
	for _, mode := range []string{"before-eval", "after-eval", "after-eval-live-quota", "concurrent-name"} {
		t.Run(mode, func(t *testing.T) {
			stale := setupSettingRefresh(t)
			key := getUserCacheKey(stale.Id)
			epoch, err := quotaCacheHydrationEpoch(key)
			require.NoError(t, err)
			wantQuota, wantName := 100, stale.Username
			if mode == "after-eval-live-quota" || mode == "concurrent-name" {
				require.NoError(t, writeUserCacheAtEpoch(stale.ToBaseUser(), true, epoch))
				require.NoError(t, common.RDB.HSet(t.Context(), key, "Quota", 70).Err())
				wantQuota = 70
			}
			if mode == "before-eval" || mode == "concurrent-name" {
				var ran atomic.Bool
				const callback = "test:setting-refill"
				require.NoError(t, DB.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
					if tx.Statement.Table != "users" || !ran.CompareAndSwap(false, true) {
						return
					}
					if mode == "concurrent-name" {
						// Simulate an independently signed field publication between the
						// settings writer's SQL read and its Redis CAS.
						wantName = "updated-name"
						next := stale.ToBaseUser()
						next.Username = wantName
						tx.AddError(writeUserMetadataCache(next))
					} else {
						tx.AddError(writeUserCacheAtEpoch(stale.ToBaseUser(), true, epoch))
					}
				}))
				err = UpdateUserSetting(stale.Id, dto.UserSetting{Language: "en"})
				require.NoError(t, DB.Callback().Query().Remove(callback))
				require.True(t, ran.Load())
				require.NoError(t, err)
			} else {
				require.NoError(t, UpdateUserSetting(stale.Id, dto.UserSetting{Language: "en"}))
				require.NoError(t, writeUserCacheAtEpoch(stale.ToBaseUser(), true, epoch))
			}
			hit, err := GetUserCache(stale.Id)
			require.NoError(t, err)
			require.Equal(t, "en", hit.GetSetting().Language)
			require.Equal(t, wantQuota, hit.Quota)
			require.Equal(t, wantName, hit.Username)
			verified, err := cacheGetUserBase(stale.Id)
			require.NoError(t, err)
			require.Equal(t, hit.Setting, verified.Setting)
			require.Equal(t, wantQuota, verified.Quota)
		})
	}
}
