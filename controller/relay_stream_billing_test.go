package controller

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/gemini"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestUpstreamSSERejectionRefundsWalletAndToken(t *testing.T) {
	for _, tc := range []struct {
		name, frame, message string
		status               int
	}{
		{"invalid effort", `{"error":{"message":"gpt-6.1-sol does not support reasoning effort \"none\"; use low, medium, high, xhigh or max","type":"invalid_request_error","param":"","code":null}}`, "does not support reasoning effort", http.StatusBadRequest},
		{"typed error", `{"type":"error","code":429,"message":"retry later"}`, "retry later", http.StatusTooManyRequests},
		{"nested failure", `{"type":"response.failed","response":{"error":{"code":"429","message":"retry later"},"usage":{}}}`, "retry later", http.StatusTooManyRequests},
		{"nested zero overrides envelope", `{"type":"response.failed","response":{"status":"failed","error":{"code":429,"message":"retry later"},"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}},"usage":{"input_tokens":999,"output_tokens":1},"timings":{"cache_n":99}}`, "retry later", http.StatusTooManyRequests},
		{"status only", `{"object":"response","status":"failed","error":null}`, "failed", http.StatusBadGateway},
		{"cancelled", `{"type":"response.cancelled","response":{"status":"cancelled"}}`, "cancelled", http.StatusBadGateway},
		{"zero details", `{"error":{"code":429,"message":"retry later"},"usage":{"total_tokens":0,"input_tokens_details":{"cached_tokens":0}}}`, "retry later", http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkUpstreamSSERejection(t, tc.frame, tc.message, tc.status)
		})
	}
}

const rejectionTestQuota = 100000

func rejectionTestRouter(t *testing.T, contentType, body string) *gin.Engine {
	t.Helper()
	return streamBillingRouter(t, "gpt-6.1-sol", contentType, body)
}

func streamBillingRouter(t *testing.T, modelName, contentType, body string) *gin.Engine {
	t.Helper()
	r := seedanceTestRouter(t, "https://example.test", "local", modelName)
	client := service.GetHttpClient()
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	client.Transport = draftChannelTestTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{Request: req, StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	service.InitTokenEncoders()
	oldTimeout, oldCount := constant.StreamingTimeout, constant.CountToken
	oldConsume, oldError := common.LogConsumeEnabled, constant.ErrorLogEnabled
	t.Cleanup(func() {
		constant.StreamingTimeout, constant.CountToken = oldTimeout, oldCount
		common.LogConsumeEnabled, constant.ErrorLogEnabled = oldConsume, oldError
	})
	constant.StreamingTimeout, constant.CountToken = 30, true
	common.LogConsumeEnabled, constant.ErrorLogEnabled = true, true
	require.NoError(t, model.DB.AutoMigrate(&model.BillingStatementEvent{}))
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 1).Update("quota", rejectionTestQuota).Error)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Update("remain_quota", rejectionTestQuota).Error)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("type", constant.ChannelTypeOpenAI).Error)
	r.POST("/v1/chat/completions", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) { Relay(c, types.RelayFormatOpenAI) })
	r.POST("/v1/responses", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) { Relay(c, types.RelayFormatOpenAIResponses) })
	return r
}

func checkUpstreamSSERejection(t *testing.T, frame, message string, status int) {
	t.Helper()
	r := rejectionTestRouter(t, "text/event-stream", ": PING\n\ndata: "+frame+"\n\ndata: [DONE]\n\n")
	resp := seedanceCall(r, http.MethodPost, "/v1/chat/completions", `{"model":"gpt-6.1-sol","stream":true,"reasoning_effort":"none","messages":[{"role":"user","content":"hello"}]}`, 1)
	require.Contains(t, resp.Body.String(), message)
	var user model.User
	var token model.Token
	require.NoError(t, model.DB.First(&user, 1).Error)
	require.NoError(t, model.DB.First(&token, 1).Error)
	require.Equal(t, rejectionTestQuota, user.Quota)
	require.Equal(t, rejectionTestQuota, token.RemainQuota)
	require.Zero(t, user.UsedQuota)
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ?", resp.Header().Get(common.RequestIdKey)).Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Equal(t, model.LogTypeError, logs[0].Type)
	require.Equal(t, status, resp.Code)
}

func TestFailedResponseSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, body            string
		status, input, output int
		estimated             bool
	}{
		{"nested zero", `{"type":"response.failed","response":{"error":{"code":429,"message":"busy"},"usage":{"input_tokens":0,"output_tokens":0}},"usage":{"input_tokens":999,"output_tokens":1}}`, 429, 0, 0, false},
		{"nested cancellation", `{"type":"response.cancelled","response":{"usage":{"input_tokens":12,"output_tokens":3}}}`, 502, 0, 0, false},
		{"only total", `{"status":"failed","usage":{"total_tokens":1000}}`, 200, 1000, 0, true},
		{"only cache", `{"status":"failed","usage":{"input_tokens_details":{"cached_tokens":1000}}}`, 200, 1000, 0, false},
		{"only reasoning", `{"status":"failed","usage":{"output_tokens_details":{"reasoning_tokens":60}}}`, 200, 0, 60, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rejectionTestRouter(t, "application/json", tc.body)
			resp := seedanceCall(r, http.MethodPost, "/v1/responses", `{"model":"gpt-6.1-sol","input":"hello"}`, 1)
			require.Equal(t, tc.status, resp.Code, resp.Body.String())
			var user model.User
			var token model.Token
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.NoError(t, model.DB.First(&token, 1).Error)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
			charge := 0
			if tc.input+tc.output > 0 {
				require.JSONEq(t, tc.body, resp.Body.String())
				charge = int(0.001 * common.QuotaPerUnit)
				require.Len(t, logs, 1)
				require.Equal(t, charge, logs[0].Quota)
				require.Equal(t, tc.input, logs[0].PromptTokens)
				require.Equal(t, tc.output, logs[0].CompletionTokens)
				require.Equal(t, tc.estimated, gjson.Get(logs[0].Other, "admin_info.local_count_tokens").Bool())
			} else {
				require.Empty(t, logs)
			}
			require.Equal(t, rejectionTestQuota-charge, user.Quota)
			require.Equal(t, rejectionTestQuota-charge, token.RemainQuota)
			require.Equal(t, charge, user.UsedQuota)
		})
	}
}

