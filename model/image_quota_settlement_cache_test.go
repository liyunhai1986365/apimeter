package model

import (
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestImageQuotaRefundBecomesSpendableOnlyAfterCommit(t *testing.T) {
	for _, outcome := range []string{"commit", "rollback"} {
		t.Run(outcome, func(t *testing.T) {
			truncateTables(t)
			resetBatchUpdateTestState(t)
			server := useUserCacheMiniRedis(t)
			common.SyncFrequency = 600
			common.BatchUpdateEnabled = true
			user := createReserveTestUser(t, 100)
			token := createReserveTestToken(t, 100)
			ok, err := TryReserveUserQuota(user.Id, 30)
			require.NoError(t, err)
			require.True(t, ok)
			ok, err = TryReserveTokenQuota(token.Id, token.Key, 30, false)
			require.NoError(t, err)
			require.True(t, ok)
			walletKey, tokenKey := getUserCacheKey(user.Id), getTokenCacheKey(token.Key)
			task := Task{TaskID: common.GetRandomString(16), Status: TaskStatusInProgress, Quota: 30}
			require.NoError(t, task.Insert())
			// Force recovery to resolve each signed marker from SQL.
			outage := &imageQuotaCleanupOutage{}
			outage.down.Store(true)
			common.RDB.AddHook(outage)
			if outcome == "rollback" {
				failNextImageUpdate(t, "tokens")
			}
			const callback = "test:observe_uncommitted_image_refund"
			observed := false
			require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
				if tx.Statement.Table != "users" || observed {
					return
				}
				observed = true
				require.Equal(t, "70", server.HGet(walletKey, "Quota"))
				require.Equal(t, "70", server.HGet(tokenKey, "RemainQuota"))
			}))
			t.Cleanup(func() { require.NoError(t, DB.Callback().Update().Remove(callback)) })
			err = SettleImageTaskQuota(ImageTaskQuotaReservation{UserID: user.Id, TokenID: token.Id, TokenKey: token.Key}, -20, func(tx *gorm.DB) error {
				task.Quota, task.Status = 10, TaskStatusSuccess
				won, err := task.UpdateWithStatusTx(tx, TaskStatusInProgress)
				require.True(t, won)
				return err
			})
			want := 90
			if outcome == "rollback" {
				require.ErrorIs(t, err, ErrImageTaskTokenReservation)
				want = 70
			} else {
				require.NoError(t, err)
			}
			require.True(t, observed)
			require.Equal(t, "70", server.HGet(walletKey, "Quota"))
			require.Equal(t, "70", server.HGet(tokenKey, "RemainQuota"))
			outage.down.Store(false)
			server.FastForward(imageQuotaCacheLease + time.Second)
			for range 2 { // Duplicate readers must not credit a refund twice.
				recoverImageQuota(walletKey, "wallet")
				recoverImageQuota(tokenKey, "token")
				require.Equal(t, strconv.Itoa(want), server.HGet(walletKey, "Quota"))
				require.Equal(t, strconv.Itoa(want), server.HGet(tokenKey, "RemainQuota"))
				require.Equal(t, strconv.Itoa(100-want), server.HGet(tokenKey, "UsedQuota"))
			}
			// The regular queued debit and the synchronous image refund coexist.
			batchUpdate()
			require.Equal(t, want, getUserQuotaFromDB(t, user.Id))
			require.Equal(t, want, getTokenFromDB(t, token.Id).RemainQuota)
		})
	}
}

