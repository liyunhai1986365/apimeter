package openai

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	// Wallet writes enqueue cache updates asynchronously. Keep Redis off for
	// this test process instead of changing the flag while a worker can read it.
	common.RedisEnabled = false
	service.InitTokenEncoders()
	m.Run()
}

func TestChatControlFramesSurviveDeferredDelivery(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	const role = "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n"
	const length = "data: " + `{"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}` + "\n\n"
	const usage = "data: " + `{"choices":[],"usage":{"prompt_tokens":13,"completion_tokens":0}}` + "\n\ndata: [DONE]\n\n"
	c, w, resp, info := newResponsesChatTestContext(t, role+length+usage, true)
	info.RelayFormat = types.RelayFormatOpenAIResponses
	u, failure := OaiChatToResponsesStreamHandler(c, info, resp)
	require.Nil(t, failure)
	require.Equal(t, 13, u.TotalTokens)
	require.Contains(t, w.Body.String(), "event: response.incomplete")
	require.NotContains(t, w.Body.String(), "event: response.completed")

	const second = "data: " + `{"choices":[{"index":1,"delta":{"role":"assistant"}}]}` + "\n\n"
	const text = "data: " + `{"choices":[{"index":0,"delta":{"content":"hello"}}]}` + "\n\n"
	c, w, resp, info = newResponsesChatTestContext(t, role+second+text+usage, true)
	_, failure = OaiStreamHandler(c, info, resp)
	require.Nil(t, failure)
	require.Equal(t, 2, strings.Count(w.Body.String(), `"role":"assistant"`))
	require.Contains(t, w.Body.String(), "hello")
}

func TestOaiResponsesHandlerCountsOutputCallsNotDeclarations(t *testing.T) {
	gin.SetMode(gin.TestMode)
	operation_setting.SetToolPriceForTest("priced_fn", 5.0)
	t.Cleanup(func() {
		operation_setting.DeleteToolPriceForTest("priced_fn")
	})

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Tools: []map[string]any{
			{"type": "web_search_preview"},
			{"type": "file_search"},
		},
		Output: []dto.ResponsesOutput{
			{Type: dto.BuildInCallWebSearchCall},
			{Type: dto.BuildInCallWebSearchCall},
			{Type: dto.BuildInCallFunctionCall, Name: "priced_fn"},
			{Type: dto.BuildInCallFunctionCall, Name: "unpriced_fn"},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{
			BuiltInTools: map[string]*relaycommon.BuildInToolInfo{
				dto.BuildInToolWebSearchPreview: {ToolName: dto.BuildInToolWebSearchPreview, CallCount: 0},
				dto.BuildInToolFileSearch:       {ToolName: dto.BuildInToolFileSearch, CallCount: 0},
			},
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	usage, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 2, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolWebSearchPreview].CallCount)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolFileSearch].CallCount)
	require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, "priced_fn")
	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools["priced_fn"].CallCount)
	assert.NotContains(t, info.ResponsesUsageInfo.BuiltInTools, "unpriced_fn")
}

func TestOaiResponsesHandlerDeclaredToolsWithoutOutputCountZero(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Tools: []map[string]any{
			{"type": "web_search_preview"},
			{"type": "file_search"},
		},
		Output: []dto.ResponsesOutput{
			{Type: "message", Role: "assistant"},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{
			BuiltInTools: map[string]*relaycommon.BuildInToolInfo{
				dto.BuildInToolWebSearchPreview: {ToolName: dto.BuildInToolWebSearchPreview, CallCount: 0},
				dto.BuildInToolFileSearch:       {ToolName: dto.BuildInToolFileSearch, CallCount: 0},
			},
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolWebSearchPreview].CallCount)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolFileSearch].CallCount)
}

func TestOaiResponsesHandlerCountsCompletedImageGenerationOutputs(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Status: []byte(`"completed"`),
		Output: []dto.ResponsesOutput{
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_1",
				Status: "completed",
				Result: "base64-a",
			},
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_2",
				Status: "completed",
				Result: "base64-b",
			},
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_empty",
				Status: "completed",
				Result: "",
			},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info := &relaycommon.RelayInfo{OriginModelName: "gpt-5.1"}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, dto.BuildInToolImageGeneration)
	assert.Equal(t, 2, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
	assert.False(t, c.GetBool("image_generation_call"))
}

