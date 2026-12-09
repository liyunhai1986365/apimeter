package model

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/stretchr/testify/require"
)

func TestReadHistoricalTaskBillingAndIssueStatements(t *testing.T) {
	for _, separate := range []bool{false, true} {
		name := "shared"
		if separate {
			name = "separate"
		}
		t.Run(name, func(t *testing.T) {
			originalMain, originalLog := DB, LOG_DB
			t.Cleanup(func() { DB, LOG_DB = originalMain, originalLog })
			DB = testdb.AssetOpener(t, filepath.Join(t.TempDir(), "main.db"))()
			LOG_DB = DB
			if separate {
				LOG_DB = testdb.AssetOpener(t, filepath.Join(t.TempDir(), "logs.db"))()
			}
			require.NoError(t, DB.AutoMigrate(&User{}, &SystemTask{}, &Task{}))
			require.NoError(t, LOG_DB.AutoMigrate(&Log{}, &BillingUsageItem{}, &AccountLedgerEntry{}, &BillingStatement{}, &BillingStatementSummary{}, &BillingStatementAdjustment{}, &BillingStatementEvent{}))
			require.NoError(t, LOG_DB.Create(&BillingStatementEvent{Id: -257, EventType: "task_billing_projection", Detail: "complete"}).Error)
			require.NoError(t, LOG_DB.Create(&BillingStatementEvent{Id: -258, EventType: "task_billing_projection", Detail: "complete"}).Error)
			month := time.Now().UTC().AddDate(0, -2, 0).Format("2006-01")
			start, err := time.Parse("2006-01", month)
			require.NoError(t, err)
			require.NoError(t, DB.Create(&SystemTask{Type: SystemTaskTypeMonthlyBilling, Status: SystemTaskStatusSucceeded, Payload: `{"month":"` + month + `"}`, TaskID: "historical-success"}).Error)
			require.NoError(t, DB.Create(&Task{UserId: 1, ChannelId: 5, TaskID: "failed-img", PrivateData: TaskPrivateData{AsyncImage: true}}).Error)
			logs := []Log{
				{UserId: 1, Type: LogTypeConsume, Content: "image usage", ModelName: "image", Quota: 120, Other: `{"actual_quota":120,"pre_consumed_quota":1265,"task_id":"img"}`},
				{UserId: 2, Type: LogTypeConsume, ModelName: "video", Quota: 7500000, Other: `{"task_id":"vid","group_ratio":0.65}`},
				{UserId: 2, Type: LogTypeRefund, ModelName: "video", Quota: 7499740, Other: `{"task_id":"vid","actual_quota":260,"pre_consumed_quota":7500000,"group_ratio":0.65}`},
				{UserId: 1, ChannelId: 5, Type: LogTypeRefund, ModelName: "image", Quota: 500, Other: `{"task_id":"failed-img","actual_quota":0,"pre_consumed_quota":500}`},
				{UserId: 3, TokenId: 30, Type: LogTypeConsume, ModelName: "chat", Quota: 200, RequestId: "sync-missing-item", Other: `{"billing_source":"wallet"}`},
			}
			for i := range logs {
				logs[i].CreatedAt = start.Unix() + int64(i+1)
			}
			require.NoError(t, LOG_DB.Create(&logs).Error)
			created, err := RecordBillingUsageConsumeLog(logs[1].Id)
			require.NoError(t, err)
			require.True(t, created)
			check := func() {
				t.Helper()
				for id, amount := range map[int]int64{1: 120, 2: 260, 3: 200} {
					rows, err := GetBillingBreakdownRows(BillingBreakdownQuery{UserId: id, Month: month})
					require.NoError(t, err)
					require.Len(t, rows, 1)
					require.Equal(t, amount, rows[0].SettlementAmount)
					require.EqualValues(t, 1, rows[0].RequestCount)
					var bill BillingStatement
					require.NoError(t, LOG_DB.Where("user_id = ? AND period_value = ?", id, month).Take(&bill).Error)
					require.Equal(t, amount, bill.SettlementAmount)
					require.Zero(t, bill.DifferenceAmount)
					require.EqualValues(t, 1, bill.Revision)
					if id == 2 {
						require.EqualValues(t, 7500000, bill.ConsumeAmount)
						require.EqualValues(t, 7499740, bill.RefundAmount)
					}
				}
			}
			for range 2 {
				result, err := GenerateMonthlyBillingStatementsForMonth(month)
				require.NoError(t, err)
				require.Empty(t, result.FailedUsers)
				check()
			}
			// A baseline worker writes into the same log store after the repair
			// completed. Its video reservation is already projected, its refund
			// and ordinary synchronous consume are missing customer breakdowns.
			late := []Log{
				{UserId: 4, TokenId: 40, Type: LogTypeConsume, Quota: 500, RequestId: "rollback-submit", ModelName: "video", Other: `{"task_id":"rollback-video"}`},
				{UserId: 4, TokenId: 40, Type: LogTypeRefund, Quota: 500, RequestId: "rollback-refund", ModelName: "video", Other: `{"task_id":"rollback-video","actual_quota":0,"pre_consumed_quota":500}`},
				{UserId: 4, TokenId: 41, Type: LogTypeConsume, Quota: 200, RequestId: "rollback-chat", ModelName: "chat", Other: `{"billing_source":"wallet"}`},
			}
			for i := range late {
				late[i].CreatedAt = start.Unix() + int64(100+i)
			}
			require.NoError(t, LOG_DB.Create(&late).Error)
			created, err = RecordBillingUsageConsumeLog(late[0].Id)
			require.NoError(t, err)
			require.True(t, created)
			for range 2 {
				rows, err := GetBillingUsageItems(BillingUsageItemQuery{UserId: 4})
				require.NoError(t, err)
				require.Len(t, rows, 3)
				for i, amount := range []int64{200, -500, 500} {
					require.Equal(t, late[2-i].Id, rows[i].LogId)
					require.Equal(t, late[2-i].TokenId, rows[i].TokenId)
					require.Equal(t, amount, rows[i].SettlementAmount)
				}
				_, err = GenerateMonthlyBillingStatementsForMonth(month)
				require.NoError(t, err)
				var bill BillingStatement
				require.NoError(t, LOG_DB.Where("user_id = ? AND period_value = ?", 4, month).Take(&bill).Error)
				require.EqualValues(t, 200, bill.SettlementAmount)
				require.EqualValues(t, 1, bill.Revision)
				check()
			}

			removed, err := DeleteOldLogBatch(t.Context(), start.Unix()+10, 10)
			require.NoError(t, err)
			require.EqualValues(t, 1, removed)
			result, err := GenerateMonthlyBillingStatementsForMonth(month)
			require.NoError(t, err)
			require.Empty(t, result.FailedUsers)
			check()
			var count int64
			require.NoError(t, LOG_DB.Model(&BillingUsageItem{}).Count(&count).Error)
			require.EqualValues(t, 2, count)
			require.NoError(t, LOG_DB.Model(&AccountLedgerEntry{}).Count(&count).Error)
			require.Zero(t, count)
			var release Log
			require.NoError(t, LOG_DB.Take(&release, logs[3].Id).Error)
			require.Equal(t, logs[3].Other, release.Other)

		})
	}
}