func TestLocalImageRefundReadBeforeLeaseExpiry(t *testing.T) {
	for _, outcome := range []string{"commit", "rollback", "missing receipt", "different receipt", "remote failure", "different accounts", "pending plan"} {
		t.Run(outcome, func(t *testing.T) {
			truncateTables(t)
			resetBatchUpdateTestState(t)
			server := useUserCacheMiniRedis(t)
			common.SyncFrequency = 600
			common.BatchUpdateEnabled = true
			user := createReserveTestUser(t, 790)
			token := createReserveTestToken(t, 790)
			token.UserId, token.UsedQuota = user.Id, 5210
			require.NoError(t, DB.Save(&token).Error)
			require.NoError(t, populateUserCache(user))
			_, err := cacheInitToken(token)
			require.NoError(t, err)
			walletKey, tokenKey := getUserCacheKey(user.Id), getTokenCacheKey(token.Key)
			task := Task{TaskID: common.GetRandomString(16), UserId: user.Id, TokenId: token.Id, Status: TaskStatusInProgress, Quota: 5210,
				PrivateData: TaskPrivateData{AsyncImage: true, TokenId: token.Id, BillingSource: BillingSourceWallet}}
			require.NoError(t, task.Insert())
			outage := &imageQuotaCleanupOutage{}
			outage.down.Store(true)
			common.RDB.AddHook(outage)
			if outcome == "rollback" {
				failNextImageUpdate(t, "tokens")
			}
			err = SettleImageTaskQuota(ImageTaskQuotaReservation{UserID: user.Id, TokenID: token.Id, TokenKey: token.Key, RefundUndelivered: true}, -5210, func(tx *gorm.DB) error {
				task.Status, task.Quota = TaskStatusFailure, 0
				won, err := task.UpdateWithStatusTx(tx, TaskStatusInProgress)
				require.True(t, won)
				return err
			})
			if outcome == "rollback" {
				require.ErrorIs(t, err, ErrImageTaskTokenReservation)
			} else {
				require.NoError(t, err)
				// Exercise the read-time proof against incomplete or unrelated rows.
				switch outcome {
				case "missing receipt":
					task.PrivateData.ImageQuotaReceipts = nil
				case "different receipt":
					task.PrivateData.ImageQuotaReceipts = &[]string{"settled:other"}
				case "remote failure":
					task.PrivateData.UpstreamTaskID = "remote-task"
				case "different accounts":
					task.UserId++
					task.TokenId++
					task.PrivateData.TokenId++
				case "pending plan":
					task.PrivateData.PendingImageSettlement = &ImageSettlement{DeliveryFailure: "retry"}
				}
				if outcome != "commit" {
					require.NoError(t, DB.Model(&task).UpdateColumns(map[string]any{
						"user_id": task.UserId, "token_id": task.TokenId, "private_data": task.PrivateData,
					}).Error)
				}
			}
			require.Equal(t, "790", server.HGet(walletKey, "Quota"))
			require.Equal(t, "790", server.HGet(tokenKey, "RemainQuota"))
			outage.down.Store(false)
			want := 790
			if outcome == "commit" {
				want = 6000
			}
			// Two readers can observe the same marker before either runs the
			// finishing Lua script. Neither may add a second credit.
			for _, entry := range []struct{ key, kind string }{{walletKey, "wallet"}, {tokenKey, "token"}} {
				hook := &imageQuotaCacheInterleave{script: imageQuotaCacheFinishScript, key: entry.key,
					before: func() { recoverImageQuota(entry.key, entry.kind) }}
				common.RDB.AddHook(hook)
			}
			for range 2 {
				wallet, err := GetUserCache(user.Id)
				require.NoError(t, err)
				require.Equal(t, want, wallet.Quota)
				cached, err := GetTokenByKey(token.Key, false)
				require.NoError(t, err)
				require.Equal(t, want, cached.RemainQuota)
				require.Equal(t, 6000-want, cached.UsedQuota)
			}
			if outcome == "commit" {
				require.Empty(t, server.HGet(walletKey, "ImageQuotaPending"))
				require.Empty(t, server.HGet(tokenKey, "ImageQuotaPending"))
				require.Equal(t, want, getUserQuotaFromDB(t, user.Id))
				require.Equal(t, want, getTokenFromDB(t, token.Id).RemainQuota)
			} else {
				require.Equal(t, "1", server.HGet(walletKey, "ImageQuotaPending"))
				require.Equal(t, "1", server.HGet(tokenKey, "ImageQuotaPending"))
			}
		})
	}
}