func TestOaiResponsesHandlerIncompleteStatusCommitsZeroImageGeneration(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Status: []byte(`"incomplete"`),
		Output: []dto.ResponsesOutput{
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_1",
				Status: "completed",
				Result: "base64-a",
			},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{
			BuiltInTools: map[string]*relaycommon.BuildInToolInfo{
				dto.BuildInToolImageGeneration: {ToolName: dto.BuildInToolImageGeneration, CallCount: 0},
			},
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func TestTerminalResponsesUsageAndShellDeltas(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	for _, event := range []string{"completed", "done", "incomplete", "cancelled", "canceled"} {
		t.Run(event, func(t *testing.T) {
			frames := []string{
				`{"type":"response.shell_call_output_content.delta","delta":{"stdout":"hello"}}`,
				`{"type":"response.shell_call_output_content.delta","delta":{"stderr":"warning"}}`,
				`{"type":"response.output_text.delta","delta":"some text"}`,
				`{"type":"response.` + event + `","response":{"usage":{"input_tokens":100,"output_tokens":7,"input_tokens_details":{"cache_write_tokens":70,"cache_write_tokens_details":{"ttl_12h_tokens":40,"ttl_30m_tokens":30}}}}}`,
				`{"type":"response.` + event + `","response":{"usage":{"output_tokens":0}}}`,
			}
			c, w, resp, info := newResponsesChatTestContext(t, "data: "+strings.Join(frames, "\n\ndata: ")+"\n\n", true)
			u, err := OaiResponsesStreamHandler(c, info, resp)
			require.Nil(t, err)
			for _, frame := range frames {
				require.Contains(t, w.Body.String(), frame)
			}
			require.Equal(t, 100, u.PromptTokens)
			require.Zero(t, u.CompletionTokens)
			require.Equal(t, 100, u.TotalTokens)
			require.Equal(t, 40, u.PromptTokensDetails.CacheWrite12hTokens())
		})
	}
}

func TestNativeResponsesStreamFailure(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const delta = `{"type":"response.output_text.delta","delta":"partial"}`
	for _, event := range []string{"response.cancelled", "response.canceled"} {
		t.Run(event+" without usage", func(t *testing.T) {
			body := "data: " + delta + "\n\ndata: " + `{"type":"` + event + `"}` + "\n\n"
			c, w, resp, info := newResponsesChatTestContext(t, body, true)
			info.SetEstimatePromptTokens(999)
			usage, failure := OaiResponsesStreamHandler(c, info, resp)
			require.Nil(t, failure)
			require.Contains(t, w.Body.String(), event)
			require.Zero(t, usage.TotalTokens)
		})
	}
	const failure = `{"type":"response.failed","response":{"status":"failed","error":{"message":"stopped"}}}`
	const rejected = `{"type":"error","code":"invalid_request_error","message":"bad input"}`
	const rateLimited = `{"type":"error","code":429,"message":"retry later"}`
	const snapshot = `{"type":"response.in_progress","response":{"usage":{"input_tokens":11,"output_tokens":5}}}`
	const final = `{"type":"response.failed","response":{"error":{"message":"stopped"},"usage":{"input_tokens":12,"output_tokens":6}}}`
	const zeroFailure = `{"type":"response.failed","response":{"error":{"message":"stopped"},"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}`
	for _, tc := range []struct {
		name   string
		frames []string
		total  int
	}{
		{"first error", []string{rejected}, 0},
		{"failed without usage", []string{delta, failure}, 0},
		{"numeric code after text", []string{delta, rateLimited}, 0},
		{"earlier usage", []string{snapshot, delta, failure}, 16},
		{"final usage", []string{snapshot, delta, final}, 18},
		{"zero trailer keeps usage", []string{snapshot, delta, zeroFailure}, 16},
		{"zero trailer without usage", []string{delta, zeroFailure}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "data: " + strings.Join(tc.frames, "\n\ndata: ") + "\n\ndata: [DONE]\n\n"
			c, w, resp, info := newResponsesChatTestContext(t, body, true)
			info.SetEstimatePromptTokens(999)
			usage, err := OaiResponsesStreamHandler(c, info, resp)
			require.NotNil(t, err)
			if tc.total == 0 {
				require.Nil(t, usage)
			} else {
				require.Equal(t, tc.total, usage.TotalTokens)
				var billable *relaycommon.StreamUsageError
				require.ErrorAs(t, err, &billable)
			}
			if len(tc.frames) == 1 {
				require.Equal(t, http.StatusBadRequest, err.StatusCode)
				require.Empty(t, w.Body.String())
			} else {
				require.Equal(t, 1, strings.Count(w.Body.String(), tc.frames[len(tc.frames)-1]))
				require.True(t, common.GetContextKeyBool(c, constant.ContextKeyRelayStreamErrorSent))
				if tc.frames[len(tc.frames)-1] == rateLimited {
					require.Equal(t, http.StatusTooManyRequests, err.StatusCode)
				}
			}
		})
	}
}

func TestResponsesFailureMergesPartialUsage(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const first = `{"type":"response.in_progress","response":{"usage":{"input_tokens":100,"output_tokens":5,"total_tokens":105,"input_tokens_details":{"cached_tokens":70,"image_tokens":4,"cache_write_tokens_details":{"ttl_12h_tokens":10}},"output_tokens_details":{"image_tokens":3}}}}`
	const middle = `{"type":"response.in_progress","response":{"usage":{"prompt_tokens_details":{"image_tokens":0,"cache_write_tokens_details":null},"output_tokens_details":null}}}`
	const last = `{"type":"response.done","response":{"status":"failed","error":{"message":"stopped"},"usage":{"output_tokens":8,"input_tokens_details":null}}}`
	for _, tc := range []struct {
		name    string
		handler func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
	}{
		{"native", OaiResponsesStreamHandler},
		{"chat", OaiResponsesToChatStreamHandler},
		{"buffered", OaiResponsesToChatBufferedStreamHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "data: " + first + "\n\ndata: " + middle + "\n\ndata: " + last + "\n\ndata: [DONE]\n\n"
			c, _, resp, info := newResponsesChatTestContext(t, body, true)
			info.SetEstimatePromptTokens(999)
			usage, err := tc.handler(c, info, resp)
			var billable *relaycommon.StreamUsageError
			require.ErrorAs(t, err, &billable)
			require.NotNil(t, usage)
			require.Equal(t, 100, usage.PromptTokens)
			require.Equal(t, 8, usage.CompletionTokens)
			require.Equal(t, 108, usage.TotalTokens)
			require.Equal(t, 70, usage.PromptTokensDetails.CachedTokens)
			require.Zero(t, usage.PromptTokensDetails.ImageTokens)
			require.Equal(t, 10, usage.PromptTokensDetails.CacheWrite12hTokens())
			require.Equal(t, 3, usage.CompletionTokenDetails.ImageTokens)
			require.True(t, types.IsSkipRetryError(err))
		})
	}
}

