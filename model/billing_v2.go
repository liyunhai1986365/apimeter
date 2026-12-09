package model

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	BillingSourceWallet       = "wallet"
	BillingSourceSubscription = "subscription"
	BillingSourceUserProvider = "user_owned_provider"

	AccountLedgerEntryTypeTopup      = "topup"
	AccountLedgerEntryTypeConsume    = "consume"
	AccountLedgerEntryTypeRefund     = "refund"
	AccountLedgerEntryTypeAdjustment = "adjustment"

	AccountLedgerSourceUsage      = "billing_usage"
	AccountLedgerSourceLog        = "log"
	AccountLedgerSourceAdjustment = "adjustment"

	BillingStatementPeriodDay   = "day"
	BillingStatementPeriodMonth = "month"

	BillingStatementStatusOpen      = "open"
	BillingStatementStatusConfirmed = "confirmed"
	BillingStatementStatusException = "exception"

	BillingStatementReconciliationMatched   = "matched"
	BillingStatementReconciliationException = "exception"

	BillingStatementConfirmationPending   = "pending"
	BillingStatementConfirmationConfirmed = "confirmed"
	BillingStatementConfirmationDisputed  = "disputed"

	BillingStatementSummaryDimensionMonthModelGroup = "month_model_group"
)

type BillingUsageItem struct {
	Id               int     `json:"id"`
	UserId           int     `json:"user_id" gorm:"index:idx_billing_usage_user_time,priority:1;index:idx_billing_usage_source_time_user,priority:3;index"`
	TokenId          int     `json:"token_id" gorm:"index"`
	TokenName        string  `json:"token_name" gorm:"type:varchar(191);index;default:''"`
	WorkspaceId      int     `json:"workspace_id" gorm:"index;default:0"`
	LogId            int     `json:"log_id" gorm:"uniqueIndex"`
	RequestId        string  `json:"request_id" gorm:"type:varchar(64);index;default:''"`
	ModelName        string  `json:"model_name" gorm:"type:varchar(191);index;default:''"`
	Group            string  `json:"group" gorm:"type:varchar(64);index;default:''"`
	BillingSource    string  `json:"billing_source" gorm:"type:varchar(32);index;index:idx_billing_usage_source_time_user,priority:1;default:'wallet'"`
	BillingMode      string  `json:"billing_mode" gorm:"type:varchar(32);index;default:''"`
	GroupRatio       float64 `json:"group_ratio" gorm:"default:1"`
	PricingVersion   string  `json:"pricing_version" gorm:"type:varchar(64);default:''"`
	BilledAt         int64   `json:"billed_at" gorm:"bigint;index:idx_billing_usage_user_time,priority:2;index:idx_billing_usage_source_time_user,priority:2"`
	BillingDate      string  `json:"billing_date" gorm:"type:varchar(10);index"`
	BillingMonth     string  `json:"billing_month" gorm:"type:varchar(7);index"`
	InputTokens      int64   `json:"input_tokens" gorm:"type:bigint;default:0"`
	OutputTokens     int64   `json:"output_tokens" gorm:"type:bigint;default:0"`
	CacheReadTokens  int64   `json:"cache_read_tokens" gorm:"type:bigint;default:0"`
	CacheWriteTokens int64   `json:"cache_write_tokens" gorm:"type:bigint;default:0"`
	BillableUnits    int64   `json:"billable_units" gorm:"type:bigint;default:0"`
	OriginalAmount   int64   `json:"original_amount" gorm:"type:bigint;default:0"`
	DiscountAmount   int64   `json:"discount_amount" gorm:"type:bigint;default:0"`
	SettlementAmount int64   `json:"settlement_amount" gorm:"type:bigint;default:0"`
	PriceSnapshot    string  `json:"price_snapshot" gorm:"type:text"`
	ReconciledStatus string  `json:"reconciled_status" gorm:"type:varchar(32);default:'pending'"`
}

type AccountLedgerEntry struct {
	Id            int    `json:"id"`
	UserId        int    `json:"user_id" gorm:"index:idx_account_ledger_user_time,priority:1;index"`
	AccountType   string `json:"account_type" gorm:"type:varchar(32);index;default:'wallet'"`
	EntryType     string `json:"entry_type" gorm:"type:varchar(32);index"`
	Amount        int64  `json:"amount" gorm:"type:bigint;default:0"`
	BalanceBefore int64  `json:"balance_before" gorm:"type:bigint;default:0"`
	BalanceAfter  int64  `json:"balance_after" gorm:"type:bigint;default:0"`
	SourceType    string `json:"source_type" gorm:"type:varchar(64);index;default:''"`
	SourceId      string `json:"source_id" gorm:"type:varchar(64);index;default:''"`
	LogId         int    `json:"log_id" gorm:"index"`
	RequestId     string `json:"request_id" gorm:"type:varchar(64);index;default:''"`
	ModelName     string `json:"model_name" gorm:"type:varchar(191);default:''"`
	TokenId       int    `json:"token_id" gorm:"index;default:0"`
	TokenName     string `json:"token_name" gorm:"type:varchar(191);default:''"`
	OccurredAt    int64  `json:"occurred_at" gorm:"bigint;index:idx_account_ledger_user_time,priority:2"`
	LedgerDate    string `json:"ledger_date" gorm:"type:varchar(10);index"`
	LedgerMonth   string `json:"ledger_month" gorm:"type:varchar(7);index"`
	Content       string `json:"content" gorm:"type:text"`
}

type BillingStatement struct {
	Id                   int    `json:"id"`
	StatementNo          string `json:"statement_no" gorm:"type:varchar(64);uniqueIndex"`
	UserId               int    `json:"user_id" gorm:"index:idx_billing_statement_user_period,priority:1;index"`
	Period               string `json:"period" gorm:"type:varchar(16);index"`
	PeriodValue          string `json:"period_value" gorm:"type:varchar(16);index:idx_billing_statement_user_period,priority:2"`
	PeriodStart          int64  `json:"period_start" gorm:"bigint;index"`
	PeriodEnd            int64  `json:"period_end" gorm:"bigint;index"`
	OpeningBalance       int64  `json:"opening_balance" gorm:"type:bigint;default:0"`
	ClosingBalance       int64  `json:"closing_balance" gorm:"type:bigint;default:0"`
	TopupAmount          int64  `json:"topup_amount" gorm:"type:bigint;default:0"`
	ConsumeAmount        int64  `json:"consume_amount" gorm:"type:bigint;default:0"`
	RefundAmount         int64  `json:"refund_amount" gorm:"type:bigint;default:0"`
	AdjustmentAmount     int64  `json:"adjustment_amount" gorm:"type:bigint;default:0"`
	RequestCount         int64  `json:"request_count" gorm:"type:bigint;default:0"`
	InputTokens          int64  `json:"input_tokens" gorm:"type:bigint;default:0"`
	OutputTokens         int64  `json:"output_tokens" gorm:"type:bigint;default:0"`
	CacheReadTokens      int64  `json:"cache_read_tokens" gorm:"type:bigint;default:0"`
	CacheWriteTokens     int64  `json:"cache_write_tokens" gorm:"type:bigint;default:0"`
	OriginalAmount       int64  `json:"original_amount" gorm:"type:bigint;default:0"`
	DiscountAmount       int64  `json:"discount_amount" gorm:"type:bigint;default:0"`
	SettlementAmount     int64  `json:"settlement_amount" gorm:"type:bigint;default:0"`
	BaseSettlementAmount int64  `json:"base_settlement_amount" gorm:"type:bigint;default:0"`
	DifferenceAmount     int64  `json:"difference_amount" gorm:"type:bigint;default:0"`
	Status               string `json:"status" gorm:"type:varchar(32);index;default:'open'"`
	ReconciliationStatus string `json:"reconciliation_status" gorm:"type:varchar(32);index;default:'matched'"`
	ConfirmationStatus   string `json:"confirmation_status" gorm:"type:varchar(32);index;default:'confirmed'"`
	Revision             int    `json:"revision" gorm:"default:1"`
	ConfirmedRevision    int    `json:"confirmed_revision" gorm:"default:0"`
	ConfirmedAt          int64  `json:"confirmed_at" gorm:"bigint;default:0;index"`
	WorkflowVersion      int    `json:"-" gorm:"default:0"`
	GeneratedAt          int64  `json:"generated_at" gorm:"bigint;index"`
	FinalizedAt          int64  `json:"finalized_at" gorm:"bigint;default:0"`
	ExceptionCount       int    `json:"exception_count" gorm:"default:0"`
}

