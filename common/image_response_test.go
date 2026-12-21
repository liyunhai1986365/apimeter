package common

import (
	"io"
	"net/http"
	"os"
	"strings"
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
