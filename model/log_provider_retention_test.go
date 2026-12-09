package model

import (
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/stretchr/testify/require"
)

func TestOldLogRetentionDistinguishesUserOwnedProviders(t *testing.T) {
	oldMain, oldLog := DB, LOG_DB
	t.Cleanup(func() { DB, LOG_DB = oldMain, oldLog })
	DB = testdb.AssetOpener(t, filepath.Join(t.TempDir(), "retention.db"))()
	LOG_DB = DB
	require.NoError(t, DB.AutoMigrate(&Log{}, &BillingUsageItem{}, &AccountLedgerEntry{}))
	records := []Log{
		{UserId: 1, Type: LogTypeConsume, Other: `{"billing_source":"wallet"}`},
		{UserId: 1, Type: LogTypeRefund, Other: `{"billing_source":"subscription"}`},
		{UserId: 1, Type: LogTypeConsume, Other: `{"debug":{"billing_source":"user_owned_provider"}}`},
		{UserId: 1, Type: LogTypeRefund, Other: `{"billing_source":"user_owned_provider",`},
		{UserId: 1, Type: LogTypeConsume, Other: `{ "billing_source" : "user_owned_provider" }`},
		{UserId: 1, Type: LogTypeRefund, Other: `{"bill\u0069ng_source":"user_owned\u005fprovider"}`},
		{UserId: 1, Type: LogTypeConsume, Other: `{"billing_source":"wallet"}`},
	}
	for i := range records {
		records[i].CreatedAt = 100
		records[i].Quota = 35
	}
	require.NoError(t, DB.Create(&records).Error)
	created, err := RecordBillingUsageConsumeLog(records[6].Id)
	require.NoError(t, err)
	require.True(t, created)
	eligible, err := CountOldLog(t.Context(), 101)
	require.NoError(t, err)
	require.EqualValues(t, 3, eligible)
	removed, err := DeleteOldLog(t.Context(), 101, 1)
	require.NoError(t, err)
	require.EqualValues(t, eligible, removed)
	var kept []int
	require.NoError(t, DB.Model(&Log{}).Where("user_id = ?", 1).Order("id").Pluck("id", &kept).Error)
	require.Equal(t, []int{records[0].Id, records[1].Id, records[2].Id, records[3].Id}, kept)
	eligible, err = CountOldLog(t.Context(), 101)
	require.NoError(t, err)
	require.Zero(t, eligible)
}