type BillingStatementSummary struct {
	Id               int     `json:"id"`
	StatementNo      string  `json:"statement_no" gorm:"type:varchar(64);index"`
	UserId           int     `json:"user_id" gorm:"index"`
	Period           string  `json:"period" gorm:"type:varchar(16);index"`
	PeriodValue      string  `json:"period_value" gorm:"type:varchar(16);index"`
	Dimension        string  `json:"dimension" gorm:"type:varchar(32);index"`
	DimensionValue   string  `json:"dimension_value" gorm:"type:varchar(191);index"`
	ModelName        string  `json:"model_name" gorm:"type:varchar(191);index;default:''"`
	Group            string  `json:"group" gorm:"type:varchar(64);index;default:''"`
	GroupRatio       float64 `json:"group_ratio" gorm:"default:0"`
	BillingSource    string  `json:"billing_source" gorm:"type:varchar(32);index;default:''"`
	BillingMode      string  `json:"billing_mode" gorm:"type:varchar(32);index;default:''"`
	RequestCount     int64   `json:"request_count" gorm:"type:bigint;default:0"`
	InputTokens      int64   `json:"input_tokens" gorm:"type:bigint;default:0"`
	OutputTokens     int64   `json:"output_tokens" gorm:"type:bigint;default:0"`
	CacheReadTokens  int64   `json:"cache_read_tokens" gorm:"type:bigint;default:0"`
	CacheWriteTokens int64   `json:"cache_write_tokens" gorm:"type:bigint;default:0"`
	OriginalAmount   int64   `json:"original_amount" gorm:"type:bigint;default:0"`
	DiscountAmount   int64   `json:"discount_amount" gorm:"type:bigint;default:0"`
	SettlementAmount int64   `json:"settlement_amount" gorm:"type:bigint;default:0"`
}

type BillingV2BackfillOptions struct {
	StartTimestamp int64
	EndTimestamp   int64
	BatchSize      int
}

type BillingV2BackfillResult struct {
	Scanned       int64 `json:"scanned"`
	UsageCreated  int64 `json:"usage_created"`
	LedgerCreated int64 `json:"ledger_created"`
	Skipped       int64 `json:"skipped"`
	Failed        int64 `json:"failed"`
}

type BillingRecentMonthGenerationResult struct {
	Month          string                  `json:"month"`
	PeriodStart    int64                   `json:"period_start"`
	PeriodEnd      int64                   `json:"period_end"`
	Backfill       BillingV2BackfillResult `json:"backfill"`
	EligibleUsers  int                     `json:"eligible_users"`
	StatementCount int                     `json:"statement_count"`
	FailedUsers    []int                   `json:"failed_users"`
}

type BillingUsageItemQuery struct {
	UserId       int
	StartTime    int64
	EndTime      int64
	BillingMonth string
	ModelName    string
	Group        string
	TokenName    string
	RequestId    string
	Limit        int
	Offset       int
}

type AccountLedgerQuery struct {
	UserId      int
	StartTime   int64
	EndTime     int64
	LedgerMonth string
	EntryType   string
	Limit       int
	Offset      int
}

type BillingStatementQuery struct {
	UserId     int
	StartMonth string
	EndMonth   string
	Period     string
	Limit      int
	Offset     int
}

type BillingBreakdownQuery struct {
	RequestId     string
	UserId        int
	Period        string
	StartDate     string
	EndDate       string
	Month         string
	ModelName     string
	Group         string
	BillingSource string
	BillingMode   string
	Limit         int
	Offset        int
	NoPagination  bool
}

type BillingBreakdownRow struct {
	Period        string  `json:"period"`
	PeriodValue   string  `json:"period_value"`
	ModelName     string  `json:"model_name"`
	Group         string  `json:"group"`
	GroupRatio    float64 `json:"group_ratio"`
	BillingSource string  `json:"billing_source"`
	BillingMode   string  `json:"billing_mode"`

	RequestCount     int64 `json:"request_count"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	OriginalAmount   int64 `json:"original_amount"`
	DiscountAmount   int64 `json:"discount_amount"`
	SettlementAmount int64 `json:"settlement_amount"`
}

type DailyBillingReconciliation struct {
	Date                  string `json:"date"`
	UsageSettlementAmount int64  `json:"usage_settlement_amount"`
	AccountConsumeAmount  int64  `json:"account_consume_amount"`
	DifferenceAmount      int64  `json:"difference_amount"`
	RequestCount          int64  `json:"request_count"`
	Status                string `json:"status"`
}

type BillingUsageTotals struct {
	RequestCount     int64 `json:"request_count"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	OriginalAmount   int64 `json:"original_amount"`
	DiscountAmount   int64 `json:"discount_amount"`
	SettlementAmount int64 `json:"settlement_amount"`
}

func fillBillingUsagePeriod(item *BillingUsageItem) {
	if item.BilledAt <= 0 {
		item.BilledAt = time.Now().Unix()
	}
	t := time.Unix(item.BilledAt, 0).UTC()
	if item.BillingDate == "" {
		item.BillingDate = t.Format("2006-01-02")
	}
	if item.BillingMonth == "" {
		item.BillingMonth = t.Format("2006-01")
	}
	if strings.TrimSpace(item.BillingSource) == "" {
		item.BillingSource = BillingSourceWallet
	}
	if item.GroupRatio == 0 {
		item.GroupRatio = 1
	}
	if item.BillableUnits == 0 {
		item.BillableUnits = item.InputTokens + item.OutputTokens + item.CacheReadTokens + item.CacheWriteTokens
	}
}

func RecordBillingUsageItem(item *BillingUsageItem) error {
	return recordBillingUsageItem(LOG_DB, item)
}

func recordBillingUsageItem(db *gorm.DB, item *BillingUsageItem) error {
	if item == nil {
		return errors.New("billing usage item is nil")
	}
	if item.UserId <= 0 {
		return errors.New("user id is required")
	}
	fillBillingUsagePeriod(item)
	return db.Create(item).Error
}

func fillAccountLedgerPeriod(entry *AccountLedgerEntry) {
	if entry.OccurredAt <= 0 {
		entry.OccurredAt = time.Now().Unix()
	}
	t := time.Unix(entry.OccurredAt, 0).UTC()
	if entry.LedgerDate == "" {
		entry.LedgerDate = t.Format("2006-01-02")
	}
	if entry.LedgerMonth == "" {
		entry.LedgerMonth = t.Format("2006-01")
	}
	if strings.TrimSpace(entry.AccountType) == "" {
		entry.AccountType = BillingSourceWallet
	}
}

func RecordAccountLedgerEntry(entry *AccountLedgerEntry) error {
	if entry == nil {
		return errors.New("account ledger entry is nil")
	}
	if entry.UserId <= 0 {
		return errors.New("user id is required")
	}
	fillAccountLedgerPeriod(entry)
	return LOG_DB.Create(entry).Error
}

func BackfillBillingV2FromLogs(options BillingV2BackfillOptions) (BillingV2BackfillResult, error) {
	if options.BatchSize <= 0 {
		options.BatchSize = 1000
	}
	if err := LOG_DB.AutoMigrate(&BillingUsageItem{}, &AccountLedgerEntry{}, &BillingStatement{}, &BillingStatementSummary{}); err != nil {
		return BillingV2BackfillResult{}, err
	}

	var result BillingV2BackfillResult
	lastID := 0
	balances := map[string]int64{}
	for {
		var logs []Log
		tx := LOG_DB.Model(&Log{}).
			Where("id > ?", lastID).
			Where("type IN ?", []int{LogTypeTopup, LogTypeConsume, LogTypeRefund, LogTypeManage}).
			Order("id asc").
			Limit(options.BatchSize)
		if options.StartTimestamp > 0 {
			tx = tx.Where("created_at >= ?", options.StartTimestamp)
		}
		if options.EndTimestamp > 0 {
			tx = tx.Where("created_at <= ?", options.EndTimestamp)
		}
		if err := tx.Find(&logs).Error; err != nil {
			return result, err
		}
		if len(logs) == 0 {
			break
		}
		for i := range logs {
			log := logs[i]
			lastID = log.Id
			result.Scanned++
			if _, err := backfillBillingV2Log(&log, balances, &result); err != nil {
				result.Failed++
			}
		}
		if len(logs) < options.BatchSize {
			break
		}
	}
	return result, nil
}

func GenerateRecentMonthlyBillingStatements(now time.Time, batchSize int) (BillingRecentMonthGenerationResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	currentMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	monthTime := currentMonth.AddDate(0, -1, 0)
	month := monthTime.Format("2006-01")

	backfill, err := BackfillBillingV2FromLogs(BillingV2BackfillOptions{
		StartTimestamp: monthTime.Unix(),
		EndTimestamp:   currentMonth.Add(-time.Second).Unix(),
		BatchSize:      batchSize,
	})
	if err != nil {
		return BillingRecentMonthGenerationResult{
			Month:       month,
			PeriodStart: monthTime.Unix(),
			PeriodEnd:   currentMonth.Add(-time.Second).Unix(),
			Backfill:    backfill,
			FailedUsers: []int{},
		}, err
	}
	result, err := GenerateMonthlyBillingStatementsForMonth(month)
	result.Backfill = backfill
	return result, err
}

