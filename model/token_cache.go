package model

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

func getTokenCacheKey(key string) string {
	return fmt.Sprintf("token:%s", common.GenerateHMAC(key))
}

func getTokenCacheFenceKey(key string) string {
	return fmt.Sprintf("token:fence:%s", common.GenerateHMAC(key))
}

func tokenCacheTTLSeconds() int {
	ttl := common.RedisKeyCacheSeconds()
	if ttl <= 0 {
		return 60
	}
	return ttl
}

// tokenCacheFenceSeconds must outlive a token mutation's database write plus
// any in-flight reader's DB-read-to-cache-init gap. The fence is not deleted
// after commit; it expires naturally so a reader holding a pre-mutation
// snapshot cannot publish it right after the mutation cleared the cache.
// While the fence exists readers simply serve the database without caching.
const tokenCacheFenceSeconds = 10

const tokenRoutingCacheVersion = "1"

// invalidateTokenCacheForMutation is called before a token metadata mutation
// writes to the database: it raises the fence and drops the cached hash so no
// reader can act on (or re-publish) the pre-mutation state.
func invalidateTokenCacheForMutation(key string) error {
	if !common.RedisEnabled || key == "" {
		return nil
	}
	ctx := context.Background()
	err := common.RDB.Set(ctx, getTokenCacheFenceKey(key), 1, time.Duration(tokenCacheFenceSeconds)*time.Second).Err()
	if err != nil {
		return err
	}
	return common.RDB.Del(ctx, getTokenCacheKey(key)).Err()
}

// A cycle replaces this token's quota. Leave a marker until a reader has
// crossed the writer's SQL row lock, whether the outer transaction commits
// or rolls back. Older readers see an incomplete hash and use the database.
type subscriptionResetCacheMarker string

func (m subscriptionResetCacheMarker) Error() string { return "subscription quota reset pending" }

func fenceSubscriptionTokenBalanceTx(tx *gorm.DB, subscriptionID int) error {
	if !common.RedisEnabled {
		return nil
	}
	query := tx.Model(&Token{}).Where("user_subscription_id = ?", subscriptionID)
	if tx.Dialector.Name() == common.DatabaseTypeSQLite {
		if err := query.UpdateColumn("id", gorm.Expr("id")).Error; err != nil {
			return err
		}
	}
	var token Token
	row := lockForUpdate(tx).Where("user_subscription_id = ?", subscriptionID).Limit(1).Find(&token)
	if row.Error != nil || row.RowsAffected == 0 {
		return row.Error
	}
	cacheKey := getTokenCacheKey(token.Key)
	const script = `
local clock = redis.call('TIME')
local now = tonumber(clock[1]) * 1000 + math.floor(tonumber(clock[2]) / 1000)
if redis.call('ZCOUNT', KEYS[3], now, '+inf') > 0 or
   tonumber(redis.call('HGET', KEYS[1], 'ImageQuotaPending') or '0') > 0 then return 0 end
-- The SQL token row is locked throughout this check and the reset. Preserve
-- the live hash until ordinary debits queued by older workers have landed.
local id = redis.call('HGET', KEYS[1], 'Id')
if id and (id ~= ARGV[4] or redis.call('HGET', KEYS[1], 'RemainQuota') ~= ARGV[5] or
           redis.call('HGET', KEYS[1], 'UsedQuota') ~= ARGV[6]) then return 0 end
redis.call('SET', KEYS[2], ARGV[1], 'PX', ARGV[3])
redis.call('DEL', KEYS[1])
redis.call('HSET', KEYS[1], 'SubscriptionReset', ARGV[1])
redis.call('EXPIRE', KEYS[1], ARGV[2])
return 1`
	ok, err := common.RDB.Eval(context.Background(), script, []string{cacheKey, quotaCacheEpochKey(cacheKey), quotaCachePendingKey(cacheKey)}, newQuotaCacheEpoch(), tokenCacheTTLSeconds(), imageQuotaCacheLease.Milliseconds(), token.Id, token.RemainQuota, token.UsedQuota).Int()
	if err == nil && ok == 0 {
		return errQuotaCacheMutationPending
	}
	return err
}

func readTokenAfterSubscriptionReset(key string, marker subscriptionResetCacheMarker) (*Token, error) {
	var token Token
	ctx, cancel := context.WithTimeout(context.Background(), imageQuotaTransactionTimeout)
	defer cancel()
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if tx.Dialector.Name() == common.DatabaseTypeSQLite {
			// A plain SELECT in WAL mode can still see the pre-reset snapshot.
			if err := tx.Model(&Token{}).Where(commonKeyCol+" = ?", key).UpdateColumn("id", gorm.Expr("id")).Error; err != nil {
				return err
			}
		}
		if err := lockForUpdate(tx).Where(commonKeyCol+" = ?", key).First(&token).Error; err != nil {
			return err
		}
		cacheKey := getTokenCacheKey(key)
		const script = `
if redis.call('HGET', KEYS[1], 'SubscriptionReset') ~= ARGV[1] then return 0 end
redis.call('DEL', KEYS[1])
redis.call('SET', KEYS[2], ARGV[2], 'PX', ARGV[3])
return 1`
		epoch := newQuotaCacheEpoch()
		cleared, err := common.RDB.Eval(ctx, script, []string{cacheKey, quotaCacheEpochKey(cacheKey)}, string(marker), epoch, imageQuotaCacheLease.Milliseconds()).Int()
		if err == nil && cleared == 1 {
			_, _ = cacheInitTokenAtEpoch(token, epoch)
		}
		return nil
	})
	return &token, err
}

