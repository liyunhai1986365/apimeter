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
)

// Early schema 3 hashes added authentication metadata without changing
// wallet fields. Preserve their pending debits until metadata is refreshed.
const walletQuotaSchemaScript = `
local function hasWalletQuotaSchema(key, current)
  local schema = tonumber(redis.call('HGET', key, 'CacheSchema') or '0')
  return schema == current or (current == 2 and schema == 3)
end
`

const userQuotaDeltaScript = walletQuotaSchemaScript + `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or not hasWalletQuotaSchema(KEYS[1], tonumber(ARGV[3]))
  or redis.call('HEXISTS', KEYS[1], 'Quota') == 0 then
  return -1
end
redis.call('HINCRBY', KEYS[1], 'Quota', tonumber(ARGV[1]))
return 1`

func quotaResultFromLua(result int, err error) (cacheQuotaResult, error) {
	if err != nil {
		return cacheQuotaMiss, err
	}
	switch result {
	case 1:
		return cacheQuotaOK, nil
	case 0:
		return cacheQuotaInsufficient, nil
	default:
		return cacheQuotaMiss, nil
	}
}

func cacheApplyUserQuotaDelta(userID int, delta int64) (cacheQuotaResult, error) {
	result, err := common.RDB.Eval(context.Background(), userQuotaDeltaScript,
		[]string{getUserCacheKey(userID)}, delta, userID, userCacheSchemaVersion).Int()
	return quotaResultFromLua(result, err)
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

// Direct mutations fence cache fills across the SQL write. Only the owner
// still listed in the pending set can publish a delta, even if Redis retries
// the script after losing a reply. Never compensate an ambiguous SQL commit.
const publishBalanceScript = `
local clock = redis.call('TIME')
local now = tonumber(clock[1]) * 1000 + math.floor(tonumber(clock[2]) / 1000)
local untilMS = tonumber(redis.call('ZSCORE', KEYS[3], ARGV[1]) or '0')
redis.call('ZREM', KEYS[3], ARGV[1])
redis.call('SET', KEYS[2], ARGV[2], 'PX', ARGV[3])
if redis.call('HGET', KEYS[1], 'Id') ~= ARGV[4] then return 0 end
if untilMS <= now or ARGV[5] == 'invalidate' then
  redis.call('DEL', KEYS[1])
  return 0
end
if ARGV[5] == 'token' then
  redis.call('HINCRBY', KEYS[1], 'RemainQuota', ARGV[6])
  redis.call('HINCRBY', KEYS[1], 'UsedQuota', ARGV[7])
  redis.call('HSET', KEYS[1], 'AccessedTime', ARGV[8])
else
  redis.call('HINCRBY', KEYS[1], 'Quota', ARGV[6])
end
return 1`

func writeBalance(key, kind string, id, delta int, conditional bool, write func(*gorm.DB) (bool, error)) (bool, error) {
	ctx, cancel := context.WithTimeout(DB.Statement.Context, imageQuotaTransactionTimeout)
	defer cancel()
	var guard *imageQuotaCacheMutation
	if common.RedisEnabled {
		var err error
		guard, err = beginImageQuotaCacheMutation(ctx, key, id, kind)
		if err != nil {
			kind = "invalidate"
		}
	}
	var changed bool
	var err error
	queued := false
	if kind == "invalidate" {
		// Redis was unavailable before the write. Record eviction and the
		// balance in one transaction, so reconnect cannot resurrect old funds.
		err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var writeErr error
			changed, writeErr = write(tx)
			if writeErr != nil || !changed {
				return writeErr
			}
			queued = true
			return CreateTaskSubmissionTx(tx, guard.invalidation())
		})
	} else {
		changed, err = write(DB.WithContext(ctx))
	}
	if !changed && err == nil {
		if !conditional {
			err = gorm.ErrRecordNotFound
		} else if guard != nil {
			// Distinguish insufficient funds from deletion behind a live hash.
			var row struct{ Id int }
			var table any = &User{}
			if guard.kind == "token" {
				table = &Token{}
			}
			err = DB.WithContext(ctx).Model(table).Select("id").Where("id = ?", id).Take(&row).Error
		}
	}
	if guard != nil {
		if !changed || err != nil {
			kind = "invalidate"
		}
		if cacheErr := common.RDB.Eval(context.Background(), publishBalanceScript, guard.keys(), guard.owner, newQuotaCacheEpoch(), imageQuotaCacheLease.Milliseconds(), id, kind, delta, -delta, common.GetTimestamp()).Err(); cacheErr != nil {
			common.SysError(fmt.Sprintf("failed to publish %s balance id=%d: %v", guard.kind, id, cacheErr))
			// The SQL write may already be committed. Return its original
			// result even if scheduling cache cleanup also encounters an outage.
			if !queued {
				if saveErr := CreateTaskSubmissionTx(DB, guard.invalidation()); saveErr != nil {
					common.SysError("failed to schedule balance cache invalidation: " + saveErr.Error())
				}
			}
		}
	}
	return changed && err == nil, err
}

func TryReserveUserQuota(id, quota int) (bool, error) {
	if quota < 0 {
		return false, errors.New("quota 不能为负数！")
	}
	if quota == 0 {
		return true, nil
	}
	if common.RedisEnabled {
		values, err := common.RDB.HMGet(context.Background(), getUserCacheKey(id), "Quota", "ImageQuotaPending").Result()
		if err == nil && (values[0] == nil || values[1] != nil) {
			_, _ = GetUserCache(id)
		}
	}
	return writeBalance(getUserCacheKey(id), "wallet", id, -quota, true, func(db *gorm.DB) (bool, error) {
		return reserveUserQuotaDB(db, id, quota)
	})
}
func TryReserveTaskUserQuota(id, quota int) (bool, error) { return TryReserveUserQuota(id, quota) }

func TryReserveTokenQuota(id int, key string, quota int, unlimited bool) (bool, error) {
	if quota < 0 {
		return false, errors.New("quota 不能为负数！")
	}
	if quota == 0 {
		return true, nil
	}
	if common.RedisEnabled {
		_, _ = GetTokenByKey(key, false)
	}
	return writeBalance(getTokenCacheKey(key), "token", id, -quota, !unlimited, func(db *gorm.DB) (bool, error) {
		if unlimited {
			return debitTokenQuotaDB(db, id, quota)
		}
		return reserveTokenQuotaDB(db, id, quota)
	})
}
func TryReserveTaskTokenQuota(id int, key string, quota int, unlimited bool) (bool, error) {
	return TryReserveTokenQuota(id, key, quota, unlimited)
}
