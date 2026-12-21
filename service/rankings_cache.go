package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
)

var ErrRankingsBusy = errors.New("too many pending rankings requests")

// Only the five validated period IDs can enter the cache. Start lazily so
// environment overrides loaded during application startup are available.
var rankingsCache = sync.OnceValue(func() *rankingStore {
	builds := common.GetEnvOrDefault("RANKING_MAX_CONCURRENT_BUILDS", 2)
	if builds < 1 || builds > 5 {
		builds = 2
	}
	callers := common.GetEnvOrDefault("RANKING_MAX_CALLERS_PER_PERIOD", 128)
	if callers < 1 {
		callers = 128
	}
	return newRankingStore(builds, callers, buildRankingsSnapshot)
})

type rankingBuildFunc func(context.Context, rankingPeriodConfig, time.Time) (*RankingsResponse, error)

type rankingStore struct {
	mu         sync.Mutex
	entries    map[string]rankingCacheItem
	pending    map[string]*rankingBuild
	slots      chan struct{}
	maxCallers int
	build      rankingBuildFunc
}

type rankingBuild struct {
	done    chan struct{}
	cancel  context.CancelFunc
	callers int
	data    *RankingsResponse
	err     error
}

func newRankingStore(builds, callers int, build rankingBuildFunc) *rankingStore {
	return &rankingStore{
		entries:    make(map[string]rankingCacheItem),
		pending:    make(map[string]*rankingBuild),
		slots:      make(chan struct{}, builds),
		maxCallers: callers,
		build:      build,
	}
}

func (s *rankingStore) get(ctx context.Context, config rankingPeriodConfig) (*RankingsResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if item, ok := s.entries[config.id]; ok && time.Now().Before(item.expiresAt) {
		s.mu.Unlock()
		return item.data, nil
	}
	job := s.pending[config.id]
	if job == nil {
		// No single caller owns the shared scan. Cancel it when the last
		// caller leaves, including when still waiting for a database slot.
		shared, cancel := context.WithCancel(context.Background())
		job = &rankingBuild{done: make(chan struct{}), cancel: cancel}
		s.pending[config.id] = job
		go s.run(shared, config, job)
	} else if job.callers >= s.maxCallers {
		s.mu.Unlock()
		return nil, ErrRankingsBusy
	}
	job.callers++
	s.mu.Unlock()

	select {
	case <-job.done:
		return job.data, job.err
	case <-ctx.Done():
		s.mu.Lock()
		job.callers--
		if job.callers == 0 && s.pending[config.id] == job {
			delete(s.pending, config.id)
			job.cancel()
		}
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *rankingStore) run(ctx context.Context, config rankingPeriodConfig, job *rankingBuild) {
	defer job.cancel()
	defer func() {
		// This worker runs outside the HTTP handler's recovery middleware.
		if r := recover(); r != nil {
			common.SysError(fmt.Sprintf("rankings build failed: %v", r))
			job.data, job.err = nil, errors.New("rankings build failed")
		}
		s.mu.Lock()
		// A canceled scan may finish after a replacement has started.
		if s.pending[config.id] == job {
			delete(s.pending, config.id)
			if job.err == nil {
				s.entries[config.id] = rankingCacheItem{data: job.data, expiresAt: time.Now().Add(rankingCacheTTL)}
			}
		}
		close(job.done)
		s.mu.Unlock()
	}()
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		job.err = ctx.Err()
		return
	}
	if job.err = ctx.Err(); job.err == nil {
		job.data, job.err = s.build(ctx, config, time.Now())
	}
}