// GenerateMonthlyBillingStatementsForMonth generates statements for every user
// that had billable usage, ledger activity, or a non-consume balance event in
// the requested UTC billing month. It deliberately uses billing projections
// instead of replaying every raw consume log so month-end generation remains
// bounded even on installations with millions of requests.
func GenerateMonthlyBillingStatementsForMonth(month string) (BillingRecentMonthGenerationResult, error) {
	monthTime, err := time.ParseInLocation("2006-01", strings.TrimSpace(month), time.UTC)
	if err != nil {
		return BillingRecentMonthGenerationResult{}, err
	}
	currentMonth := monthTime.AddDate(0, 1, 0)
	result := BillingRecentMonthGenerationResult{
		Month:       monthTime.Format("2006-01"),
		PeriodStart: monthTime.Unix(),
		PeriodEnd:   currentMonth.Add(-time.Second).Unix(),
		FailedUsers: []int{},
	}

	userSet := map[int]struct{}{}
	var usageUsers []struct {
		UserId int
	}
	if err := LOG_DB.Model(&BillingUsageItem{}).
		Where("billing_month = ?", result.Month).
		Select("user_id").
		Group("user_id").
		Scan(&usageUsers).Error; err != nil {
		return result, err
	}
	for _, row := range usageUsers {
		if row.UserId > 0 {
			userSet[row.UserId] = struct{}{}
		}
	}
	var ledgerUsers []struct {
		UserId int
	}
	if err := LOG_DB.Model(&AccountLedgerEntry{}).
		Where("ledger_month = ?", result.Month).
		Select("user_id").
		Group("user_id").
		Scan(&ledgerUsers).Error; err != nil {
		return result, err
	}
	for _, row := range ledgerUsers {
		if row.UserId > 0 {
			userSet[row.UserId] = struct{}{}
		}
	}
	var balanceEventUsers []struct {
		UserId int
	}
	if err := LOG_DB.Model(&Log{}).
		Where("created_at >= ? AND created_at <= ?", result.PeriodStart, result.PeriodEnd).
		Where("(type IN ?) OR (type = ? AND NOT EXISTS (?))", []int{LogTypeTopup, LogTypeRefund, LogTypeManage}, LogTypeConsume, matchingBillingItem(LOG_DB)).
		Select("user_id").
		Group("user_id").
		Scan(&balanceEventUsers).Error; err != nil {
		return result, err
	}
	for _, row := range balanceEventUsers {
		if row.UserId > 0 {
			userSet[row.UserId] = struct{}{}
		}
	}

	users := make([]int, 0, len(userSet))
	for userId := range userSet {
		users = append(users, userId)
	}
	sort.Ints(users)
	result.EligibleUsers = len(users)
	for _, userId := range users {
		if _, _, err := generateMonthlyBillingStatement(userId, result.Month, monthTime, true); err != nil {
			result.FailedUsers = append(result.FailedUsers, userId)
			continue
		}
		result.StatementCount++
	}
	return result, nil
}

func backfillBillingV2Log(log *Log, balances map[string]int64, result *BillingV2BackfillResult) (bool, error) {
	if DB == LOG_DB {
		return backfillBillingLog(LOG_DB, log, balances, result)
	}
	// Repeat runs only need a read for logs that already have ledger entries.
	var existing int64
	if err := LOG_DB.Model(&AccountLedgerEntry{}).Where("log_id = ?", log.Id).Count(&existing).Error; err != nil {
		return false, err
	}
	if existing != 0 {
		result.Skipped++
		return false, nil
	}
	// An upgrade recovery may reclassify a remote charge after this batch
	// selected its logs. Read the current log under the same lock as recovery.
	var created bool
	err := LOG_DB.Transaction(func(tx *gorm.DB) error {
		if err := lockForUpdate(tx).First(log, log.Id).Error; err != nil {
			return err
		}
		if err := lockBillingLedgerUser(tx, log.UserId); err != nil {
			return err
		}
		var err error
		created, err = backfillBillingLog(tx, log, nil, result)
		return err
	})
	return created, err
}

// Separate log servers can project, repair, and resume backfill concurrently.
// A user's oldest retained log serializes updates to those reporting balances.
func lockBillingLedgerUser(tx *gorm.DB, userID int) error {
	var first Log
	return lockForUpdate(tx).Select("id").Where("user_id = ?", userID).Order("id ASC").Take(&first).Error
}

func priorLedgerBalance(tx *gorm.DB, userID int, account string, beforeID int) (int64, error) {
	q := tx.Model(&AccountLedgerEntry{}).Where("user_id = ? AND account_type = ?", userID, account)
	if beforeID > 0 {
		q = q.Where("id < ?", beforeID)
	}
	var entry AccountLedgerEntry
	err := q.Select("balance_after").Order("id DESC").Limit(1).Find(&entry).Error
	return entry.BalanceAfter, err
}

func backfillBillingLog(db *gorm.DB, log *Log, balances map[string]int64, result *BillingV2BackfillResult) (bool, error) {
	var ledgerCount int64
	if err := db.Model(&AccountLedgerEntry{}).Where("log_id = ?", log.Id).Count(&ledgerCount).Error; err != nil {
		return false, err
	}
	if ledgerCount > 0 {
		result.Skipped++
		return false, nil
	}

	lineType, amount, ok := billingLogAmount(*log)
	if !ok {
		result.Skipped++
		return false, nil
	}
	accountType := BillingSourceWallet
	other, _ := common.StrToMap(log.Other)
	if log.Type == LogTypeConsume || log.Type == LogTypeRefund {
		accountType = billingSourceFromLogOther(other)
		if shouldSkipPlatformBillingSource(accountType) {
			result.Skipped++
			return false, nil
		}
	}
	key := fmt.Sprintf("%d:%s", log.UserId, accountType)
	before := balances[key]
	if balances == nil {
		var err error
		before, err = priorLedgerBalance(db, log.UserId, accountType, 0)
		if err != nil {
			return false, err
		}
	}
	after := before + amount
	ledger := &AccountLedgerEntry{
		UserId:        log.UserId,
		AccountType:   accountType,
		EntryType:     lineType,
		Amount:        amount,
		BalanceBefore: before,
		BalanceAfter:  after,
		SourceType:    AccountLedgerSourceLog,
		SourceId:      strconv.Itoa(log.Id),
		LogId:         log.Id,
		RequestId:     log.RequestId,
		ModelName:     log.ModelName,
		TokenId:       log.TokenId,
		TokenName:     log.TokenName,
		OccurredAt:    log.CreatedAt,
		Content:       log.Content,
	}
	if log.Type == LogTypeConsume {
		ledger.SourceType = AccountLedgerSourceUsage
	}
	fillAccountLedgerPeriod(ledger)
	if err := db.Create(ledger).Error; err != nil {
		return false, err
	}
	if balances != nil {
		balances[key] = after
	}
	result.LedgerCreated++

	if log.Type != LogTypeConsume {
		return true, nil
	}
	var usageCount int64
	if err := db.Model(&BillingUsageItem{}).Where("log_id = ?", log.Id).Count(&usageCount).Error; err != nil {
		return true, err
	}
	if usageCount > 0 {
		return true, nil
	}
	usage := billingUsageItemFromLog(log, other)
	if err := recordBillingUsageItem(db, &usage); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") || strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			return true, nil
		}
		return true, err
	}
	result.UsageCreated++
	return true, nil
}

// RecordBillingUsageConsumeLog records the usage fact used by billing
// breakdowns without extending the derived account ledger. User and
// subscription balances are updated by the funding flow before the consume log
// is written; the account ledger is reporting data and must not be on the live
// request path.
func RecordBillingUsageConsumeLog(logId int) (bool, error) {
	return recordBillingUsageConsumeLog(LOG_DB, logId)
}

func recordBillingUsageConsumeLog(db *gorm.DB, logId int) (bool, error) {
	if logId <= 0 {
		return false, nil
	}
	var log Log
	if err := db.Where("id = ? AND type = ?", logId, LogTypeConsume).First(&log).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	if db != DB && log.RequestId != "" && gjson.Get(log.Other, "billing_source").String() == "" {
		// Upgrade recovery can fill the source of an already committed remote
		// log. A worker that fetched the old row must not publish it afterward.
		var created bool
		err := db.Transaction(func(tx *gorm.DB) error {
			var current Log
			if err := lockForUpdate(tx).First(&current, log.Id).Error; err != nil {
				return err
			}
			var err error
			created, err = projectBillingUsage(tx, &current)
			return err
		})
		return created, err
	}
	return projectBillingUsage(db, &log)
}

