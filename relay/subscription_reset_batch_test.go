package relay

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSubscriptionResetContinuesPastPendingToken(t *testing.T) {
	_, first := setupImageReservationSession(t, true, true)
	if !common.RedisEnabled {
		useImageTaskTestRedis(t, miniredis.RunT(t).Addr())
	}
	db := model.DB
	now := model.GetDBTimestamp()
	require.NoError(t, db.Model(&model.SubscriptionPlan{}).Where("id = ?", 724).Updates(map[string]any{
		"quota_reset_period": model.SubscriptionResetCustom, "quota_reset_custom_seconds": 3600,
	}).Error)
	model.InvalidateSubscriptionPlanCache(724)
	t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(724) })
	require.NoError(t, db.Model(&model.UserSubscription{}).Where("id = ?", 725).Updates(map[string]any{
		"last_reset_time": now - 3605, "next_reset_time": now - 5,
	}).Error)
	second := model.UserSubscription{Id: 726, UserId: first.UserId, PlanId: 724, AmountUsed: 400, AmountTotal: 100000,
		Status: "active", StartTime: now - 3700, EndTime: now + 4000, LastResetTime: now - 3605, NextResetTime: now - 5}
	require.NoError(t, db.Create(&second).Error)
	_, err := model.GetTokenByKey(first.TokenKey, false)
	require.NoError(t, err)
	hash := "token:" + common.GenerateHMAC(first.TokenKey)
	require.NoError(t, common.RDB.HIncrBy(t.Context(), hash, "RemainQuota", -1).Err())
	require.NoError(t, common.RDB.HIncrBy(t.Context(), hash, "UsedQuota", 1).Err())
	n, err := model.ResetDueSubscriptions(2)
	require.ErrorContains(t, err, "subscription 725")
	require.Equal(t, 1, n)
	require.NoError(t, db.First(&second, 726).Error)
	require.Zero(t, second.AmountUsed)
	require.Greater(t, second.NextResetTime, now)
	var blocked model.UserSubscription
	require.NoError(t, db.First(&blocked, 725).Error)
	require.Equal(t, now-5, blocked.NextResetTime)
	require.NoError(t, common.RDB.HIncrBy(t.Context(), hash, "RemainQuota", 1).Err())
	require.NoError(t, common.RDB.HIncrBy(t.Context(), hash, "UsedQuota", -1).Err())
	n, err = model.ResetDueSubscriptions(2)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.NoError(t, db.First(&blocked, 725).Error)
	require.Greater(t, blocked.NextResetTime, now)
	t.Logf("both subscriptions reset, recovered subscription %d", blocked.Id)
}

func TestSubscriptionResetSkipsChangedCandidate(t *testing.T) {
	for _, change := range []string{"period", "plan"} {
		t.Run(change, func(t *testing.T) {
			_, info := setupImageReservationSession(t, true, true)
			db := model.DB
			now := model.GetDBTimestamp()
			scanned := map[string]any{"last_reset_time": now - 3601, "next_reset_time": now - 5}
			changed := map[string]any{"next_reset_time": now - 1}
			if change == "plan" {
				// The old plan disappeared before the candidate was locked.
				scanned["plan_id"] = 729
				changed = map[string]any{"plan_id": 724}
			}
			sub := db.Model(&model.UserSubscription{}).Where("id = ?", info.SubscriptionId)
			require.NoError(t, sub.Updates(scanned).Error)
			wrote := false
			const cb = "test:subscription_changed_after_scan"
			require.NoError(t, db.Callback().Query().After("gorm:query").Register(cb, func(tx *gorm.DB) {
				if _, ok := tx.Statement.Dest.(*[]model.UserSubscription); ok && !wrote {
					wrote = true
					tx.AddError(sub.Updates(changed).Error)
				}
			}))
			count, resetErr := model.ResetDueSubscriptions(1)
			require.NoError(t, db.Callback().Query().Remove(cb))
			require.True(t, wrote)
			require.NoError(t, resetErr)
			require.Zero(t, count)
			var current model.UserSubscription
			require.NoError(t, db.First(&current, info.SubscriptionId).Error)
			require.EqualValues(t, 10000, current.AmountUsed)
		})
	}
}
