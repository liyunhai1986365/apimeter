package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRankingDBPeriodsAndAliases(t *testing.T) {
	setupRankingsTestDB(t)
	pool, err := model.DB.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	now := time.Unix(1800000000, 0)
	config, err := rankingConfig("week")
	require.NoError(t, err)
	start, end := rankingTimeRange(config, now)
	prev, _ := previousRankingTimeRange(config, start)
	require.NoError(t, model.DB.Create(&[]model.Model{
		{ModelName: "main", AliasModels: "alias, shared", SortOrder: 1},
		{ModelName: "prefix-", NameRule: model.NameRulePrefix, SortOrder: 2},
		{ModelName: "-suffix", NameRule: model.NameRuleSuffix, SortOrder: 3},
		{ModelName: "part", NameRule: model.NameRuleContains, SortOrder: 4, AliasModels: "shared"},
	}).Error)
	consume := model.LogTypeConsume
	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{Type: consume, CreatedAt: prev - 1, ModelName: "ancient", InputTokens: 901},
		{Type: consume, CreatedAt: prev, ModelName: "main", PromptTokens: 10},
		{Type: consume, CreatedAt: start - 1, ModelName: "shared", InputTokens: 5},
		{Type: consume, CreatedAt: start, ModelName: "alias", InputTokens: 20, PromptTokens: 999, CompletionTokens: 3, Other: `{"upstream_model_name":"unknown"}`},
		{Type: consume, CreatedAt: end, ModelName: "other", PromptTokens: 7, Other: `{"upstream_model_name":" shared "}`},
		{Type: consume, CreatedAt: end, ModelName: "alias", InputTokens: 9, Other: `{"upstream_model_name":"prefix-part-suffix"}`},
		{Type: consume, CreatedAt: end, ModelName: "part-suffix", InputTokens: 8, Other: `{malformed`},
		{Type: consume, CreatedAt: end, ModelName: "has-part", InputTokens: 7, Other: `{"upstream_model_name":42}`},
		{Type: consume, CreatedAt: end, ModelName: "unknown", InputTokens: 6, Other: `{"upstream_model_name":"other"}`},
		{Type: consume, CreatedAt: end, ModelName: "", InputTokens: 100},
		{Type: consume, CreatedAt: end + 1, ModelName: "future", InputTokens: 902},
		{Type: model.LogTypeRefund, CreatedAt: end, ModelName: "main", InputTokens: 903},
		{Type: model.LogTypeError, CreatedAt: end, ModelName: "main", InputTokens: 904},
	}).Error)
	require.NoError(t, model.LOG_DB.Exec("INSERT INTO logs (created_at,type,model_name,prompt_tokens,input_tokens,completion_tokens,other) VALUES (?, ?, ?, ?, NULL, NULL, NULL)", end, consume, "legacy", 3).Error)
	snapshot, err := buildRankingsSnapshot(ctx, config, now)
	require.NoError(t, err)
	got := map[string]int64{}
	for _, m := range snapshot.Models {
		got[m.ModelName] = m.TotalTokens
	}
	require.Equal(t, map[string]int64{"main": 30, "prefix-": 9, "-suffix": 8, "part": 7, "other": 6, "legacy": 3}, got)
	require.Equal(t, 100.0, snapshot.Models[0].GrowthPct)
	require.Equal(t, 1, *snapshot.Models[0].PreviousRank)
	require.Equal(t, 2, snapshot.ModelsHistory.Buckets)
	require.Equal(t, int64(63), snapshot.Vendors[0].TotalTokens)
	all, err := rankingConfig("all")
	require.NoError(t, err)
	lifetime, err := buildRankingsSnapshot(ctx, all, now)
	require.NoError(t, err)
	require.Equal(t, "ancient", lifetime.Models[0].ModelName)
	require.Nil(t, lifetime.Models[0].PreviousRank)
	require.Equal(t, int64(45), lifetime.Models[1].TotalTokens)
}

func TestRankingDBCancelClosesCursor(t *testing.T) {
	setupRankingsTestDB(t)
	pool, err := model.DB.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{Type: model.LogTypeConsume, InputTokens: 1, ModelName: "one"},
		{Type: model.LogTypeConsume, InputTokens: 1, ModelName: "two"},
	}).Error)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	visited := 0
	err = model.WalkRankingConsumeLogs(ctx, 0, 0, func(row model.RankingConsumeLogRow) { visited++; cancel() })
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, visited)
	probe, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	require.NoError(t, pool.PingContext(probe))
}

func TestRankingDBMixedRolesShareOneScan(t *testing.T) {
	setupRankingsTestDB(t)
	common.OptionMapRWMutex.Lock()
	old := common.OptionMap
	common.OptionMap = map[string]string{"RankingsDataVisibility": "hidden_exact"}
	common.OptionMapRWMutex.Unlock()
	defer func() { common.OptionMapRWMutex.Lock(); common.OptionMap = old; common.OptionMapRWMutex.Unlock() }()
	require.NoError(t, model.LOG_DB.Create(&model.Log{Type: model.LogTypeConsume, CreatedAt: time.Now().Unix() - 1, InputTokens: 12345, ModelName: "one"}).Error)
	var reads atomic.Int32
	require.NoError(t, model.LOG_DB.Callback().Row().Before("gorm:row").Register("test:rankings", func(tx *gorm.DB) {
		if tx.Statement.Table == "logs" {
			reads.Add(1)
		}
	}))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			role := common.RoleCommonUser
			if i%2 == 0 {
				role = common.RoleAdminUser
			}
			out, err := GetRankingsSnapshotContext(context.Background(), "week", role)
			if err != nil || out == nil || len(out.Models) != 1 {
				t.Errorf("missing result: %v", err)
				return
			}
			expected := int64(100)
			if i%2 == 0 {
				expected = 12345
			}
			if out.ExactData != (i%2 == 0) || out.Models[0].TotalTokens != expected {
				t.Errorf("unexpected role visibility: %+v", out.Models[0])
			}
			out.Models[0].TotalTokens = -1
		}()
	}
	close(start)
	wg.Wait()
	require.EqualValues(t, 1, reads.Load())
	cached, err := GetRankingsSnapshotForRole("", common.RoleAdminUser)
	require.NoError(t, err)
	require.EqualValues(t, 12345, cached.Models[0].TotalTokens)
}

