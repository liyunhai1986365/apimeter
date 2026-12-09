package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
)

func TestSandOrganizationQueryBackoff(t *testing.T) {
	for _, mode := range []string{"local", "redis"} {
		t.Run(mode, func(t *testing.T) {
			oldRedis, oldRDB := common.RedisEnabled, common.RDB
			common.RedisEnabled = false
			t.Cleanup(func() { common.RedisEnabled, common.RDB = oldRedis, oldRDB })
			if mode == "redis" {
				addr := os.Getenv("SAND_TEST_REDIS_ADDR")
				if addr == "" {
					t.Skip("set SAND_TEST_REDIS_ADDR to verify multi-node backoff")
				}
				common.RDB = redis.NewClient(&redis.Options{Addr: addr})
				t.Cleanup(func() { _ = common.RDB.Close() })
				require.NoError(t, common.RDB.Ping(t.Context()).Err())
				common.RedisEnabled = true
			}
			organization := common.GetUUID()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("Authorization") == "Bearer limited" {
					w.Header().Set("Retry-After", "30")
					w.WriteHeader(http.StatusTooManyRequests)
				}
			}))
			defer server.Close()
			call := func(scope, key, op string) (int, int) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer "+key)
				resp, err := DoSandRead(server.Client(), req, relaycommon.OfficialMagiProfileID, model.SandAccountScope(scope, key), op)
				require.NoError(t, err)
				_, err = io.Copy(io.Discard, resp.Body)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				after, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
				return resp.StatusCode, after
			}
			code, after := call(organization, "limited", SandGenerationQuery)
			require.Equal(t, 429, code)
			require.Equal(t, 30, after)
			if mode == "redis" {
				// Simulate a second node that only shares Redis.
				sandCooldowns.Lock()
				sandCooldowns.until = nil
				sandCooldowns.Unlock()
			}
			code, after = call(organization, "second-key", SandArkQuery)
			require.Equal(t, 429, code)
			require.GreaterOrEqual(t, after, 29)
			require.Equal(t, int32(1), calls.Load())
			code, _ = call(organization+"-other", "second-key", SandGenerationQuery)
			require.Equal(t, 200, code)
			code, _ = call(organization, "limited", SandBatchQuery)
			require.Equal(t, 429, code)
			code, _ = call(organization, "second-key", SandBatchQuery)
			require.Equal(t, 429, code)
			code, _ = call(organization, "second-key", SandBatchResult)
			require.Equal(t, 200, code)
			require.Equal(t, int32(4), calls.Load())
		})
	}
	now := time.Now().UTC().Truncate(time.Second)
	require.Equal(t, 45*time.Second, sandRetryDelay(now.Add(45*time.Second).Format(http.TimeFormat), now))
	require.Equal(t, 10*time.Second, sandRetryDelay("invalid", now))
}
