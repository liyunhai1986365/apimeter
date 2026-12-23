package controller

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// A transport-level failure invites a second billable request from clients
// that retry 5xx. A protocol-level failure must still be recorded as failed.
func TestBilledInBandFailureWireFormat(t *testing.T) {
	const chatUsage = `"usage":{"prompt_tokens":400,"completion_tokens":100,"total_tokens":500}`
	const responseUsage = `"usage":{"input_tokens":400,"output_tokens":100,"total_tokens":500}`
	const untyped = `"error":{"message":"busy","code":503}`
	const typed = `"error":{"type":"upstream","message":"busy","code":"503"}`
	const failed = `"status":"failed"`
	const event = `"type":"error","code":503,"message":"busy"`
	const nested = `{"type":"response.failed","response":{` + typed + `,` + responseUsage + `}}`
	for _, tc := range []struct {
		name, protocol, frame string
		input, output         int
	}{
		{"175", "chat stream", `{` + typed + `,` + chatUsage + `}`, 400, 100},
		{"200", "responses stream", nested, 400, 100},
		{"260", "chat", `{` + untyped + `,` + chatUsage + `}`, 400, 100},
		{"264", "chat", `{` + failed + `,` + responseUsage + `}`, 500, 0},
		{"265", "chat", `{` + event + `,` + responseUsage + `}`, 500, 0},
		{"266", "responses", `{` + untyped + `,` + responseUsage + `}`, 400, 100},
		{"270", "responses", `{` + failed + `,` + responseUsage + `}`, 400, 100},
		{"271", "responses", `{` + event + `,` + responseUsage + `}`, 400, 100},
		{"272", "chat stream", `{` + untyped + `,` + chatUsage + `}`, 400, 100},
		{"274", "chat stream", `{"type":"response.failed",` + typed + `,` + responseUsage + `}`, 500, 0},
		{"275", "chat stream", `{"error":"busy",` + chatUsage + `}`, 400, 100},
		{"276", "chat stream", `{` + failed + `,` + responseUsage + `}`, 500, 0},
		{"277", "chat stream", `{` + event + `,` + responseUsage + `}`, 500, 0},
		{"279", "responses stream", strings.Replace(nested, "upstream", "server_error", 1), 400, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := strings.HasSuffix(tc.protocol, " stream")
			chat := strings.HasPrefix(tc.protocol, "chat")
			contentType, body := "application/json", tc.frame
			path, request := "/v1/responses", `{"model":"gpt-6.1-sol","input":"hello"`
			if chat {
				path, request = "/v1/chat/completions", `{"model":"gpt-6.1-sol","messages":[{"role":"user","content":"hello"}]`
			}
			if stream {
				contentType, body = "text/event-stream", "data: "+tc.frame+"\n\n"
				request += `,"stream":true`
			}
			r := rejectionTestRouter(t, contentType, body)
			useStreamTestTokenPricing(t)
			var calls atomic.Int32
			service.GetHttpClient().Transport = draftChannelTestTransport(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{Request: req, StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			resp := seedanceCall(r, http.MethodPost, path, request+"}", 1)
			require.EqualValues(t, 1, calls.Load())
			require.Equal(t, 200, resp.Code, resp.Body.String())
			require.Contains(t, resp.Header().Get("Content-Type"), contentType)
			got := resp.Body.String()
			if !chat {
				if stream {
					require.Equal(t, "event: response.failed\n"+body, got)
				} else {
					require.JSONEq(t, body, got)
				}
			} else {
				public := got
				if stream {
					frames := strings.Split(strings.TrimSuffix(got, "\n\n"), "\n\n")
					require.Len(t, frames, 3)
					require.Equal(t, "data: [DONE]", frames[2])
					require.JSONEq(t, tc.frame[:strings.Index(tc.frame, `,"usage":`)]+"}", strings.TrimPrefix(frames[0], "data: "))
					public = strings.TrimPrefix(frames[1], "data: ")
					require.Equal(t, "chat.completion.chunk", gjson.Get(public, "object").Str)
					require.Equal(t, "[]", gjson.Get(public, "choices").Raw)
				} else {
					for _, key := range []string{"type", "error", "status", "message", "code"} {
						require.Equal(t, gjson.Get(tc.frame, key).Raw, gjson.Get(got, key).Raw)
					}
				}
				require.Equal(t, "gpt-6.1-sol", gjson.Get(public, "model").Str)
				require.EqualValues(t, tc.input, gjson.Get(public, "usage.prompt_tokens").Int())
				require.EqualValues(t, tc.output, gjson.Get(public, "usage.completion_tokens").Int())
				if tc.output == 0 {
					require.EqualValues(t, 400, gjson.Get(public, "usage.input_tokens").Int())
				}
			}
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
			require.Len(t, logs, 1)
			require.Equal(t, tc.input, logs[0].PromptTokens)
			require.Equal(t, tc.output, logs[0].CompletionTokens)
			var user model.User
			var token model.Token
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.NoError(t, model.DB.First(&token, 1).Error)
			require.Equal(t, rejectionTestQuota-500, user.Quota)
			require.Equal(t, user.Quota, token.RemainQuota)
			var failures int64
			require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("type = ?", model.LogTypeError).Count(&failures).Error)
			require.EqualValues(t, 1, failures)
		})
	}
}