// Capture epoch before reading the database. Existing hashes may have pending
// quota debits. Upgrade request metadata in place on a matching token.
func cacheInitTokenAtEpoch(token Token, epoch string) (int, error) {
	allowIps := ""
	if token.AllowIps != nil {
		allowIps = *token.AllowIps
	}
	cacheKey := getTokenCacheKey(token.Key)
	var existing Token
	fields, readErr := common.RedisHGetObjFields(cacheKey, &existing)
	repair := readErr != nil || verifyTokenCache(token.Key, &existing, fields) != nil
	expiresAt := time.Now().Add(time.Duration(tokenCacheTTLSeconds()) * time.Second).UnixMilli()
	mac, err := token.cacheMAC(expiresAt)
	if err != nil {
		return 0, err
	}
	const script = quotaCacheHydrationGuardScript + `
if redis.call('EXISTS', KEYS[2]) == 1 then
  return 0
end
local routingVersion = '` + tokenRoutingCacheVersion + `'
local exists = redis.call('EXISTS', KEYS[1])
if exists == 1 and (ARGV[27] ~= 'true' or redis.call('HEXISTS', KEYS[1], 'SubscriptionReset') == 1 or
   (redis.call('HGET', KEYS[1], 'CacheMAC') or '') ~= ARGV[28]) then
  return 2
end
redis.call('HSET', KEYS[1],
  'Id', ARGV[1], 'UserId', ARGV[2], 'Status', ARGV[3], 'Name', ARGV[4],
  'CreatedTime', ARGV[5], 'ExpiredTime', ARGV[7],
  'UnlimitedQuota', ARGV[8], 'ModelLimitsEnabled', ARGV[9], 'ModelLimits', ARGV[10],
  'AllowIps', ARGV[11], 'Group', ARGV[12], 'CrossGroupRetry', ARGV[13],
  'AutoGroups', ARGV[14], 'CacheExpiresAt', ARGV[25], 'CacheMAC', ARGV[26],
  'GroupPolicy', ARGV[17], 'RoutingVersion', routingVersion,
  'BillingSource', ARGV[19], 'SubscriptionPlanId', ARGV[20], 'UserSubscriptionId', ARGV[21],
  'WorkspaceId', ARGV[22], 'ImageFormat', ARGV[23], 'ImageStore', ARGV[24])
for _, counter in ipairs({{'AccessedTime', ARGV[6]}, {'RemainQuota', ARGV[15]}, {'UsedQuota', ARGV[16]}}) do
  if not string.match(redis.call('HGET', KEYS[1], counter[1]) or '', '^-?%d+$') then
    redis.call('HSET', KEYS[1], counter[1], counter[2])
  end
end
redis.call('EXPIRE', KEYS[1], ARGV[18])
return 1 + exists`

	return common.RDB.Eval(context.Background(), script, []string{
		getTokenCacheKey(token.Key), getTokenCacheFenceKey(token.Key),
		quotaCacheEpochKey(getTokenCacheKey(token.Key)), quotaCachePendingKey(getTokenCacheKey(token.Key)),
	},
		token.Id, token.UserId, token.Status, token.Name,
		token.CreatedTime, token.AccessedTime, token.ExpiredTime,
		strconv.FormatBool(token.UnlimitedQuota), strconv.FormatBool(token.ModelLimitsEnabled),
		token.ModelLimits, allowIps, token.Group, strconv.FormatBool(token.CrossGroupRetry),
		token.AutoGroups, token.RemainQuota, token.UsedQuota,
		token.GroupPolicy, tokenCacheTTLSeconds(), token.BillingSource, token.SubscriptionPlanId,
		token.UserSubscriptionId, token.WorkspaceId, token.ImageSettings.Format, token.ImageSettings.Store,
		expiresAt, mac, strconv.FormatBool(repair), fields["CacheMAC"], epoch,
	).Int()
}

// cacheGetTokenByKey 从缓存读取 token；不完整的哈希（如仅有配额字段）会被拒绝。
func cacheGetTokenByKey(key string) (*Token, error) {
	if !common.RedisEnabled {
		return nil, fmt.Errorf("redis is not enabled")
	}
	var token Token
	cacheKey := getTokenCacheKey(key)
	fields, err := common.RedisHGetObjFields(cacheKey, &token)
	if err != nil {
		return nil, err
	}
	if marker := fields["SubscriptionReset"]; marker != "" {
		return nil, subscriptionResetCacheMarker(marker)
	}
	if token.ImageQuotaPending > 0 {
		recoverImageQuota(cacheKey, "token")
		token = Token{}
		fields, err = common.RedisHGetObjFields(cacheKey, &token)
		if err != nil {
			return nil, err
		}
	}
	if err := verifyTokenCache(key, &token, fields); err != nil {
		return nil, err
	}
	return &token, nil
}

func verifyTokenCache(key string, token *Token, fields map[string]string) error {
	if fields["RoutingVersion"] != tokenRoutingCacheVersion || token.Id <= 0 {
		return fmt.Errorf("token cache is incomplete")
	}
	for _, field := range []string{"GroupPolicy", "BillingSource", "SubscriptionPlanId", "UserSubscriptionId", "WorkspaceId", "ImageFormat", "ImageStore"} {
		if _, ok := fields[field]; !ok {
			return fmt.Errorf("token cache is missing %s", field)
		}
	}
	token.ImageSettings = TokenImageSettings{Format: fields["ImageFormat"], Store: fields["ImageStore"]}.Normalized()
	token.Key = key
	expiresAt, err := strconv.ParseInt(fields["CacheExpiresAt"], 10, 64)
	if err != nil {
		return errAuthCacheIntegrity
	}
	mac, err := token.cacheMAC(expiresAt)
	if err != nil || !validAuthCacheMAC(mac, fields["CacheMAC"], expiresAt) {
		return errAuthCacheIntegrity
	}
	return nil
}
