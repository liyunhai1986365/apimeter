package controller

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const responsesViaChatSettings = `{"advanced_custom":{"advanced_routes":[{"incoming_path":"/v1/responses","upstream_path":"/v1/chat/completions","converter":"openai_responses_to_openai_chat_completions"}]}}`

func TestResponsesViaChatSettlement(t *testing.T) {
	const transcript = "a visible answer with several words"
	const audioFrame = "data: " + `{"choices":[{"delta":{"audio":{"transcript":"` + transcript + `"}}}]}` + "\n\n"
	for _, tc := range []struct {
		name, body         string
		prompt, completion int
	}{
		{"late id and split name",
			"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{"}}]}}]}` + "\n\n" +
				"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"real","function":{"name":"look"}}]}}]}` + "\n\n" +
				"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"up","arguments":"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n", 3, 9},
		{"legacy function", `{"choices":[{"message":{"function_call":{"name":"lookup","arguments":"{}"}}}]}`, 3, 9},
		{"mirrored function JSON", `{"choices":[{"message":{"function_call":{"name":"lookup","arguments":"{}"},"tool_calls":[{"id":"real","function":{"name":"lookup","arguments":"{}"}}]}}]}`, 3, 9},
		{"mirrored function stream", "data: " + `{"choices":[{"delta":{"function_call":{"name":"lookup","arguments":"{}"},"tool_calls":[{"id":"real","function":{"name":"lookup","arguments":"{}"}}]}}]}` + "\n\n", 3, 9},
		{"name only in legacy JSON", `{"choices":[{"message":{"function_call":{"name":"lookup","arguments":"{}"},"tool_calls":[{"id":"real","function":{"arguments":"{}"}}]}}]}`, 3, 9},
		{"name only in legacy stream", "data: " + `{"choices":[{"delta":{"function_call":{"name":"lookup","arguments":"{}"},"tool_calls":[{"id":"real","function":{"arguments":"{}"}}]}}]}` + "\n\n", 3, 9},
		{"name only in modern stream", "data: " + `{"choices":[{"delta":{"function_call":{"arguments":"{}"},"tool_calls":[{"id":"real","function":{"name":"lookup","arguments":"{}"}}]}}]}` + "\n\n", 3, 9},
		{"empty placeholders", "data: " + `{"choices":[{"delta":{"function_call":{"arguments":" "},"tool_calls":[{"id":"real","function":{"name":"lookup","arguments":"{}"}},{"id":"placeholder"},{"function":{"name":" ","arguments":" "}}]}}]}` + "\n\n", 3, 9},
		{"cumulative name",
			"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"real","function":{"name":"look"}}]}}]}` + "\n\n" +
				"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"real","function":{"name":"lookup","arguments":"{}"}}]}}]}` + "\n\n", 3, 9},
		{"split name with partial arguments",
			"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"real","function":{"name":"look","arguments":"{"}}]}}]}` + "\n\n" +
				"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"up","arguments":"}"}}]}}]}` + "\n\n", 3, 9},
		{"sole nonzero index",
			"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":3,"id":"real","function":{"name":"lookup"}}]}}]}` + "\n\n" +
				"data: " + `{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{}"}}]}}]}` + "\n\n", 3, 9},
		{"audio missing usage", audioFrame, 3, 6},
		{"audio and partial usage", audioFrame + "data: " + `{"choices":[],"usage":{"prompt_tokens":23}}` + "\n\n", 23, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contentType, body := "application/json", tc.body
			stream := strings.HasPrefix(body, "data:")
			if stream {
				contentType, body = "text/event-stream", body+"data: [DONE]\n\n"
			}
			router := rejectionTestRouter(t, contentType, body)
			useStreamTestTokenPricing(t)
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Updates(map[string]any{
				"type": constant.ChannelTypeAdvancedCustom, "settings": responsesViaChatSettings, "setting": `{"pass_through_body_enabled":false}`,
			}).Error)
			client := service.GetHttpClient()
			transport := client.Transport
			client.Transport = draftChannelTestTransport(func(req *http.Request) (*http.Response, error) {
				require.Equal(t, "/v1/chat/completions", req.URL.Path)
				data, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.Equal(t, "hello my friend", gjson.GetBytes(data, "messages.0.content").Str)
				req.Body = io.NopCloser(strings.NewReader(string(data)))
				return transport.RoundTrip(req)
			})
			request := `{"model":"gpt-6.1-sol","input":"hello my friend"}`
			if stream {
				request = `{"model":"gpt-6.1-sol","input":"hello my friend","stream":true}`
			}
			resp := seedanceCall(router, http.MethodPost, "/v1/responses", request, 1)
			require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
			response := gjson.Parse(resp.Body.String())
			if stream {
				for _, line := range strings.Split(resp.Body.String(), "\n") {
					if frame, ok := strings.CutPrefix(line, "data: "); ok && gjson.Get(frame, "type").Str == "response.completed" {
						response = gjson.Get(frame, "response")
					} else if ok && gjson.Get(frame, "item.type").Str == "function_call" {
						require.Equal(t, "lookup", gjson.Get(frame, "item.name").Str)
					}
				}
			}
			require.Len(t, response.Get("output").Array(), 1, resp.Body.String())
			item := response.Get("output.0")
			if !strings.HasPrefix(tc.body, audioFrame) {
				require.Equal(t, "function_call", item.Get("type").Str)
				require.Equal(t, "lookup", item.Get("name").Str)
				require.Equal(t, "{}", item.Get("arguments").Str)
				require.NotEmpty(t, item.Get("call_id").Str)
				if stream || strings.Contains(tc.body, `"id":"real"`) {
					require.Equal(t, "real", item.Get("call_id").Str)
				}
			} else {
				require.Equal(t, "message", item.Get("type").Str)
				require.Equal(t, transcript, item.Get("content.0.text").Str)
			}
			require.Equal(t, tc.prompt, int(response.Get("usage.input_tokens").Int()))
			require.Equal(t, tc.completion, int(response.Get("usage.output_tokens").Int()))
			charge := tc.prompt + tc.completion
			var user model.User
			var token model.Token
			var logs []model.Log
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.NoError(t, model.DB.First(&token, 1).Error)
			require.NoError(t, model.LOG_DB.Where("request_id = ?", resp.Header().Get(common.RequestIdKey)).Find(&logs).Error)
			require.Len(t, logs, 1)
			require.Equal(t, model.LogTypeConsume, logs[0].Type)
			require.Equal(t, tc.prompt, logs[0].PromptTokens)
			require.Equal(t, tc.completion, logs[0].CompletionTokens)
			require.Equal(t, charge, logs[0].Quota)
			require.Equal(t, charge, user.UsedQuota)
			require.Equal(t, rejectionTestQuota-charge, user.Quota)
			require.Equal(t, user.Quota, token.RemainQuota)
		})
	}
}

