package dto

import (
	"testing"

	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/require"
)

func TestEmbeddingTokenCountMeta(t *testing.T) {
	r := EmbeddingRequest{Input: []any{
		"first",
		map[string]any{"type": "text", "text": "second"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AA==", "detail": "low"}},
		"third",
		map[string]any{"type": "video_url", "video_url": map[string]any{"url": "https://media.invalid/clip.mp4"}},
	}}
	meta := r.GetTokenCountMeta()
	require.Equal(t, "first\nsecond\nthird", meta.CombineText)
	require.Len(t, meta.Files, 2)
	require.Equal(t, types.FileTypeImage, meta.Files[0].FileType)
	require.Equal(t, "low", meta.Files[0].Detail)
	require.Equal(t, "data:image/png;base64,AA==", meta.Files[0].Source.GetRawData())
	require.Equal(t, types.FileTypeVideo, meta.Files[1].FileType)
	require.Equal(t, "https://media.invalid/clip.mp4", meta.Files[1].Source.GetRawData())
}
