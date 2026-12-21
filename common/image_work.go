package common

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/semaphore"
)

// Reserve before submitting work. Budgeting a complete response up front
// avoids waiting for more memory while holding a partial, billable result.
type imageWorkPool struct {
	response int64
	budget   int64
	jobs     *semaphore.Weighted
	bytes    *semaphore.Weighted
}

func newImageWorkPool(responseMB, budgetMB, jobs int) *imageWorkPool {
	if responseMB < 1 || responseMB > 16384 {
		responseMB = 512
	}
	if budgetMB < 1 || budgetMB > 1<<20 {
		budgetMB = 8192
	}
	if jobs < 1 || jobs > 4096 {
		jobs = 32
	}
	budget := int64(budgetMB) << 20
	return &imageWorkPool{
		response: int64(responseMB) << 20, budget: budget,
		jobs: semaphore.NewWeighted(int64(jobs)), bytes: semaphore.NewWeighted(budget),
	}
}

var imagePool = sync.OnceValue(func() *imageWorkPool {
	return newImageWorkPool(GetEnvOrDefault("IMAGE_MAX_RESPONSE_MB", 512),
		GetEnvOrDefault("IMAGE_INFLIGHT_MB", 8192), GetEnvOrDefault("IMAGE_MAX_CONCURRENT", 32))
})

var ErrImageBusy = errors.New("image processing capacity exhausted")
var ErrImageResponseTooLarge = errors.New("upstream image response exceeds the configured byte limit")

// ImageWork covers a whole request including retries, conversion and settlement.
// A local asynchronous worker takes a reference before publishing its goroutine.
type ImageWork struct {
	pool   *imageWorkPool
	weight int64
	refs   atomic.Int64
	extra  atomic.Int64
}

func TryImageWork(requestBytes int64) (*ImageWork, error) {
	return imagePool().acquire(context.Background(), requestBytes, false)
}

// Only the serial poller waits. HTTP callers never form a queue retaining
// uploads. A pending poll keeps its database receipt until it can run.
func WaitImageWork(ctx context.Context) (*ImageWork, error) {
	return imagePool().acquire(ctx, 0, true)
}

func (p *imageWorkPool) acquire(ctx context.Context, requestBytes int64, wait bool) (*ImageWork, error) {
	// A single permitted large request can always run exclusively, even if
	// the operator configured a smaller aggregate budget.
	weight := min(p.response, p.budget)
	weight += min(max(requestBytes, 0), p.budget-weight)
	if wait {
		if err := p.jobs.Acquire(ctx, 1); err != nil {
			return nil, err
		}
		if err := p.bytes.Acquire(ctx, weight); err != nil {
			p.jobs.Release(1)
			return nil, err
		}
	} else {
		if !p.jobs.TryAcquire(1) {
			return nil, ErrImageBusy
		}
		if !p.bytes.TryAcquire(weight) {
			p.jobs.Release(1)
			return nil, ErrImageBusy
		}
	}
	w := &ImageWork{pool: p, weight: weight}
	w.refs.Store(1)
	return w, nil
}

func (w *ImageWork) Retain() { w.refs.Add(1) }
func (w *ImageWork) Release() {
	if w.refs.Add(-1) == 0 {
		slots := 1 + w.extra.Load()
		w.pool.bytes.Release(slots * w.weight)
		w.pool.jobs.Release(slots)
	}
}

// Reserve all additional split attempts before sending the first one. Never
// wait on a nested reservation while holding a parent slot.
func (w *ImageWork) TrySplit(extra int) error {
	n := int64(extra)
	p := w.pool
	if n <= 0 || n > p.budget/w.weight || !p.jobs.TryAcquire(n) {
		return ErrImageBusy
	}
	if !p.bytes.TryAcquire(n * w.weight) {
		p.jobs.Release(n)
		return ErrImageBusy
	}
	// The merged response stays live until the final worker settles it.
	w.extra.Add(n)
	return nil
}

// Apply to the actual body read by the adapter, including decoded chunked
// responses and SSE. Reading one extra byte must fail, never return partial JSON.
func LimitImageResponse(resp *http.Response) error {
	return limitImageResponse(resp, imagePool().response)
}

func limitImageResponse(resp *http.Response, limit int64) error {
	if resp == nil || resp.Body == nil {
		return errors.New("missing upstream image response")
	}
	if _, ok := resp.Body.(*imageResponseBody); ok {
		return nil
	}
	resp.Body = &imageResponseBody{ReadCloser: http.MaxBytesReader(nil, resp.Body, limit)}
	if resp.ContentLength > limit {
		_ = resp.Body.Close()
		return ErrImageResponseTooLarge
	}
	return nil
}

type imageResponseBody struct {
	io.ReadCloser
	once sync.Once
	err  error
}

func (r *imageResponseBody) Close() error {
	r.once.Do(func() { r.err = r.ReadCloser.Close() })
	return r.err
}

func (r *imageResponseBody) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if _, ok := err.(*http.MaxBytesError); ok {
		_ = r.Close()
		return n, ErrImageResponseTooLarge
	}
	return n, err
}

// ReadImageResponse consumes and closes the body. Bound any allocation based
// on an untrusted Content-Length. Chunked transfers obey the same read limit.
func ReadImageResponse(resp *http.Response) ([]byte, error) {
	if err := LimitImageResponse(resp); err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// For streams of unknown length and very large responses, avoid retaining
	// the unused capacity of a geometrically growing buffer through settlement.
	if resp.ContentLength <= 0 || resp.ContentLength > 16<<20 {
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		return data, nil
	}
	var data bytes.Buffer
	data.Grow(int(resp.ContentLength) + bytes.MinRead)
	if _, err := data.ReadFrom(resp.Body); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}
