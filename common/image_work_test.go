package common

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestImageWorkCapacityAndHandoff(t *testing.T) {
	p := newImageWorkPool(1, 4, 4)
	acquire := func(bytes int64) *ImageWork {
		w, err := p.acquire(t.Context(), bytes, false)
		require.NoError(t, err)
		return w
	}
	busy := func() {
		w, err := p.acquire(t.Context(), 0, false)
		require.Nil(t, w)
		require.ErrorIs(t, err, ErrImageBusy)
	}
	w := acquire(0)
	require.NoError(t, w.TrySplit(3))
	require.ErrorIs(t, w.TrySplit(1), ErrImageBusy)
	w.Retain()
	w.Release()
	busy()
	w.Release()
	big := acquire(math.MaxInt64)
	busy()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err := p.acquire(ctx, 0, true)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	big.Release()
	w = acquire(1)
	require.ErrorIs(t, w.TrySplit(3), ErrImageBusy)
	require.NoError(t, w.TrySplit(2))
	busy()
	w.Release()
	w = acquire(0)
	require.NoError(t, w.TrySplit(3))
	w.Release()
}

func TestImageWorkConcurrentCeilings(t *testing.T) {
	for _, p := range []*imageWorkPool{newImageWorkPool(1, 20, 4), newImageWorkPool(1, 4, 20)} {
		var admitted, rejected, unexpected atomic.Int64
		var ready, done sync.WaitGroup
		release := make(chan struct{})
		for range 80 {
			ready.Add(1)
			done.Add(1)
			go func() {
				defer done.Done()
				w, err := p.acquire(t.Context(), 0, false)
				if err != nil {
					if errors.Is(err, ErrImageBusy) {
						rejected.Add(1)
					} else {
						unexpected.Add(1)
					}
					ready.Done()
					return
				}
				admitted.Add(1)
				ready.Done()
				<-release
				w.Release()
			}()
		}
		ready.Wait()
		wait := make(chan error, 1)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		go func() {
			w, err := p.acquire(ctx, 0, true)
			if err == nil {
				w.Release()
			}
			wait <- err
		}()
		close(release)
		done.Wait()
		err := <-wait
		cancel()
		require.NoError(t, err)
		require.EqualValues(t, 4, admitted.Load())
		require.EqualValues(t, 76, rejected.Load())
		require.Zero(t, unexpected.Load())
	}
}

type imageCloseCounter struct {
	io.Reader
	closes int
}

func (r *imageCloseCounter) Close() error { r.closes++; return nil }

func TestImageResponseLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		length   int64
		body     string
		tooLarge bool
	}{
		{"known", 5, "12345", true}, {"chunked", -1, "12345", true}, {"incorrect", 2, "12345", true},
		{"exact", 4, "1234", false}, {"chunked exact", -1, "1234", false}, {"empty", 0, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := &imageCloseCounter{Reader: strings.NewReader(tc.body)}
			resp := &http.Response{Body: original, ContentLength: tc.length}
			err := limitImageResponse(resp, 4)
			var data []byte
			if err == nil {
				data, err = ReadImageResponse(resp)
			}
			require.NoError(t, resp.Body.Close())
			require.Equal(t, 1, original.closes)
			if tc.tooLarge {
				require.ErrorIs(t, err, ErrImageResponseTooLarge)
				require.Nil(t, data)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.body, string(data))
			}
		})
	}
	require.Error(t, LimitImageResponse(nil))
}
