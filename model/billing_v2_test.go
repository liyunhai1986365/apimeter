package model

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestBillingV2BackfillCreatesUsageAndAccountLedger(t *testing.T) {
	truncateTables(t)
	require.NoError(t, LOG_DB.AutoMigrate(
		&BillingUsageItem{},
		&AccountLedgerEntry{},
		&BillingStatement{},
		&BillingStatementSummary{},
		&BillingStatementAdjustment{},
		&BillingStatementEvent{},
	))
	day := time.Date(2026, 6, 12, 0, 0, 0, 0, time.UTC)
	require.NoError(t, LOG_DB.Create(&[]Log{
		{
			Id:        7001,
			UserId:    1001,
			CreatedAt: day.Add(time.Hour).Unix(),
			Type:      LogTypeTopup,
			Quota:     50000,
			Content:   "top up",
		},
		{
			Id:               7002,
			UserId:           1001,
			CreatedAt:        day.Add(2 * time.Hour).Unix(),
			Type:             LogTypeConsume,
			ModelName:        "gpt-4.1",
			TokenId:          2001,
			TokenName:        "prod-key",
			Group:            "vip",
			RequestId:        "req-billing-v2",
			Quota:            8000,
			PromptTokens:     1200,
			CompletionTokens: 300,
			Other: common.MapToJsonStr(map[string]interface{}{
				"group_ratio":    0.8,
				"billing_source": "wallet",
				"billing_mode":   "tiered_expr",
				"cache_tokens":   100,
			}),
		},
		{
			Id:        7003,
			UserId:    1001,
			CreatedAt: day.Add(3 * time.Hour).Unix(),
			Type:      LogTypeRefund,
			Quota:     1000,
			Content:   "refund",
		},
	}).Error)

	result, err := BackfillBillingV2FromLogs(BillingV2BackfillOptions{
		StartTimestamp: day.Unix(),
		EndTimestamp:   day.AddDate(0, 0, 1).Add(-time.Second).Unix(),
		BatchSize:      100,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(3), result.Scanned)
	assert.Equal(t, int64(1), result.UsageCreated)
	assert.Equal(t, int64(3), result.LedgerCreated)

	usageItems, err := GetBillingUsageItems(BillingUsageItemQuery{
		UserId:    1001,
		StartTime: day.Unix(),
		EndTime:   day.AddDate(0, 0, 1).Add(-time.Second).Unix(),
		Limit:     20,
	})
	require.NoError(t, err)
	require.Len(t, usageItems, 1)
	assert.Equal(t, "req-billing-v2", usageItems[0].RequestId)
	assert.Equal(t, "gpt-4.1", usageItems[0].ModelName)
	assert.Equal(t, "vip", usageItems[0].Group)
	assert.Equal(t, int64(1100), usageItems[0].InputTokens)
	assert.Equal(t, int64(300), usageItems[0].OutputTokens)
	assert.Equal(t, int64(10000), usageItems[0].OriginalAmount)
	assert.Equal(t, int64(2000), usageItems[0].DiscountAmount)
	assert.Equal(t, int64(8000), usageItems[0].SettlementAmount)

	ledger, err := GetAccountLedgerEntries(AccountLedgerQuery{
		UserId:    1001,
		StartTime: day.Unix(),
		EndTime:   day.AddDate(0, 0, 1).Add(-time.Second).Unix(),
		Limit:     20,
	})
	require.NoError(t, err)
	require.Len(t, ledger, 3)
	assert.Equal(t, AccountLedgerEntryTypeTopup, ledger[0].EntryType)
	assert.Equal(t, int64(50000), ledger[0].Amount)
	assert.Equal(t, int64(50000), ledger[0].BalanceAfter)
	assert.Equal(t, AccountLedgerEntryTypeConsume, ledger[1].EntryType)
	assert.Equal(t, int64(-8000), ledger[1].Amount)
	assert.Equal(t, int64(42000), ledger[1].BalanceAfter)
	assert.Equal(t, AccountLedgerEntryTypeRefund, ledger[2].EntryType)
	assert.Equal(t, int64(1000), ledger[2].Amount)
	assert.Equal(t, int64(43000), ledger[2].BalanceAfter)
}

func TestBillingV2SkipsUserOwnedProviderConsumeLogs(t *testing.T) {
	truncateTables(t)
	require.NoError(t, LOG_DB.AutoMigrate(
		&BillingUsageItem{},
		&AccountLedgerEntry{},
		&BillingStatement{},
		&BillingStatementSummary{},
		&BillingStatementAdjustment{},
		&BillingStatementEvent{},
	))

	day := time.Date(2026, 6, 12, 0, 0, 0, 0, time.UTC)
	log := &Log{
		Id:               7051,
		UserId:           1001,
		CreatedAt:        day.Add(time.Hour).Unix(),
		Type:             LogTypeConsume,
		ModelName:        "gpt-5",
		TokenId:          2001,
		TokenName:        "byok-key",
		Group:            BuildUserOwnedProviderGroup(1001, 9001),
		RequestId:        "req-user-owned-provider",
		Quota:            8000,
		PromptTokens:     1200,
		CompletionTokens: 300,
		Other: common.MapToJsonStr(map[string]interface{}{
			"billing_source": "user_owned_provider",
			"billing_mode":   "ratio",
		}),
	}
	require.NoError(t, LOG_DB.Create(log).Error)

	created, err := RecordBillingUsageConsumeLog(log.Id)
	require.NoError(t, err)
	assert.False(t, created)

	var usageCount int64
	require.NoError(t, LOG_DB.Model(&BillingUsageItem{}).Count(&usageCount).Error)
	assert.Equal(t, int64(0), usageCount)

	var ledgerCount int64
	require.NoError(t, LOG_DB.Model(&AccountLedgerEntry{}).Count(&ledgerCount).Error)
	assert.Equal(t, int64(0), ledgerCount)

	result, err := BackfillBillingV2FromLogs(BillingV2BackfillOptions{
		StartTimestamp: day.Unix(),
		EndTimestamp:   day.AddDate(0, 0, 1).Add(-time.Second).Unix(),
		BatchSize:      100,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), result.Scanned)
	assert.Equal(t, int64(0), result.UsageCreated)
	assert.Equal(t, int64(0), result.LedgerCreated)
	assert.Equal(t, int64(1), result.Skipped)
}

func TestBillingV2UsageItemInfersPerRequestBillingModeFromFixedPrice(t *testing.T) {
	usage := billingUsageItemFromLog(&Log{
		Id:        7101,
		UserId:    1001,
		CreatedAt: time.Date(2026, 6, 12, 0, 0, 0, 0, time.UTC).Unix(),
		Type:      LogTypeConsume,
		ModelName: "image-model",
		Quota:     500,
	}, map[string]interface{}{
		"model_price": 0.01,
	})

	assert.Equal(t, "per-request", usage.BillingMode)
}

func TestBillingV2BuildsMonthlyStatementAndDailyReconciliation(t *testing.T) {
	truncateTables(t)
	require.NoError(t, LOG_DB.AutoMigrate(
		&BillingUsageItem{},
		&AccountLedgerEntry{},
		&BillingStatement{},
		&BillingStatementSummary{},
		&BillingStatementAdjustment{},
		&BillingStatementEvent{},
	))

	day := time.Date(2026, 6, 12, 0, 0, 0, 0, time.UTC)
	require.NoError(t, RecordBillingUsageItem(&BillingUsageItem{
		UserId:           1001,
		TokenId:          2001,
		TokenName:        "prod-key",
		LogId:            7101,
		RequestId:        "req-1",
		ModelName:        "gpt-4.1",
		Group:            "vip",
		BillingSource:    BillingSourceWallet,
		GroupRatio:       0.8,
		BilledAt:         day.Add(time.Hour).Unix(),
		BillingDate:      "2026-06-12",
		BillingMonth:     "2026-06",
		InputTokens:      1000,
		OutputTokens:     200,
		OriginalAmount:   10000,
		DiscountAmount:   2000,
		SettlementAmount: 8000,
	}))
	require.NoError(t, RecordBillingUsageItem(&BillingUsageItem{
		UserId:           1001,
		TokenId:          2002,
		TokenName:        "side-key",
		LogId:            7102,
		RequestId:        "req-2",
		ModelName:        "claude-sonnet-4",
		Group:            "default",
		BillingSource:    BillingSourceWallet,
		GroupRatio:       1,
		BilledAt:         day.Add(2 * time.Hour).Unix(),
		BillingDate:      "2026-06-12",
		BillingMonth:     "2026-06",
		InputTokens:      500,
		OutputTokens:     100,
		OriginalAmount:   5000,
		SettlementAmount: 5000,
	}))
	require.NoError(t, RecordBillingUsageItem(&BillingUsageItem{
		UserId:           1001,
		TokenId:          2003,
		TokenName:        "byok-key",
		LogId:            7103,
		RequestId:        "req-user-owned-provider",
		ModelName:        "gpt-5",
		Group:            BuildUserOwnedProviderGroup(1001, 9001),
		BillingSource:    BillingSourceUserProvider,
		GroupRatio:       1,
		BilledAt:         day.Add(3 * time.Hour).Unix(),
		BillingDate:      "2026-06-12",
		BillingMonth:     "2026-06",
		InputTokens:      700,
		OutputTokens:     100,
		OriginalAmount:   9000,
		SettlementAmount: 9000,
	}))
	require.NoError(t, RecordAccountLedgerEntry(&AccountLedgerEntry{
		UserId:        1001,
		AccountType:   BillingSourceWallet,
		EntryType:     AccountLedgerEntryTypeConsume,
		Amount:        -8000,
		BalanceBefore: 20000,
		BalanceAfter:  12000,
		SourceType:    AccountLedgerSourceUsage,
		SourceId:      "7101",
		OccurredAt:    day.Add(time.Hour).Unix(),
		LedgerDate:    "2026-06-12",
		LedgerMonth:   "2026-06",
	}))
	require.NoError(t, RecordAccountLedgerEntry(&AccountLedgerEntry{
		UserId:        1001,
		AccountType:   BillingSourceUserProvider,
		EntryType:     AccountLedgerEntryTypeConsume,
		Amount:        -9000,
		BalanceBefore: 0,
		BalanceAfter:  -9000,
		SourceType:    AccountLedgerSourceUsage,
		SourceId:      "7103",
		OccurredAt:    day.Add(3 * time.Hour).Unix(),
		LedgerDate:    "2026-06-12",
		LedgerMonth:   "2026-06",
	}))
	require.NoError(t, RecordAccountLedgerEntry(&AccountLedgerEntry{
		UserId:        1001,
		AccountType:   BillingSourceWallet,
		EntryType:     AccountLedgerEntryTypeConsume,
		Amount:        -5000,
		BalanceBefore: 12000,
		BalanceAfter:  7000,
		SourceType:    AccountLedgerSourceUsage,
		SourceId:      "7102",
		OccurredAt:    day.Add(2 * time.Hour).Unix(),
		LedgerDate:    "2026-06-12",
		LedgerMonth:   "2026-06",
	}))

	reconciliations, err := GetDailyBillingReconciliations(BillingStatementQuery{
		UserId:     1001,
		StartMonth: "2026-06",
		EndMonth:   "2026-06",
	})
	require.NoError(t, err)
	require.Len(t, reconciliations, 1)
	assert.Equal(t, "2026-06-12", reconciliations[0].Date)
	assert.Equal(t, int64(13000), reconciliations[0].UsageSettlementAmount)
	assert.Equal(t, int64(13000), reconciliations[0].AccountConsumeAmount)
	assert.Equal(t, BillingStatementStatusConfirmed, reconciliations[0].Status)

	statement, summaries, err := GenerateMonthlyBillingStatement(1001, "2026-06")
	require.NoError(t, err)
	assert.Equal(t, BillingStatementPeriodMonth, statement.Period)
	assert.Equal(t, int64(1500), statement.InputTokens)
	assert.Equal(t, int64(300), statement.OutputTokens)
	assert.Equal(t, int64(15000), statement.OriginalAmount)
	assert.Equal(t, int64(2000), statement.DiscountAmount)
	assert.Equal(t, int64(13000), statement.SettlementAmount)
	assert.Equal(t, BillingStatementStatusOpen, statement.Status)
	assert.Equal(t, BillingStatementConfirmationPending, statement.ConfirmationStatus)
	require.Len(t, summaries, 2)
	var gptVipSummary BillingStatementSummary
	for _, summary := range summaries {
		assert.Equal(t, BillingStatementSummaryDimensionMonthModelGroup, summary.Dimension)
		if summary.ModelName == "gpt-4.1" && summary.Group == "vip" {
			gptVipSummary = summary
		}
	}
	assert.Equal(t, int64(1000), gptVipSummary.InputTokens)
	assert.Equal(t, int64(200), gptVipSummary.OutputTokens)
	assert.Equal(t, int64(8000), gptVipSummary.SettlementAmount)
}

func TestGenerateMonthlyBillingStatementUsesRawNetUsageAndUTCMonth(t *testing.T) {
	truncateTables(t)
	require.NoError(t, LOG_DB.AutoMigrate(
		&BillingUsageItem{},
		&AccountLedgerEntry{},
		&BillingStatement{},
		&BillingStatementSummary{},
		&BillingStatementAdjustment{},
		&BillingStatementEvent{},
	))

	june := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	julyBoundary := time.Date(2026, 7, 1, 0, 30, 0, 0, time.UTC)
	require.NoError(t, LOG_DB.Create(&[]Log{
		{
			Id: 7501, UserId: 1001, CreatedAt: june.Unix(), Type: LogTypeConsume,
			ModelName: "gpt-raw", Group: "vip", Quota: 1000, PromptTokens: 100, CompletionTokens: 20,
			Other: common.MapToJsonStr(map[string]interface{}{
				"group_ratio": 0.5, "billing_source": BillingSourceWallet, "billing_mode": "ratio",
			}),
		},
		{
			Id: 7502, UserId: 1001, CreatedAt: june.Add(time.Minute).Unix(), Type: LogTypeRefund,
			ModelName: "gpt-raw", Group: "vip", Quota: 200,
			Other: common.MapToJsonStr(map[string]interface{}{
				"group_ratio": 0.5, "billing_source": BillingSourceWallet, "billing_mode": "ratio",
			}),
		},
		{
			Id: 7503, UserId: 1001, CreatedAt: julyBoundary.Unix(), Type: LogTypeConsume,
			ModelName: "gpt-boundary", Group: "vip", Quota: 300,
			Other: common.MapToJsonStr(map[string]interface{}{
				"group_ratio": 1, "billing_source": BillingSourceWallet, "billing_mode": "ratio",
			}),
		},
	}).Error)

	// A stale/incomplete projection must not override the retained raw log truth.
	require.NoError(t, RecordBillingUsageItem(&BillingUsageItem{
		UserId: 1001, LogId: 7501, ModelName: "stale", BillingMonth: "2026-06",
		BilledAt: june.Unix(), SettlementAmount: 10,
	}))

	statement, summaries, err := GenerateMonthlyBillingStatement(1001, "2026-06")
	require.NoError(t, err)
	assert.Equal(t, int64(1), statement.RequestCount)
	assert.Equal(t, int64(1000), statement.ConsumeAmount)
	assert.Equal(t, int64(200), statement.RefundAmount)
	assert.Equal(t, int64(800), statement.SettlementAmount)
	assert.Equal(t, int64(0), statement.DifferenceAmount)
	assert.Equal(t, BillingStatementStatusOpen, statement.Status)
	assert.Equal(t, BillingStatementConfirmationPending, statement.ConfirmationStatus)
	require.Len(t, summaries, 1)
	assert.Equal(t, "gpt-raw", summaries[0].ModelName)
	assert.Equal(t, float64(0.5), summaries[0].GroupRatio)
	assert.Equal(t, int64(1), summaries[0].RequestCount)
	assert.Equal(t, int64(800), summaries[0].SettlementAmount)

	julyStatement, _, err := GenerateMonthlyBillingStatement(1001, "2026-07")
	require.NoError(t, err)
	assert.Equal(t, int64(300), julyStatement.SettlementAmount)
	assert.Equal(t, int64(1), julyStatement.RequestCount)
}

func TestMonthlyBillingSeparatesFundingSources(t *testing.T) {
	previousDB := LOG_DB
	LOG_DB = testdb.AssetOpener(t, filepath.Join(t.TempDir(), "billing.db"))()
	t.Cleanup(func() { LOG_DB = previousDB })
	require.NoError(t, LOG_DB.AutoMigrate(&Log{}, &BillingUsageItem{}, &AccountLedgerEntry{}, &BillingStatement{},
		&BillingStatementSummary{}, &BillingStatementAdjustment{}, &BillingStatementEvent{}))
	const userID = 1001
	const month = "2026-06"
	at := time.Date(2026, 6, 12, 12, 0, 0, 0, time.UTC)
	for _, entry := range []struct {
		source, mode string
		kind, amount int
	}{
		{BillingSourceWallet, "ratio", LogTypeConsume, 300},
		{BillingSourceSubscription, "ratio", LogTypeConsume, 500},
		{BillingSourceWallet, "per-request", LogTypeConsume, 200},
		{BillingSourceWallet, "ratio", LogTypeRefund, 50},
		{BillingSourceSubscription, "ratio", LogTypeRefund, 200},
	} {
		other := map[string]any{"billing_source": entry.source, "billing_mode": entry.mode, "group_ratio": 1.0}
		log := Log{UserId: userID, CreatedAt: at.Unix(), ModelName: "video", Group: "vip", Type: entry.kind, Quota: entry.amount, Other: common.MapToJsonStr(other)}
		require.NoError(t, LOG_DB.Create(&log).Error)
		if entry.kind == LogTypeConsume {
			item := billingUsageItemFromLog(&log, other)
			require.NoError(t, RecordBillingUsageItem(&item))
		}
	}
	t.Run("daily and monthly breakdowns", func(t *testing.T) {
		for _, period := range []string{BillingStatementPeriodDay, BillingStatementPeriodMonth} {
			rows, err := GetBillingBreakdownRows(BillingBreakdownQuery{UserId: userID, Month: month, Period: period})
			require.NoError(t, err)
			require.Len(t, rows, 2)
			for _, row := range rows {
				require.EqualValues(t, 500, row.SettlementAmount)
			}
			require.NotEqual(t, rows[0].BillingSource, rows[1].BillingSource)
		}
	})
	check := func(t *testing.T, summaries []BillingStatementSummary) {
		t.Helper()
		require.Len(t, summaries, 2)
		for _, row := range summaries {
			require.Equal(t, "2026-06 / video / vip / 1", row.DimensionValue)
			switch row.BillingSource {
			case BillingSourceWallet:
				require.EqualValues(t, 450, row.SettlementAmount)
				require.EqualValues(t, 2, row.RequestCount)
			case BillingSourceSubscription:
				require.EqualValues(t, 300, row.SettlementAmount)
				require.EqualValues(t, 1, row.RequestCount)
			default:
				t.Fatalf("unexpected billing source %q", row.BillingSource)
			}
		}
		require.NotEqual(t, summaries[0].BillingSource, summaries[1].BillingSource)
	}
	t.Run("raw monthly statement", func(t *testing.T) {
		statement, summaries, err := GenerateMonthlyBillingStatement(userID, month)
		require.NoError(t, err)
		require.EqualValues(t, 750, statement.SettlementAmount)
		check(t, summaries)
	})
	t.Run("scheduled monthly statement with settlement deltas", func(t *testing.T) {
		result, err := GenerateMonthlyBillingStatementsForMonth(month)
		require.NoError(t, err)
		require.Empty(t, result.FailedUsers)
		summaries, err := GetBillingStatementSummaries("BILL-202606-1001")
		require.NoError(t, err)
		check(t, summaries)
	})
}

func TestBillingV2BreakdownRowsSeparateSupplierDiscountChanges(t *testing.T) {
	truncateTables(t)
	require.NoError(t, LOG_DB.AutoMigrate(
		&BillingUsageItem{},
		&AccountLedgerEntry{},
		&BillingStatement{},
		&BillingStatementSummary{},
		&BillingStatementAdjustment{},
		&BillingStatementEvent{},
	))

	day := time.Date(2026, 6, 12, 0, 0, 0, 0, time.UTC)
	require.NoError(t, RecordBillingUsageItem(&BillingUsageItem{
		UserId:           1001,
		TokenId:          2001,
		TokenName:        "prod-key",
		LogId:            7301,
		RequestId:        "req-breakdown-1",
		ModelName:        "gpt-4.1",
		Group:            "vip",
		BillingSource:    BillingSourceWallet,
		BillingMode:      "tiered_expr",
		GroupRatio:       0.8,
		BilledAt:         day.Add(time.Hour).Unix(),
		InputTokens:      1000,
		OutputTokens:     200,
		CacheReadTokens:  100,
		CacheWriteTokens: 50,
		OriginalAmount:   10000,
		DiscountAmount:   2000,
		SettlementAmount: 8000,
	}))
	require.NoError(t, RecordBillingUsageItem(&BillingUsageItem{
		UserId:           1001,
		TokenId:          2001,
		TokenName:        "prod-key",
		LogId:            7302,
		RequestId:        "req-breakdown-2",
		ModelName:        "gpt-4.1",
		Group:            "vip",
		BillingSource:    BillingSourceWallet,
		BillingMode:      "tiered_expr",
		GroupRatio:       0.8,
		BilledAt:         day.Add(2 * time.Hour).Unix(),
		InputTokens:      500,
		OutputTokens:     100,
		CacheReadTokens:  20,
		CacheWriteTokens: 10,
		OriginalAmount:   5000,
		DiscountAmount:   1000,
		SettlementAmount: 4000,
	}))
	require.NoError(t, RecordBillingUsageItem(&BillingUsageItem{
		UserId:           1001,
		TokenId:          2002,
		TokenName:        "default-key",
		LogId:            7303,
		RequestId:        "req-breakdown-3",
		ModelName:        "gpt-4.1",
		Group:            "default",
		BillingSource:    BillingSourceWallet,
		BillingMode:      "ratio",
		GroupRatio:       1,
		BilledAt:         day.AddDate(0, 0, 1).Add(time.Hour).Unix(),
		InputTokens:      200,
		OutputTokens:     80,
		OriginalAmount:   1000,
		SettlementAmount: 1000,
	}))
	require.NoError(t, RecordBillingUsageItem(&BillingUsageItem{
		UserId:           1001,
		TokenId:          2003,
		TokenName:        "vip-ratio-key",
		LogId:            7304,
		RequestId:        "req-breakdown-4",
		ModelName:        "gpt-4.1",
		Group:            "vip",
		BillingSource:    BillingSourceWallet,
		BillingMode:      "ratio",
		GroupRatio:       0.8,
		BilledAt:         day.Add(3 * time.Hour).Unix(),
		InputTokens:      300,
		OutputTokens:     60,
		OriginalAmount:   3000,
		DiscountAmount:   600,
		SettlementAmount: 2400,
	}))
	require.NoError(t, RecordBillingUsageItem(&BillingUsageItem{
		UserId:           1001,
		TokenId:          2004,
		TokenName:        "vip-fixed-key",
		LogId:            7305,
		RequestId:        "req-breakdown-5",
		ModelName:        "gpt-4.1",
		Group:            "vip",
		BillingSource:    BillingSourceWallet,
		BillingMode:      "per-request",
		GroupRatio:       1,
		BilledAt:         day.Add(4 * time.Hour).Unix(),
		OriginalAmount:   500,
		SettlementAmount: 500,
	}))

	monthlyRows, err := GetBillingBreakdownRows(BillingBreakdownQuery{
		UserId: 1001,
		Period: BillingStatementPeriodMonth,
		Month:  "2026-06",
	})
	require.NoError(t, err)
	require.Len(t, monthlyRows, 3)
	var discountedVIPRow BillingBreakdownRow
	var fullPriceVIPRow BillingBreakdownRow
	for _, row := range monthlyRows {
		if row.ModelName != "gpt-4.1" || row.Group != "vip" {
			continue
		}
		if row.GroupRatio == 0.8 {
			discountedVIPRow = row
		}
		if row.GroupRatio == 1 {
			fullPriceVIPRow = row
		}
	}
	assert.Equal(t, "2026-06", discountedVIPRow.PeriodValue)
	assert.Equal(t, BillingSourceWallet, discountedVIPRow.BillingSource)
	assert.Equal(t, int64(3), discountedVIPRow.RequestCount)
	assert.Equal(t, int64(1800), discountedVIPRow.InputTokens)
	assert.Equal(t, int64(360), discountedVIPRow.OutputTokens)
	assert.Equal(t, int64(120), discountedVIPRow.CacheReadTokens)
	assert.Equal(t, int64(60), discountedVIPRow.CacheWriteTokens)
	assert.Equal(t, int64(18000), discountedVIPRow.OriginalAmount)
	assert.Equal(t, int64(3600), discountedVIPRow.DiscountAmount)
	assert.Equal(t, int64(14400), discountedVIPRow.SettlementAmount)
	assert.Equal(t, int64(1), fullPriceVIPRow.RequestCount)
	assert.Equal(t, int64(500), fullPriceVIPRow.OriginalAmount)
	assert.Equal(t, int64(500), fullPriceVIPRow.SettlementAmount)

	exportRows, err := GetBillingBreakdownRows(BillingBreakdownQuery{
		UserId:       1001,
		Period:       BillingStatementPeriodMonth,
		Month:        "2026-06",
		Limit:        1,
		NoPagination: true,
	})
	require.NoError(t, err)
	require.Len(t, exportRows, 3)

	dailyRows, err := GetBillingBreakdownRows(BillingBreakdownQuery{
		UserId:    1001,
		Period:    BillingStatementPeriodDay,
		StartDate: "2026-06-12",
		EndDate:   "2026-06-12",
	})
	require.NoError(t, err)
	require.Len(t, dailyRows, 2)
	assert.Equal(t, "2026-06-12", dailyRows[0].PeriodValue)

	statement, summaries, err := GenerateMonthlyBillingStatement(1001, "2026-06")
	require.NoError(t, err)
	assert.Equal(t, int64(15900), statement.SettlementAmount)
	require.Len(t, summaries, 3)
	var discountedDetail BillingStatementSummary
	var fullPriceDetail BillingStatementSummary
	for _, summary := range summaries {
		if summary.Dimension == BillingStatementSummaryDimensionMonthModelGroup &&
			summary.ModelName == "gpt-4.1" &&
			summary.Group == "vip" &&
			summary.GroupRatio == 0.8 {
			discountedDetail = summary
		}
		if summary.Dimension == BillingStatementSummaryDimensionMonthModelGroup &&
			summary.ModelName == "gpt-4.1" &&
			summary.Group == "vip" &&
			summary.GroupRatio == 1 {
			fullPriceDetail = summary
		}
	}
	assert.Equal(t, "2026-06", discountedDetail.PeriodValue)
	assert.Equal(t, int64(14400), discountedDetail.SettlementAmount)
	assert.Equal(t, int64(3600), discountedDetail.DiscountAmount)
	assert.Equal(t, int64(500), fullPriceDetail.SettlementAmount)
}

func TestGenerateRecentMonthlyBillingStatementsBackfillsPreviousFullMonth(t *testing.T) {
	truncateTables(t)
	require.NoError(t, LOG_DB.AutoMigrate(
		&BillingUsageItem{},
		&AccountLedgerEntry{},
		&BillingStatement{},
		&BillingStatementSummary{},
		&BillingStatementAdjustment{},
		&BillingStatementEvent{},
	))

	now := time.Date(2026, 6, 13, 10, 0, 0, 0, time.UTC)
	may := time.Date(2026, 5, 12, 0, 0, 0, 0, time.UTC)
	june := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	require.NoError(t, LOG_DB.Create(&[]Log{
		{
			Id:        7401,
			UserId:    1001,
			CreatedAt: may.Add(time.Hour).Unix(),
			Type:      LogTypeTopup,
			Quota:     20000,
			Content:   "may topup",
		},
		{
			Id:               7402,
			UserId:           1001,
			CreatedAt:        may.Add(2 * time.Hour).Unix(),
			Type:             LogTypeConsume,
			ModelName:        "gpt-4.1",
			TokenId:          2001,
			TokenName:        "may-key",
			Group:            "vip",
			RequestId:        "req-may-billing",
			Quota:            8000,
			PromptTokens:     1000,
			CompletionTokens: 300,
			Other: common.MapToJsonStr(map[string]interface{}{
				"group_ratio":    0.8,
				"billing_source": "wallet",
				"billing_mode":   "tiered_expr",
			}),
		},
		{
			Id:               7403,
			UserId:           1002,
			CreatedAt:        may.Add(3 * time.Hour).Unix(),
			Type:             LogTypeConsume,
			ModelName:        "claude-sonnet-4",
			Group:            "default",
			RequestId:        "req-may-user-2",
			Quota:            5000,
			PromptTokens:     700,
			CompletionTokens: 200,
		},
		{
			Id:               7404,
			UserId:           1001,
			CreatedAt:        june.Add(time.Hour).Unix(),
			Type:             LogTypeConsume,
			ModelName:        "gpt-4.1",
			Group:            "vip",
			RequestId:        "req-june-billing",
			Quota:            3000,
			PromptTokens:     300,
			CompletionTokens: 80,
		},
	}).Error)

	result, err := GenerateRecentMonthlyBillingStatements(now, 100)
	require.NoError(t, err)
	assert.Equal(t, "2026-05", result.Month)
	assert.Equal(t, int64(3), result.Backfill.Scanned)
	assert.Equal(t, int64(2), result.Backfill.UsageCreated)
	assert.Equal(t, 2, result.StatementCount)
	assert.Empty(t, result.FailedUsers)

	statements, err := GetBillingStatements(BillingStatementQuery{
		StartMonth: "2026-05",
		EndMonth:   "2026-06",
		Period:     BillingStatementPeriodMonth,
		Limit:      10,
	})
	require.NoError(t, err)
	require.Len(t, statements, 2)
	for _, statement := range statements {
		assert.Equal(t, "2026-05", statement.PeriodValue)
	}

	juneRows, err := GetBillingBreakdownRows(BillingBreakdownQuery{
		Period: BillingStatementPeriodMonth,
		Month:  "2026-06",
	})
	require.NoError(t, err)
	require.Len(t, juneRows, 1, "retained June consumption is readable independently of the May close")
	assert.EqualValues(t, 3000, juneRows[0].SettlementAmount)
}

func TestGenerateMonthlyBillingStatementsForMonthUsesBoundedProjections(t *testing.T) {
	truncateTables(t)
	require.NoError(t, LOG_DB.AutoMigrate(
		&BillingUsageItem{},
		&AccountLedgerEntry{},
		&BillingStatement{},
		&BillingStatementSummary{},
		&BillingStatementAdjustment{},
		&BillingStatementEvent{},
	))

	august := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)
	require.NoError(t, LOG_DB.Create(&[]Log{
		{
			Id:        7501,
			UserId:    1001,
			CreatedAt: august.Add(time.Hour).Unix(),
			Type:      LogTypeTopup,
			Quota:     20000,
		},
		{
			Id:        7502,
			UserId:    1003,
			CreatedAt: august.Add(2 * time.Hour).Unix(),
			Type:      LogTypeTopup,
			Quota:     3000,
		},
		{
			Id:        7503,
			UserId:    1001,
			CreatedAt: august.Add(5 * time.Hour).Unix(),
			Type:      LogTypeRefund,
			ModelName: "gpt-4.1",
			Group:     "vip",
			Quota:     2000,
			Other: common.MapToJsonStr(map[string]interface{}{
				"group_ratio":        0.8,
				"billing_source":     BillingSourceWallet,
				"billing_mode":       "tiered_expr",
				"pre_consumed_quota": 8000,
				"actual_quota":       6000,
			}),
		},
		{
			Id:        7504,
			UserId:    1002,
			CreatedAt: august.Add(6 * time.Hour).Unix(),
			Type:      LogTypeConsume,
			ModelName: "claude-sonnet-4",
			Group:     "default",
			Quota:     1000,
			Content:   "tiered_expr：tier=default",
			Other: common.MapToJsonStr(map[string]interface{}{
				"group_ratio":        1,
				"billing_source":     BillingSourceWallet,
				"billing_mode":       "tiered_expr",
				"pre_consumed_quota": 5000,
				"actual_quota":       6000,
			}),
		},
	}).Error)
	require.NoError(t, RecordBillingUsageItem(&BillingUsageItem{
		UserId:           1001,
		LogId:            7511,
		ModelName:        "gpt-4.1",
		Group:            "vip",
		GroupRatio:       0.8,
		BillingSource:    BillingSourceWallet,
		BillingMode:      "tiered_expr",
		BilledAt:         august.Add(3 * time.Hour).Unix(),
		InputTokens:      1200,
		OutputTokens:     300,
		OriginalAmount:   10000,
		DiscountAmount:   2000,
		SettlementAmount: 8000,
	}))
	require.NoError(t, RecordBillingUsageItem(&BillingUsageItem{
		UserId:           1002,
		LogId:            7512,
		ModelName:        "claude-sonnet-4",
		Group:            "default",
		GroupRatio:       1,
		BillingSource:    BillingSourceWallet,
		BillingMode:      "tokens",
		BilledAt:         august.Add(4 * time.Hour).Unix(),
		InputTokens:      700,
		OutputTokens:     200,
		OriginalAmount:   5000,
		SettlementAmount: 5000,
	}))

	result, err := GenerateMonthlyBillingStatementsForMonth("2026-08")
	require.NoError(t, err)
	assert.Equal(t, 3, result.EligibleUsers)
	assert.Equal(t, 3, result.StatementCount)
	assert.Empty(t, result.FailedUsers)
	assert.Zero(t, result.Backfill.Scanned)

	statement, err := GetBillingStatementByNo("BILL-202608-1001", 1001)
	require.NoError(t, err)
	assert.Equal(t, int64(20000), statement.TopupAmount)
	assert.Equal(t, int64(8000), statement.ConsumeAmount)
	assert.Equal(t, int64(2000), statement.RefundAmount)
	assert.Equal(t, int64(6000), statement.SettlementAmount)
	assert.Zero(t, statement.DifferenceAmount)
	assert.Equal(t, BillingStatementReconciliationMatched, statement.ReconciliationStatus)

	consumeAdjustment, err := GetBillingStatementByNo("BILL-202608-1002", 1002)
	require.NoError(t, err)
	assert.Equal(t, int64(6000), consumeAdjustment.ConsumeAmount)
	assert.Zero(t, consumeAdjustment.RefundAmount)
	assert.Equal(t, int64(6000), consumeAdjustment.SettlementAmount)
	assert.Zero(t, consumeAdjustment.DifferenceAmount)
	assert.Equal(t, BillingStatementReconciliationMatched, consumeAdjustment.ReconciliationStatus)

	topupOnly, err := GetBillingStatementByNo("BILL-202608-1003", 1003)
	require.NoError(t, err)
	assert.Equal(t, int64(3000), topupOnly.TopupAmount)
	assert.Zero(t, topupOnly.RequestCount)

	var ledgerCount int64
	require.NoError(t, LOG_DB.Model(&AccountLedgerEntry{}).Count(&ledgerCount).Error)
	assert.Zero(t, ledgerCount)

	var summaryCount int64
	require.NoError(t, LOG_DB.Model(&BillingStatementSummary{}).
		Where("statement_no = ?", statement.StatementNo).
		Count(&summaryCount).Error)
	assert.Equal(t, int64(1), summaryCount)
	var refundSummary BillingStatementSummary
	require.NoError(t, LOG_DB.Where("statement_no = ?", statement.StatementNo).First(&refundSummary).Error)
	assert.Equal(t, int64(1), refundSummary.RequestCount)
	assert.Equal(t, int64(7500), refundSummary.OriginalAmount)
	assert.Equal(t, int64(1500), refundSummary.DiscountAmount)
	assert.Equal(t, int64(6000), refundSummary.SettlementAmount)
	var consumeAdjustmentSummary BillingStatementSummary
	require.NoError(t, LOG_DB.Where("statement_no = ?", consumeAdjustment.StatementNo).First(&consumeAdjustmentSummary).Error)
	assert.Equal(t, int64(1), consumeAdjustmentSummary.RequestCount)
	assert.Equal(t, int64(6000), consumeAdjustmentSummary.SettlementAmount)
}