func TestResponsesJSONStatusAndRetry(t *testing.T) {
	for name, handler := range map[string]func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError){
		"native": OaiResponsesHandler, "chat": OaiResponsesToChatHandler,
	} {
		native := name == "native"
		invalidRequest, serverError := http.StatusBadRequest, http.StatusServiceUnavailable
		if native {
			// A typed JSON rejection preserves the upstream HTTP status.
			invalidRequest, serverError = http.StatusOK, http.StatusOK
		}
		for _, tc := range []struct {
			name, body string
			status     int
			billable   bool
		}{
			{"status only", `{"status":"failed"}`, 502, false},
			{"nested rejection", `{"type":"response.failed","response":{"status":"failed","error":{"code":429,"message":"busy"},"usage":{"input_tokens":0,"output_tokens":0}},"usage":{"input_tokens":999,"output_tokens":1}}`, 429, false},
			{"nested cancellation", `{"type":"response.cancelled","response":{"status":"cancelled","usage":{"input_tokens":10,"output_tokens":2}},"usage":{"input_tokens":999,"output_tokens":1}}`, 502, !native},
			{"nested null fallback", `{"type":"response.failed","response":{"error":{"code":429,"message":"busy"},"usage":null},"usage":{"input_tokens":10,"total_tokens":12}}`, 429, true},
			{"nested empty", `{"response":{"status":"failed","usage":{}},"usage":{"input_tokens":999}}`, 502, false},
			{"nested error only", `{"response":{"error":{"message":"busy","code":429},"usage":{"input_tokens":10,"output_tokens":2}},"usage":"ignored"}`, 429, !native},
			{"typed error", `{"type":"error","code":429,"message":"busy"}`, 429, false},
			{"no type", `{"status":"failed","error":{"message":"stopped","code":"server_error"}}`, 502, false},
			{"numeric code", `{"status":"failed","error":{"type":"server_error","code":503}}`, serverError, false},
			{"invalid request", `{"error":{"type":"invalid_request_error","message":"bad"}}`, invalidRequest, false},
			{"usage", `{"status":"failed","error":{"message":"stopped"},"usage":{"input_tokens":10,"output_tokens":2}}`, 502, true},
			{"image only", `{"status":"failed","usage":{"input_tokens_details":{},"prompt_tokens_details":{"image_tokens":7}}}`, 502, true},
			{"empty error", `{"status":"completed","error":{},"usage":{"input_tokens":10,"output_tokens":2}}`, 200, false},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				c, w, resp, info := newResponsesChatTestContext(t, tc.body, false)
				resp.Header.Set("Content-Type", "application/json")
				usage, failure := handler(c, info, resp)
				if tc.name == "empty error" {
					require.Nil(t, failure)
					require.NotEmpty(t, w.Body.String())
					require.Equal(t, 12, usage.TotalTokens)
					return
				}
				require.NotNil(t, failure)
				require.Equal(t, tc.status, failure.StatusCode)
				require.Empty(t, w.Body.String())
				guarded := tc.name == "nested cancellation" || tc.name == "nested error only"
				require.Equal(t, tc.billable || guarded, types.IsSkipRetryError(failure))
				require.Equal(t, tc.billable, usage != nil)
				if tc.name == "image only" {
					require.Equal(t, 7, usage.PromptTokensDetails.ImageTokens)
				} else if tc.billable {
					require.Equal(t, 10, usage.PromptTokens)
					require.Equal(t, 2, usage.CompletionTokens)
					require.Equal(t, 12, usage.TotalTokens)
				}
			})
		}
	}
}

