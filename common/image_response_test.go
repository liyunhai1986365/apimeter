package common

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

type imageCloseCounter struct {
	io.Reader
	closes int
}

func (r *imageCloseCounter) Close() error { r.closes++; return nil }

func TestReadImageResponseUsesLengthOnlyAsAllocationHint(t *testing.T) {
	for _, tc := range []struct {
		name   string
		length int64
	}{
		{"known", 5}, {"chunked", -1}, {"understated", 2}, {"large declaration", 1 << 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := &imageCloseCounter{Reader: strings.NewReader("12345")}
			body, err := ReadImageResponse(&http.Response{Body: original, ContentLength: tc.length})
			require.NoError(t, err)
			require.Equal(t, "12345", string(body))
			require.Equal(t, 1, original.closes)
		})
	}
	_, err := ReadImageResponse(nil)
	require.Error(t, err)
}

// Opt in because the complete body and the temporary read buffers can coexist.
func TestLargeImageResponseRead(t *testing.T) {
	if os.Getenv("TEST_LARGE_IMAGE_RESPONSE") != "1" {
		t.Skip("opt-in large image response read")
	}
	const size = 513 << 20
	chunk := strings.Repeat("x", 1<<20)
	var parts []io.Reader
	for range 513 {
		parts = append(parts, strings.NewReader(chunk))
	}
	source := &imageCloseCounter{Reader: io.MultiReader(parts...)}
	data, err := ReadImageResponse(&http.Response{ContentLength: size, Body: source})
	require.NoError(t, err)
	require.Len(t, data, size)
	require.Equal(t, byte('x'), data[size-1])
	require.Equal(t, 1, source.closes)
}

type blockedImageBody struct {
	ready   chan int
	release chan struct{}
}

func (r blockedImageBody) Read(buf []byte) (int, error) {
	r.ready <- len(buf)
	<-r.release
	return 0, io.EOF
}

// Hold all four reads past a GC. The deterministic assertion checks the
// very first read buffer, independent of unrelated runtime allocations.
func TestImageResponseSlowHeaders(t *testing.T) {
	for _, size := range []int64{-1, 16 << 20} {
		ready, release := make(chan int, 4), make(chan struct{})
		var a, b runtime.MemStats
		var wg sync.WaitGroup
		runtime.GC()
		runtime.ReadMemStats(&a)
		for range 4 {
			wg.Go(func() {
				_, err := ReadImageResponse(&http.Response{ContentLength: size, Body: io.NopCloser(blockedImageBody{ready, release})})
				if err != nil {
					t.Error(err)
				}
			})
		}
		var largest int
		for range 4 {
			largest = max(largest, <-ready)
		}
		runtime.GC()
		runtime.ReadMemStats(&b)
		close(release)
		wg.Wait()
		t.Logf("length=%d first buffer=%d four stalled responses heap delta=%.3f MiB", size, largest, (float64(b.HeapAlloc)-float64(a.HeapAlloc))/(1<<20))
		require.LessOrEqual(t, largest, 64<<10)
	}
}

func BenchmarkImageResponseTransfer(b *testing.B) {
	for _, size := range []int{32 << 10, 1 << 20, 4 << 20, 16 << 20} {
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			data := bytes.Repeat([]byte{'x'}, size)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				got, err := ReadImageResponse(&http.Response{ContentLength: int64(size), Body: io.NopCloser(bytes.NewReader(data))})
				if err != nil || len(got) != size || got[size-1] != 'x' {
					b.Fatal("incomplete response", err)
				}
			}
		})
	}
}

type imageBodyChunks struct {
	remaining int
	read      int
	maxAhead  int
}

func (r *imageBodyChunks) Read(buf []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	r.maxAhead = max(r.maxAhead, len(buf)-7*r.read)
	n := min(r.remaining, len(buf), 16384)
	for i := range buf[:n] {
		buf[i] = byte((r.read + i) % 251)
	}
	r.read += n
	r.remaining -= n
	return n, nil
}

func TestImageResponseGrowsWithReceivedBytes(t *testing.T) {
	for _, tc := range []struct{ declared, actual int }{
		{16 << 20, 1}, {16 << 20, 32 << 10}, {(1 << 20) + 3, (1 << 20) + 3}, {65 << 10, 1 << 20}, {16 << 20, 16 << 20},
	} {
		src := &imageBodyChunks{remaining: tc.actual}
		data, err := ReadImageResponse(&http.Response{ContentLength: int64(tc.declared), Body: io.NopCloser(src)})
		require.NoError(t, err)
		require.Len(t, data, tc.actual)
		for i, v := range data {
			if v != byte(i%251) {
				t.Fatalf("corrupt response at byte %d", i)
			}
		}
		require.LessOrEqual(t, src.maxAhead, 64<<10)
	}
}
