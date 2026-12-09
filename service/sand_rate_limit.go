package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
)

const (
	SandGenerationQuery = "generation_query"
	SandArkQuery        = "ark_query"
	SandBatchQuery      = "batch_query"
	SandBatchResult     = "batch_result"
	SandAssetRead       = "asset_read"
)

var sandCooldowns struct {
	sync.Mutex
	until map[string]time.Time
}

func sandRetryDelay(header string, now time.Time) time.Duration {
	if sec, err := strconv.ParseInt(header, 10, 32); err == nil && sec > 0 {
		return time.Duration(sec) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil && date.After(now) {
		return date.Sub(now)
	}
	return 10 * time.Second
}

func sandCooldownTTL(ctx context.Context, key string) time.Duration {
	sandCooldowns.Lock()
	local := time.Until(sandCooldowns.until[key])
	sandCooldowns.Unlock()
	if local > 0 {
		return local
	}
	if common.RedisEnabled && common.RDB != nil {
		if ttl, err := common.RDB.PTTL(ctx, key).Result(); err == nil && ttl > 0 {
			return ttl
		}
	}
	return 0
}

func extendSandCooldown(ctx context.Context, key string, delay time.Duration) {
	sandCooldowns.Lock()
	now := time.Now()
	if sandCooldowns.until == nil {
		sandCooldowns.until = make(map[string]time.Time)
	}
	for k, expires := range sandCooldowns.until {
		if !expires.After(now) {
			delete(sandCooldowns.until, k)
		}
	}
	if until := now.Add(delay); until.After(sandCooldowns.until[key]) {
		sandCooldowns.until[key] = until
	}
	sandCooldowns.Unlock()
	if common.RedisEnabled && common.RDB != nil {
		// Concurrent 429s may arrive in any order. A shorter response must
		// never truncate another node's longer cooldown.
		const script = "if redis.call('pttl', KEYS[1]) < tonumber(ARGV[1]) then return redis.call('psetex', KEYS[1], ARGV[1], '1') end return 0"
		_ = common.RDB.Eval(ctx, script, []string{key}, delay.Milliseconds()).Err()
	}
}

// DoSandRead shares only provider-declared quota buckets. Each gateway node
// honors its local deadline during a Redis outage; Redis coordinates nodes
// and survives gateway restarts when enabled.
func DoSandRead(client *http.Client, req *http.Request, profile, account, operation string) (*http.Response, error) {
	if relaycommon.CanonicalTaskProfile(profile) != relaycommon.OfficialMagiProfileID {
		return client.Do(req)
	}
	bucket := operation
	if operation == SandArkQuery {
		bucket = SandGenerationQuery
	}
	key := "sand:backoff:" + account + ":" + bucket
	if ttl := sandCooldownTTL(req.Context(), key); ttl > 0 {
		body := `{"code":"rate_limit_exceeded","message":"Organization query rate limit exceeded"}`
		if operation == SandArkQuery {
			body = `{"error":{"code":"RateLimitExceeded","message":"Organization query rate limit exceeded"}}`
		}
		if operation == SandAssetRead {
			body = `{"code":"00009","message":"Organization asset rate limit exceeded"}`
		}
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Content-Type": {"application/json"}, "Retry-After": {strconv.FormatInt(int64((ttl+time.Second-1)/time.Second), 10)}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
	resp, err := client.Do(req)
	if err == nil && resp.StatusCode == http.StatusTooManyRequests {
		delay := sandRetryDelay(resp.Header.Get("Retry-After"), time.Now())
		ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), time.Second)
		defer cancel()
		extendSandCooldown(ctx, key, delay)
		if resp.Header.Get("Retry-After") == "" {
			resp.Header.Set("Retry-After", fmt.Sprint(int64(delay/time.Second)))
		}
	}
	return resp, err
}

type SandReadRateLimitError struct{ RetryAfter string }

func (*SandReadRateLimitError) Error() string { return "Sand read rate limit exceeded" }