func TestBillingReadsDifferentOwnersAtReusedLogID(t *testing.T) {
	originalMain, originalLog := DB, LOG_DB
	t.Cleanup(func() { DB, LOG_DB = originalMain, originalLog })
	DB = testdb.AssetOpener(t, filepath.Join(t.TempDir(), "collision.db"))()
	LOG_DB = DB
	require.NoError(t, LOG_DB.AutoMigrate(&Log{}, &BillingUsageItem{}, &AccountLedgerEntry{}))
	at := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC).Unix()
	for _, item := range []BillingUsageItem{
		{UserId: 1, TokenId: 10, RequestId: "R-ONE", LogId: 16, SettlementAmount: 120, BilledAt: at},
		{UserId: 2, TokenId: 20, RequestId: "R-TWO", LogId: 19, SettlementAmount: 210, BilledAt: at},
	} {
		require.NoError(t, RecordBillingUsageItem(&item))
	}
	logs := []Log{
		{Id: 16, UserId: 1, TokenId: 10, RequestId: "r-one", Quota: 200, CreatedAt: at, Type: LogTypeConsume},
		{Id: 19, UserId: 3, TokenId: 30, RequestId: "R-THREE", Quota: 310, CreatedAt: at, Type: LogTypeConsume},
		{Id: 20, UserId: 1, Type: LogTypeManage, CreatedAt: at},
	}
	require.NoError(t, LOG_DB.Create(&logs).Error)
	for _, charge := range []struct {
		owner   int
		request string
		amount  int64
	}{{1, "R-ONE", 120}, {1, "r-one", 200}, {2, "R-TWO", 210}, {3, "R-THREE", 310}} {
		q := BillingUsageItemQuery{UserId: charge.owner, RequestId: charge.request}
		rows, err := GetBillingUsageItems(q)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, charge.request, rows[0].RequestId)
		require.Equal(t, charge.amount, rows[0].SettlementAmount)
		rows, err = GetBillingUsageItems(BillingUsageItemQuery{UserId: 4, RequestId: charge.request})
		require.NoError(t, err)
		require.Empty(t, rows)
	}
	first, err := GetBillingUsageItems(BillingUsageItemQuery{UserId: 1, Limit: 1})
	require.NoError(t, err)
	second, err := GetBillingUsageItems(BillingUsageItemQuery{UserId: 1, Limit: 1, Offset: 1})
	require.NoError(t, err)
	require.Equal(t, "R-ONE", first[0].RequestId)
	require.Equal(t, "r-one", second[0].RequestId)
	removed, err := DeleteOldLog(t.Context(), at+1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, removed)
	for _, id := range []int{16, 19} {
		var log Log
		require.NoError(t, LOG_DB.Take(&log, id).Error)
	}
	totals, err := GetBillingUsageTotals(BillingUsageItemQuery{UserId: 1})
	require.NoError(t, err)
	require.EqualValues(t, 320, totals.SettlementAmount)
}

