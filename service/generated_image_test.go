package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
)

func TestImagePollingDoesNotFollowRedirects(t *testing.T) {
	var redirected atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			redirected.Store(true)
			return
		}
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	_, status, err := fetchImageTaskResult(t.Context(), server.URL, "test", "image", "")
	require.NoError(t, err)
	require.Equal(t, http.StatusTemporaryRedirect, status)
	require.False(t, redirected.Load())
}

func TestResolveImageResultPath(t *testing.T) {
	const base = "https://api.test/v1?key=secret"
	for ref, want := range map[string]string{
		"result.webp":               "https://api.test/v1/result.webp",
		"/files/photo.JPG?sig=%2B":  "https://api.test/files/photo.JPG?sig=%2B",
		"../images/file%20name.png": "https://api.test/images/file%20name.png",
	} {
		resolved, ok := ResolveImageResultPath(base, ref)
		require.True(t, ok, ref)
		require.Equal(t, want, resolved)
	}
	for _, ref := range []string{"", "//other.test/x.png", "/%2Fother.test/x.png", "/%5Cother.test/x.png",
		"file:///tmp/x.png", "data:image/png;base64,x.png", "/9j/4AAQSkZJRg==", "invalid", "bad%zz.png"} {
		_, ok := ResolveImageResultPath(base, ref)
		require.False(t, ok, ref)
	}
}

func TestImagePollingCancelsDecodeWait(t *testing.T) {
	for _, wait := range []string{"slots", "pixels", "cancel while waiting for pixels"} {
		t.Run(wait, func(t *testing.T) {
			if wait == "slots" {
				for range cap(generatedImageSlots) {
					generatedImageSlots <- struct{}{}
					defer func() { <-generatedImageSlots }()
				}
			} else {
				require.True(t, generatedImagePixels.TryAcquire(maxGeneratedImagePixels))
				defer generatedImagePixels.Release(maxGeneratedImagePixels)
			}
			task := &model.Task{Status: model.TaskStatusInProgress, Quota: 10000}
			body := []byte(`{"state":"succeeded","data":{"images":[{"b64_json":"` + pollingImagePNG + `"}]}}`)
			var ctx context.Context
			var cancel context.CancelFunc
			want := context.DeadlineExceeded
			if wait == "cancel while waiting for pixels" {
				ctx, cancel = context.WithCancel(t.Context())
				want = context.Canceled
			} else {
				ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
			}
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- ApplyFetchedImageTask(ctx, task, body) }()
			if want == context.Canceled {
				require.Eventually(t, func() bool { return len(generatedImageSlots) == 1 }, time.Second, time.Millisecond)
				cancel()
			}
			select {
			case err := <-done:
				require.ErrorIs(t, err, want)
			case <-time.After(2 * time.Second):
				t.Fatal("image validation still queued after cancellation")
			}
			require.EqualValues(t, model.TaskStatusInProgress, task.Status)
			require.Equal(t, 10000, task.Quota)
			require.Empty(t, task.Data)
			require.Nil(t, task.PrivateData.PendingImageSettlement)
		})
		require.Empty(t, generatedImageSlots)
		require.True(t, generatedImagePixels.TryAcquire(maxGeneratedImagePixels))
		generatedImagePixels.Release(maxGeneratedImagePixels)
	}
}

func TestConcurrentGeneratedImageDecoding(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewGray(image.Rect(0, 0, 1024, 1024))))
	valid := base64.StdEncoding.EncodeToString(buf.Bytes())
	truncated := base64.StdEncoding.EncodeToString(buf.Bytes()[:buf.Len()-16])
	const workers = 12
	results := make(chan error, workers)
	for range workers {
		go func() {
			_, _, err := DecodeGeneratedImageBase64(truncated)
			if err == nil {
				t.Error("truncated image passed validation")
			}
			_, _, err = DecodeGeneratedImageBase64(valid)
			results <- err
		}()
	}
	for range workers {
		require.NoError(t, <-results)
	}
	require.Empty(t, generatedImageSlots)
	require.True(t, generatedImagePixels.TryAcquire(maxGeneratedImagePixels))
	generatedImagePixels.Release(maxGeneratedImagePixels)
}