func projectBillingUsage(db *gorm.DB, log *Log) (bool, error) {
	other, _ := common.StrToMap(log.Other)
	if shouldSkipPlatformBillingSource(billingSourceFromLogOther(other)) {
		return false, nil
	}
	if log.UserId <= 0 {
		return false, nil
	}
	usage, _ := monthlyBillingLogItem(log, other)
	fillBillingUsagePeriod(&usage)
	result := db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "log_id"}}, DoNothing: true}).Create(&usage)
	return result.RowsAffected != 0, result.Error
}

// Task settlement adjustments and image completions are durable billing facts.
// A task refund reverses an earlier posted charge. An image reservation has no
// posted charge until delivery, so releasing that reservation is a zero posting.
func isTaskBillingAdjustment(log *Log) bool {
	fields := gjson.Parse(log.Other)
	return (log.Type == LogTypeConsume && (log.Content == "image usage" ||
		(fields.Get("pre_consumed_quota").Exists() && fields.Get("actual_quota").Exists()))) ||
		(log.Type == LogTypeRefund && fields.Get("task_id").String() != "")
}

func projectFundingLog(db *gorm.DB, log *Log) error {
	if log.Type != LogTypeConsume && !isTaskBillingAdjustment(log) {
		return nil
	}
	_, err := projectBillingUsage(db, log)
	return err
}

func billingDisplayValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "-"
	}
	return value
}

func billingModeFromLog(other map[string]interface{}) string {
	if mode := billingValueString(other, "billing_mode", ""); mode != "" {
		return mode
	}
	if billingValueFloat(other, "model_price", 0) > 0 {
		return "per-request"
	}
	return "ratio"
}

func shouldSkipPlatformBillingSource(source string) bool {
	return strings.TrimSpace(source) == BillingSourceUserProvider
}

func billingSourceFromLogOther(other map[string]interface{}) string {
	return billingValueString(other, "billing_source", BillingSourceWallet)
}

func excludeUserProviderBilling(tx *gorm.DB) *gorm.DB {
	return tx.Where("(billing_source IS NULL OR billing_source = '' OR billing_source <> ?)", BillingSourceUserProvider)
}

func excludeUserProviderLedger(tx *gorm.DB) *gorm.DB {
	return tx.Where("(account_type IS NULL OR account_type = '' OR account_type <> ?)", BillingSourceUserProvider).
		Where("(entry_type <> ? OR NOT EXISTS (SELECT 1 FROM billing_usage_items AS item WHERE item.log_id = account_ledger_entries.log_id AND NOT ("+differentBillingEvent(tx, "item", "account_ledger_entries")+") AND item.settlement_amount = 0 AND item.price_snapshot LIKE ?))",
			AccountLedgerEntryTypeRefund, `%"reservation_only":true%`)
}

func billingUsageItemFromLog(log *Log, other map[string]interface{}) BillingUsageItem {
	groupRatio := billingValueFloat(other, "group_ratio", 1)
	if groupRatio == 0 {
		groupRatio = 1
	}
	settlement := int64(log.Quota)
	original := settlement
	if groupRatio > 0 {
		original = int64(math.Round(float64(settlement) / groupRatio))
	}
	cacheRead := int64(billingValueInt(other, "cache_tokens", 0))
	cacheWrite := int64(billingValueInt(other, "cache_write_tokens", 0))
	input := int64(log.PromptTokens) - cacheRead - cacheWrite
	if inputTotal := billingValueInt(other, "input_tokens_total", 0); inputTotal > 0 {
		input = int64(inputTotal) - cacheRead - cacheWrite
	}
	if textInput := billingValueInt(other, "text_input", 0); textInput > 0 {
		input = int64(textInput)
	}
	if input < 0 {
		input = 0
	}
	output := int64(log.CompletionTokens)
	if textOutput := billingValueInt(other, "text_output", 0); textOutput > 0 {
		output = int64(textOutput)
	}
	return BillingUsageItem{
		UserId:           log.UserId,
		TokenId:          log.TokenId,
		TokenName:        log.TokenName,
		LogId:            log.Id,
		RequestId:        log.RequestId,
		ModelName:        log.ModelName,
		Group:            log.Group,
		BillingSource:    billingSourceFromLogOther(other),
		BillingMode:      billingModeFromLog(other),
		GroupRatio:       groupRatio,
		BilledAt:         log.CreatedAt,
		InputTokens:      input,
		OutputTokens:     output,
		CacheReadTokens:  cacheRead,
		CacheWriteTokens: cacheWrite,
		OriginalAmount:   original,
		DiscountAmount:   original - settlement,
		SettlementAmount: settlement,
		PriceSnapshot:    billingUsagePriceSnapshot(log.Other, log.Content),
	}
}

func GetBillingUsageItems(query BillingUsageItemQuery) ([]BillingUsageItem, error) {
	limit := query.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	tx := LOG_DB.Model(&BillingUsageItem{})
	if query.UserId > 0 {
		tx = tx.Where("user_id = ?", query.UserId)
	}
	tx = excludeUserProviderBilling(tx)
	if query.StartTime > 0 {
		tx = tx.Where("billed_at >= ?", query.StartTime)
	}
	if query.EndTime > 0 {
		tx = tx.Where("billed_at <= ?", query.EndTime)
	}
	if strings.TrimSpace(query.BillingMonth) != "" {
		tx = tx.Where("billing_month = ?", strings.TrimSpace(query.BillingMonth))
	}
	if strings.TrimSpace(query.ModelName) != "" {
		tx = tx.Where("model_name = ?", strings.TrimSpace(query.ModelName))
	}
	if strings.TrimSpace(query.Group) != "" {
		tx = tx.Where(logGroupCol+" = ?", strings.TrimSpace(query.Group))
	}
	if strings.TrimSpace(query.TokenName) != "" {
		tx = tx.Where("token_name = ?", strings.TrimSpace(query.TokenName))
	}
	if strings.TrimSpace(query.RequestId) != "" {
		tx = tx.Where(billingRequestID(tx, "request_id")+" = ?", strings.TrimSpace(query.RequestId))
	}
	var rows []BillingUsageItem
	extra, err := readUnprojectedBillingUsage(query)
	if err != nil {
		return nil, err
	}
	offset := max(query.Offset, 0)
	if len(extra) == 0 {
		err = tx.Order("billed_at desc, id desc").Limit(limit).Offset(offset).Find(&rows).Error
		return rows, err
	}
	if err = tx.Order("billed_at desc, id desc").Limit(limit + min(offset, math.MaxInt-limit)).Find(&rows).Error; err != nil {
		return nil, err
	}
	return mergeBillingUsagePage(rows, extra, offset, limit), nil
}

// Separate video adjustments share the submit request. The image settlement
// itself is the request. Preserve this distinction in the existing projection
// even when the raw log and its descriptive content are later removed.
func billingUsagePriceSnapshot(other, content string) string {
	fields := gjson.Parse(other)
	if !fields.Get("pre_consumed_quota").Exists() || !fields.Get("actual_quota").Exists() {
		return other
	}
	return billingSnapshotWithCount(other, settlementRequestCount(content))
}

func settlementRequestCount(content string) int64 {
	if content == "image usage" {
		return 1
	}
	return 0
}

// Appending a compact top-level member lets all supported databases read the
// same generated marker without casting malformed legacy text to JSON. Its
// position at the end of the object excludes nested keys and quoted values.
func billingSnapshotWithCount(snapshot string, count int64) string {
	if gjson.Get(snapshot, "billing_request_count").Exists() {
		snapshot, _ = sjson.Delete(snapshot, "billing_request_count")
	}
	updated, err := sjson.Set(snapshot, "billing_request_count", count)
	if err != nil {
		return snapshot
	}
	return updated
}

const (
	settlementSnapshotSQL = `price_snapshot LIKE '%"pre_consumed_quota"%' AND price_snapshot LIKE '%"actual_quota"%'`
	zeroRequestsSQL       = `price_snapshot LIKE '%,"billing!_request!_count":0}' ESCAPE '!'`
	oneRequestSQL         = `price_snapshot LIKE '%,"billing!_request!_count":1}' ESCAPE '!'`
)