func TestRecordBillingUsageConsumeLogDoesNotExtendLedger(t *testing.T) {
	truncateTables(t)
	require.NoError(t, LOG_DB.AutoMigrate(
		&BillingUsageItem{},
		&AccountLedgerEntry{},
		&BillingStatement{},
		&BillingStatementSummary{},
		&BillingStatementAdjustment{},
		&BillingStatementEvent{},
	))
	require.NoError(t, DB.Create(&User{
		Id:       1001,
		Username: "billing-usage-only",
		Quota:    50000,
	}).Error)

	day := time.Date(2026, 6, 12, 0, 0, 0, 0, time.UTC)
	require.NoError(t, RecordAccountLedgerEntry(&AccountLedgerEntry{
		UserId:        1001,
		AccountType:   BillingSourceWallet,
		EntryType:     AccountLedgerEntryTypeTopup,
		Amount:        20000,
		BalanceBefore: 0,
		BalanceAfter:  20000,
		OccurredAt:    day.Unix(),
	}))
	require.NoError(t, LOG_DB.Create(&Log{
		Id:               7201,
		UserId:           1001,
		CreatedAt:        day.Add(time.Hour).Unix(),
		Type:             LogTypeConsume,
		ModelName:        "gpt-4.1",
		TokenId:          2001,
		TokenName:        "prod-key",
		Group:            "vip",
		RequestId:        "req-live-billing-v2",
		Quota:            6000,
		PromptTokens:     800,
		CompletionTokens: 200,
		Other: common.MapToJsonStr(map[string]interface{}{
			"group_ratio":    0.75,
			"billing_source": "wallet",
			"billing_mode":   "ratio",
		}),
	}).Error)

	created, err := RecordBillingUsageConsumeLog(7201)
	require.NoError(t, err)
	assert.True(t, created)

	created, err = RecordBillingUsageConsumeLog(7201)
	require.NoError(t, err)
	assert.False(t, created)

	usageItems, err := GetBillingUsageItems(BillingUsageItemQuery{UserId: 1001, Limit: 10})
	require.NoError(t, err)
	require.Len(t, usageItems, 1)
	assert.Equal(t, int64(6000), usageItems[0].SettlementAmount)
	assert.Equal(t, int64(8000), usageItems[0].OriginalAmount)

	ledger, err := GetAccountLedgerEntries(AccountLedgerQuery{UserId: 1001, Limit: 10})
	require.NoError(t, err)
	require.Len(t, ledger, 1)
	assert.Equal(t, AccountLedgerEntryTypeTopup, ledger[0].EntryType)
	assert.Equal(t, int64(20000), ledger[0].BalanceAfter)

	var userQuota int
	require.NoError(t, DB.Model(&User{}).Where("id = ?", 1001).Pluck("quota", &userQuota).Error)
	assert.Equal(t, 50000, userQuota)
}