func TestResponsesViaChatInterruptedSettlement(t *testing.T) {
	const start = "data: " + `{"choices":[{"delta":{"content":[{"type":"text","text":"a visible answer with several words"}]}}]}` + "\n\n"
	const nameless = "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"orphan","function":{"arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	for _, tc := range []struct {
		name, tail string
		charge     int
	}{
		{"malformed after delivery", "data: {broken\n\n", 9},
		{"nameless tool after delivery", nameless + "data: [DONE]\n\n", 9},
		{"nameless tool and reported input", nameless + "data: " + `{"choices":[],"usage":{"prompt_tokens":23}}` + "\n\ndata: [DONE]\n\n", 29},
		{"nameless tool and reported zero", nameless + "data: " + `{"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}` + "\n\ndata: [DONE]\n\n", 0},
		{"nameless legacy tool", "data: " + `{"choices":[{"delta":{"function_call":{"arguments":"{}"}}}]}` + "\n\ndata: [DONE]\n\n", 9},
		{"reported partial", "data: " + `{"choices":[],"usage":{"prompt_tokens":23}}` + "\n\ndata: {broken\n\n", 29},
		{"reported zero", "data: " + `{"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}` + "\n\ndata: {broken\n\n", 0},
		{"explicit rejection", "data: " + `{"error":{"message":"rejected","code":429}}` + "\n\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := rejectionTestRouter(t, "text/event-stream", start+tc.tail)
			useStreamTestTokenPricing(t)
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Updates(map[string]any{
				"type": constant.ChannelTypeAdvancedCustom, "settings": responsesViaChatSettings, "setting": `{"pass_through_body_enabled":false}`,
			}).Error)
			resp := seedanceCall(router, http.MethodPost, "/v1/responses", `{"model":"gpt-6.1-sol","input":"hello my friend","stream":true}`, 1)
			require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
			require.Contains(t, resp.Body.String(), "a visible answer with several words")
			require.Equal(t, 1, strings.Count(resp.Body.String(), "event: response.failed"))
			require.NotContains(t, resp.Body.String(), "event: response.completed")
			require.NotContains(t, resp.Body.String(), "orphan")
			for _, line := range strings.Split(resp.Body.String(), "\n") {
				if frame, ok := strings.CutPrefix(line, "data: "); ok && gjson.Get(frame, "type").Str == "response.failed" {
					require.Equal(t, "failed", gjson.Get(frame, "response.status").Str)
					require.EqualValues(t, tc.charge, gjson.Get(frame, "response.usage.total_tokens").Int())
					require.Len(t, gjson.Get(frame, "response.output").Array(), 1)
				}
			}
			var user model.User
			var token model.Token
			var logs []model.Log
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.NoError(t, model.DB.First(&token, 1).Error)
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
			require.Equal(t, tc.charge, user.UsedQuota)
			require.Equal(t, rejectionTestQuota-tc.charge, user.Quota)
			require.Equal(t, user.Quota, token.RemainQuota)
			if tc.charge > 0 {
				require.Len(t, logs, 1)
				require.Equal(t, tc.charge, logs[0].Quota)
				require.Equal(t, "error", gjson.Get(logs[0].Other, "stream_status.status").Str)
			} else {
				require.Empty(t, logs)
			}
		})
	}
}