func TestResponsesComplementaryUsageDetails(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const report = `{"input_tokens":12,"output_tokens":15,"input_tokens_details":{"cached_tokens":4,"cache_write_tokens_details":{"ttl_30m_tokens":1}},"prompt_tokens_details":{"image_tokens":7,"cache_write_tokens_details":{"ttl_12h_tokens":2}},"output_tokens_details":{"reasoning_tokens":1},"completion_tokens_details":{"image_tokens":10}}`
	for _, tc := range []struct {
		name    string
		stream  bool
		handler func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
	}{
		{"native", false, OaiResponsesHandler}, {"chat", false, OaiResponsesToChatHandler},
		{"stream", true, OaiResponsesStreamHandler}, {"chat stream", true, OaiResponsesToChatStreamHandler},
		{"buffered", true, OaiResponsesToChatBufferedStreamHandler},
	} {
		for _, status := range []string{"failed", "completed"} {
			t.Run(tc.name+"/"+status, func(t *testing.T) {
				body := `{"status":"` + status + `","usage":` + report + `}`
				if tc.stream {
					body = `data: {"type":"response.` + status + `","response":` + body + `}` + "\n\ndata: [DONE]\n\n"
				}
				c, _, resp, info := newResponsesChatTestContext(t, body, tc.stream)
				usage, failure := tc.handler(c, info, resp)
				if status == "failed" {
					require.NotNil(t, failure)
					require.True(t, types.IsSkipRetryError(failure))
				} else {
					require.Nil(t, failure)
				}
				require.NotNil(t, usage)
				require.Equal(t, 27, usage.TotalTokens)
				require.Equal(t, 4, usage.PromptTokensDetails.CachedTokens)
				require.Equal(t, 7, usage.PromptTokensDetails.ImageTokens)
				require.Equal(t, 3, usage.PromptTokensDetails.CacheCreationTokensTotal())
				require.Equal(t, 1, usage.CompletionTokenDetails.ReasoningTokens)
				require.Equal(t, 10, usage.CompletionTokenDetails.ImageTokens)
			})
		}
	}
}

func TestResponsesUsagePrefersExplicitNativeZero(t *testing.T) {
	var response dto.OpenAIResponsesResponse
	require.Nil(t, decodeResponsesBody([]byte(`{"usage":{"input_tokens":10,"output_tokens":0,
		"completion_tokens":42,"output_tokens_details":{"image_tokens":0},
		"completion_tokens_details":{"image_tokens":42}}}`), &response))
	require.Equal(t, 10, response.Usage.TotalTokens)
	require.Zero(t, response.Usage.OutputTokens)
	require.Zero(t, response.Usage.OutputTokensDetails.ImageTokens)
}

