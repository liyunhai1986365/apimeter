package model

import (
	"sort"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// A reused numeric ID does not establish that a retained log belongs to an
// older posting. Empty historical request IDs alone cannot distinguish events.
func differentBillingEvent(db *gorm.DB, a, b string) string {
	left, right := a+".request_id", b+".request_id"
	compare := billingRequestID(db, left) + " <> " + billingRequestID(db, right)
	return "COALESCE((" + a + ".user_id <> " + b + ".user_id OR (" + a + ".token_id > 0 AND " + b + ".token_id > 0 AND " + a + ".token_id <> " + b + ".token_id) OR (" + left + " <> '' AND " + right + " <> '' AND " + compare + ")), FALSE)"
}

func billingRequestID(db *gorm.DB, column string) string {
	if db.Dialector.Name() == "mysql" {
		return "BINARY " + column
	}
	return column
}

type readBillingUsage struct {
	BillingUsageItem
	Requests int64
}

// Older ledger writers sometimes recorded the original log ID in source_id only.
func ledgerMatchesID(db *gorm.DB, table, id string) string {
	cast := "TEXT"
	if db.Dialector.Name() == "mysql" {
		cast = "BINARY"
	}
	return "(account_ledger_entries.log_id = " + id +
		" OR (COALESCE(account_ledger_entries.log_id,0) = 0 AND account_ledger_entries.source_type IN ('log','billing_usage') AND account_ledger_entries.source_id = CAST(" + id + " AS " + cast + "))) AND NOT (" +
		differentBillingEvent(db, table, "account_ledger_entries") + ")"
}

func ledgerOnlyRefunds(db *gorm.DB) *gorm.DB {
	item := db.Model(&BillingUsageItem{}).Select("1").Where("settlement_amount <= 0").Where(ledgerMatchesID(db, "billing_usage_items", "billing_usage_items.log_id"))
	raw := db.Model(&Log{}).Select("1").Where("type = ?", LogTypeRefund).Where(ledgerMatchesID(db, "logs", "logs.id"))
	return db.Model(&AccountLedgerEntry{}).Where("entry_type = ? AND NOT EXISTS (?) AND NOT EXISTS (?)", AccountLedgerEntryTypeRefund, item, raw).Scopes(excludeUserProviderLedger)
}

func usageFromRefundLedger(entry *AccountLedgerEntry) BillingUsageItem {
	// The ledger has no pricing group or discount. Expose the documented
	// settlement and leave unavailable pricing dimensions unspecified.
	return BillingUsageItem{Id: -entry.Id*2 + 1, UserId: entry.UserId, TokenId: entry.TokenId, TokenName: entry.TokenName, LogId: entry.LogId,
		RequestId: entry.RequestId, ModelName: entry.ModelName, BillingSource: entry.AccountType,
		OriginalAmount: -entry.Amount, SettlementAmount: -entry.Amount, BilledAt: entry.OccurredAt, BillingDate: entry.LedgerDate, BillingMonth: entry.LedgerMonth}
}

func matchingBillingItem(db *gorm.DB) *gorm.DB {
	return db.Model(&BillingUsageItem{}).Select("1").Where("billing_usage_items.log_id = logs.id").
		Where("NOT (" + differentBillingEvent(db, "billing_usage_items", "logs") + ")")
}

// These rows are computed from the source on read. Both owners retain their
// original request IDs and posting amounts, even after the database restarts.
func readUnprojectedBillingUsage(query BillingUsageItemQuery) ([]readBillingUsage, error) {
	tx := LOG_DB.Model(&Log{}).Where("user_id > 0 AND type IN ? AND NOT EXISTS (?)", []int{LogTypeConsume, LogTypeRefund}, matchingBillingItem(LOG_DB))
	if query.UserId > 0 {
		tx = tx.Where("user_id = ?", query.UserId)
	}
	if q := strings.TrimSpace(query.RequestId); q != "" {
		tx = tx.Where(billingRequestID(LOG_DB, "request_id")+" = ?", q)
	}
	if q := strings.TrimSpace(query.ModelName); q != "" {
		tx = tx.Where("model_name = ?", q)
	}
	if q := strings.TrimSpace(query.TokenName); q != "" {
		tx = tx.Where("token_name = ?", q)
	}
	if q := strings.TrimSpace(query.Group); q != "" {
		tx = tx.Where(logGroupCol+" = ?", q)
	}
	if query.StartTime > 0 {
		tx = tx.Where("created_at >= ?", query.StartTime)
	}
	if query.EndTime > 0 {
		tx = tx.Where("created_at <= ?", query.EndTime)
	}
	if month := strings.TrimSpace(query.BillingMonth); month != "" {
		first, err := time.Parse("2006-01", month)
		if err != nil {
			return nil, nil
		}
		tx = tx.Where("created_at >= ? AND created_at < ?", first.Unix(), first.AddDate(0, 1, 0).Unix())
	}
	var logs []*Log
	if err := tx.Order("id").Find(&logs).Error; err != nil {
		return nil, err
	}
	if err := classifyLegacyImageReleases(LOG_DB, logs); err != nil {
		return nil, err
	}
	rows := make([]readBillingUsage, 0, len(logs))
	for i := range logs {
		log := logs[i]
		other, _ := common.StrToMap(log.Other)
		if (log.Type == LogTypeRefund && !isTaskBillingAdjustment(log)) || shouldSkipPlatformBillingSource(billingSourceFromLogOther(other)) {
			continue
		}
		item, requests := monthlyBillingLogItem(log, other)
		fillBillingUsagePeriod(&item)
		// Persisted IDs are positive. Give a read-only row a stable pagination key.
		item.Id = -log.Id * 2
		rows = append(rows, readBillingUsage{item, requests})
	}
	if strings.TrimSpace(query.Group) == "" {
		ledger := ledgerOnlyRefunds(LOG_DB).Where("model_name <> ''")
		if query.UserId > 0 {
			ledger = ledger.Where("user_id = ?", query.UserId)
		}
		if q := strings.TrimSpace(query.RequestId); q != "" {
			ledger = ledger.Where(billingRequestID(LOG_DB, "request_id")+" = ?", q)
		}
		if q := strings.TrimSpace(query.ModelName); q != "" {
			ledger = ledger.Where("model_name = ?", q)
		}
		if q := strings.TrimSpace(query.TokenName); q != "" {
			ledger = ledger.Where("token_name = ?", q)
		}
		if q := strings.TrimSpace(query.BillingMonth); q != "" {
			ledger = ledger.Where("ledger_month = ?", q)
		}
		if query.StartTime > 0 {
			ledger = ledger.Where("occurred_at >= ?", query.StartTime)
		}
		if query.EndTime > 0 {
			ledger = ledger.Where("occurred_at <= ?", query.EndTime)
		}
		var refunds []AccountLedgerEntry
		if err := ledger.Order("id").Find(&refunds).Error; err != nil {
			return nil, err
		}
		for i := range refunds {
			rows = append(rows, readBillingUsage{BillingUsageItem: usageFromRefundLedger(&refunds[i])})
		}
	}
	return rows, nil
}

func mergeBillingUsagePage(stored []BillingUsageItem, extra []readBillingUsage, offset, limit int) []BillingUsageItem {
	for _, row := range extra {
		stored = append(stored, row.BillingUsageItem)
	}
	sort.Slice(stored, func(i, j int) bool {
		if stored[i].BilledAt != stored[j].BilledAt {
			return stored[i].BilledAt > stored[j].BilledAt
		}
		return stored[i].Id > stored[j].Id
	})
	offset = min(len(stored), max(offset, 0))
	return stored[offset : offset+min(limit, len(stored)-offset)]
}
