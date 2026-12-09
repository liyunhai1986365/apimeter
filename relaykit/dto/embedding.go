package dto

import (
	"errors"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/types"
)

type EmbeddingOptions struct {
	Seed             int      `json:"seed,omitempty"`
	Temperature      *float64 `json:"temperature,omitempty"`
	TopK             int      `json:"top_k,omitempty"`
	TopP             *float64 `json:"top_p,omitempty"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64 `json:"presence_penalty,omitempty"`
	NumPredict       int      `json:"num_predict,omitempty"`
	NumCtx           int      `json:"num_ctx,omitempty"`
}

type EmbeddingRequest struct {
	Model            string   `json:"model"`
	Input            any      `json:"input"`
	EncodingFormat   string   `json:"encoding_format,omitempty"`
	Dimensions       *int     `json:"dimensions,omitempty"`
	User             string   `json:"user,omitempty"`
	Seed             *float64 `json:"seed,omitempty"`
	Temperature      *float64 `json:"temperature,omitempty"`
	TopP             *float64 `json:"top_p,omitempty"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64 `json:"presence_penalty,omitempty"`
}

func (r *EmbeddingRequest) GetTokenCountMeta() *types.TokenCountMeta {
	if text, ok := r.Input.(string); ok {
		return &types.TokenCountMeta{CombineText: text}
	}
	items, _ := r.Input.([]any)
	meta := &types.TokenCountMeta{}
	var texts []string
	for _, item := range items {
		switch value := item.(type) {
		case string:
			texts = append(texts, value)
		case map[string]any:
			kind, _ := value["type"].(string)
			switch kind {
			case ContentTypeText:
				if text, ok := value["text"].(string); ok {
					texts = append(texts, text)
				}
			case ContentTypeImageURL:
				part := MediaContent{Type: kind, ImageUrl: value[kind]}
				if source := part.ToFileSource(); source != nil {
					meta.Files = append(meta.Files, types.NewImageFileMeta(source, part.GetImageMedia().Detail))
				}
			case ContentTypeVideoUrl:
				part := MediaContent{Type: kind, VideoUrl: value[kind]}
				if source := part.ToFileSource(); source != nil {
					meta.Files = append(meta.Files, types.NewFileMeta(types.FileTypeVideo, source))
				}
			}
		}
	}
	meta.CombineText = strings.Join(texts, "\n")
	return meta
}

func (r *EmbeddingRequest) IsStream(c *http.Request) bool {
	return false
}

func (r *EmbeddingRequest) SetModelName(modelName string) {
	if modelName != "" {
		r.Model = modelName
	}
}

func (r *EmbeddingRequest) ParseInput() []string {
	if r.Input == nil {
		return make([]string, 0)
	}
	var input []string
	switch r.Input.(type) {
	case string:
		input = []string{r.Input.(string)}
	case []any:
		input = make([]string, 0, len(r.Input.([]any)))
		for _, item := range r.Input.([]any) {
			if str, ok := item.(string); ok {
				input = append(input, str)
			}
		}
	}
	return input
}

// PlainTextInput rejects a partial batch before a text-only provider can receive
// fewer inputs than the gateway estimated.
func (r *EmbeddingRequest) PlainTextInput() ([]string, error) {
	input := r.ParseInput()
	if items, ok := r.Input.([]any); ok && len(input) != len(items) {
		return nil, types.NewErrorWithStatusCode(errors.New("embedding conversion accepts only plain text input"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	return input, nil
}

type EmbeddingResponseItem struct {
	Object    string    `json:"object"`
	Index     int       `json:"index"`
	Embedding []float64 `json:"embedding"`
}

type EmbeddingResponse struct {
	Object string                  `json:"object"`
	Data   []EmbeddingResponseItem `json:"data"`
	Model  string                  `json:"model"`
	Usage  `json:"usage"`
}