func TestResponsesInterruptedStreamKeepsConfirmedUsage(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const first = "data: " + `{"type":"response.in_progress","response":{"usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110}}}` + "\n\n"
	const failed = "data: " + `{"type":"response.failed","response":{"status":"failed","usage":{"input_tokens":0,"output_tokens":0}}}` + "\n\n"
	const envelope = "data: " + `{"type":"error","message":"stopped","usage":{"input_tokens":100,"output_tokens":10}}` + "\n\n"
	const both = "data: " + `{"type":"response.failed","response":{"usage":{"input_tokens":100,"output_tokens":10}},"usage":{"input_tokens":999}}` + "\n\n"
	const untyped = "data: " + `{"error":{"message":"stopped","code":429},"usage":{"input_tokens":100,"output_tokens":10}}` + "\n\n"
	const failedStatus = "data: " + `{"type":"response.done","response":{"status":"failed","error":{"message":"stopped"}},"usage":{"input_tokens":100,"output_tokens":10}}` + "\n\n"
	const zeroTotal = "data: " + `{"type":"response.failed","response":{"status":"failed","usage":{"total_tokens":0}}}` + "\n\n"
	const chatEnvelope = "data: " + `{"type":"error","code":429,"message":"retry later","usage":{"prompt_tokens":100,"completion_tokens":10}}` + "\n\n"
	const chatNested = "data: " + `{"type":"response.failed","response":{"error":{"message":"stopped"},"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}}}` + "\n\n"
	const mixed = "data: " + `{"type":"response.in_progress","response":{"usage":{"input_tokens":100,"output_tokens":5}}}` + "\n\ndata: " + `{"type":"error","message":"stopped","usage":{"completion_tokens":10}}` + "\n\n"
	for name, handler := range map[string]func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError){
		"native":   OaiResponsesStreamHandler,
		"chat":     OaiResponsesToChatStreamHandler,
		"buffered": OaiResponsesToChatBufferedStreamHandler,
	} {
		for ending, body := range map[string]string{
			"zero": first + failed, "eof": first, "done": first + "data: [DONE]\n\n",
			"top-level": envelope, "nested wins": both,
			"untyped error": untyped, "failed status": failedStatus, "zero total": first + zeroTotal,
			"chat envelope": chatEnvelope, "chat nested": chatNested, "mixed aliases": mixed,
		} {
			t.Run(name+"/"+ending, func(t *testing.T) {
				c, _, resp, info := newResponsesChatTestContext(t, body, true)
				info.SetEstimatePromptTokens(999)
				usage, apiErr := handler(c, info, resp)
				switch ending {
				case "top-level", "untyped error", "chat envelope", "failed status":
					require.NotNil(t, apiErr)
					require.Equal(t, name == "native", types.IsSkipRetryError(apiErr))
					require.Nil(t, usage)
					return
				}
				var billable *relaycommon.StreamUsageError
				require.ErrorAs(t, apiErr, &billable)
				require.True(t, types.IsSkipRetryError(apiErr))
				require.NotNil(t, usage)
				require.Equal(t, 100, usage.PromptTokens)
				require.Equal(t, 10, usage.CompletionTokens)
				require.Equal(t, 110, usage.TotalTokens)
			})
		}
	}
}

func TestResponsesStreamUsagePriority(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const delta = "data: " + `{"type":"response.output_text.delta","delta":"visible text"}` + "\n\n"
	for _, tc := range []struct {
		name, nested  string
		input, output int
	}{
		{"envelope only", "null", 20, 7},
		{"empty placeholder", "{}", 20, 7},
		{"nested wins", `{"input_tokens":12,"output_tokens":4}`, 12, 4},
		{"nested zero wins", `{"input_tokens":0,"output_tokens":0}`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := "data: " + `{"type":"response.completed","response":{"status":"completed","usage":` + tc.nested + `},"usage":{"input_tokens":20,"output_tokens":7}}` + "\n\n"
			c, _, resp, info := newResponsesChatTestContext(t, delta+frame+frame, true)
			info.SetEstimatePromptTokens(999)
			u, err := OaiResponsesStreamHandler(c, info, resp)
			require.Nil(t, err)
			require.Equal(t, tc.input, u.PromptTokens)
			require.Equal(t, tc.output, u.CompletionTokens)
			require.False(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
		})
	}
}

