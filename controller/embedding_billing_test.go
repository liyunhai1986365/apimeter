package controller

import (
	"io"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestEmbeddingGatewayChargesStructuredText(t *testing.T) {
	const modelName = "qwen3-vl-embedding"
	const text = "The same text should have the same estimated length in either representation."
	router := submissionTestRouter(t, modelName, constant.ChannelTypeAli, "local", false)
	router.POST("/v1/embeddings", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) {
		Relay(c, types.RelayFormatEmbedding)
	})
	oldCount, prices, ratios := constant.CountToken, ratio_setting.ModelPrice2JSONString(), ratio_setting.ModelRatio2JSONString()
	t.Cleanup(func() {
		constant.CountToken = oldCount
		_ = ratio_setting.UpdateModelPriceByJSONString(prices)
		_ = ratio_setting.UpdateModelRatioByJSONString(ratios)
	})
	constant.CountToken = true
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString("{}"))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"qwen3-vl-embedding":1}`))

	const output = `"output":{"embeddings":[{"index":0,"embedding":[0.5]}]}`
	reportUsage := false
	calls := 0
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		calls++
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.Equal(t, "/api/v1/services/embeddings/multimodal-embedding/multimodal-embedding", req.URL.Path)
		require.Equal(t, text, gjson.GetBytes(body, "input.contents.0.text").Str)
		if reportUsage {
			return tokenStackTestResponse("{" + output + `,"usage":{"input_tokens":7}}`), nil
		}
		return tokenStackTestResponse("{" + output + "}"), nil
	})
	charge := func(input any) int {
		t.Helper()
		body, err := common.Marshal(map[string]any{"model": modelName, "input": input})
		require.NoError(t, err)
		wallet, key, _, count, _ := submissionTestBalances(t)
		res := seedanceCall(router, http.MethodPost, "/v1/embeddings", string(body), 1)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		require.Equal(t, 0.5, gjson.GetBytes(res.Body.Bytes(), "data.0.embedding.0").Float())
		tokens := int(gjson.GetBytes(res.Body.Bytes(), "usage.total_tokens").Int())
		var log model.Log
		require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", res.Header().Get(common.RequestIdKey), model.LogTypeConsume).Take(&log).Error)
		newWallet, newKey, _, newCount, _ := submissionTestBalances(t)
		require.Equal(t, count+1, newCount)
		require.Equal(t, tokens, log.PromptTokens)
		require.Equal(t, tokens, log.Quota)
		require.Equal(t, tokens, wallet-newWallet)
		require.Equal(t, tokens, key-newKey)
		return tokens
	}
	estimated := charge(text)
	require.Positive(t, estimated)
	structured := []any{map[string]any{"type": "text", "text": text}}
	require.Equal(t, estimated, charge(structured))
	reportUsage = true
	require.Equal(t, 7, charge(structured))
	require.Equal(t, 3, calls)
}

func TestTextOnlyEmbeddingBatch(t *testing.T) {
	for _, provider := range []struct {
		name         string
		channel, api int
		secondItem   string
	}{
		{"Baidu", constant.ChannelTypeBaidu, constant.APITypeBaidu, "input.1"},
		{"Ollama", constant.ChannelTypeOllama, constant.APITypeOllama, "input.1"},
		{"Gemini", constant.ChannelTypeGemini, constant.APITypeGemini, "requests.1.content.parts.0.text"},
	} {
		t.Run(provider.name, func(t *testing.T) {
			const name = "text-embedding-004"
			router := submissionTestRouter(t, name, provider.channel, "local", false)
			router.POST("/v1/embeddings", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) {
				Relay(c, types.RelayFormatEmbedding)
			})
			useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
				t.Fatal("partial batch reached upstream")
				return nil, nil
			})
			wallet, key, _, count, _ := submissionTestBalances(t)
			res := seedanceCall(router, http.MethodPost, "/v1/embeddings",
				`{"model":"text-embedding-004","input":["one",{"type":"text","text":"two"}]}`, 1)
			require.Equal(t, http.StatusBadRequest, res.Code, res.Body.String())
			newWallet, newKey, _, newCount, _ := submissionTestBalances(t)
			require.Equal(t, wallet, newWallet)
			require.Equal(t, key, newKey)
			require.Equal(t, count, newCount)

			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: name}}
			converted, err := relay.GetAdaptor(provider.api).ConvertEmbeddingRequest(nil, info, dto.EmbeddingRequest{Model: name, Input: []any{"one", "two"}})
			require.NoError(t, err)
			body, err := common.Marshal(converted)
			require.NoError(t, err)
			require.Equal(t, "two", gjson.GetBytes(body, provider.secondItem).Str)
		})
	}
}

func TestAliEmbeddingResultAndInputErrors(t *testing.T) {
	const modelName = "qwen3-vl-embedding"
	router := submissionTestRouter(t, modelName, constant.ChannelTypeAli, "local", false)
	router.POST("/v1/embeddings", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) {
		Relay(c, types.RelayFormatEmbedding)
	})
	for _, tc := range []struct {
		name     string
		input    string
		encoding string
		vectors  string
		status   int
	}{
		{"float", `"hello"`, "float", `[{"index":0,"embedding":[0.5]}]`, 200},
		{"base64", `"hello"`, "base64", `[{"index":0,"embedding":[0.5]}]`, 200},
		{"no_vectors", `"hello"`, "float", `[]`, 502},
		{"missing_vector", `"hello"`, "float", `[{"index":0}]`, 502},
		{"empty_vector_after_valid", `["one","two"]`, "base64", `[{"index":0,"embedding":[0.5]},{"index":1,"embedding":[]}]`, 502},
		{"unsupported_input", `[{"type":"other"}]`, "float", "", 400},
		{"invalid_image", `[{"type":"image_url","image_url":{"url":""}}]`, "float", "", 400},
		{"invalid_text", `[{"type":"text","text":7}]`, "float", "", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
				calls++
				return tokenStackTestResponse(`{"output":{"embeddings":` + tc.vectors + `},"usage":{"input_tokens":4}}`), nil
			})
			wallet, key, _, logs, _ := submissionTestBalances(t)
			r := seedanceCall(router, http.MethodPost, "/v1/embeddings", `{"model":"qwen3-vl-embedding","input":`+tc.input+`,"encoding_format":"`+tc.encoding+`"}`, 1)
			require.Equal(t, tc.status, r.Code, r.Body.String())
			currentWallet, currentKey, _, currentLogs, _ := submissionTestBalances(t)
			if tc.status == http.StatusOK {
				require.Equal(t, 1, calls)
				vector := gjson.GetBytes(r.Body.Bytes(), "data.0.embedding")
				if tc.encoding == "base64" {
					require.Equal(t, "AAAAPw==", vector.String())
				} else {
					require.Equal(t, 0.5, vector.Get("0").Float())
				}
				require.Equal(t, 500, wallet-currentWallet)
				require.Equal(t, 500, key-currentKey)
				require.Equal(t, logs+1, currentLogs)
				return
			}
			if tc.status == http.StatusBadRequest {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}
			require.False(t, gjson.GetBytes(r.Body.Bytes(), "data").Exists())
			require.Equal(t, wallet, currentWallet)
			require.Equal(t, key, currentKey)
			require.Equal(t, logs, currentLogs)
		})
	}
}
