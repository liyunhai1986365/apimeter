package model

import (
	"crypto/hmac"
	"errors"
	"time"

	"github.com/QuantumNous/new-api/common"
)

var errAuthCacheIntegrity = errors.New("authentication cache is unsigned, expired or inconsistent")

// Sign authoritative metadata only. The wallet and token counters are updated
// separately by atomic quota scripts, including during rolling upgrades.
func authCacheMAC(key string, metadata any) (string, error) {
	payload, err := common.Marshal(metadata)
	if err != nil {
		return "", err
	}
	return common.GenerateHMACWithKey([]byte("auth-cache-v1:"+common.CryptoSecret), key+"\x00"+string(payload)), nil
}

func validAuthCacheMAC(expected, actual string, expiresAt int64) bool {
	return expiresAt > time.Now().UnixMilli() && expected != "" && hmac.Equal([]byte(expected), []byte(actual))
}

func (u UserBase) cacheMAC() (string, error) {
	u.Quota = 0
	return authCacheMAC(getUserCacheKey(u.Id), []any{u, u.AuthVersion, u.SubaccountAuthVersion, u.CacheSchema, u.CacheExpiresAt})
}

func (token Token) cacheMAC(expiresAt int64) (string, error) {
	key := getTokenCacheKey(token.Key)
	token.Key = ""
	token.RemainQuota, token.UsedQuota, token.AccessedTime = 0, 0, 0
	if token.AllowIps != nil && *token.AllowIps == "" {
		token.AllowIps = nil
	}
	token.ImageSettings = token.ImageSettings.Normalized()
	return authCacheMAC(key, []any{token, token.AutoGroups, tokenRoutingCacheVersion, expiresAt})
}