func TestResponsesUsageAcrossTransports(t *testing.T) {
	const delta = "data: " + `{"type":"response.output_text.delta","delta":"a visible answer"}` + "\n\n"
	const done = "data: " + `{"type":"response.output_text.done","text":"a visible answer"}` + "\n\n"
	const terminal = "data: " + `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"a visible answer"}]}],"usage":`
	for name, handler := range map[string]func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError){
		"native": OaiResponsesStreamHandler, "chat": OaiResponsesToChatStreamHandler, "buffered": OaiResponsesToChatBufferedStreamHandler,
	} {
		for _, tc := range []struct {
			name, ending string
			input        int
		}{
			{"missing", terminal + "null}}\n\n", 40},
			{"partial", terminal + `{"input_tokens":20}}}` + "\n\n", 20},
			{"damaged", "data: {broken\n\n", 40},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				c, _, resp, info := newResponsesChatTestContext(t, delta+done+tc.ending, true)
				info.SetEstimatePromptTokens(40)
				usage, apiErr := handler(c, info, resp)
				if tc.name == "damaged" {
					var incurred *relaycommon.StreamUsageError
					if name == "buffered" {
						require.NotNil(t, apiErr)
						require.NotErrorAs(t, apiErr, &incurred)
						require.Nil(t, usage)
						return
					}
					require.ErrorAs(t, apiErr, &incurred)
				} else {
					require.Nil(t, apiErr)
				}
				require.NotNil(t, usage)
				require.Equal(t, tc.input, usage.PromptTokens)
				require.Equal(t, service.CountTextToken("a visible answer", info.UpstreamModelName), usage.CompletionTokens)
				require.True(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
				if tc.name == "partial" && name != "native" {
					require.NotNil(t, usage.BillingUsage)
					require.True(t, usage.BillingUsage.Estimated)
					require.Equal(t, usage.CompletionTokens, usage.BillingUsage.OpenAIUsage.OutputTokens)
				}
			})
		}
	}
}

func TestNativeResponsesCustomToolUsage(t *testing.T) {
	const input = "a visible answer with several words"
	const item = `{"type":"custom_tool_call","id":"ct","call_id":"c","name":"exec","input":"` + input + `"}`
	const jsonBody = `{"status":"completed","output":[` + item + `]}`
	const delta = `data: {"type":"response.custom_tool_call_input.delta","item_id":"ct","output_index":0,"delta":"` + input + `"}` + "\n\n"
	const done = `data: {"type":"response.custom_tool_call_input.done","item_id":"ct","input":"` + input + `"}` + "\n\n"
	const itemDone = `data: {"type":"response.output_item.done","output_index":0,"item":` + item + `}` + "\n\n"
	const terminal = `data: {"type":"response.completed","response":{"output":[]}}` + "\n\n"
	const full = `data: {"type":"response.completed","response":` + jsonBody + `}` + "\n\n"
	for name, body := range map[string]string{
		"json": jsonBody, "delta": delta + terminal, "done": done + terminal,
		"item": itemDone + terminal, "terminal": full, "all": delta + done + itemDone + full,
	} {
		t.Run(name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, body, name != "json")
			info.SetEstimatePromptTokens(3)
			handler := OaiResponsesStreamHandler
			if name == "json" {
				handler = OaiResponsesHandler
				resp.Header.Set("Content-Type", "application/json")
			}
			usage, err := handler(c, info, resp)
			require.Nil(t, err)
			require.Contains(t, w.Body.String(), input)
			require.Equal(t, 3, usage.PromptTokens)
			require.Equal(t, service.CountTextToken(input, info.UpstreamModelName), usage.CompletionTokens)
		})
	}
}

func TestResponsesOrderedUsageAcrossTransports(t *testing.T) {
	const tail = `data: {"type":"response.output_text.delta","item_id":"b","delta":"tail"}` + "\n\n"
	const full = `data: {"type":"response.completed","response":{"output":[{"type":"message","id":"a","content":[{"type":"output_text","text":"hello "}]},{"type":"message","id":"b","content":[{"type":"output_text","text":"tail"}]}]}}` + "\n\n"
	const parts = `data: {"type":"response.output_text.done","output_index":0,"content_index":1,"text":"tail"}` + "\n\n" +
		`data: {"type":"response.output_text.done","output_index":0,"content_index":0,"text":"hello "}` + "\n\n" +
		`data: {"type":"response.completed","response":{"output":[]}}` + "\n\n"
	for name, handler := range map[string]func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError){
		"native": OaiResponsesStreamHandler, "chat": OaiResponsesToChatStreamHandler, "buffered": OaiResponsesToChatBufferedStreamHandler,
	} {
		for scenario, body := range map[string]string{"parts": parts, "id only": tail + full} {
			t.Run(name+"/"+scenario, func(t *testing.T) {
				c, _, resp, info := newResponsesChatTestContext(t, body, name != "buffered")
				info.UpstreamModelName = "gpt-6.1-sol"
				usage, err := handler(c, info, resp)
				require.Nil(t, err)
				require.Equal(t, service.CountTextToken("hello tail", info.UpstreamModelName), usage.CompletionTokens)
			})
		}
	}
}

