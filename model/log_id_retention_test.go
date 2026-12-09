package model

import (
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/stretchr/testify/require"
)

func TestArchivedLogIDsRemainReserved(t *testing.T) {
	open := testdb.AssetOpener(t, filepath.Join(t.TempDir(), "log-retention.db"))
	oldMain, oldLog := DB, LOG_DB
	t.Cleanup(func() { DB, LOG_DB = oldMain, oldLog })
	DB = open()
	LOG_DB = DB
	require.NoError(t, DB.AutoMigrate(&Log{}, &BillingUsageItem{}, &AccountLedgerEntry{}, &BillingStatementEvent{}))

	// A baseline can already have deleted all raw logs. Either billing table
	// or a completed projection scan can know the highest allocated ID.
	for _, archived := range []struct {
		name string
		row  any
	}{
		{"usage", &BillingUsageItem{LogId: 90, UserId: 100, RequestId: "archived-usage", SettlementAmount: 200}},
		{"ledger", &AccountLedgerEntry{LogId: 100, UserId: 100, RequestId: "archived-ledger"}},
		{"cursor", &BillingStatementEvent{Id: taskBillingProjectionMigration, EventType: "task_billing_projection", Detail: "complete:110"}},
	} {
		t.Run(archived.name, func(t *testing.T) {
			require.NoError(t, DB.Create(archived.row).Error)
			require.NoError(t, restoreArchivedLogID())
			require.NoError(t, restoreArchivedLogID())
			var count int64
			require.NoError(t, DB.Model(&Log{}).Count(&count).Error)
			require.EqualValues(t, 1, count)
		})
	}
	checkEmpty := func() {
		t.Helper()
		logs, count, err := GetAllLogs(LogTypeUnknown, 0, 0, "", "", "", 0, 10, 0, "", "", "")
		require.NoError(t, err)
		require.Zero(t, count)
		require.Empty(t, logs)
		logs, err = GetLogByTokenId(0)
		require.NoError(t, err)
		require.Empty(t, logs)
		available, err := CountOldLog(t.Context(), 9000)
		require.NoError(t, err)
		require.Zero(t, available)
	}
	checkEmpty()
	latestID := 110
	for _, request := range []string{"first", "second"} {
		log := &Log{UserId: 45, Type: LogTypeConsume, Content: "private content", CreatedAt: 100, RequestId: request, Quota: 300}
		require.NoError(t, DB.Create(log).Error)
		require.Greater(t, log.Id, latestID)
		latestID = log.Id
		created, err := RecordBillingUsageConsumeLog(log.Id)
		require.NoError(t, err)
		require.True(t, created)
		n, err := DeleteOldLog(t.Context(), 101, 1)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		checkEmpty()
		var marker Log
		require.NoError(t, DB.Take(&marker).Error)
		require.Greater(t, marker.Id, log.Id)
		require.Empty(t, marker.RequestId)
		require.Empty(t, marker.Content)
		require.Zero(t, marker.UserId)
		var total int64
		require.NoError(t, DB.Model(&Log{}).Count(&total).Error)
		require.EqualValues(t, 1, total)
		var item BillingUsageItem
		require.NoError(t, DB.Where("log_id = ?", log.Id).Take(&item).Error)
		require.Equal(t, request, item.RequestId)
		require.EqualValues(t, 300, item.SettlementAmount)
		DB = open()
		LOG_DB = DB
		require.NoError(t, restoreArchivedLogID())
	}
	var old BillingUsageItem
	require.NoError(t, DB.Where("log_id = ?", 90).Take(&old).Error)
	require.Equal(t, "archived-usage", old.RequestId)
	require.EqualValues(t, 200, old.SettlementAmount)
}