// With neither log nor ledger left, an unmarked pre-upgrade usage item
// retains the original one-request convention.
func billingUsageRequestSQL(tx *gorm.DB) string {
	return `CASE WHEN settlement_amount < 0 OR ` + zeroRequestsSQL + ` THEN 0
	WHEN ` + settlementSnapshotSQL + ` THEN CASE
	WHEN ` + zeroRequestsSQL + ` THEN 0 WHEN ` + oneRequestSQL + ` THEN 1
	WHEN COALESCE((SELECT content FROM logs WHERE id = billing_usage_items.log_id AND NOT (` + differentBillingEvent(tx, "logs", "billing_usage_items") + `)),
		(SELECT content FROM account_ledger_entries WHERE log_id = billing_usage_items.log_id AND NOT (` + differentBillingEvent(tx, "account_ledger_entries", "billing_usage_items") + `) ORDER BY id LIMIT 1),
		'image usage') <> 'image usage' THEN 0 ELSE 1 END ELSE 1 END`
}

func GetBillingUsageTotals(query BillingUsageItemQuery) (BillingUsageTotals, error) {
	tx := LOG_DB.Model(&BillingUsageItem{})
	if query.UserId > 0 {
		tx = tx.Where("user_id = ?", query.UserId)
	}
	tx = excludeUserProviderBilling(tx)
	if query.StartTime > 0 {
		tx = tx.Where("billed_at >= ?", query.StartTime)
	}
	if query.EndTime > 0 {
		tx = tx.Where("billed_at <= ?", query.EndTime)
	}
	if strings.TrimSpace(query.BillingMonth) != "" {
		tx = tx.Where("billing_month = ?", strings.TrimSpace(query.BillingMonth))
	}
	if strings.TrimSpace(query.ModelName) != "" {
		tx = tx.Where("model_name = ?", strings.TrimSpace(query.ModelName))
	}
	if strings.TrimSpace(query.Group) != "" {
		tx = tx.Where(logGroupCol+" = ?", strings.TrimSpace(query.Group))
	}
	if strings.TrimSpace(query.TokenName) != "" {
		tx = tx.Where("token_name = ?", strings.TrimSpace(query.TokenName))
	}
	if strings.TrimSpace(query.RequestId) != "" {
		tx = tx.Where(billingRequestID(tx, "request_id")+" = ?", strings.TrimSpace(query.RequestId))
	}
	var totals BillingUsageTotals
	err := tx.Select("COALESCE(SUM(" + billingUsageRequestSQL(tx) + "), 0) AS request_count, COALESCE(SUM(input_tokens),0) AS input_tokens, COALESCE(SUM(output_tokens),0) AS output_tokens, COALESCE(SUM(cache_read_tokens),0) AS cache_read_tokens, COALESCE(SUM(cache_write_tokens),0) AS cache_write_tokens, COALESCE(SUM(original_amount),0) AS original_amount, COALESCE(SUM(discount_amount),0) AS discount_amount, COALESCE(SUM(settlement_amount),0) AS settlement_amount").
		Scan(&totals).Error
	if err != nil {
		return totals, err
	}
	extra, err := readUnprojectedBillingUsage(query)
	for _, row := range extra {
		totals.RequestCount += row.Requests
		totals.InputTokens += row.InputTokens
		totals.OutputTokens += row.OutputTokens
		totals.CacheReadTokens += row.CacheReadTokens
		totals.CacheWriteTokens += row.CacheWriteTokens
		totals.OriginalAmount += row.OriginalAmount
		totals.DiscountAmount += row.DiscountAmount
		totals.SettlementAmount += row.SettlementAmount
	}
	return totals, err
}

func GetAccountLedgerEntries(query AccountLedgerQuery) ([]AccountLedgerEntry, error) {
	limit := query.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	tx := LOG_DB.Model(&AccountLedgerEntry{})
	if query.UserId > 0 {
		tx = tx.Where("user_id = ?", query.UserId)
	}
	tx = excludeUserProviderLedger(tx)
	if query.StartTime > 0 {
		tx = tx.Where("occurred_at >= ?", query.StartTime)
	}
	if query.EndTime > 0 {
		tx = tx.Where("occurred_at <= ?", query.EndTime)
	}
	if strings.TrimSpace(query.LedgerMonth) != "" {
		tx = tx.Where("ledger_month = ?", strings.TrimSpace(query.LedgerMonth))
	}
	if strings.TrimSpace(query.EntryType) != "" {
		tx = tx.Where("entry_type = ?", strings.TrimSpace(query.EntryType))
	}
	var rows []AccountLedgerEntry
	err := tx.Order("occurred_at asc, id asc").Limit(limit).Offset(query.Offset).Find(&rows).Error
	return rows, err
}

type billingDetailKey struct {
	PeriodValue   string
	ModelName     string
	Group         string
	GroupRatio    float64
	BillingSource string
}

func (item *BillingUsageItem) detailKey(periodValue string) billingDetailKey {
	ratio := item.GroupRatio
	if ratio == 0 {
		ratio = 1
	}
	return billingDetailKey{
		PeriodValue: billingDisplayValue(periodValue), ModelName: billingDisplayValue(item.ModelName),
		Group: billingDisplayValue(item.Group), GroupRatio: ratio, BillingSource: billingDisplayValue(item.BillingSource),
	}
}

func GetBillingBreakdownRows(query BillingBreakdownQuery) ([]BillingBreakdownRow, error) {
	period := strings.TrimSpace(query.Period)
	if period == "" {
		period = BillingStatementPeriodMonth
	}
	tx := LOG_DB.Model(&BillingUsageItem{})
	if query.UserId > 0 {
		tx = tx.Where("user_id = ?", query.UserId)
	}
	tx = excludeUserProviderBilling(tx)
	if strings.TrimSpace(query.Month) != "" {
		tx = tx.Where("billing_month = ?", strings.TrimSpace(query.Month))
	}
	if strings.TrimSpace(query.StartDate) != "" {
		if period == BillingStatementPeriodMonth {
			tx = tx.Where("billing_month >= ?", strings.TrimSpace(query.StartDate))
		} else {
			tx = tx.Where("billing_date >= ?", strings.TrimSpace(query.StartDate))
		}
	}
	if strings.TrimSpace(query.EndDate) != "" {
		if period == BillingStatementPeriodMonth {
			tx = tx.Where("billing_month <= ?", strings.TrimSpace(query.EndDate))
		} else {
			tx = tx.Where("billing_date <= ?", strings.TrimSpace(query.EndDate))
		}
	}
	if id := strings.TrimSpace(query.RequestId); id != "" {
		tx = tx.Where(billingRequestID(tx, "request_id")+" = ?", id)
	}
	if strings.TrimSpace(query.ModelName) != "" {
		tx = tx.Where("model_name = ?", strings.TrimSpace(query.ModelName))
	}
	if strings.TrimSpace(query.Group) != "" {
		tx = tx.Where(logGroupCol+" = ?", strings.TrimSpace(query.Group))
	}
	if strings.TrimSpace(query.BillingSource) != "" {
		tx = tx.Where("billing_source = ?", strings.TrimSpace(query.BillingSource))
	}
	if strings.TrimSpace(query.BillingMode) != "" {
		tx = tx.Where("billing_mode = ?", strings.TrimSpace(query.BillingMode))
	}

	var items []readBillingUsage
	if err := tx.Select("billing_usage_items.*, " + billingUsageRequestSQL(tx) + " AS requests").
		Order("billing_date asc, billing_month asc, model_name asc, id asc").Find(&items).Error; err != nil {
		return nil, err
	}

	extra, err := readUnprojectedBillingUsage(BillingUsageItemQuery{UserId: query.UserId, BillingMonth: query.Month, ModelName: query.ModelName, Group: query.Group, RequestId: query.RequestId})
	if err != nil {
		return nil, err
	}
	for _, row := range extra {
		date := row.BillingMonth
		if period != BillingStatementPeriodMonth {
			date = row.BillingDate
		}
		if (query.StartDate != "" && date < query.StartDate) || (query.EndDate != "" && date > query.EndDate) ||
			(query.BillingSource != "" && row.BillingSource != query.BillingSource) || (query.BillingMode != "" && row.BillingMode != query.BillingMode) {
			continue
		}
		items = append(items, row)
	}
	if len(extra) > 0 {
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].BillingDate != items[j].BillingDate {
				return items[i].BillingDate < items[j].BillingDate
			}
			if items[i].ModelName != items[j].ModelName {
				return items[i].ModelName < items[j].ModelName
			}
			return items[i].Id < items[j].Id
		})
	}
	collectors := map[billingDetailKey]*BillingBreakdownRow{}
	order := make([]billingDetailKey, 0)
	for _, item := range items {
		periodValue := item.BillingMonth
		if period == BillingStatementPeriodDay {
			periodValue = item.BillingDate
		}
		key := item.detailKey(periodValue)
		row := collectors[key]
		if row == nil {
			row = &BillingBreakdownRow{
				Period:        period,
				PeriodValue:   key.PeriodValue,
				ModelName:     key.ModelName,
				Group:         key.Group,
				GroupRatio:    key.GroupRatio,
				BillingSource: key.BillingSource,
				BillingMode:   billingDisplayValue(item.BillingMode),
			}
			collectors[key] = row
			order = append(order, key)
		}
		row.RequestCount += item.Requests
		row.InputTokens += item.InputTokens
		row.OutputTokens += item.OutputTokens
		row.CacheReadTokens += item.CacheReadTokens
		row.CacheWriteTokens += item.CacheWriteTokens
		row.OriginalAmount += item.OriginalAmount
		row.DiscountAmount += item.DiscountAmount
		row.SettlementAmount += item.SettlementAmount
	}

	rows := make([]BillingBreakdownRow, 0, len(order))
	for _, key := range order {
		rows = append(rows, *collectors[key])
	}
	if query.NoPagination {
		return rows, nil
	}
	offset := query.Offset
	if offset < 0 {
		offset = 0
	}
	if offset >= len(rows) {
		return []BillingBreakdownRow{}, nil
	}
	limit := query.Limit
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	end := offset + limit
	if end > len(rows) {
		end = len(rows)
	}
	return rows[offset:end], nil
}