func TestResponsesViaChatMissingNameBeforeDelivery(t *testing.T) {
	const tool = `"tool_calls":[{"index":0,"id":"orphan","function":{"arguments":"{}"}}]`
	for _, tc := range []struct{ name, contentType, body string }{
		{"tool only", "text/event-stream", "data: " + `{"choices":[{"delta":{` + tool + `}}]}` + "\n\ndata: [DONE]\n\n"},
		{"JSON with undelivered text", "application/json", `{"choices":[{"message":{"content":"unpublished",` + tool + `}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := rejectionTestRouter(t, tc.contentType, tc.body)
			useStreamTestTokenPricing(t)
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Updates(map[string]any{
				"type": constant.ChannelTypeAdvancedCustom, "settings": responsesViaChatSettings, "setting": `{"pass_through_body_enabled":false}`,
			}).Error)
			request := `{"model":"gpt-6.1-sol","input":"hello my friend"}`
			if tc.contentType == "text/event-stream" {
				request = `{"model":"gpt-6.1-sol","input":"hello my friend","stream":true}`
			}
			resp := seedanceCall(router, http.MethodPost, "/v1/responses", request, 1)
			require.Equal(t, http.StatusBadGateway, resp.Code, resp.Body.String())
			require.NotContains(t, resp.Body.String(), "event:")
			require.NotContains(t, resp.Body.String(), "unpublished")
			var user model.User
			var token model.Token
			var count int64
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.NoError(t, model.DB.First(&token, 1).Error)
			require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("type = ?", model.LogTypeConsume).Count(&count).Error)
			require.Zero(t, count)
			require.Zero(t, user.UsedQuota)
			require.Equal(t, rejectionTestQuota, user.Quota)
			require.Equal(t, user.Quota, token.RemainQuota)
		})
	}
}
