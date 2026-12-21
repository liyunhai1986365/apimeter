package model

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLogStatCursorCancellationReleasesConnection(t *testing.T) {
	truncateTables(t)
	require.NoError(t, LOG_DB.Create(&[]Log{{Type: LogTypeConsume, Quota: 10}, {Type: LogTypeConsume, Quota: 20}}).Error)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q, err := (LogStatFilter{}).query(ctx)
	require.NoError(t, err)
	count := 0
	err = scanLogStatRows(ctx, q, false, func(int, int, string, string) { count++; cancel() })
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, count)
	pool, err := LOG_DB.DB()
	require.NoError(t, err)
	require.Eventually(t, func() bool { return pool.Stats().InUse == 0 }, time.Second, time.Millisecond)
	_, err = (LogStatFilter{}).SumModelProfitStats(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestLogStatNullableLegacyRowsAndScanError(t *testing.T) {
	truncateTables(t)
	require.NoError(t, LOG_DB.Exec("INSERT INTO logs(type, quota, other, model_name) VALUES (2, 50, NULL, NULL), (6, NULL, NULL, NULL)").Error)
	ctx := context.Background()
	f := LogStatFilter{}
	stat, err := f.SumUsedQuota(ctx)
	require.NoError(t, err)
	require.Equal(t, Stat{Quota: 50, BaseQuota: 50, CostQuota: 50}, stat)
	summary, err := f.SumModelProfitStats(ctx)
	require.NoError(t, err)
	require.Len(t, summary.Items, 1)
	require.Equal(t, "unknown", summary.Items[0].ModelName)
	// SQLite allows malformed values in legacy integer columns.
	require.NoError(t, LOG_DB.Exec("INSERT INTO logs(type, quota) VALUES (2, 'bad')").Error)
	stat, err = f.SumUsedQuota(ctx)
	require.Error(t, err)
	require.Zero(t, stat)
	summary, err = f.SumModelProfitStats(ctx)
	require.Error(t, err)
	require.Zero(t, summary)
}

func TestLogStatCancelWhileWaitingForDatabase(t *testing.T) {
	// The test database has one connection. Occupy it for both the main
	// workspace lookup and the unscoped log query.
	pool, err := DB.DB()
	require.NoError(t, err)
	conn, err := pool.Conn(context.Background())
	require.NoError(t, err)
	defer conn.Close()
	for _, f := range []LogStatFilter{{Workspace: "alpha"}, {}, {LogType: LogTypeRefund}} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		_, err := f.SumUsedQuota(ctx)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}
}