func GetDailyBillingReconciliations(query BillingStatementQuery) ([]DailyBillingReconciliation, error) {
	usage := LOG_DB.Model(&BillingUsageItem{})
	ledger := LOG_DB.Model(&AccountLedgerEntry{})
	if query.UserId > 0 {
		usage = usage.Where("user_id = ?", query.UserId)
		ledger = ledger.Where("user_id = ?", query.UserId)
	}
	usage = excludeUserProviderBilling(usage)
	ledger = excludeUserProviderLedger(ledger)
	if strings.TrimSpace(query.StartMonth) != "" {
		usage = usage.Where("billing_month >= ?", query.StartMonth)
		ledger = ledger.Where("ledger_month >= ?", query.StartMonth)
	}
	if strings.TrimSpace(query.EndMonth) != "" {
		usage = usage.Where("billing_month <= ?", query.EndMonth)
		ledger = ledger.Where("ledger_month <= ?", query.EndMonth)
	}
	type usageRow struct {
		Date   string
		Amount int64
		Count  int64
	}
	type ledgerRow struct {
		Date   string
		Amount int64
	}
	var usageRows []usageRow
	var ledgerRows []ledgerRow
	if err := usage.Select("billing_date AS date, COALESCE(SUM(settlement_amount), 0) AS amount, SUM(" + billingUsageRequestSQL(usage) + ") AS count").
		Group("billing_date").Scan(&usageRows).Error; err != nil {
		return nil, err
	}
	if err := ledger.Where("entry_type IN ?", []string{AccountLedgerEntryTypeConsume, AccountLedgerEntryTypeRefund}).
		Select("ledger_date AS date, COALESCE(-SUM(amount), 0) AS amount").
		Group("ledger_date").Scan(&ledgerRows).Error; err != nil {
		return nil, err
	}
	byDate := map[string]*DailyBillingReconciliation{}
	for _, row := range usageRows {
		byDate[row.Date] = &DailyBillingReconciliation{
			Date:                  row.Date,
			UsageSettlementAmount: row.Amount,
			RequestCount:          row.Count,
		}
	}
	extra, err := readUnprojectedBillingUsage(BillingUsageItemQuery{UserId: query.UserId})
	if err != nil {
		return nil, err
	}
	for _, row := range extra {
		if (query.StartMonth != "" && row.BillingMonth < query.StartMonth) || (query.EndMonth != "" && row.BillingMonth > query.EndMonth) {
			continue
		}
		item := byDate[row.BillingDate]
		if item == nil {
			item = &DailyBillingReconciliation{Date: row.BillingDate}
			byDate[row.BillingDate] = item
		}
		item.UsageSettlementAmount += row.SettlementAmount
		item.RequestCount += row.Requests
	}
	for _, row := range ledgerRows {
		item := byDate[row.Date]
		if item == nil {
			item = &DailyBillingReconciliation{Date: row.Date}
			byDate[row.Date] = item
		}
		item.AccountConsumeAmount = row.Amount
	}
	rows := make([]DailyBillingReconciliation, 0, len(byDate))
	for _, row := range byDate {
		row.DifferenceAmount = row.AccountConsumeAmount - row.UsageSettlementAmount
		if row.DifferenceAmount == 0 {
			row.Status = BillingStatementStatusConfirmed
		} else {
			row.Status = BillingStatementStatusException
		}
		rows = append(rows, *row)
	}
	return rows, nil
}

func GenerateMonthlyBillingStatement(userId int, month string) (BillingStatement, []BillingStatementSummary, error) {
	monthTime, err := time.ParseInLocation("2006-01", strings.TrimSpace(month), time.UTC)
	if err != nil {
		return BillingStatement{}, nil, err
	}
	return generateMonthlyBillingStatement(userId, monthTime.Format("2006-01"), monthTime, false)
}

func generateMonthlyBillingStatement(userID int, month string, monthTime time.Time, scheduled bool) (statement BillingStatement, summaries []BillingStatementSummary, err error) {
	start := monthTime.Unix()
	end := monthTime.AddDate(0, 1, 0).Unix() - 1
	no := fmt.Sprintf("BILL-%s-%d", strings.ReplaceAll(month, "-", ""), userID)
	err = LOG_DB.Transaction(func(tx *gorm.DB) error {
		// Recovery takes this same user lock before moving an existing posting.
		// Acquire it before reading the source so a generator cannot publish a
		// stale snapshot after a funding correction, including the first issue.
		if err := lockBillingLedgerUser(tx, userID); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		statement, summaries, err = generateMonthlyBillingStatementFromProjections(tx, userID, month, start, end, no, !scheduled)
		return err
	})
	return
}

