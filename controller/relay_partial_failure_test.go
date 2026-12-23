package controller

import (
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestPartialSSEFailureSettlement(t *testing.T) {
	const chat = `{"model":"gpt-6.1-sol","stream":true,"messages":[{"role":"user","content":"hello my friend"}]}`
	const responses = `{"model":"gpt-6.1-sol","stream":true,"input":"hello my friend"}`
	const text = "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"ok"}}]}` + "\n\n"
	const delta = "data: " + `{"type":"response.output_text.delta","delta":"ok"}` + "\n\n"
	const reject = `"error":{"type":"upstream","code":"503","message":"stop"}`
	const zero = `"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`
	const reported = `"usage":{"prompt_tokens":400,"completion_tokens":100,"total_tokens":500}`
	for _, tc := range []struct {
		name, request, first, last string
		input, output              int
	}{
		{"177 reported", chat, text, `{` + reject + `,` + reported + `}`, 400, 100},
		{"178 missing", chat, text, `{` + reject + `}`, 11, 2},
		{"179 EOF", chat, text, "", 11, 2},
		{"normal DONE", chat, text + "data: [DONE]\n\n", "", 11, 1},
		{"normal finish reason", chat, text + "data: " + `{"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n", "", 11, 1},
		{"EOF with report", chat, text + "data: {" + reported + "}\n\n", "", 400, 100},
		{"EOF explicit zero", chat, text + "data: {" + zero + "}\n\n", "", 0, 0},
		{"203 missing", responses, delta, `{"type":"response.failed","response":{` + reject + `}}`, 3, 1},
		{"chat explicit zero", chat, text, `{` + reject + `,` + zero + `}`, 0, 0},
		{"responses explicit zero", responses, delta, `{"type":"response.failed","response":{` + reject + `,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}`, 0, 0},
		{"earlier snapshot", chat, text + "data: {" + reported + "}\n\n", `{` + reject + `}`, 400, 100},
		{"responses reasoning only", responses, "data: " + `{"type":"response.reasoning_text.delta","delta":"hidden"}` + "\n\n", `{"type":"response.failed","response":{` + reject + `}}`, 0, 0},
		{"responses mixed", responses, delta + "data: " + `{"type":"response.reasoning_text.delta","delta":"hidden"}` + "\n\n", `{"type":"response.failed","response":{` + reject + `}}`, 3, 1},
		{"responses metadata only", responses, "data: {\"type\":\"response.created\",\"response\":{}}\n\n", `{"type":"response.failed","response":{` + reject + `}}`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.first
			if tc.last != "" {
				body += "data: " + tc.last + "\n\n"
			}
			r := rejectionTestRouter(t, "text/event-stream", body)
			useStreamTestTokenPricing(t)
			path := "/v1/chat/completions"
			if tc.request == responses {
				path = "/v1/responses"
			}
			resp := seedanceCall(r, http.MethodPost, path, tc.request, 1)
			require.Equal(t, 200, resp.Code, resp.Body.String())
			got := resp.Body.String()
			if tc.last != "" {
				require.Equal(t, 1, strings.Count(got, `"message":"stop"`))
			}
			if tc.request == chat {
				require.Equal(t, 1, strings.Count(got, "[DONE]"))
				if tc.input > 0 || tc.last == "" {
					frames := strings.Split(strings.TrimSuffix(got, "\n\n"), "\n\n")
					require.Equal(t, 1, strings.Count(got, `"usage":`), got)
					require.GreaterOrEqual(t, len(frames), 2)
					tail := strings.TrimPrefix(frames[len(frames)-2], "data: ")
					require.EqualValues(t, tc.input, gjson.Get(tail, "usage.prompt_tokens").Int())
					require.EqualValues(t, tc.output, gjson.Get(tail, "usage.completion_tokens").Int())
				}
			} else {
				require.Contains(t, got, "event: response.failed\ndata: "+tc.last+"\n\n")
				require.NotContains(t, got, "[DONE]")
			}
			var user model.User
			var token model.Token
			var logs []model.Log
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.NoError(t, model.DB.First(&token, 1).Error)
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
			require.Equal(t, rejectionTestQuota-tc.input-tc.output, user.Quota)
			require.Equal(t, user.Quota, token.RemainQuota)
			if tc.last != "" && tc.input+tc.output == 0 {
				require.Empty(t, logs)
				return
			}
			require.Len(t, logs, 1)
			require.Equal(t, tc.input+tc.output, logs[0].Quota)
			require.Equal(t, tc.input, logs[0].PromptTokens)
			require.Equal(t, tc.output, logs[0].CompletionTokens)
		})
	}
}
