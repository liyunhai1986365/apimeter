package limiter

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func useLimiterMiniRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()

	previousInstance := instance

	redisServer := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	require.NoError(t, redisClient.Ping(context.Background()).Err())

	instance = nil
	once = sync.Once{}

	t.Cleanup(func() {
		_ = redisClient.Close()
		instance = previousInstance
		once = sync.Once{}
		if previousInstance != nil {
			once.Do(func() {})
		}
	})

	return redisServer, redisClient
}

func TestAllowRecoversAfterInitialScriptLoadFailure(t *testing.T) {
	ctx := context.Background()
	store, client := useLimiterMiniRedis(t)
	store.SetError("ERR startup load failed")
	limiter := New(ctx, client)
	store.SetError("")
	var byHash, bySource atomic.Int32
	store.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
		switch cmd {
		case "EVALSHA":
			byHash.Add(1)
		case "EVAL":
			bySource.Add(1)
		}
		return false
	})
	for range 3 {
		ok, err := limiter.Allow(ctx, "rateLimit:startup")
		require.NoError(t, err)
		require.True(t, ok)
	}
	require.EqualValues(t, 3, byHash.Load())
	require.EqualValues(t, 1, bySource.Load())
}

func TestAllowFallsBackToEvalAfterScriptFlush(t *testing.T) {
	ctx := context.Background()
	_, redisClient := useLimiterMiniRedis(t)

	redisLimiter := New(ctx, redisClient)

	allowed, err := redisLimiter.Allow(
		ctx,
		"rateLimit:test-before-flush",
		WithCapacity(60),
		WithRate(60),
		WithRequested(60),
	)
	require.NoError(t, err)
	assert.True(t, allowed)

	exists, err := rateLimit.Exists(ctx, redisClient).Result()
	require.NoError(t, err)
	require.Len(t, exists, 1)
	assert.True(t, exists[0])

	require.NoError(t, redisClient.ScriptFlush(ctx).Err())

	exists, err = rateLimit.Exists(ctx, redisClient).Result()
	require.NoError(t, err)
	require.Len(t, exists, 1)
	assert.False(t, exists[0])

	allowed, err = redisLimiter.Allow(
		ctx,
		"rateLimit:test-after-flush",
		WithCapacity(60),
		WithRate(60),
		WithRequested(60),
	)
	require.NoError(t, err)
	assert.True(t, allowed)

	exists, err = rateLimit.Exists(ctx, redisClient).Result()
	require.NoError(t, err)
	require.Len(t, exists, 1)
	assert.True(t, exists[0])
}