func generateMonthlyBillingStatementFromProjections(tx *gorm.DB, userId int, month string, start, end int64, statementNo string, includeUnprojected bool) (BillingStatement, []BillingStatementSummary, error) {
	var ledgerTotals []struct {
		EntryType string
		Amount    int64
	}
	if err := tx.Model(&AccountLedgerEntry{}).
		Where("user_id = ? AND ledger_month = ?", userId, month).
		Scopes(excludeUserProviderLedger).
		Select("entry_type, COALESCE(SUM(amount), 0) AS amount").
		Group("entry_type").
		Scan(&ledgerTotals).Error; err != nil {
		return BillingStatement{}, nil, err
	}
	ledgerAmounts := make(map[string]int64, len(ledgerTotals))
	for _, row := range ledgerTotals {
		ledgerAmounts[row.EntryType] = row.Amount
	}
	// Read posted facts and remaining raw events together. Manual reissues use
	// retained raw billing values, including when an older projection was stale.
	outstanding := matchingBillingItem(tx)
	consume := tx.Where("type = ?", LogTypeConsume)
	if !includeUnprojected {
		consume = consume.Where("NOT EXISTS (?)", outstanding)
	}
	accounted := tx.Model(&AccountLedgerEntry{}).Where("ledger_month = ?", month).Where(ledgerMatchesID(tx, "logs", "logs.id")).
		Where("(logs.type = ? AND entry_type = ?) OR (logs.type = ? AND entry_type = ?)", LogTypeConsume, AccountLedgerEntryTypeConsume, LogTypeRefund, AccountLedgerEntryTypeRefund)
	var balanceLogs []struct {
		Log
		Accounted, Projected bool
		LedgerAmount         int64
	}
	if err := tx.Model(&Log{}).
		Select("logs.*, EXISTS (?) AS projected, EXISTS (?) AS accounted, (?) AS ledger_amount", outstanding, accounted.Session(&gorm.Session{}).Select("1"), accounted.Session(&gorm.Session{}).Select("COALESCE(SUM(amount),0)")).
		Where("user_id = ? AND created_at >= ? AND created_at <= ?", userId, start, end).
		Where(tx.Where("type IN ?", []int{LogTypeTopup, LogTypeRefund, LogTypeManage}).Or(consume)).
		Order("created_at, id").Find(&balanceLogs).Error; err != nil {
		return BillingStatement{}, nil, err
	}
	raw := make([]*Log, len(balanceLogs))
	for i := range balanceLogs {
		raw[i] = &balanceLogs[i].Log
	}
	if err := classifyLegacyImageReleases(tx, raw); err != nil {
		return BillingStatement{}, nil, err
	}
	rawAmounts := map[string]int64{}

	settlementDeltaLogs := make([]Log, 0)
	for i := range balanceLogs {
		log := balanceLogs[i].Log
		entryType := ""
		other, _ := common.StrToMap(log.Other)
		switch log.Type {
		case LogTypeTopup:
			entryType = AccountLedgerEntryTypeTopup
		case LogTypeRefund:
			if shouldSkipPlatformBillingSource(billingSourceFromLogOther(other)) {
				continue
			}
			entryType = AccountLedgerEntryTypeRefund
			if gjson.Get(log.Other, "reservation_only").Bool() {
				continue
			}
			if includeUnprojected || !balanceLogs[i].Projected {
				settlementDeltaLogs = append(settlementDeltaLogs, log)
			}
		case LogTypeManage:
			entryType = AccountLedgerEntryTypeAdjustment
		case LogTypeConsume:
			if shouldSkipPlatformBillingSource(billingSourceFromLogOther(other)) {
				continue
			}

			entryType = AccountLedgerEntryTypeConsume
			settlementDeltaLogs = append(settlementDeltaLogs, log)
		}
		if entryType != "" {
			rawAmounts[entryType] += int64(log.Quota)
		}
	}
	statement := BillingStatement{
		StatementNo: statementNo, UserId: userId, Period: BillingStatementPeriodMonth,
		PeriodValue: month, PeriodStart: start, PeriodEnd: end, GeneratedAt: time.Now().Unix(),
	}
	posted := tx.Model(&BillingUsageItem{}).Where("user_id = ? AND billing_month = ?", userId, month).Scopes(excludeUserProviderBilling)
	if includeUnprojected {
		raw := tx.Model(&Log{}).Select("1").Where("logs.id = billing_usage_items.log_id AND logs.type IN ?", []int{LogTypeConsume, LogTypeRefund}).
			Where("NOT (" + differentBillingEvent(tx, "logs", "billing_usage_items") + ")")
		posted = posted.Where("NOT EXISTS (?)", raw)
	}
	// A legacy refund can remain only in the account ledger after log cleanup.
	// Pair it with its own raw event or signed projection, never another refund
	// elsewhere in the customer's month.
	var ledgerOnly []AccountLedgerEntry
	if err := ledgerOnlyRefunds(tx).Where("user_id = ? AND ledger_month = ?", userId, month).Order("id").Find(&ledgerOnly).Error; err != nil {
		return BillingStatement{}, nil, err
	}
	summaries, err := buildBillingStatementSummaries(posted, statement, settlementDeltaLogs, ledgerOnly)
	if err != nil {
		return BillingStatement{}, nil, err
	}
	for _, row := range summaries {
		statement.RequestCount += row.RequestCount
		statement.InputTokens += row.InputTokens
		statement.OutputTokens += row.OutputTokens
		statement.CacheReadTokens += row.CacheReadTokens
		statement.CacheWriteTokens += row.CacheWriteTokens
		statement.OriginalAmount += row.OriginalAmount
		statement.DiscountAmount += row.DiscountAmount
		statement.SettlementAmount += row.SettlementAmount
	}
	for entryType, amount := range rawAmounts {
		if _, exists := ledgerAmounts[entryType]; !exists && entryType != AccountLedgerEntryTypeConsume && entryType != AccountLedgerEntryTypeRefund {
			ledgerAmounts[entryType] = amount
		}
	}
	// Combine evidence per posting. One migrated ledger record only covers its
	// own event. A conflicting ledger amount remains visible as a difference.
	ledger := tx.Model(&AccountLedgerEntry{}).Select("1").Where("ledger_month = ?", month)
	itemLedger := ledger.Session(&gorm.Session{}).Where(ledgerMatchesID(tx, "billing_usage_items", "billing_usage_items.log_id")).
		Where("(settlement_amount < 0 AND entry_type = ?) OR (settlement_amount >= 0 AND entry_type = ?)", AccountLedgerEntryTypeRefund, AccountLedgerEntryTypeConsume)
	var missing struct{ Consumes, Refunds int64 }
	if err := posted.Session(&gorm.Session{}).Where("NOT EXISTS (?)", itemLedger).
		Select("COALESCE(SUM(CASE WHEN settlement_amount > 0 THEN settlement_amount ELSE 0 END),0) AS consumes, COALESCE(SUM(CASE WHEN settlement_amount < 0 THEN -settlement_amount ELSE 0 END),0) AS refunds").
		Scan(&missing).Error; err != nil {
		return BillingStatement{}, nil, err
	}
	ledgerAmounts[AccountLedgerEntryTypeConsume] -= missing.Consumes
	ledgerAmounts[AccountLedgerEntryTypeRefund] += missing.Refunds
	for _, row := range balanceLogs {
		log := row.Log
		if log.Type != LogTypeConsume && log.Type != LogTypeRefund {
			continue
		}
		other, _ := common.StrToMap(log.Other)
		if shouldSkipPlatformBillingSource(billingSourceFromLogOther(other)) {
			continue
		}
		if log.Type == LogTypeRefund && gjson.Get(log.Other, "reservation_only").Bool() {
			if !row.Projected {
				ledgerAmounts[AccountLedgerEntryTypeRefund] -= row.LedgerAmount
			}
			continue
		}
		if !row.Accounted && (includeUnprojected || !row.Projected) {
			if log.Type == LogTypeConsume {
				ledgerAmounts[AccountLedgerEntryTypeConsume] -= int64(log.Quota)
			} else {
				ledgerAmounts[AccountLedgerEntryTypeRefund] += int64(log.Quota)
			}
		}
	}
	for entryType, amount := range ledgerAmounts {
		switch entryType {
		case AccountLedgerEntryTypeTopup:
			statement.TopupAmount = amount
		case AccountLedgerEntryTypeConsume:
			statement.ConsumeAmount = -amount
		case AccountLedgerEntryTypeRefund:
			statement.RefundAmount = amount
		case AccountLedgerEntryTypeAdjustment:
			statement.AdjustmentAmount = amount
		}
	}
	statement.DifferenceAmount = statement.ConsumeAmount - statement.RefundAmount - statement.SettlementAmount
	if statement.DifferenceAmount == 0 {
		statement.Status = BillingStatementStatusOpen
		statement.ReconciliationStatus = BillingStatementReconciliationMatched
		statement.ConfirmationStatus = BillingStatementConfirmationPending
		statement.FinalizedAt = statement.GeneratedAt
	} else {
		statement.Status = BillingStatementStatusException
		statement.ReconciliationStatus = BillingStatementReconciliationException
		statement.ConfirmationStatus = BillingStatementConfirmationPending
		statement.ExceptionCount = 1
	}
	statement.BaseSettlementAmount = statement.SettlementAmount
	statement.Revision = 1
	statement.WorkflowVersion = BillingStatementWorkflowVersion
	err = saveMonthlyBillingStatement(tx, &statement, summaries)
	return statement, summaries, err
}

func saveMonthlyBillingStatement(tx *gorm.DB, statement *BillingStatement, summaries []BillingStatementSummary) error {
	if statement == nil {
		return errors.New("billing statement is nil")
	}
	var existing BillingStatement
	err := lockForUpdate(tx).Where("statement_no = ?", statement.StatementNo).First(&existing).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	calculatedBase := statement.BaseSettlementAmount
	if calculatedBase == 0 && statement.SettlementAmount != 0 {
		calculatedBase = statement.SettlementAmount
	}
	var adjustmentTotal int64
	if err := tx.Model(&BillingStatementAdjustment{}).
		Where("statement_no = ?", statement.StatementNo).
		Select("COALESCE(SUM(amount), 0)").
		Scan(&adjustmentTotal).Error; err != nil {
		return err
	}
	statement.BaseSettlementAmount = calculatedBase
	statement.AdjustmentAmount = adjustmentTotal
	statement.SettlementAmount = calculatedBase + adjustmentTotal
	changed := existing.Id == 0 ||
		existing.BaseSettlementAmount != calculatedBase ||
		existing.ConsumeAmount != statement.ConsumeAmount ||
		existing.RefundAmount != statement.RefundAmount ||
		existing.RequestCount != statement.RequestCount ||
		existing.DifferenceAmount != statement.DifferenceAmount
	if existing.Id > 0 {
		statement.Id = existing.Id
		if !changed {
			var previous []BillingStatementSummary
			if err := tx.Where("statement_no = ?", statement.StatementNo).Find(&previous).Error; err != nil {
				return err
			}
			changed = !sameBillingSummaries(previous, summaries)
		}
		if changed {
			statement.Revision = existing.Revision + 1
			if statement.Revision <= 1 {
				statement.Revision = 2
			}
			statement.ConfirmedRevision = existing.ConfirmedRevision
			statement.ConfirmedAt = existing.ConfirmedAt
			if statement.ReconciliationStatus == BillingStatementReconciliationMatched {
				statement.Status = BillingStatementStatusOpen
				statement.ConfirmationStatus = BillingStatementConfirmationPending
			}
		} else {
			statement.Status = existing.Status
			statement.ReconciliationStatus = existing.ReconciliationStatus
			statement.ConfirmationStatus = existing.ConfirmationStatus
			statement.Revision = existing.Revision
			statement.ConfirmedRevision = existing.ConfirmedRevision
			statement.ConfirmedAt = existing.ConfirmedAt
		}
		statement.WorkflowVersion = BillingStatementWorkflowVersion
		if err := tx.Save(statement).Error; err != nil {
			return err
		}
	} else if err := tx.Create(statement).Error; err != nil {
		return err
	}
	if err := tx.Where("statement_no = ?", statement.StatementNo).Delete(&BillingStatementSummary{}).Error; err != nil {
		return err
	}
	if len(summaries) > 0 {
		if err := tx.Create(&summaries).Error; err != nil {
			return err
		}
	}
	if changed {
		if err := recordBillingStatementEventTx(tx, *statement, BillingStatementEventGenerated, BillingActorSystem, 0, "", ""); err != nil {
			return err
		}
	}
	return nil
}

