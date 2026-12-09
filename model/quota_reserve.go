package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

type cacheQuotaResult int

const (
	cacheQuotaInsufficient cacheQuotaResult = iota
	cacheQuotaOK
	cacheQuotaMiss
	quotaReservedInDB
	cacheQuotaNeedsRecovery
	cacheQuotaWriteThrough
)

// Early schema 3 hashes added authentication metadata without changing
// wallet fields. Preserve their pending debits until metadata is refreshed.
const walletQuotaSchemaScript = `
local function hasWalletQuotaSchema(key, current)
  local schema = tonumber(redis.call('HGET', key, 'CacheSchema') or '0')
  return schema == current or (current == 2 and schema == 3)
end
`

const userQuotaReserveScript = walletQuotaSchemaScript + `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or not hasWalletQuotaSchema(KEYS[1], tonumber(ARGV[3]))
  or redis.call('HEXISTS', KEYS[1], 'Quota') == 0 then
  return -1
end
local quota = tonumber(redis.call('HGET', KEYS[1], 'Quota'))
if quota == nil or quota < tonumber(ARGV[1]) then
  if redis.call('HEXISTS', KEYS[1], 'ImageQuotaPending') == 1 then return -2 end
  return 0
end
redis.call('HINCRBY', KEYS[1], 'Quota', -tonumber(ARGV[1]))
return 1`

const userQuotaDeltaScript = walletQuotaSchemaScript + `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or not hasWalletQuotaSchema(KEYS[1], tonumber(ARGV[3]))
  or redis.call('HEXISTS', KEYS[1], 'Quota') == 0 then
  return -1
end
redis.call('HINCRBY', KEYS[1], 'Quota', tonumber(ARGV[1]))
return 1`

// A resettable subscription token cannot leave a delta in a periodic batch
// that might flush after the next cycle. Old hashes have no source field yet.
const tokenQuotaPersistenceResult = `
if ARGV[4] == '1' then
  local source = redis.call('HGET', KEYS[1], 'BillingSource')
  if not source or source == 'subscription' then return 3 end
end
return 1`

const tokenQuotaReserveScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or redis.call('HEXISTS', KEYS[1], 'RemainQuota') == 0
  or redis.call('HEXISTS', KEYS[1], 'UsedQuota') == 0 then
  return -1
end
local remain = tonumber(redis.call('HGET', KEYS[1], 'RemainQuota'))
if remain == nil or remain < tonumber(ARGV[1]) then
  if redis.call('HEXISTS', KEYS[1], 'ImageQuotaPending') == 1 then return -2 end
  return 0
end
redis.call('HINCRBY', KEYS[1], 'RemainQuota', -tonumber(ARGV[1]))
redis.call('HINCRBY', KEYS[1], 'UsedQuota', tonumber(ARGV[1]))
redis.call('HSET', KEYS[1], 'AccessedTime', ARGV[3])
` + tokenQuotaPersistenceResult

const tokenQuotaDeltaScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or redis.call('HEXISTS', KEYS[1], 'RemainQuota') == 0
  or redis.call('HEXISTS', KEYS[1], 'UsedQuota') == 0 then
  return -1
end
redis.call('HINCRBY', KEYS[1], 'RemainQuota', tonumber(ARGV[1]))
redis.call('HINCRBY', KEYS[1], 'UsedQuota', -tonumber(ARGV[1]))
redis.call('HSET', KEYS[1], 'AccessedTime', ARGV[3])
` + tokenQuotaPersistenceResult

func quotaResultFromLua(result int, err error) (cacheQuotaResult, error) {
	if err != nil {
		return cacheQuotaMiss, err
	}
	switch result {
	case 1:
		return cacheQuotaOK, nil
	case 0:
		return cacheQuotaInsufficient, nil
	case -2:
		return cacheQuotaNeedsRecovery, nil
	case 3:
		return cacheQuotaWriteThrough, nil
	default:
		return cacheQuotaMiss, nil
	}
}

func cacheTryReserveUserQuota(userID int, amount int64) (cacheQuotaResult, error) {
	result, err := common.RDB.Eval(context.Background(), userQuotaReserveScript,
		[]string{getUserCacheKey(userID)}, amount, userID, userCacheSchemaVersion).Int()
	return quotaResultFromLua(result, err)
}

func cacheApplyUserQuotaDelta(userID int, delta int64) (cacheQuotaResult, error) {
	result, err := common.RDB.Eval(context.Background(), userQuotaDeltaScript,
		[]string{getUserCacheKey(userID)}, delta, userID, userCacheSchemaVersion).Int()
	return quotaResultFromLua(result, err)
}