func TestBillingUsageCountSurvivesLogRotation(t *testing.T) {
	for _, scenario := range []struct {
		model, content string
		count          int64
	}{{"image", "image usage", 1}, {"video", "task settlement", 0}} {
		for _, generation := range []string{"new", "legacy", "unprojected"} {
			t.Run(scenario.model+"/"+generation, func(t *testing.T) {
				previousDB, previousLog := DB, LOG_DB
				DB = testdb.AssetOpener(t, filepath.Join(t.TempDir(), "billing-rotation.db"))()
				LOG_DB = DB
				t.Cleanup(func() { DB, LOG_DB = previousDB, previousLog })
				require.NoError(t, DB.AutoMigrate(&Log{}, &BillingUsageItem{}, &AccountLedgerEntry{}, &User{}, &Token{}))
				modelName := scenario.model + "-" + generation
				params := RecordTaskBillingLogParams{Force: true, UserId: 1917, LogType: LogTypeConsume, ModelName: modelName,
					Content: scenario.content, Quota: 110, Other: map[string]any{"pre_consumed_quota": 100, "actual_quota": 110, "upstream_counter": int64(9007199254740993)}}
				id := RecordTaskBillingLog(params)
				require.Positive(t, id)
				query := BillingUsageItemQuery{UserId: params.UserId, ModelName: modelName}
				var log Log
				require.NoError(t, DB.First(&log, id).Error)
				checkTotals := func() {
					t.Helper()
					totals, err := GetBillingUsageTotals(query)
					require.NoError(t, err)
					require.Equal(t, scenario.count, totals.RequestCount)
					require.EqualValues(t, 110, totals.SettlementAmount)
				}
				if generation == "unprojected" {
					// Simulate the old writer which published only the raw log.
					require.NoError(t, DB.Where("log_id = ?", id).Delete(&BillingUsageItem{}).Error)
				} else {
					created, err := RecordBillingUsageConsumeLog(id)
					require.NoError(t, err)
					require.False(t, created, "log ID %d was projected by the original write", id)
					if generation == "legacy" {
						require.NoError(t, DB.Model(&BillingUsageItem{}).Where("log_id = ?", id).UpdateColumn("price_snapshot", log.Other).Error)
					}
					checkTotals()
				}
				n, err := DeleteOldLogBatch(t.Context(), log.CreatedAt+1, 10)
				require.NoError(t, err)
				if generation == "new" {
					require.EqualValues(t, 1, n)
				} else {
					require.Zero(t, n, "keep the only remaining source of request classification")
				}
				checkTotals()
				if generation == "unprojected" {
					var count int64
					require.NoError(t, DB.Model(&BillingUsageItem{}).Where("log_id = ?", id).Count(&count).Error)
					require.Zero(t, count, "cleanup must not backfill old events")
					return
				}
				var item BillingUsageItem
				require.NoError(t, DB.Where("log_id = ?", id).Take(&item).Error)
				require.Equal(t, "9007199254740993", gjson.Get(item.PriceSnapshot, "upstream_counter").Raw)
				if generation == "new" {
					require.Equal(t, strconv.FormatInt(scenario.count, 10), gjson.Get(item.PriceSnapshot, "billing_request_count").Raw)
				}
				var ledgerRows int64
				require.NoError(t, DB.Model(&AccountLedgerEntry{}).Where("log_id = ?", id).Count(&ledgerRows).Error)
				require.Zero(t, ledgerRows)
				if generation == "legacy" {
					require.NoError(t, DB.Delete(&Log{}, id).Error)
					// An upgrade can also encounter a log that is already gone. A
					// retained ledger identifies the posting, otherwise only the
					// baseline convention of one usage item per request is known.
					require.NoError(t, DB.Model(&item).UpdateColumn("price_snapshot", log.Other).Error)
					totals, err := GetBillingUsageTotals(query)
					require.NoError(t, err)
					require.EqualValues(t, 1, totals.RequestCount)
					require.NoError(t, RecordAccountLedgerEntry(&AccountLedgerEntry{UserId: params.UserId, LogId: id, Content: scenario.content}))
					checkTotals()
				}
			})
		}
	}
}
