package model

import (
	"database/sql"
	"sort"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// A projection can be inserted between reading posted events and scanning
// unmatched raw logs, or between two refund batches. Keep every source on
// one snapshot. PostgreSQL's default READ COMMITTED is per statement.
func readBillingSnapshot[T any](db *gorm.DB, read func(*gorm.DB) (T, error)) (result T, err error) {
	opts := &sql.TxOptions{}
	switch db.Dialector.Name() {
	case "postgres", "mysql":
		opts.Isolation, opts.ReadOnly = sql.LevelRepeatableRead, true
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		var readErr error
		result, readErr = read(tx)
		return readErr
	}, opts)
	return
}

// Limits only the working set for lookups that must release the connection
// before a second query. At 8 KiB per snapshot this is about 2 MiB per batch.
const billingReadBatch = 256

type billingLogRow struct {
	Log
	Accounted, Projected bool
	LedgerAmount         int64
}

func billingLogColumns(db *gorm.DB) string {
	return "logs.id, user_id, created_at, type, content, token_name, model_name, quota, prompt_tokens, completion_tokens, channel_id, token_id, " + db.Statement.Quote("group") + ", request_id, other"
}

// visit may only aggregate in memory. A transaction can have a single
// connection, so no other statement can execute until Rows has been closed.
func scanBillingRows[T any](q *gorm.DB, visit func(*T)) error {
	rows, err := q.Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	scan := q.Session(&gorm.Session{NewDB: true})
	for rows.Next() {
		var row T
		if err := scan.ScanRows(rows, &row); err != nil {
			return err
		}
		visit(&row)
	}
	return rows.Err()
}

func classifyBillingBatch(db *gorm.DB, batch []billingLogRow) error {
	var refunds []*Log
	for i := range batch {
		if batch[i].Type == LogTypeRefund {
			refunds = append(refunds, &batch[i].Log)
		}
	}
	return classifyLegacyImageReleases(db, refunds)
}

// Only legacy refunds need a task lookup. A transaction cannot issue that
// lookup while a cursor is open. Defer at most one batch, and on overflow
// reread only the refund range after closing the cursor. No deferred event
// is aggregated until we know which of these two paths will handle it.
func walkBillingLogs(db, q *gorm.DB, visit func(*billingLogRow)) error {
	var pending []billingLogRow
	var low, high int
	overflow := false
	err := scanBillingRows(q.Session(&gorm.Session{}), func(row *billingLogRow) {
		if legacyReleaseTaskID(&row.Log) == "" {
			visit(row)
			return
		}
		if len(pending) == 0 && !overflow {
			low, high = row.Id, row.Id
		}
		low, high = min(low, row.Id), max(high, row.Id)
		if len(pending) == billingReadBatch {
			overflow, pending = true, nil
		}
		if !overflow {
			pending = append(pending, *row)
		}
	})
	if err != nil {
		return err
	}
	apply := func(batch []billingLogRow) error {
		if err := classifyBillingBatch(db, batch); err != nil {
			return err
		}
		for i := range batch {
			visit(&batch[i])
		}
		return nil
	}
	if !overflow {
		return apply(pending)
	}
	refunds := q.Session(&gorm.Session{}).Where("logs.type = ? AND logs.id BETWEEN ? AND ?", LogTypeRefund, low, high).
		Order("logs.id").Limit(billingReadBatch)
	page := refunds.Session(&gorm.Session{})
	for {
		var batch []billingLogRow
		if err := page.Find(&batch).Error; err != nil {
			return err
		}
		last := len(batch) < billingReadBatch
		if !last {
			page = refunds.Session(&gorm.Session{}).Where("logs.id > ?", batch[len(batch)-1].Id)
		}
		candidates := batch[:0]
		for i := range batch {
			if legacyReleaseTaskID(&batch[i].Log) != "" {
				candidates = append(candidates, batch[i])
			}
		}
		if err := apply(candidates); err != nil || last {
			return err
		}
	}
}

func unprojectedUsage(log *Log) (readBillingUsage, bool) {
	if log.Type == LogTypeRefund && !isTaskBillingAdjustment(log) {
		return readBillingUsage{}, false
	}
	other, _ := common.StrToMap(log.Other)
	if shouldSkipPlatformBillingSource(billingSourceFromLogOther(other)) {
		return readBillingUsage{}, false
	}
	item, requests := monthlyBillingLogItem(log, other)
	fillBillingUsagePeriod(&item)
	// Persisted IDs are positive. Leave odd negative IDs for ledger refunds.
	item.Id = -log.Id * 2
	return readBillingUsage{item, requests}, true
}

const refundUsageColumns = "id, user_id, token_id, token_name, log_id, request_id, model_name, account_type, amount, occurred_at, ledger_date, ledger_month"