func TestMonthlyBillingCombinesArchivedRefundsPerEvent(t *testing.T) {
	originalMain, originalLog := DB, LOG_DB
	t.Cleanup(func() { DB, LOG_DB = originalMain, originalLog })
	DB = testdb.AssetOpener(t, filepath.Join(t.TempDir(), "mixed-refunds.db"))()
	LOG_DB = DB
	require.NoError(t, LOG_DB.AutoMigrate(&Log{}, &BillingUsageItem{}, &AccountLedgerEntry{}, &BillingStatement{}, &BillingStatementSummary{}, &BillingStatementAdjustment{}, &BillingStatementEvent{}))
	at := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC).Unix()
	for i, amount := range []int64{1120, -500, -500} {
		item := BillingUsageItem{UserId: 9, LogId: 16 + i, BilledAt: at, SettlementAmount: amount, OriginalAmount: amount, ModelName: "video", BillingSource: BillingSourceWallet}
		require.NoError(t, RecordBillingUsageItem(&item))
	}
	entry := AccountLedgerEntry{UserId: 9, LogId: 17, EntryType: AccountLedgerEntryTypeRefund, Amount: 500, OccurredAt: at, ModelName: "video"}
	require.NoError(t, RecordAccountLedgerEntry(&entry))
	check := func(wantRefund, wantDifference int64) {
		t.Helper()
		bill, _, err := GenerateMonthlyBillingStatement(9, "2026-10")
		require.NoError(t, err)
		require.EqualValues(t, 1120, bill.ConsumeAmount)
		require.EqualValues(t, 120, bill.SettlementAmount)
		require.Equal(t, wantRefund, bill.RefundAmount)
		require.Equal(t, wantDifference, bill.DifferenceAmount)
	}
	check(1000, 0)
	// One signed refund now exists only in the ledger, the other only as a projection.
	require.NoError(t, LOG_DB.Where("log_id = ?", 17).Delete(&BillingUsageItem{}).Error)
	check(1000, 0)
	rows, err := GetBillingBreakdownRows(BillingBreakdownQuery{UserId: 9, Month: "2026-10"})
	require.NoError(t, err)
	var total int64
	for _, row := range rows {
		total += row.SettlementAmount
	}
	require.EqualValues(t, 120, total)
	// Reintroduce independent, conflicting evidence to ensure it remains visible.
	signed := BillingUsageItem{UserId: 9, LogId: 17, BilledAt: at, SettlementAmount: -500, OriginalAmount: -500, ModelName: "video"}
	require.NoError(t, RecordBillingUsageItem(&signed))
	require.NoError(t, LOG_DB.Model(&entry).UpdateColumn("amount", 480).Error)
	check(980, 20)
}
