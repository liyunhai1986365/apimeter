package model

import (
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Reset receipts use the same monotonic IDs as reservations. This preserves
// ordering within one second and needs no extra read on the pre-consume path.
const subscriptionResetReceipt = "quota_reset"
const subscriptionBaselineReceipt = "quota_baseline"

func subscriptionResetKey(id int, token bool) string {
	if token {
		return fmt.Sprintf("quota-reset/token/%d", id)
	}
	return fmt.Sprintf("quota-reset/sub/%d", id)
}

// The subscription row is locked by all callers. The first manual reset also
// records the prior token cycle, since only the subscription balance is reset.
func recordSubscriptionResetTx(tx *gorm.DB, sub *UserSubscription, tokenReset bool) error {
	if !tokenReset {
		baseline := map[string]any{"request_id": subscriptionResetKey(sub.Id, true), "user_id": sub.UserId, "user_subscription_id": sub.Id, "status": subscriptionBaselineReceipt, "pre_consumed": 0, "created_at": sub.LastResetTime, "updated_at": common.GetTimestamp()}
		if err := tx.Model(&SubscriptionPreConsumeRecord{}).Clauses(clause.OnConflict{DoNothing: true}).Create(baseline).Error; err != nil {
			return err
		}
	}
	key := subscriptionResetKey(sub.Id, tokenReset)
	if err := tx.Where("request_id = ?", key).Delete(&SubscriptionPreConsumeRecord{}).Error; err != nil {
		return err
	}
	return tx.Create(&SubscriptionPreConsumeRecord{RequestId: key, UserId: sub.UserId, UserSubscriptionId: sub.Id, Status: subscriptionResetReceipt}).Error
}

type subscriptionCycle struct{ funding, token SubscriptionPreConsumeRecord }

func subscriptionCycleTx(tx *gorm.DB, sub *UserSubscription) (subscriptionCycle, error) {
	var rows []SubscriptionPreConsumeRecord
	err := lockForUpdate(tx).Where("request_id IN ?", []string{subscriptionResetKey(sub.Id, false), subscriptionResetKey(sub.Id, true)}).Find(&rows).Error
	var cycle subscriptionCycle
	for _, row := range rows {
		if row.Status == subscriptionResetReceipt && (row.CreatedAt > cycle.funding.CreatedAt || row.CreatedAt == cycle.funding.CreatedAt && row.Id > cycle.funding.Id) {
			cycle.funding = row
		}
		if row.RequestId == subscriptionResetKey(sub.Id, true) {
			cycle.token = row
		}
	}
	return cycle, err
}

func (hold SubscriptionHold) expired(marker SubscriptionPreConsumeRecord, schedule int64) bool {
	if marker.Status == subscriptionBaselineReceipt {
		return hold.ReceiptAt <= marker.CreatedAt && hold.Period < marker.CreatedAt
	}
	if marker.Id == 0 {
		return hold.Period < schedule
	}
	// MySQL 5.7 can reuse deleted AUTO_INCREMENT values after a restart.
	// Only use an ID to order two receipts issued in the same second.
	if hold.ReceiptAt > 0 && hold.ReceiptAt != marker.CreatedAt {
		return hold.ReceiptAt < marker.CreatedAt
	}
	if hold.ReceiptID > 0 && hold.ReceiptAt > 0 {
		return hold.ReceiptID < marker.Id
	}
	// Tasks created by pre-upgrade binaries have only a second-resolution time.
	return hold.Period <= marker.CreatedAt
}

func (c subscriptionCycle) adjust(hold SubscriptionHold, schedule int64, delta int) (int, int, SubscriptionHold) {
	tokenHold := hold.Quota
	if hold.TokenQuota != nil {
		tokenHold = *hold.TokenQuota
	}
	if hold.expired(c.token, schedule) {
		tokenHold = 0
	}
	fundingExpired := hold.expired(c.funding, schedule)
	if fundingExpired {
		hold.Quota = 0
	}
	funded := max(delta, -hold.Quota)
	tokenDelta := max(delta, -tokenHold)
	if c.funding.Id != 0 && fundingExpired {
		hold.ReceiptID, hold.ReceiptAt = c.funding.Id, c.funding.CreatedAt
	}
	hold.Period = schedule
	hold.Quota += funded
	tokenHold += tokenDelta
	hold.TokenQuota = nil
	if tokenHold != hold.Quota {
		hold.TokenQuota = &tokenHold
	}
	return funded, tokenDelta, hold
}

const subscriptionExtended = "extended"
const subscriptionTopUpPrefix = "quota-grow/"

func (r SubscriptionPreConsumeRecord) topUpPrefix() string {
	return fmt.Sprintf("%s%d/", subscriptionTopUpPrefix, r.Id)
}

// A request can grow on either side of a reset. Its original receipt and each
// committed increase retain their order relative to the two reset markers.
func (r SubscriptionPreConsumeRecord) reservationTx(tx *gorm.DB, cycle subscriptionCycle, schedule int64) (int, SubscriptionHold, error) {
	rows := []SubscriptionPreConsumeRecord{r}
	if r.Status == subscriptionExtended {
		var growth []SubscriptionPreConsumeRecord
		if err := lockForUpdate(tx).Where("request_id LIKE ?", r.topUpPrefix()+"%").Order("id").Find(&growth).Error; err != nil {
			return 0, SubscriptionHold{}, err
		}
		rows = append(rows, growth...)
	}
	var total, funded, linked int
	var latest SubscriptionHold
	for _, row := range rows {
		latest = SubscriptionHold{Period: row.CreatedAt, ReceiptID: row.Id, ReceiptAt: row.CreatedAt}
		amount := int(row.PreConsumed)
		total += amount
		if !latest.expired(cycle.funding, schedule) {
			funded += amount
		}
		if !latest.expired(cycle.token, schedule) {
			linked += amount
		}
	}
	_, _, hold := cycle.adjust(latest, schedule, 0)
	hold.Quota = funded
	if linked != funded {
		hold.TokenQuota = &linked
	}
	return total, hold, nil
}
