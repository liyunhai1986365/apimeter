package model

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
)

func TestBalanceCacheDisconnectAndReconnect(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
			db := testdb.AssetOpener(t, filepath.Join(t.TempDir(), "balances.db"))()
			oldDB, oldLog, oldRedis, oldRDB := DB, LOG_DB, common.RedisEnabled, common.RDB
			t.Cleanup(func() {
				DB, LOG_DB, common.RedisEnabled, common.RDB = oldDB, oldLog, oldRedis, oldRDB
				InitColForTest()
			})
			DB, LOG_DB = db, db
			InitColForTest()
			resetBatchUpdateTestState(t)
			common.BatchUpdateEnabled, common.RedisEnabled = batch, true
			require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &SystemTask{}))
			addr := os.Getenv("FINANCE_TEST_REDIS_ADDR")
			if addr == "" {
				addr = miniredis.RunT(t).Addr()
			}
			index := map[string]int{"mysql": 7, "postgres": 8, "sqlite": 9}[db.Dialector.Name()]
			opts := redis.Options{Addr: addr, DB: index, Password: os.Getenv("FINANCE_TEST_REDIS_PASSWORD"), MaxRetries: -1}
			client := redis.NewClient(&opts)
			t.Cleanup(func() { _ = client.Close() })
			common.RDB = client
			id := common.GetRandomInt(900000000) + 1000000
			u := User{Id: id, Username: "cache", Quota: 100, AuthVersion: 1, Status: common.UserStatusEnabled}
			token := Token{Id: id, UserId: id, Key: common.GetRandomString(32), RemainQuota: 100, Status: common.TokenStatusEnabled, BillingSource: "wallet"}
			require.NoError(t, db.Create(&u).Error)
			require.NoError(t, db.Create(&token).Error)
			ctx := t.Context()
			require.NoError(t, client.Ping(ctx).Err())
			assertCache := func(want int) {
				t.Helper()
				user, err := GetUserCache(id)
				require.NoError(t, err)
				require.Equal(t, want, user.Quota)
				key, err := GetTokenByKey(token.Key, false)
				require.NoError(t, err)
				require.Equal(t, want, key.RemainQuota)
				require.Equal(t, 100-want, key.UsedQuota)
			}
			assertCache(100)
			require.NoError(t, DecreaseUserQuota(id, 10, false))
			require.NoError(t, DecreaseTokenQuota(id, token.Key, 10))
			assertCache(90)
			require.NoError(t, client.Del(ctx, getUserCacheKey(id), getTokenCacheKey(token.Key)).Err())
			assertCache(90)
			offline := redis.NewClient(&opts)
			require.NoError(t, offline.Close())
			common.RDB = offline
			require.NoError(t, DecreaseUserQuota(id, 20, false))
			require.NoError(t, DecreaseTokenQuota(id, token.Key, 20))
			require.Equal(t, 70, getUserQuotaFromDB(t, id))
			require.Equal(t, 70, getTokenFromDB(t, id).RemainQuota)
			common.RDB = client
			require.True(t, HasPendingTaskRefunds())
			require.NoError(t, RetryBalanceInvalidations(ctx, 10))
			require.NoError(t, RetryBalanceInvalidations(ctx, 10))
			assertCache(70)
			require.NoError(t, client.HSet(ctx, getUserCacheKey(id), "Quota", 1500).Err())
			require.NoError(t, client.HSet(ctx, getTokenCacheKey(token.Key), "RemainQuota", 1500).Err())
			ok, err := TryReserveUserQuota(id, 71)
			require.NoError(t, err)
			require.False(t, ok)
			ok, err = TryReserveTokenQuota(id, token.Key, 71, false)
			require.NoError(t, err)
			require.False(t, ok)
			assertCache(70)
		})
	}
}