// Row identifiers change when a statement is regenerated. All published
// dimensions and amounts must still describe the revision the user confirmed.
func sameBillingSummaries(previous, next []BillingStatementSummary) bool {
	if len(previous) != len(next) {
		return false
	}
	rows := make(map[BillingStatementSummary]int, len(previous))
	for _, row := range previous {
		row.Id = 0
		rows[row]++
	}
	for _, row := range next {
		row.Id = 0
		if rows[row] == 0 {
			return false
		}
		rows[row]--
	}
	return true
}

func monthlyBillingLogItem(log *Log, other map[string]any) (BillingUsageItem, int64) {
	item := billingUsageItemFromLog(log, other)
	if log.Type == LogTypeRefund {
		item.InputTokens, item.OutputTokens, item.CacheReadTokens, item.CacheWriteTokens = 0, 0, 0, 0
		if gjson.Get(log.Other, "reservation_only").Bool() {
			item.SettlementAmount, item.OriginalAmount = 0, 0
		}
		item.PriceSnapshot = billingSnapshotWithCount(item.PriceSnapshot, 0)
		item.OriginalAmount = -item.OriginalAmount
		item.SettlementAmount = -item.SettlementAmount
		item.DiscountAmount = item.OriginalAmount - item.SettlementAmount
		return item, 0
	}
	_, pre := other["pre_consumed_quota"]
	_, actual := other["actual_quota"]
	if pre && actual {
		return item, settlementRequestCount(log.Content)
	}
	return item, 1
}

func buildBillingStatementSummaries(posted *gorm.DB, statement BillingStatement, settlementDeltaLogs []Log, ledgerOnly []AccountLedgerEntry) ([]BillingStatementSummary, error) {
	type summaryAggregate struct {
		BillingUsageItem
		RequestCount int64
	}
	ratioExpr := "CASE WHEN group_ratio = 0 THEN 1 ELSE group_ratio END"
	selectExpr := strings.Join([]string{
		"model_name",
		logGroupCol,
		ratioExpr + " AS group_ratio",
		"billing_source",
		"COALESCE(MIN(billing_mode), '') AS billing_mode",
		"SUM(" + billingUsageRequestSQL(posted) + ") AS request_count",
		"COALESCE(SUM(input_tokens), 0) AS input_tokens",
		"COALESCE(SUM(output_tokens), 0) AS output_tokens",
		"COALESCE(SUM(cache_read_tokens), 0) AS cache_read_tokens",
		"COALESCE(SUM(cache_write_tokens), 0) AS cache_write_tokens",
		"COALESCE(SUM(original_amount), 0) AS original_amount",
		"COALESCE(SUM(discount_amount), 0) AS discount_amount",
		"COALESCE(SUM(settlement_amount), 0) AS settlement_amount",
	}, ", ")
	var aggregates []summaryAggregate
	if err := posted.Session(&gorm.Session{}).
		Select(selectExpr).
		Group(strings.Join([]string{"model_name", logGroupCol, ratioExpr, "billing_source"}, ", ")).
		Scan(&aggregates).Error; err != nil {
		return nil, err
	}
	collectors := make(monthlyBillingSummaries, len(aggregates))
	for i := range aggregates {
		collectors.add(statement, &aggregates[i].BillingUsageItem, aggregates[i].RequestCount)
	}
	for i := range settlementDeltaLogs {
		log := &settlementDeltaLogs[i]
		other, _ := common.StrToMap(log.Other)
		item, requests := monthlyBillingLogItem(log, other)
		collectors.add(statement, &item, requests)
	}
	for _, refund := range ledgerOnly {
		// The historical ledger retains amount, source and model. It may lack
		// the original pricing group and rate, which cannot be recovered here.
		item := usageFromRefundLedger(&refund)
		collectors.add(statement, &item, 0)
	}
	return collectors.sorted(), nil
}

type monthlyBillingSummaries map[billingDetailKey]*BillingStatementSummary

func (summaries monthlyBillingSummaries) add(statement BillingStatement, item *BillingUsageItem, requestCount int64) {
	key := item.detailKey(statement.PeriodValue)
	row := summaries[key]
	if row == nil {
		row = &BillingStatementSummary{
			StatementNo:    statement.StatementNo,
			UserId:         statement.UserId,
			Period:         statement.Period,
			PeriodValue:    statement.PeriodValue,
			Dimension:      BillingStatementSummaryDimensionMonthModelGroup,
			DimensionValue: strings.Join([]string{key.PeriodValue, key.ModelName, key.Group, strconv.FormatFloat(key.GroupRatio, 'f', -1, 64)}, " / "),
			ModelName:      key.ModelName,
			Group:          key.Group,
			GroupRatio:     key.GroupRatio,
			BillingSource:  key.BillingSource,
			BillingMode:    billingDisplayValue(item.BillingMode),
		}
		summaries[key] = row
	} else if mode := billingDisplayValue(item.BillingMode); mode < row.BillingMode {
		// The projected SQL aggregate chooses MIN when one dimension contains
		// several pricing modes. Raw regeneration must publish the same label.
		row.BillingMode = mode
	}
	row.RequestCount += requestCount
	row.InputTokens += item.InputTokens
	row.OutputTokens += item.OutputTokens
	row.CacheReadTokens += item.CacheReadTokens
	row.CacheWriteTokens += item.CacheWriteTokens
	row.OriginalAmount += item.OriginalAmount
	row.DiscountAmount += item.DiscountAmount
	row.SettlementAmount += item.SettlementAmount
}

func (summaries monthlyBillingSummaries) sorted() []BillingStatementSummary {
	rows := make([]BillingStatementSummary, 0, len(summaries))
	for _, row := range summaries {
		rows = append(rows, *row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].ModelName != rows[j].ModelName {
			return rows[i].ModelName < rows[j].ModelName
		}
		if rows[i].Group != rows[j].Group {
			return rows[i].Group < rows[j].Group
		}
		if rows[i].GroupRatio != rows[j].GroupRatio {
			return rows[i].GroupRatio < rows[j].GroupRatio
		}
		return rows[i].BillingSource < rows[j].BillingSource
	})
	return rows
}

func GetBillingStatements(query BillingStatementQuery) ([]BillingStatement, error) {
	limit := query.Limit
	if limit <= 0 || limit > 100 {
		limit = 24
	}
	tx := LOG_DB.Model(&BillingStatement{})
	if query.UserId > 0 {
		tx = tx.Where("user_id = ?", query.UserId)
	}
	if strings.TrimSpace(query.Period) != "" {
		tx = tx.Where("period = ?", query.Period)
	}
	if strings.TrimSpace(query.StartMonth) != "" {
		tx = tx.Where("period_value >= ?", query.StartMonth)
	}
	if strings.TrimSpace(query.EndMonth) != "" {
		tx = tx.Where("period_value <= ?", query.EndMonth)
	}
	var rows []BillingStatement
	err := tx.Order("period_value desc, id desc").Limit(limit).Offset(query.Offset).Find(&rows).Error
	return rows, err
}

func GetBillingStatementByNo(statementNo string, userId int) (BillingStatement, error) {
	var row BillingStatement
	tx := LOG_DB.Model(&BillingStatement{}).Where("statement_no = ?", strings.TrimSpace(statementNo))
	if userId > 0 {
		tx = tx.Where("user_id = ?", userId)
	}
	err := tx.First(&row).Error
	return row, err
}

func GetBillingStatementSummaries(statementNo string) ([]BillingStatementSummary, error) {
	var rows []BillingStatementSummary
	err := LOG_DB.Model(&BillingStatementSummary{}).
		Where("statement_no = ?", strings.TrimSpace(statementNo)).
		Order("dimension asc, settlement_amount desc, id asc").
		Find(&rows).Error
	return rows, err
}