func walkRefundLedger(q *gorm.DB, visit func(readBillingUsage)) error {
	return scanBillingRows(q.Select(refundUsageColumns), func(entry *AccountLedgerEntry) {
		visit(readBillingUsage{BillingUsageItem: usageFromRefundLedger(entry)})
	})
}

func walkUnprojectedBillingUsage(db *gorm.DB, query BillingUsageItemQuery, visit func(readBillingUsage)) error {
	logs, ledger := unprojectedBillingQueries(db, query)
	if logs != nil {
		err := walkBillingLogs(db, logs, func(row *billingLogRow) {
			if item, ok := unprojectedUsage(&row.Log); ok {
				visit(item)
			}
		})
		if err != nil {
			return err
		}
	}
	if ledger != nil {
		return walkRefundLedger(ledger, visit)
	}
	return nil
}

// Keep the database's original display order unless there are fallback rows.
// In that case the previous stable merge used Go string ordering and the first
// event's pricing label, including ties between real and synthetic IDs.
type breakdownOrder struct {
	date, model string
	id          int
}

func (a breakdownOrder) before(b breakdownOrder) bool {
	if a.date != b.date {
		return a.date < b.date
	}
	if a.model != b.model {
		return a.model < b.model
	}
	return a.id < b.id
}

type breakdownGroup struct {
	row   BillingBreakdownRow
	first breakdownOrder
	mode  string
}

func collectBillingBreakdown(db, tx *gorm.DB, query BillingBreakdownQuery, period string) ([]BillingBreakdownRow, error) {
	groups := make(map[billingDetailKey]*breakdownGroup)
	var order []*breakdownGroup
	add := func(item *readBillingUsage) {
		periodValue := item.BillingMonth
		if period == BillingStatementPeriodDay {
			periodValue = item.BillingDate
		}
		key := item.detailKey(periodValue)
		pos := breakdownOrder{item.BillingDate, item.ModelName, item.Id}
		group := groups[key]
		if group == nil {
			mode := billingDisplayValue(item.BillingMode)
			group = &breakdownGroup{first: pos, mode: mode, row: BillingBreakdownRow{
				Period: period, PeriodValue: key.PeriodValue, ModelName: key.ModelName, Group: key.Group,
				GroupRatio: key.GroupRatio, BillingSource: key.BillingSource, BillingMode: mode,
			}}
			groups[key] = group
			order = append(order, group)
		} else if pos.before(group.first) {
			group.first = pos
			group.mode = billingDisplayValue(item.BillingMode)
		}
		row := &group.row
		row.RequestCount += item.Requests
		row.InputTokens += item.InputTokens
		row.OutputTokens += item.OutputTokens
		row.CacheReadTokens += item.CacheReadTokens
		row.CacheWriteTokens += item.CacheWriteTokens
		row.OriginalAmount += item.OriginalAmount
		row.DiscountAmount += item.DiscountAmount
		row.SettlementAmount += item.SettlementAmount
	}
	// price_snapshot is only used inside the request-count expression.
	q := tx.Select("id, billing_date, billing_month, model_name, " + tx.Statement.Quote("group") + ", group_ratio, billing_source, billing_mode, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, original_amount, discount_amount, settlement_amount, " + billingUsageRequestSQL(tx) + " AS requests").
		Order("billing_date asc, billing_month asc, model_name asc, id asc")
	if err := scanBillingRows(q, add); err != nil {
		return nil, err
	}
	hasExtra := false
	filter := BillingUsageItemQuery{UserId: query.UserId, BillingMonth: query.Month, ModelName: query.ModelName, Group: query.Group, RequestId: query.RequestId}
	err := walkUnprojectedBillingUsage(db, filter, func(item readBillingUsage) {
		hasExtra = true
		date := item.BillingMonth
		if period != BillingStatementPeriodMonth {
			date = item.BillingDate
		}
		if (query.StartDate != "" && date < query.StartDate) || (query.EndDate != "" && date > query.EndDate) ||
			(query.BillingSource != "" && item.BillingSource != query.BillingSource) || (query.BillingMode != "" && item.BillingMode != query.BillingMode) {
			return
		}
		add(&item)
	})
	if err != nil {
		return nil, err
	}
	if hasExtra {
		sort.SliceStable(order, func(i, j int) bool { return order[i].first.before(order[j].first) })
	}
	// Pagination applies to finished groups. Do not pin every group in
	// the returned slice when a client requests only one page.
	if !query.NoPagination {
		offset := min(len(order), max(query.Offset, 0))
		limit := query.Limit
		if limit <= 0 || limit > 500 {
			limit = 500
		}
		order = order[offset : offset+min(limit, len(order)-offset)]
	}
	rows := make([]BillingBreakdownRow, len(order))
	for i, group := range order {
		rows[i] = group.row
		if hasExtra {
			rows[i].BillingMode = group.mode
		}
	}
	return rows, nil
}