func TestRankingStoreCancellationAndCapacity(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	started := make(chan string, 4)
	release := make(chan struct{})
	var calls atomic.Int32
	store := newRankingStore(1, 2, func(shared context.Context, c rankingPeriodConfig, _ time.Time) (*RankingsResponse, error) {
		calls.Add(1)
		started <- c.id
		select {
		case <-release:
			return &RankingsResponse{}, nil
		case <-shared.Done():
			return nil, shared.Err()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	ask := func(c context.Context, key string) <-chan error {
		result := make(chan error, 1)
		go func() { _, err := store.get(c, rankingPeriodConfig{id: key}); result <- err }()
		return result
	}
	waitFor := func(key string, n int) {
		t.Helper()
		require.Eventually(t, func() bool {
			store.mu.Lock()
			defer store.mu.Unlock()
			job := store.pending[key]
			return job != nil && job.callers == n
		}, time.Second, time.Millisecond)
	}
	leader, cancelLeader := context.WithCancel(ctx)
	defer cancelLeader()
	first := ask(leader, "week")
	waitFor("week", 1)
	require.Eventually(t, func() bool { return len(started) == 1 }, time.Second, time.Millisecond)
	second := ask(ctx, "week")
	waitFor("week", 2)
	_, err := store.get(ctx, rankingPeriodConfig{id: "week"})
	require.ErrorIs(t, err, ErrRankingsBusy)
	cancelLeader()
	require.ErrorIs(t, <-first, context.Canceled)
	waitFor("week", 1)
	queued, cancelQueued := context.WithCancel(ctx)
	defer cancelQueued()
	third := ask(queued, "year")
	waitFor("year", 1)
	cancelQueued()
	require.ErrorIs(t, <-third, context.Canceled)
	fourth := ask(ctx, "all")
	waitFor("all", 1)
	require.EqualValues(t, 1, calls.Load())
	close(release)
	require.NoError(t, <-second)
	require.NoError(t, <-fourth)
	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, "week", <-started)
	require.Equal(t, "all", <-started)
}

func TestRankingStoreLastCallerCancelsAndRetries(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	transient := errors.New("scan failed")
	var calls atomic.Int32
	store := newRankingStore(1, 5, func(ctx context.Context, _ rankingPeriodConfig, _ time.Time) (*RankingsResponse, error) {
		switch calls.Add(1) {
		case 1:
			close(started)
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		case 2:
			return nil, transient
		default:
			return &RankingsResponse{ExactData: true}, nil
		}
	})
	config := rankingPeriodConfig{id: "all"}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	first, disconnect := context.WithCancel(ctx)
	defer disconnect()
	done := make(chan error, 1)
	go func() { _, err := store.get(first, config); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	disconnect()
	require.ErrorIs(t, <-done, context.Canceled)
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, err := store.get(ctx, config)
	require.ErrorIs(t, err, transient)
	for i := 0; i < 2; i++ {
		got, err := store.get(ctx, config)
		require.NoError(t, err)
		require.True(t, got.ExactData)
	}
	require.EqualValues(t, 3, calls.Load())
}

func TestRankingDBConcurrentPeriodsDuringPricingRefresh(t *testing.T) {
	setupRankingsTestDB(t)
	pool, err := model.DB.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	require.NoError(t, model.LOG_DB.Create(&model.Log{Type: model.LogTypeConsume, CreatedAt: time.Now().Unix() - 5, InputTokens: 10, ModelName: "one"}).Error)
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	var wg sync.WaitGroup
	for _, period := range []string{"today", "week", "month", "year", "all"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			model.InvalidatePricingCache()
			out, err := GetRankingsSnapshotContext(ctx, period, common.RoleGuestUser)
			if err != nil || out == nil || len(out.Models) != 1 || out.Models[0].ModelName != "one" {
				t.Errorf("period %s: %v", period, err)
			}
			_ = model.GetSupportedEndpointMap()
		}()
	}
	wg.Wait()
	require.NoError(t, ctx.Err())
}

func TestRankingCacheDetachesShortLists(t *testing.T) {
	models := make([]RankedModel, 1000)
	rank := 8
	models[0].PreviousRank = &rank
	short := limitRankedModels(models, rankingLeaderboardLimit)
	require.Len(t, short, rankingLeaderboardLimit)
	require.NotSame(t, &models[0], &short[0])
	movers := make([]RankingMover, 1000)
	first := limitRankingMovers(movers, rankingMoverLimit)
	require.NotSame(t, &movers[0], &first[0])
	response := cloneRankingsSnapshot(&RankingsResponse{Models: short})
	*response.Models[0].PreviousRank = 17
	require.Equal(t, 8, *short[0].PreviousRank)
}