func TestResponsesTextRecoveryAcrossTransports(t *testing.T) {
	const prefix = "data: " + `{"type":"response.output_text.delta","delta":"a","output_index":0,"content_index":0}` + "\n\n"
	const done = "data: " + `{"type":"response.output_text.done","text":"a visible answer","output_index":0,"content_index":0}` + "\n\n"
	const item = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a visible answer"}]}`
	const itemDone = "data: " + `{"type":"response.output_item.done","output_index":0,"item":` + item + "}\n\n"
	const terminal = "data: " + `{"type":"response.completed","response":{"status":"completed","output":[]}}` + "\n\n"
	const full = "data: " + `{"type":"response.completed","response":{"status":"completed","output":[` + item + "]}}\n\n"
	for name, handler := range map[string]func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError){
		"native": OaiResponsesStreamHandler, "chat": OaiResponsesToChatStreamHandler, "buffered": OaiResponsesToChatBufferedStreamHandler,
	} {
		for scenario, body := range map[string]string{
			"done": done + terminal, "item": itemDone + terminal, "terminal": prefix + full,
			"repeated": prefix + done + done + itemDone + full,
		} {
			t.Run(name+"/"+scenario, func(t *testing.T) {
				c, w, resp, info := newResponsesChatTestContext(t, body, name != "buffered")
				info.SetEstimatePromptTokens(40)
				u, failure := handler(c, info, resp)
				require.Nil(t, failure)
				require.Equal(t, 40, u.PromptTokens)
				require.Equal(t, service.CountTextToken("a visible answer", info.UpstreamModelName), u.CompletionTokens)
				switch name {
				case "buffered":
					var chat dto.OpenAITextResponse
					require.NoError(t, common.Unmarshal(w.Body.Bytes(), &chat))
					require.Equal(t, "a visible answer", chat.Choices[0].Message.StringContent())
					require.Equal(t, u.TotalTokens, chat.Usage.TotalTokens)
				case "chat":
					var text strings.Builder
					for _, line := range strings.Split(w.Body.String(), "\n") {
						if !strings.HasPrefix(line, "data: {") {
							continue
						}
						var chunk dto.ChatCompletionsStreamResponse
						require.NoError(t, common.UnmarshalJsonStr(strings.TrimPrefix(line, "data: "), &chunk))
						for _, choice := range chunk.Choices {
							text.WriteString(choice.Delta.GetContentString())
						}
					}
					require.Equal(t, "a visible answer", text.String())
				}
			})
		}
	}
}

func TestChatRoleWaitsForContent(t *testing.T) {
	const body = "data: " + `{"choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\ndata: " + `{"choices":[{"delta":{"content":"hello"}}]}` + "\n\ndata: " + `{"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	c, w, resp, info := newResponsesChatTestContext(t, body, true)
	_, failure := OaiStreamHandler(c, info, resp)
	require.Nil(t, failure)
	requireOrderedSubstrings(t, w.Body.String(), `"role":"assistant"`, `"content":"hello"`, `"finish_reason":"stop"`, "[DONE]")
	require.Equal(t, 1, strings.Count(w.Body.String(), `"role":"assistant"`))
}

func TestChatEmptyStreamPolicy(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	for name, handler := range map[string]func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError){
		"native": OaiStreamHandler, "responses": OaiChatToResponsesStreamHandler,
	} {
		for _, tc := range []struct {
			name, data string
			noCharge   *bool
			want       int
		}{
			{"default", ": ping\n\n", nil, -1},
			{"placeholder", "data: {}\n\n", nil, -1},
			{"no choices", "data: " + `{"choices":[]}` + "\n\n", nil, -1},
			{"empty choice", "data: " + `{"choices":[{}]}` + "\n\n", nil, -1},
			{"null choice", "data: " + `{"choices":[null]}` + "\n\n", nil, -1},
			{"empty delta", "data: " + `{"choices":[{"delta":{}}]}` + "\n\n", nil, -1},
			{"role only", "data: " + `{"choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\n", common.GetPointer(true), -1},
			{"stop only", "data: " + `{"choices":[{"finish_reason":"stop"}]}` + "\n\n", nil, -1},
			{"legacy stop", "data: " + `{"choices":[{"finish_reason":"stop"}]}` + "\n\n", common.GetPointer(false), 12},
			{"stop and report", "data: " + `{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":13}}` + "\n\n", nil, 13},
			{"empty usage", "data: " + `{"choices":[],"usage":{}}` + "\n\n", nil, -1},
			{"reported input", "data: " + `{"choices":[],"usage":{"prompt_tokens":20}}` + "\n\n", nil, 20},
			{"enabled", "data: [DONE]\n\n", common.GetPointer(true), -1},
			{"legacy", "data: [DONE]\n\n", common.GetPointer(false), 12},
			{"explicit zero", "data: " + `{"usage":{"prompt_tokens":0,"completion_tokens":0}}` + "\n\n", nil, 0},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				c, w, resp, info := newResponsesChatTestContext(t, tc.data, true)
				info.ChannelSetting.NoChargeEmptyFailure = tc.noCharge
				info.SetEstimatePromptTokens(12)
				u, err := handler(c, info, resp)
				if tc.want < 0 {
					require.NotNil(t, err)
					require.Equal(t, http.StatusBadGateway, err.StatusCode)
					require.Nil(t, u)
					require.Empty(t, w.Body.String())
					return
				}
				require.Nil(t, err)
				require.NotNil(t, u)
				require.Equal(t, tc.want, u.TotalTokens)
			})
		}
	}
}