func cacheTryReserveTokenQuota(id int, key string, amount int64) (cacheQuotaResult, error) {
	return changeTokenQuotaCache(tokenQuotaReserveScript, id, key, amount, false)
}

func cacheApplyTokenQuotaDelta(id int, key string, delta int64) (cacheQuotaResult, error) {
	return changeTokenQuotaCache(tokenQuotaDeltaScript, id, key, delta, false)
}

func changeTokenQuotaCache(script string, id int, key string, delta int64, classifyBatch bool) (cacheQuotaResult, error) {
	batch := 0
	if classifyBatch {
		batch = 1
	}
	result, err := common.RDB.Eval(context.Background(), script,
		[]string{getTokenCacheKey(key)}, delta, id, common.GetTimestamp(), batch).Int()
	return quotaResultFromLua(result, err)
}

// persistUserQuotaDelta 把已在缓存侧预扣成功的增量落库；批量模式下入队，
// 直写模式下要求行存在（用户已删除时报错，交由调用方补偿缓存）。
func persistUserQuotaDelta(id int, delta int, durable bool) error {
	if !durable && common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeUserQuota, id, delta)
		return nil
	}
	result := DB.Model(&User{}).Where("id = ?", id).Update("quota", gorm.Expr("quota + ?", delta))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func persistTokenQuotaDelta(id int, delta int, durable bool) error {
	if !durable && common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeTokenQuota, id, delta)
		return nil
	}
	changed, err := debitTokenQuotaDB(DB, id, -delta)
	if err != nil {
		return err
	}
	if !changed {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func debitTokenQuotaDB(db *gorm.DB, id, quota int) (bool, error) {
	result := db.Model(&Token{}).Where("id = ?", id).Updates(map[string]any{
		"remain_quota":  gorm.Expr("remain_quota - ?", quota),
		"used_quota":    gorm.Expr("used_quota + ?", quota),
		"accessed_time": common.GetTimestamp(),
	})
	return result.RowsAffected == 1, result.Error
}

func reserveUserQuotaDB(db *gorm.DB, id int, quota int) (bool, error) {
	result := db.Model(&User{}).
		Where("id = ? AND quota >= ?", id, quota).
		Update("quota", gorm.Expr("quota - ?", quota))
	return result.RowsAffected == 1, result.Error
}

func reserveTokenQuotaDB(db *gorm.DB, id int, quota int) (bool, error) {
	return debitTokenQuotaDB(db.Where("remain_quota >= ?", quota), id, quota)
}

// A concurrent image reservation or token edit can prevent hydration on a
// cache miss. Hold our own guard through the SQL write, so releasing the
// other guard cannot let an older snapshot populate the hash. Re-check
// after acquiring it: a live hash might already contain queued debits.
func reserveColdQuota(cacheKey, kind string, id, quota int, tryCache func() (cacheQuotaResult, error),
	reserveDB func(*gorm.DB, int, int) (bool, error)) (cacheQuotaResult, error) {
	ctx, cancel := context.WithTimeout(DB.Statement.Context, imageQuotaTransactionTimeout)
	defer cancel()
	guard, err := beginImageQuotaCacheMutation(ctx, cacheKey, id, kind)
	defer guard.finish(true) // This guard never creates a Redis debit marker.
	if err != nil {
		return cacheQuotaMiss, err
	}
	if result, err := tryCache(); err != nil || result != cacheQuotaMiss {
		return result, err
	}
	ok, err := reserveDB(DB.WithContext(ctx), id, quota)
	if err != nil || !ok {
		return cacheQuotaInsufficient, err
	}
	return quotaReservedInDB, nil
}

// TryReserveUserQuota atomically checks and deducts a user's wallet quota.
// 缓存命中时以缓存余额为准（避免批量模式下过期的数据库余额放大并发超扣）；
// Redis 异常或水合失败时降级为数据库条件更新，保证服务可用。
func TryReserveUserQuota(id int, quota int) (bool, error) {
	return tryReserveUserQuota(id, quota, false)
}

func TryReserveTaskUserQuota(id int, quota int) (bool, error) {
	return tryReserveUserQuota(id, quota, true)
}

func tryReserveUserQuota(id int, quota int, durable bool) (bool, error) {
	if quota < 0 {
		return false, errors.New("quota 不能为负数！")
	}
	if quota == 0 {
		return true, nil
	}
	if !common.RedisEnabled {
		return reserveUserQuotaDB(DB, id, quota)
	}

	tryCache := func() (cacheQuotaResult, error) { return cacheTryReserveUserQuota(id, int64(quota)) }
	result, err := tryCache()
	if err == nil && result == cacheQuotaMiss {
		if _, hydrateErr := GetUserCache(id); hydrateErr == nil {
			result, err = tryCache()
		}
	}
	if err != nil {
		common.SysLog("user quota cache reserve unavailable, falling back to database: " + err.Error())
		return reserveUserQuotaDB(DB, id, quota)
	}
	if result == cacheQuotaMiss {
		result, err = reserveColdQuota(getUserCacheKey(id), "wallet", id, quota, tryCache, reserveUserQuotaDB)
		if err != nil || result == quotaReservedInDB {
			return result == quotaReservedInDB, err
		}
	}
	if result == cacheQuotaInsufficient {
		return false, nil
	}
	if result == cacheQuotaNeedsRecovery {
		recoverImageQuota(getUserCacheKey(id), "wallet")
		if result, err = tryCache(); err != nil || result != cacheQuotaOK {
			return false, err
		}
	}
	if err = persistUserQuotaDelta(id, -quota, durable); err != nil {
		compensated, compensateErr := cacheApplyUserQuotaDelta(id, int64(quota))
		if compensateErr != nil || compensated != cacheQuotaOK {
			common.SysError(fmt.Sprintf("failed to compensate reserved user quota: result=%d error=%v", compensated, compensateErr))
		}
		return false, err
	}
	return true, nil
}

// TryReserveTokenQuota atomically checks and deducts a token quota. Unlimited
// tokens skip the balance check but still update remain/used accounting.
func TryReserveTokenQuota(id int, key string, quota int, unlimited bool) (bool, error) {
	return tryReserveTokenQuota(id, key, quota, unlimited, false)
}

func TryReserveTaskTokenQuota(id int, key string, quota int, unlimited bool) (bool, error) {
	return tryReserveTokenQuota(id, key, quota, unlimited, true)
}

func tryReserveTokenQuota(id int, key string, quota int, unlimited bool, durable bool) (bool, error) {
	if quota < 0 {
		return false, errors.New("quota 不能为负数！")
	}
	if quota == 0 {
		return true, nil
	}
	if unlimited && !durable {
		return true, DecreaseTokenQuota(id, key, quota)
	}
	reserveDB := reserveTokenQuotaDB
	if unlimited {
		reserveDB = debitTokenQuotaDB
	}
	if !common.RedisEnabled {
		return reserveDB(DB, id, quota)
	}
	tryCache := func() (cacheQuotaResult, error) {
		if unlimited {
			return changeTokenQuotaCache(tokenQuotaDeltaScript, id, key, -int64(quota), common.BatchUpdateEnabled && !durable)
		}
		return changeTokenQuotaCache(tokenQuotaReserveScript, id, key, int64(quota), common.BatchUpdateEnabled && !durable)
	}
	result, err := tryCache()
	if err == nil && result == cacheQuotaMiss {
		if _, hydrateErr := GetTokenByKey(key, true); hydrateErr == nil {
			result, err = tryCache()
		}
	}
	if err != nil {
		common.SysLog("token quota cache reserve unavailable, falling back to database: " + err.Error())
		return reserveDB(DB, id, quota)
	}
	if result == cacheQuotaMiss {
		result, err = reserveColdQuota(getTokenCacheKey(key), "token", id, quota, tryCache, reserveDB)
		if err != nil || result == quotaReservedInDB {
			return result == quotaReservedInDB, err
		}
	}
	if result == cacheQuotaInsufficient {
		return false, nil
	}
	if result == cacheQuotaNeedsRecovery {
		recoverImageQuota(getTokenCacheKey(key), "token")
		if result, err = tryCache(); err != nil || (result != cacheQuotaOK && result != cacheQuotaWriteThrough) {
			return false, err
		}
	}
	if err = persistTokenQuotaDelta(id, -quota, durable || result == cacheQuotaWriteThrough); err != nil {
		compensated, compensateErr := cacheApplyTokenQuotaDelta(id, key, int64(quota))
		if compensateErr != nil || compensated != cacheQuotaOK {
			common.SysError(fmt.Sprintf("failed to compensate reserved token quota: result=%d error=%v", compensated, compensateErr))
		}
		return false, err
	}
	return true, nil
}
