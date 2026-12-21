package model

import (
	"strconv"
	"time"

	"gorm.io/gorm"
)

// Each source releases its DB connection after a bounded read. In particular
// a legacy task lookup must not wait for a cursor on the same connection.
type billingUsageCursor struct {
	items []BillingUsageItem
	load  func() ([]BillingUsageItem, error)
}

func (c *billingUsageCursor) peek() (*BillingUsageItem, error) {
	for len(c.items) == 0 && c.load != nil {
		batch, err := c.load()
		if err != nil {
			return nil, err
		}
		if batch == nil {
			c.load = nil
			break
		}
		c.items = batch
	}
	if len(c.items) == 0 {
		return nil, nil
	}
	return &c.items[0], nil
}

// Synthetic IDs decrease with increasing source IDs. Each source therefore
// uses the same order as the final (billed_at DESC, synthetic ID DESC) merge.
func usageCursor[T any](q *gorm.DB, stamp string, synthetic bool, key func(*T) (int64, int), convert func([]T) ([]BillingUsageItem, error)) billingUsageCursor {
	if q == nil {
		return billingUsageCursor{}
	}
	order, op := " DESC", "<"
	if synthetic {
		order, op = " ASC", ">"
	}
	q = q.Order(stamp + " DESC, id" + order).Limit(billingReadBatch)
	var at int64
	var id int
	first, done := true, false
	return billingUsageCursor{load: func() ([]BillingUsageItem, error) {
		if done {
			return nil, nil
		}
		page := q.Session(&gorm.Session{})
		if !first {
			page = page.Where("("+stamp+" < ? OR ("+stamp+" = ? AND id "+op+" ?))", at, at, id)
		}
		var batch []T
		if err := page.Find(&batch).Error; err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			return nil, nil
		}
		first, done = false, len(batch) < billingReadBatch
		at, id = key(&batch[len(batch)-1])
		return convert(batch)
	}}
}

func billingUsagePage(posted *gorm.DB, filter BillingUsageItemQuery, offset, limit int) ([]BillingUsageItem, error) {
	logs, ledger := unprojectedBillingQueries(LOG_DB, filter)
	// fillBillingUsagePeriod assigns the current time to legacy undated logs.
	// Freeze that value for this read so a second boundary cannot move a row.
	now := time.Now().Unix()
	stamp := "CASE WHEN created_at > 0 THEN created_at ELSE " + strconv.FormatInt(now, 10) + " END"
	raw := usageCursor(logs, stamp, true, func(row *billingLogRow) (int64, int) {
		if row.CreatedAt <= 0 {
			return now, row.Id
		}
		return row.CreatedAt, row.Id
	}, func(batch []billingLogRow) ([]BillingUsageItem, error) {
		if err := classifyBillingBatch(LOG_DB, batch); err != nil {
			return nil, err
		}
		items := make([]BillingUsageItem, 0, len(batch))
		for i := range batch {
			if batch[i].CreatedAt <= 0 {
				batch[i].CreatedAt = now
			}
			if row, ok := unprojectedUsage(&batch[i].Log); ok {
				items = append(items, row.BillingUsageItem)
			}
		}
		return items, nil
	})
	refunds := usageCursor(ledger, "COALESCE(occurred_at,0)", true, func(e *AccountLedgerEntry) (int64, int) { return e.OccurredAt, e.Id }, func(batch []AccountLedgerEntry) ([]BillingUsageItem, error) {
		items := make([]BillingUsageItem, len(batch))
		for i := range batch {
			items[i] = usageFromRefundLedger(&batch[i])
		}
		return items, nil
	})
	firstLog, err := raw.peek()
	if err != nil {
		return nil, err
	}
	firstRefund, err := refunds.peek()
	if err != nil {
		return nil, err
	}
	if firstLog == nil && firstRefund == nil {
		var items []BillingUsageItem
		err := posted.Order("billed_at desc, id desc").Offset(offset).Limit(limit).Find(&items).Error
		return items, err
	}
	stored := usageCursor(posted, "COALESCE(billed_at,0)", false, func(i *BillingUsageItem) (int64, int) { return i.BilledAt, i.Id }, func(batch []BillingUsageItem) ([]BillingUsageItem, error) { return batch, nil })
	result := make([]BillingUsageItem, 0, limit)
	for len(result) < limit {
		var next *billingUsageCursor
		for _, source := range []*billingUsageCursor{&stored, &raw, &refunds} {
			item, err := source.peek()
			if err != nil {
				return nil, err
			}
			if item == nil {
				continue
			}
			if next == nil || item.BilledAt > next.items[0].BilledAt || (item.BilledAt == next.items[0].BilledAt && item.Id > next.items[0].Id) {
				next = source
			}
		}
		if next == nil {
			break
		}
		if offset > 0 {
			offset--
		} else {
			result = append(result, next.items[0])
		}
		next.items = next.items[1:]
	}
	return result, nil
}