func TestResponsesCompletedImageSurvivesStreamFailure(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const done = "data: " + `{"type":"response.output_item.done","output_index":0,"item":{"type":"image_generation_call","id":"img_1","status":"completed","result":"base64-a"}}` + "\n\n"
	const created = "data: " + `{"type":"response.created","response":{}}` + "\n\n"
	const failedWithImage = "data: " + `{"type":"response.failed","response":{"status":"failed","output":[{"type":"image_generation_call","id":"img_1","status":"completed","result":"base64-a"}]}}` + "\n\n"
	for _, prefix := range []string{created, done} {
		c, w, resp, info := newResponsesChatTestContext(t, prefix+failedWithImage, true)
		_, err := OaiResponsesStreamHandler(c, info, resp)
		var incurred *relaycommon.StreamUsageError
		require.ErrorAs(t, err, &incurred)
		require.Contains(t, w.Body.String(), "base64-a")
		require.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
	}
	for name, ending := range map[string]string{
		"EOF": "", "failed": "data: " + `{"type":"response.failed","response":{"status":"failed"}}` + "\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			c, _, resp, info := newResponsesChatTestContext(t, done+done+ending, true)
			u, err := OaiResponsesStreamHandler(c, info, resp)
			var incurred *relaycommon.StreamUsageError
			require.ErrorAs(t, err, &incurred)
			require.NotNil(t, u)
			require.Zero(t, u.TotalTokens)
			require.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
		})
	}
}

func runResponsesImageBillingStream(t *testing.T, events ...string) *relaycommon.RelayInfo {
	t.Helper()
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	var body strings.Builder
	for _, event := range events {
		body.WriteString("data: ")
		body.WriteString(event)
		body.WriteString("\n\n")
	}
	body.WriteString("data: [DONE]\n\n")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set(common.RequestIdKey, "responses-image-billing-test")
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		DisablePing:     true,
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-5.1",
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body.String())),
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}

	_, apiErr := OaiResponsesStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, info.ResponsesUsageInfo)
	require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, dto.BuildInToolImageGeneration)
	return info
}

func TestOaiResponsesStreamHandlerDeduplicatesCompletedImageOutput(t *testing.T) {
	item := `{"type":"image_generation_call","id":"img_1","call_id":"call_1","status":"completed","result":"base64-a"}`
	info := runResponsesImageBillingStream(
		t,
		`{"type":"response.output_item.done","output_index":0,"item":`+item+`}`,
		`{"type":"response.completed","response":{"status":"completed","output":[`+item+`],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
	)

	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func TestOaiResponsesStreamHandlerKeepsCompletedImageOnIncomplete(t *testing.T) {
	info := runResponsesImageBillingStream(
		t,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"image_generation_call","id":"img_1","status":"completed","result":"base64-a"}}`,
		`{"type":"response.incomplete","response":{"status":"incomplete"}}`,
	)

	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func TestOaiResponsesStreamHandlerDoesNotCountPartialImageEvent(t *testing.T) {
	info := runResponsesImageBillingStream(
		t,
		`{"type":"response.image_generation_call.partial_image","output_index":0,"partial_image_b64":"partial-bytes"}`,
		`{"type":"response.completed","response":{"status":"completed","output":[]}}`,
	)

	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}