func useStreamTestTokenPricing(t *testing.T) {
	t.Helper()
	prices, ratios, completion := ratio_setting.ModelPrice2JSONString(), ratio_setting.ModelRatio2JSONString(), ratio_setting.CompletionRatio2JSONString()
	t.Cleanup(func() {
		_ = ratio_setting.UpdateModelPriceByJSONString(prices)
		_ = ratio_setting.UpdateModelRatioByJSONString(ratios)
		_ = ratio_setting.UpdateCompletionRatioByJSONString(completion)
	})
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString("{}"))
	const pricing = `{"gpt-6.1-sol":1,"gemini-nano-banana-3":1}`
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(pricing))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(pricing))
}

func TestGeminiStandaloneZeroSettlement(t *testing.T) {
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	svg := base64.StdEncoding.EncodeToString([]byte(`<svg><text>Hello</text><image href="data:image/png;base64,` + png + `"/></svg>`))
	const request = `{"contents":[{"role":"user","parts":[{"text":"hello my friend"}]}],"generationConfig":{"imageConfig":{"task":"SVG_LAYERING"},"responseModalities":["IMAGE"]}}`
	const zeroText = `{"modality":"TEXT","tokenCount":0}`
	for _, tc := range []struct {
		count string
		want  int
	}{{"1120", 1120}, {"0", 0}} {
		for _, mode := range []string{"combined", "standalone", "with prompt"} {
			t.Run(tc.count+"/"+mode, func(t *testing.T) {
				details := `{"modality":"IMAGE","tokenCount":` + tc.count + `}`
				trailer := ""
				if mode == "combined" {
					details += "," + zeroText
				} else {
					prompt := ""
					if mode == "with prompt" {
						prompt = `"promptTokenCount":5,`
					}
					trailer = `data: {"usageMetadata":{` + prompt + `"candidatesTokensDetails":[` + zeroText + `]}}` + "\n\n"
				}
				body := `data: {"candidates":[{"index":0,"finishReason":"STOP","content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/svg+xml","data":"` + svg + `"}}]}}],"usageMetadata":{"promptTokenCount":5,"candidatesTokensDetails":[` + details + `]}}` + "\n\n" + trailer
				r := streamBillingRouter(t, "gemini-nano-banana-3", "text/event-stream", body)
				require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Updates(map[string]any{
					"type":    constant.ChannelTypeGemini,
					"setting": `{"protocol":{"native_modes":["gemini.generate_content"]},"pass_through_body_enabled":false}`,
				}).Error)
				r.POST("/v1beta/models/*path", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) { Relay(c, types.RelayFormatGemini) })
				useStreamTestTokenPricing(t)
				resp := seedanceCall(r, http.MethodPost, "/v1beta/models/gemini-nano-banana-3:streamGenerateContent?alt=sse", request, 1)
				require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
				require.Contains(t, resp.Body.String(), svg)
				var user model.User
				var token model.Token
				var logs []model.Log
				require.NoError(t, model.DB.First(&user, 1).Error)
				require.NoError(t, model.DB.First(&token, 1).Error)
				require.NoError(t, model.LOG_DB.Find(&logs).Error)
				require.Len(t, logs, 1)
				require.Equal(t, model.LogTypeConsume, logs[0].Type)
				require.Equal(t, 5, logs[0].PromptTokens)
				require.Equal(t, tc.want, logs[0].CompletionTokens)
				require.False(t, gjson.Get(logs[0].Other, "admin_info.local_count_tokens").Bool())
				require.Equal(t, 5+tc.want, logs[0].Quota)
				require.Equal(t, logs[0].Quota, user.UsedQuota)
				require.Equal(t, rejectionTestQuota-user.UsedQuota, user.Quota)
				require.Equal(t, user.Quota, token.RemainQuota)
			})
		}
	}
}

func TestStreamDeliverySettlement(t *testing.T) {
	const responsesJSON = `{"model":"gpt-6.1-sol","input":"hello my friend"}`
	const output = `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a visible answer with several words"}]}]`
	const chat = `{"model":"gpt-6.1-sol","stream":true,"messages":[{"role":"user","content":"hello my friend"}]}`
	const responses = `{"model":"gpt-6.1-sol","stream":true,"input":"hello my friend"}`
	const delta = "data: " + `{"type":"response.output_text.delta","delta":"visible answer here"}` + "\n\n"
	const complete = "data: " + `{"type":"response.completed","response":{"status":"completed"}}` + "\n\n"
	const failed = "data: " + `{"type":"response.failed","response":{"status":"failed","error":{"code":429,"message":"busy"}}}` + "\n\n"
	for _, tc := range []struct {
		name, request, body   string
		status, input, output int
		source                string
		failed                bool
	}{
		{"delivered then EOF", responses, delta, 200, 3, 3, "local", true},
		{"delivered then malformed", responses, delta + "data: {broken\n\n", 200, 3, 3, "local", true},
		{"text done then EOF", responses, "data: " + `{"type":"response.output_text.done","text":"visible answer here"}` + "\n\n", 200, 3, 3, "local", true},
		{"terminal tool arguments", responses, "data: " + `{"type":"response.completed","response":{"output":[{"type":"function_call","arguments":"some function arguments"}]}}` + "\n\n", 200, 3, 3, "local", false},
		{"terminal summary", responses, "data: " + `{"type":"response.completed","response":{"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"step by step arguments"}]}]}}` + "\n\n", 200, 3, 4, "local", false},
		{"delivered then rejected", responses, delta + failed, 200, 3, 3, "local", true},
		{"rejected", responses, failed, 429, 0, 0, "", true},
		{"nested", responses, delta + "data: " + `{"type":"response.completed","response":{"usage":{"input_tokens":20,"output_tokens":7}}}` + "\n\n", 200, 20, 7, "upstream", false},
		{"envelope", responses, "data: " + `{"type":"response.completed","response":{"status":"completed"},"usage":{"input_tokens":20,"output_tokens":7}}` + "\n\n", 200, 20, 7, "upstream", false},
		{"no usage", responses, delta + complete, 200, 3, 3, "local", false},
		{"function arguments", responses, "data: " + `{"type":"response.function_call_arguments.delta","delta":"some function arguments"}` + "\n\n" + complete, 200, 3, 3, "local", false},
		{"reasoning", responses, "data: " + `{"type":"response.reasoning_text.delta","delta":"step by step arguments"}` + "\n\n" + complete, 200, 3, 4, "local", false},
		{"terminal output", responses, "data: " + `{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"fully delivered answer but no deltas"}]}]}}` + "\n\n", 200, 3, 6, "local", false},
		{"heartbeat", chat, ": PING\n\n", 502, 0, 0, "", true},
		{"empty choice", chat, "data: " + `{"choices":[{}]}` + "\n\ndata: [DONE]\n\n", 502, 0, 0, "", true},
		{"empty tool", chat, "data: " + `{"choices":[{"delta":{"tool_calls":[{}]}}]}` + "\n\ndata: [DONE]\n\n", 502, 0, 0, "", true},
		{"blank tool name", chat, "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"  "}}]}}]}` + "\n\ndata: [DONE]\n\n", 502, 0, 0, "", true},
		{"blank audio", chat, "data: " + `{"choices":[{"delta":{"audio":{"data":"   "}}}]}` + "\n\ndata: [DONE]\n\n", 502, 0, 0, "", true},
		{"split tools", chat, "data: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"id0","type":"function","function":{"name":"weather","arguments":"{}"}}]}}]}` + "\n\ndata: " + `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"id1","type":"function","function":{"name":"clock","arguments":"{}"}}]}}]}` + "\n\ndata: [DONE]\n\n", 200, 11, 18, "local", false},
		{"empty image", chat, "data: " + `{"choices":[{"delta":{"images":[null]}}]}` + "\n\ndata: [DONE]\n\n", 502, 0, 0, "", true},
		{"empty part", chat, "data: " + `{"choices":[{"delta":{"content":[{}]}}]}` + "\n\ndata: [DONE]\n\n", 502, 0, 0, "", true},
		{"chat refusal", chat, "data: " + `{"choices":[{"delta":{"refusal":"a visible answer with several words"}}]}` + "\n\ndata: [DONE]\n\n", 200, 11, 6, "local", false},
		{"chat transcript", chat, "data: " + `{"choices":[{"delta":{"audio":{"transcript":"a visible answer with several words"}}}]}` + "\n\ndata: [DONE]\n\n", 200, 11, 6, "local", false},
		{"legacy tool", chat, "data: " + `{"choices":[{"delta":{"function_call":{"name":"weather","arguments":"{\"city\":\"test\"}"}}}]}` + "\n\ndata: [DONE]\n\n", 200, 11, 13, "local", false},
		{"null choice", chat, "data: " + `{"choices":[null]}` + "\n\ndata: [DONE]\n\n", 502, 0, 0, "", true},
		{"role and stop", chat, "data: " + `{"choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\ndata: " + `{"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n", 502, 0, 0, "", true},
		{"partial delta then done", responses, "data: " + `{"type":"response.output_text.delta","delta":"visible"}` + "\n\ndata: " + `{"type":"response.output_text.done","text":"visible answer here"}` + "\n\n" + complete, 200, 3, 3, "local", false},
		{"content part refusal", responses, "data: " + `{"type":"response.content_part.done","part":{"type":"refusal","refusal":"visible answer here"}}` + "\n\n" + complete, 200, 3, 3, "local", false},
		{"content part after delta", responses, delta + "data: " + `{"type":"response.content_part.done","part":{"type":"output_text","text":"visible answer here"}}` + "\n\n" + complete, 200, 3, 3, "local", false},
		{"late item id", responses, "data: " + `{"type":"response.output_text.delta","output_index":0,"delta":"visible answer here"}` + "\n\ndata: " + `{"type":"response.output_text.done","item_id":"msg_b","text":"visible answer here"}` + "\n\n" + complete, 200, 3, 3, "local", false},
		{"JSON missing", responsesJSON, output + "}", 200, 3, 6, "local", false},
		{"JSON input only", responsesJSON, output + `,"usage":{"input_tokens":20}}`, 200, 20, 6, "local", false},
		{"JSON output only", responsesJSON, output + `,"usage":{"output_tokens":7}}`, 200, 3, 7, "local", false},
		{"JSON reported", responsesJSON, output + `,"usage":{"input_tokens":20,"output_tokens":7}}`, 200, 20, 7, "upstream", false},
		{"JSON zero", responsesJSON, output + `,"usage":{"input_tokens":0,"output_tokens":0}}`, 200, 0, 0, "upstream", false},
		{"JSON explicit zeros override total", responsesJSON, output + `,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":100}}`, 200, 0, 0, "upstream", false},
		{"chat explicit zeros override total", chat, "data: " + `{"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":100}}` + "\n\ndata: [DONE]\n\n", 200, 0, 0, "upstream", false},
		{"placeholder", chat, "data: {}\n\ndata: [DONE]\n\n", 502, 0, 0, "", true},
		{"empty choices", chat, "data: " + `{"choices":[],"usage":{}}` + "\n\ndata: [DONE]\n\n", 502, 0, 0, "", true},
		{"done only", chat, "data: [DONE]\n\n", 502, 0, 0, "", true},
		{"explicit zero", chat, "data: " + `{"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}` + "\n\ndata: [DONE]\n\n", 200, 0, 0, "upstream", false},
		{"input only", chat, "data: " + `{"usage":{"prompt_tokens":20}}` + "\n\ndata: [DONE]\n\n", 200, 20, 0, "upstream", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contentType := "text/event-stream"
			if tc.request == responsesJSON {
				contentType = "application/json"
			}
			router := rejectionTestRouter(t, contentType, tc.body)
			useStreamTestTokenPricing(t)
			path := "/v1/responses"
			if tc.request == chat {
				path = "/v1/chat/completions"
			}
			resp := seedanceCall(router, http.MethodPost, path, tc.request, 1)
			require.Equal(t, tc.status, resp.Code, resp.Body.String())
			if strings.HasPrefix(tc.body, delta) {
				require.Contains(t, resp.Body.String(), "visible answer here")
			}
			if tc.request == responsesJSON {
				require.Contains(t, resp.Body.String(), "a visible answer with several words")
			}
			var user model.User
			var token model.Token
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.NoError(t, model.DB.First(&token, 1).Error)
			charge := tc.input + tc.output
			require.Equal(t, charge, user.UsedQuota)
			require.Equal(t, rejectionTestQuota-charge, user.Quota)
			require.Equal(t, rejectionTestQuota-charge, token.RemainQuota)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Find(&logs).Error)
			var consumes, failures int
			for _, log := range logs {
				switch log.Type {
				case model.LogTypeConsume:
					consumes++
					require.Equal(t, charge, log.Quota)
					require.Equal(t, tc.input, log.PromptTokens)
					require.Equal(t, tc.output, log.CompletionTokens)
					require.Equal(t, tc.source, gjson.Get(log.Other, "admin_info.usage_billing_path").String())
					require.Equal(t, tc.source == "local", gjson.Get(log.Other, "admin_info.local_count_tokens").Bool())
				case model.LogTypeError:
					failures++
				}
			}
			require.Equal(t, tc.source != "", consumes == 1)
			require.Equal(t, tc.failed, failures == 1)
			require.LessOrEqual(t, consumes, 1)
			require.LessOrEqual(t, failures, 1)
		})
	}
}

func enableChatViaResponsesForBillingTest(t *testing.T) {
	t.Helper()
	settings := model_setting.GetGlobalSettings()
	old := settings.ChatCompletionsToResponsesPolicy
	t.Cleanup(func() { settings.ChatCompletionsToResponsesPolicy = old })
	settings.ChatCompletionsToResponsesPolicy = model_setting.ChatCompletionsToResponsesPolicy{Enabled: true, AllChannels: true, ModelPatterns: []string{"gpt-6.1-sol"}}
}

func TestChatJSONAndStreamSettlement(t *testing.T) {
	const text = "a visible answer with several words"
	const function = `{"name":"fetch","arguments":"{\"query\":\"a visible answer with several words\"}"}`
	for _, tc := range []struct {
		name, fields string
		output       int
	}{
		{"text", `"content":"` + text + `"`, 6},
		{"refusal", `"refusal":"` + text + `"`, 6},
		{"reasoning", `"reasoning_content":"` + text + `"`, 6},
		{"transcript", `"audio":{"transcript":"` + text + `"}`, 6},
		{"legacy", `"function_call":` + function, 18},
		{"tool", `"tool_calls":[{"id":"call","type":"function","function":` + function + `}]`, 18},
		{"empty", `"role":"assistant"`, 0},
		{"blank arguments", `"tool_calls":[{"index":0,"function":{"arguments":"   "}}]`, 0},
	} {
		for _, mode := range []string{"true", "false"} {
			t.Run(tc.name+"/stream="+mode, func(t *testing.T) {
				contentType, body := "application/json", `{"choices":[{"index":0,"message":{`+tc.fields+`},"finish_reason":"stop"}]}`
				if mode == "true" {
					contentType, body = "text/event-stream", `data: {"choices":[{"index":0,"delta":{`+tc.fields+`},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n"
				}
				r := rejectionTestRouter(t, contentType, body)
				useStreamTestTokenPricing(t)
				resp := seedanceCall(r, http.MethodPost, "/v1/chat/completions", `{"model":"gpt-6.1-sol","stream":`+mode+`,"messages":[{"role":"user","content":"hello my friend"}]}`, 1)
				var user model.User
				var token model.Token
				var logs []model.Log
				require.NoError(t, model.DB.First(&user, 1).Error)
				require.NoError(t, model.DB.First(&token, 1).Error)
				require.NoError(t, model.LOG_DB.Find(&logs).Error)
				require.Len(t, logs, 1)
				charge := 0
				if tc.output > 0 {
					charge = 11 + tc.output
					require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
					require.Equal(t, 1, strings.Count(resp.Body.String(), text))
					require.Equal(t, model.LogTypeConsume, logs[0].Type)
					require.Equal(t, 11, logs[0].PromptTokens)
					require.Equal(t, tc.output, logs[0].CompletionTokens)
					require.True(t, gjson.Get(logs[0].Other, "admin_info.local_count_tokens").Bool())
					require.Equal(t, "local", gjson.Get(logs[0].Other, "admin_info.usage_billing_path").String())
				} else {
					require.Equal(t, http.StatusBadGateway, resp.Code, resp.Body.String())
					require.Equal(t, model.LogTypeError, logs[0].Type)
				}
				require.Equal(t, charge, logs[0].Quota)
				require.Equal(t, charge, user.UsedQuota)
				require.Equal(t, rejectionTestQuota-charge, user.Quota)
				require.Equal(t, user.Quota, token.RemainQuota)
			})
		}
	}
}

func TestConvertedChatOrphanArguments(t *testing.T) {
	enableChatViaResponsesForBillingTest(t)
	const args = `data: {"type":"response.function_call_arguments.done","item_id":"fc","output_index":1,"arguments":"{}"}` + "\n\n"
	for _, tc := range []struct {
		name, usage string
		charge      int
	}{{"missing", "", 0}, {"reported", `,"usage":{"input_tokens":13,"output_tokens":7}`, 20}} {
		for _, format := range []string{"orphan", "terminal", "json"} {
			for _, mode := range []string{"true", "false"} {
				if format == "json" && mode == "true" {
					continue
				}
				t.Run(tc.name+"/"+format+"/stream="+mode, func(t *testing.T) {
					end := `data: {"type":"response.completed","response":{"status":"completed","output":[]` + tc.usage + `}}` + "\n\n"
					contentType, body := "text/event-stream", `data: {"type":"response.created","response":{"id":"resp_1"}}`+"\n\n"+args+end
					if format != "orphan" {
						result := `{"status":"completed","output":[{"type":"function_call","id":"fc","call_id":"call","arguments":"{}"}]` + tc.usage + `}`
						body = `data: {"type":"response.completed","response":` + result + `}` + "\n\n"
						if format == "json" {
							contentType, body = "application/json", result
						}
					}
					r := rejectionTestRouter(t, contentType, body)
					useStreamTestTokenPricing(t)
					resp := seedanceCall(r, http.MethodPost, "/v1/chat/completions", `{"model":"gpt-6.1-sol","stream":`+mode+`,"messages":[{"role":"user","content":"hello my friend"}]}`, 1)
					require.Equal(t, http.StatusBadGateway, resp.Code, resp.Body.String())
					require.NotContains(t, resp.Body.String(), `"tool_calls"`)
					var user model.User
					var token model.Token
					var logs []model.Log
					require.NoError(t, model.DB.First(&user, 1).Error)
					require.NoError(t, model.DB.First(&token, 1).Error)
					require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
					require.Equal(t, tc.charge, user.UsedQuota)
					require.Equal(t, rejectionTestQuota-tc.charge, user.Quota)
					require.Equal(t, user.Quota, token.RemainQuota)
					if tc.charge == 0 {
						require.Empty(t, logs)
					} else {
						require.Len(t, logs, 1)
						require.Equal(t, tc.charge, logs[0].Quota)
						require.False(t, gjson.Get(logs[0].Other, "admin_info.local_count_tokens").Bool())
					}
				})
			}
		}
	}
}

func TestConvertedChatDeliveryAndSettlement(t *testing.T) {
	enableChatViaResponsesForBillingTest(t)
	const text = "a visible answer with several words"
	const completed = `{"type":"response.completed","response":{"status":"completed","output":[`
	const message = `{"type":"message","role":"assistant","content":[]}`
	const done = `{"type":"response.output_text.done","output_index":0,"text":"` + text + `"}`
	const tool = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call","name":"lookup","arguments":""}}`
	const args = `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc","arguments":"{\"query\":\"a visible answer with several words\"}"}`
	for _, tc := range []struct {
		name, field, output string
		events              []string
		tokens              int
	}{
		{"refusal", "refusal", `{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"` + text + `"}]}`, []string{`{"type":"response.refusal.delta","delta":"a visible"}`, `{"type":"response.refusal.done","refusal":"` + text + `"}`}, 6},
		{"summary", "reasoning_content", `{"type":"reasoning","summary":[{"type":"summary_text","text":"` + text + `"}]}`, nil, 6},
		{"only reasoning", "reasoning_content", `{"type":"reasoning","content":[{"type":"reasoning_text","text":"` + text + `"}]}`, nil, 6},
		{"empty terminal message", "content", message, []string{done}, 6},
		{"refusal part", "refusal", "", []string{`{"type":"response.content_part.done","part":{"type":"refusal","refusal":"` + text + `"}}`}, 6},
		{"text part", "content", "", []string{`{"type":"response.content_part.done","part":{"type":"output_text","text":"` + text + `"}}`}, 6},
		{"late message id", "content", `{"type":"message","id":"msg_b","content":[{"type":"output_text","text":"` + text + `"}]}`, []string{
			`{"type":"response.output_text.delta","output_index":0,"delta":"` + text + `"}`,
			`{"type":"response.output_text.done","item_id":"msg_b","text":"` + text + `"}`,
			`{"type":"response.content_part.done","item_id":"msg_b","part":{"type":"output_text","text":"` + text + `"}}`,
		}, 6},
		{"split tool identity", "arguments", `{"type":"function_call","id":"fc","call_id":"call_true","name":"lookup"}`, []string{
			`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"query\":"}`,
			`{"type":"response.function_call_arguments.done","item_id":"fc","arguments":"{\"query\":\"a visible answer with several words\"}"}`,
		}, 10},
		{"unindexed tool item", "arguments", `{"type":"function_call","id":"fc","call_id":"call_true","name":"lookup"}`, []string{
			`{"type":"response.function_call_arguments.done","output_index":0,"arguments":"{\"query\":\"a visible answer with several words\"}"}`,
			`{"type":"response.output_item.done","item":{"type":"function_call","id":"fc","call_id":"call_true","name":"lookup"}}`,
		}, 10},
		{"sparse terminal", "content", `{"type":"message","content":[{"type":"output_text","text":"hello "}]}`, []string{`{"type":"response.output_text.done","output_index":1,"text":"` + text + `"}`}, 7},
		{"tool done", "arguments", "", []string{tool, args}, 10},
		{"late tool identity", "arguments", `{"type":"function_call","id":"fc","call_id":"call_true","name":"lookup"}`, []string{args}, 10},
		{"renumbered output", "content", `{"type":"message","id":"msg_b","content":[{"type":"output_text","text":"` + text + `"}]}`, []string{
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"reason here"}]}}`,
			`{"type":"response.output_text.done","output_index":1,"item_id":"msg_b","text":"` + text + `"}`,
		}, 8},
		{"tool before text", "arguments", `{"type":"message","content":[{"type":"output_text","text":"hello "}]}`, []string{tool, args}, 11},
	} {
		for _, mode := range []string{"true", "false"} {
			t.Run(tc.name+"/stream="+mode, func(t *testing.T) {
				events := append(tc.events, completed+tc.output+`]}}`)
				r := rejectionTestRouter(t, "text/event-stream", "data: "+strings.Join(events, "\n\ndata: ")+"\n\n")
				useStreamTestTokenPricing(t)
				resp := seedanceCall(r, http.MethodPost, "/v1/chat/completions", `{"model":"gpt-6.1-sol","stream":`+mode+`,"messages":[{"role":"user","content":"hello my friend"}]}`, 1)
				require.Equal(t, http.StatusOK, resp.Code)
				payload := resp.Body.String()
				if mode == "true" {
					var delivered strings.Builder
					for _, line := range strings.Split(payload, "\n") {
						data, ok := strings.CutPrefix(line, "data: ")
						if !ok {
							continue
						}
						delta := gjson.Get(data, "choices.0.delta")
						for _, key := range []string{"content", "refusal", "reasoning_content", "tool_calls.0.function.arguments"} {
							delivered.WriteString(delta.Get(key).String())
						}
					}
					payload = delivered.String()
				}
				require.Equal(t, 1, strings.Count(payload, text), resp.Body.String())
				require.Contains(t, resp.Body.String(), `"`+tc.field+`":`)
				if strings.Contains(tc.output, "call_true") {
					require.NotContains(t, resp.Body.String(), `"id":"fc"`)
					require.Equal(t, 1, strings.Count(resp.Body.String(), `"id":"call_true"`))
					require.NotContains(t, resp.Body.String(), `"error"`)
				}
				var user model.User
				var token model.Token
				var logs []model.Log
				require.NoError(t, model.DB.First(&user, 1).Error)
				require.NoError(t, model.DB.First(&token, 1).Error)
				require.NoError(t, model.LOG_DB.Find(&logs).Error)
				require.Len(t, logs, 1)
				require.Equal(t, model.LogTypeConsume, logs[0].Type)
				require.True(t, gjson.Get(logs[0].Other, "admin_info.local_count_tokens").Bool())
				require.Equal(t, 11, logs[0].PromptTokens)
				require.Equal(t, tc.tokens, logs[0].CompletionTokens)
				require.Equal(t, 11+tc.tokens, logs[0].Quota)
				require.Equal(t, logs[0].Quota, user.UsedQuota)
				require.Equal(t, rejectionTestQuota-user.UsedQuota, user.Quota)
				require.Equal(t, user.Quota, token.RemainQuota)
			})
		}
	}
}

func TestResponsesEventIdentitySettlement(t *testing.T) {
	enableChatViaResponsesForBillingTest(t)
	const first = `{"type":"response.output_text.delta","output_index":0,"delta":"first answer "}`
	const second = `{"type":"response.output_text.delta","output_index":1,"delta":"second answer"}`
	const doneA = `{"type":"response.output_text.done","item_id":"msg_a","text":"first answer "}`
	const doneB = `{"type":"response.output_text.done","item_id":"msg_b","text":"second answer"}`
	const messages = `[{"type":"message","id":"msg_a","role":"assistant","content":[{"type":"output_text","text":"first answer "}]},{"type":"message","id":"msg_b","role":"assistant","content":[{"type":"output_text","text":"second answer"}]}]`
	const answer = "first answer second answer"
	const text = "a visible answer with several words"
	const delta = `{"type":"response.output_text.delta","sequence_number":1,"output_index":0,"item_id":"msg","content_index":0,"delta":"` + text + `"}`
	for _, tc := range []struct {
		name                       string
		events                     []string
		output, content, reasoning string
		tokens                     int
		reported                   bool
	}{
		{"indexed messages", []string{first, second,
			`{"type":"response.output_text.done","output_index":0,"item_id":"msg_a","text":"first answer "}`,
			`{"type":"response.output_text.done","output_index":1,"item_id":"msg_b","text":"second answer"}`,
		}, messages, answer, "", 4, false},
		{"late ids", []string{first, second, doneA, doneB}, messages, answer, "", 4, false},
		{"late ids reported", []string{first, second, doneA, doneB}, messages, answer, "", 7, true},
		{"terminal ids", []string{first, second}, messages, answer, "", 4, false},
		{"reasoning part", []string{
			`{"type":"response.reasoning_text.delta","output_index":0,"content_index":0,"delta":"` + text + `"}`,
			`{"type":"response.content_part.done","output_index":0,"content_index":0,"part":{"type":"reasoning_text","text":"` + text + `"}}`,
		}, "[]", "", text, 6, false},
		{"replayed sequence", []string{delta, delta,
			`{"type":"response.output_text.done","item_id":"msg","output_index":0,"text":"` + text + `"}`,
		}, "[]", text, "", 6, false},
	} {
		for _, mode := range []string{"native", "stream", "buffered"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				path := "/v1/chat/completions"
				stream := "true"
				if mode == "buffered" {
					stream = "false"
				}
				request := `{"model":"gpt-6.1-sol","stream":` + stream + `,"messages":[{"role":"user","content":"hello my friend"}]}`
				input := 11
				if mode == "native" {
					path, request, input = "/v1/responses", `{"model":"gpt-6.1-sol","stream":true,"input":"hello my friend"}`, 3
				}
				usage := ""
				if tc.reported {
					usage, input = `,"usage":{"input_tokens":13,"output_tokens":7}`, 13
				}
				end := `{"type":"response.completed","response":{"status":"completed","output":` + tc.output + usage + `}}`
				body := "data: " + strings.Join(tc.events, "\n\ndata: ") + "\n\ndata: " + end + "\n\n"
				r := rejectionTestRouter(t, "text/event-stream", body)
				useStreamTestTokenPricing(t)
				resp := seedanceCall(r, http.MethodPost, path, request, 1)
				payload := resp.Body.String()
				require.Equal(t, http.StatusOK, resp.Code, payload)
				var content, reasoning strings.Builder
				if mode == "buffered" {
					message := gjson.Get(payload, "choices.0.message")
					content.WriteString(message.Get("content").Str)
					reasoning.WriteString(message.Get("reasoning_content").Str)
				} else {
					completed := 0
					for _, line := range strings.Split(payload, "\n") {
						data, ok := strings.CutPrefix(line, "data: ")
						if !ok {
							continue
						}
						event := gjson.Parse(data)
						if mode == "stream" {
							content.WriteString(event.Get("choices.0.delta.content").Str)
							reasoning.WriteString(event.Get("choices.0.delta.reasoning_content").Str)
							continue
						}
						// A native done event repeats its delta as a snapshot.
						switch event.Get("type").Str {
						case "response.output_text.delta":
							content.WriteString(event.Get("delta").Str)
						case "response.reasoning_text.delta":
							reasoning.WriteString(event.Get("delta").Str)
						case "response.completed":
							completed++
							require.JSONEq(t, tc.output, event.Get("response.output").Raw)
						}
					}
					if mode == "native" {
						require.Equal(t, 1, completed)
					} else {
						require.Equal(t, 1, strings.Count(payload, "data: [DONE]"))
					}
				}
				require.Equal(t, tc.content, content.String(), payload)
				require.Equal(t, tc.reasoning, reasoning.String(), payload)
				var user model.User
				var token model.Token
				var logs []model.Log
				require.NoError(t, model.DB.First(&user, 1).Error)
				require.NoError(t, model.DB.First(&token, 1).Error)
				require.NoError(t, model.LOG_DB.Find(&logs).Error)
				require.Len(t, logs, 1)
				require.Equal(t, model.LogTypeConsume, logs[0].Type)
				require.Equal(t, !tc.reported, gjson.Get(logs[0].Other, "admin_info.local_count_tokens").Bool())
				require.Equal(t, input, logs[0].PromptTokens)
				require.Equal(t, tc.tokens, logs[0].CompletionTokens)
				charge := input + tc.tokens
				require.Equal(t, charge, logs[0].Quota)
				require.Equal(t, charge, user.UsedQuota)
				require.Equal(t, rejectionTestQuota-charge, user.Quota)
				require.Equal(t, user.Quota, token.RemainQuota)
			})
		}
	}
}

func TestReportedUsageSettlementAcrossHTTPStatus(t *testing.T) {
	const chat = `{"model":"gpt-6.1-sol","messages":[{"role":"user","content":"hello"}]}`
	const responses = `{"model":"gpt-6.1-sol","input":"hello"}`
	const failure = `{"status":"failed","error":{"code":502,"message":"busy"},"usage":{"input_tokens":12,"output_tokens":3}}`
	const details = `"usage":{"prompt_tokens":12,"completion_tokens_details":{"reasoning_tokens":700}}`
	const completed = `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` + details + `}`
	for _, tc := range []struct {
		name, request, body   string
		status, input, output int
	}{
		{"responses in-band", responses, failure, 200, 12, 3},
		{"responses HTTP error", responses, failure, 502, 0, 0},
		{"chat HTTP error", chat, `{"error":{"message":"busy"},"usage":{"prompt_tokens":12,"completion_tokens":3}}`, 502, 0, 0},
		{"typed chat rejection", chat, `{"error":{"type":"server_error","code":"503","message":"busy"},"usage":{"prompt_tokens":12,"completion_tokens":3}}`, 200, 0, 0},
		{"typed responses rejection", responses, `{"error":{"type":"server_error","code":"503","message":"busy"},"usage":{"input_tokens":12,"output_tokens":3}}`, 200, 0, 0},
		{"nested zero", responses, `{"response":{"usage":{"input_tokens":0,"output_tokens":0}},"usage":{"input_tokens":555}}`, 400, 0, 0},
		{"nested positive", responses, `{"response":{"usage":{"input_tokens":12,"output_tokens":3}},"usage":{"input_tokens":555}}`, 502, 0, 0},
		{"malformed", chat, `{"error":{"message":"busy"},"usage":{"prompt_tokens":12,"completion_tokens":"bad"}}`, 400, 0, 0},
		{"explicit zero output", chat, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":12,"completion_tokens":0,"completion_tokens_details":{"reasoning_tokens":700}}}`, 200, 12, 0},
		{"chat reasoning", chat, completed, 200, 12, 700},
		{"chat failed reasoning", chat, `{"error":{"message":"busy"},` + details + `}`, 200, 12, 700},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rejectionTestRouter(t, "application/json", tc.body)
			useStreamTestTokenPricing(t)
			var calls atomic.Int32
			service.GetHttpClient().Transport = draftChannelTestTransport(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{Request: req, StatusCode: tc.status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			path := "/v1/chat/completions"
			if tc.request == responses {
				path = "/v1/responses"
			}
			resp := seedanceCall(r, http.MethodPost, path, tc.request, 1)
			require.EqualValues(t, 1, calls.Load())
			if tc.status != 200 || tc.input+tc.output == 0 {
				require.Equal(t, tc.status, resp.Code)
				require.Contains(t, resp.Body.String(), `"error"`)
			}
			var user model.User
			var token model.Token
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.NoError(t, model.DB.First(&token, 1).Error)
			want := tc.input + tc.output
			require.Equal(t, want, user.UsedQuota)
			require.Equal(t, rejectionTestQuota-want, user.Quota)
			require.Equal(t, rejectionTestQuota-want, token.RemainQuota)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
			if want == 0 {
				require.Empty(t, logs)
				return
			}
			require.Len(t, logs, 1)
			require.Equal(t, tc.input, logs[0].PromptTokens)
			require.Equal(t, tc.output, logs[0].CompletionTokens)
		})
	}
}

func TestInterruptedStreamNeverRetriesOrFallsBack(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	err := relaycommon.WithStreamUsage(types.NewOpenAIError(errors.New("incomplete function arguments"), types.ErrorCodeBadResponse, 502), &dto.Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120})
	err = service.NormalizeViolationFeeError(err)
	require.False(t, shouldRetryWithTokenGroupPlan(c, err, 3, true))
	require.False(t, canTryFallbackModel(c, err))
}

func TestGeminiChatRetryAfterFirstFrameRejection(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{IsStream: true, DisablePing: true, RelayFormat: types.RelayFormatOpenAI, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-test"}}
	info.SetEstimatePromptTokens(99)
	const rejection = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"first upstream rejected"}}`
	for i, data := range []string{
		rejection,
		`{"modelVersion":"gemini-test","responseId":"rejected-attempt"}` + "\n\ndata: " + rejection,
		`{"candidates":[{"content":{"parts":[{"text":"backup answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"totalTokenCount":13}}`,
	} {
		info.BeginAttempt()
		usage, err := gemini.GeminiChatStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader("data: " + data + "\n\n"))})
		if i < 2 {
			require.NotNil(t, err)
			require.Nil(t, usage)
			require.False(t, c.Writer.Written())
			require.True(t, shouldRetryWithTokenGroupPlan(c, err, 1, true))
			require.True(t, canTryFallbackModel(c, err))
			continue
		}
		require.Nil(t, err)
		require.Equal(t, 13, usage.TotalTokens)
		require.Contains(t, w.Body.String(), "backup answer")
		require.NotContains(t, w.Body.String(), "first upstream rejected")
		require.NotContains(t, w.Body.String(), "rejected-attempt")
	}
}

func TestHTTPRejectionUsageNeverCommitsAttempt(t *testing.T) {
	const rejection = `{"error":{"type":"server_error","message":"overloaded"},"usage":{"prompt_tokens":400,"completion_tokens":100,"total_tokens":500}}`
	const success = `{"choices":[{"message":{"role":"assistant","content":"backup"}}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`
	for _, tc := range []struct {
		name                     string
		status, attempts, charge int
	}{
		{"backup succeeds", 200, 2, 12},
		{"both rejected", 503, 2, 0},
		{"bad request", 400, 1, 0},
		{"forbidden", 403, 2, 0},
		{"rate limited", 429, 2, 0},
		{"server error", 500, 2, 0},
		{"bad gateway", 502, 2, 0},
		{"gateway timeout", 504, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rejectionTestRouter(t, "application/json", "")
			useStreamTestTokenPricing(t)
			common.RetryTimes = 1 // restored by seedanceTestRouter
			backup := "https://backup.test"
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("retry_enabled", true).Error)
			require.NoError(t, model.DB.Create(&model.Channel{Id: 21, Name: "backup", Type: constant.ChannelTypeOpenAI, Group: "default", Models: "gpt-6.1-sol", Status: common.ChannelStatusEnabled, BaseURL: &backup, Key: "local"}).Error)
			createConfigurableResourceAbility(t, model.DB, 21, "gpt-6.1-sol", true, 0)
			var hosts []string
			service.GetHttpClient().Transport = draftChannelTestTransport(func(req *http.Request) (*http.Response, error) {
				hosts = append(hosts, req.URL.Host)
				status, body := tc.status, rejection
				if tc.status == http.StatusOK {
					if req.URL.Host == "example.test" {
						status = http.StatusServiceUnavailable
					} else {
						body = success
					}
				}
				return &http.Response{Request: req, StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			resp := seedanceCall(r, http.MethodPost, "/v1/chat/completions", `{"model":"gpt-6.1-sol","messages":[{"role":"user","content":"hello"}]}`, 1)
			require.Equal(t, []string{"example.test", "backup.test"}[:tc.attempts], hosts)
			require.Equal(t, tc.status, resp.Code, resp.Body.String())
			var user model.User
			var token model.Token
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.NoError(t, model.DB.First(&token, 1).Error)
			require.Equal(t, rejectionTestQuota-tc.charge, user.Quota)
			require.Equal(t, user.Quota, token.RemainQuota)
			require.Equal(t, tc.charge, user.UsedQuota)
			require.Equal(t, tc.charge, token.UsedQuota)
			var logs []model.Log
			var items []model.BillingUsageItem
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
			require.NoError(t, model.DB.Find(&items).Error)
			if tc.charge == 0 {
				require.Contains(t, resp.Body.String(), "overloaded")
				require.Empty(t, logs)
				require.Empty(t, items)
				return
			}
			require.Equal(t, "backup", gjson.Get(resp.Body.String(), "choices.0.message.content").String())
			require.Len(t, logs, 1)
			require.Equal(t, 21, logs[0].ChannelId)
			require.Equal(t, tc.charge, logs[0].Quota)
			require.Len(t, items, 1)
			require.Equal(t, logs[0].Id, items[0].LogId)
			require.EqualValues(t, tc.charge, items[0].SettlementAmount)
		})
	}
}

func TestHTTPRejectionUsageKeepsOnlyViolationFee(t *testing.T) {
	const body = `{"error":{"message":"Content violates usage guidelines","type":"invalid_request_error","code":"policy"},"usage":{"prompt_tokens":400,"completion_tokens":100,"total_tokens":500}}`
	r := rejectionTestRouter(t, "application/json", body)
	useStreamTestTokenPricing(t)
	service.GetHttpClient().Transport = draftChannelTestTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{Request: req, StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	resp := seedanceCall(r, http.MethodPost, "/v1/chat/completions", `{"model":"gpt-6.1-sol","messages":[{"role":"user","content":"hello"}]}`, 1)
	require.Equal(t, http.StatusBadRequest, resp.Code)
	require.Contains(t, resp.Body.String(), "violation_fee.")
	var user model.User
	var token model.Token
	var logs []model.Log
	var items []model.BillingUsageItem
	require.NoError(t, model.DB.First(&user, 1).Error)
	require.NoError(t, model.DB.First(&token, 1).Error)
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
	require.NoError(t, model.DB.Find(&items).Error)
	require.Equal(t, rejectionTestQuota-25000, user.Quota)
	require.Equal(t, user.Quota, token.RemainQuota)
	require.Len(t, logs, 1)
	require.Equal(t, 25000, logs[0].Quota)
	require.Len(t, items, 1)
	require.Equal(t, logs[0].Id, items[0].LogId)
	require.EqualValues(t, 25000, items[0].SettlementAmount)
}
