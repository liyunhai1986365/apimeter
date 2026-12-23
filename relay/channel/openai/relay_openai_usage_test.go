package openai

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestChatToolBillingReconcilesCompatibleFrames(t *testing.T) {
	for _, tc := range []struct {
		name   string
		deltas []string
		count  int
	}{
		{"modern and legacy mirrors", []string{
			`{"function_call":{"name":"lookup","arguments":"{"},"tool_calls":[{"id":"a","function":{"name":"lookup","arguments":"{}"}}]}`,
			`{"function_call":{"arguments":"}"}}`,
		}, 1},
		{"split arguments without index", []string{
			`{"tool_calls":[{"index":3,"id":"a","function":{"name":"look"}}]}`,
			`{"tool_calls":[{"function":{"name":"lookup","arguments":"{}"}}]}`,
		}, 1},
		{"separate calls", []string{
			`{"tool_calls":[{"id":"a","function":{"name":"lookup","arguments":"{}"}},{"id":"b","function":{"name":"lookup","arguments":"{}"}}]}`,
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out chatStreamOutput
			for _, delta := range tc.deltas {
				chatChoicePayload(gjson.Parse(`{"delta":`+delta+`}`), &out)
			}
			text, count := out.billingText()
			require.Equal(t, tc.count, count)
			require.Equal(t, strings.Repeat("lookup{}", tc.count), text)
		})
	}
}

func TestChatToolUsageAcrossFrameLayouts(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	choice := func(index int, tools string) string {
		return fmt.Sprintf(`{"choices":[{"index":%d,"delta":{"tool_calls":[%s]}}]}`, index, tools)
	}
	const weather = `{"index":0,"id":"id0","function":{"name":"weather","arguments":"{}"}}`
	const clock = `{"index":1,"id":"id1","function":{"name":"clock","arguments":"{}"}}`
	for name, frames := range map[string][]string{
		"together": {choice(0, weather+","+clock)},
		"split":    {choice(0, weather), choice(0, clock)},
		"multiple choices": {
			choice(0, weather), choice(1, strings.Replace(clock, `"index":1`, `"index":0`, 1)),
		},
		"missing indexes": {
			choice(0, `{"id":"id0","function":{"name":"weather"}}`),
			choice(0, `{"id":"id1","function":{"name":"clock"}}`),
			choice(0, `{"id":"id1","function":{"arguments":"{}"}}`),
			choice(0, `{"id":"id0","function":{"arguments":"{}"}}`),
		},
		"interleaved": {
			choice(0, `{"index":0,"id":"id0","function":{"name":"weather","arguments":"{"}}`),
			choice(0, clock),
			choice(0, `{"index":0,"function":{"arguments":"}"}}`),
		},
		"deferred IDs": {
			choice(0, `{"index":0,"id":"id0"}`),
			choice(0, `{"index":1,"id":"id1"}`),
			choice(0, `{"index":0,"function":{"name":"weather","arguments":"{}"}},{"index":1,"function":{"name":"clock","arguments":"{}"}}`),
		},
	} {
		t.Run(name, func(t *testing.T) {
			body := "data: " + strings.Join(frames, "\n\ndata: ") + "\n\ndata: [DONE]\n\n"
			c, w, resp, info := newResponsesChatTestContext(t, body, true)
			info.RelayMode = relayconstant.RelayModeChatCompletions
			info.SetEstimatePromptTokens(11)
			u, failure := OaiStreamHandler(c, info, resp)
			require.Nil(t, failure)
			want := service.CountTextToken("weather{}clock{}", info.UpstreamModelName) + 2*7
			require.Equal(t, want, u.CompletionTokens)
			require.Equal(t, 11+want, u.TotalTokens)
			for _, id := range []string{"id0", "id1"} {
				require.Contains(t, w.Body.String(), `"id":"`+id+`"`)
			}

			c, w, resp, info = newResponsesChatTestContext(t, body, true)
			info.RelayFormat = types.RelayFormatOpenAIResponses
			_, failure = OaiChatToResponsesStreamHandler(c, info, resp)
			require.Nil(t, failure)
			var output gjson.Result
			for _, line := range strings.Split(w.Body.String(), "\n") {
				if frame, ok := strings.CutPrefix(line, "data: "); ok && gjson.Get(frame, "type").Str == "response.completed" {
					output = gjson.Get(frame, "response.output")
				}
			}
			require.Len(t, output.Array(), 2, w.Body.String())
			for i, tool := range output.Array() {
				require.Equal(t, fmt.Sprintf("id%d", i), tool.Get("call_id").Str)
				require.Equal(t, []string{"weather", "clock"}[i], tool.Get("name").Str)
				require.Equal(t, "{}", tool.Get("arguments").Str)
			}
		})
	}
}

func TestChatBlankMediaAndToolControls(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	for name, handler := range map[string]func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError){
		"chat": OaiStreamHandler, "responses": OaiChatToResponsesStreamHandler,
	} {
		for _, delta := range []string{
			`{"audio":{"data":"  \n\t"}}`,
			`{"tool_calls":[{"id":"call","function":{"name":"   "}}]}`,
			`{"function_call":{"name":"  \t"}}`,
			`{"tool_calls":[{"index":0,"function":{"arguments":"   "}}]}`,
		} {
			t.Run(name+"/"+delta, func(t *testing.T) {
				body := "data: " + `{"choices":[{"delta":` + delta + `}]}` + "\n\n"
				c, w, resp, info := newResponsesChatTestContext(t, body, true)
				info.RelayMode = relayconstant.RelayModeChatCompletions
				info.SetEstimatePromptTokens(11)
				u, failure := handler(c, info, resp)
				require.NotNil(t, failure)
				require.Equal(t, http.StatusBadGateway, failure.StatusCode)
				require.Nil(t, u)
				require.Empty(t, w.Body.String())
			})
		}
	}
}

func TestChatJSONAndSSEUsageParity(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	const tool = `{"tool_calls":[{"id":"real","type":"function","function":{"name":"weather","arguments":"{}"}}]}`
	for _, tc := range []struct {
		name, message, report, text string
		tools                       int
	}{
		{"text", `{"content":"hello"}`, "", "hello", 0},
		{"refusal", `{"refusal":"can not answer"}`, "", "can not answer", 0},
		{"reasoning", `{"reasoning_content":"clear visible thought"}`, "", "clear visible thought", 0},
		{"audio", `{"audio":{"transcript":"a visible speech"}}`, "", "a visible speech", 0},
		{"legacy", `{"function_call":{"name":"weather","arguments":"{}"}}`, "", "weather{}", 1},
		{"partial", tool, `,"usage":{"prompt_tokens":11}`, "weather{}", 1},
		{"reported zero", tool, `,"usage":{"prompt_tokens":11,"completion_tokens":0}`, "", 0},
		{"inferred zero", tool, `,"usage":{"prompt_tokens":11,"total_tokens":11}`, "", 0},
	} {
		for _, route := range []struct {
			name            string
			stream, convert bool
			handler         func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
		}{
			{"chat", false, false, OpenaiHandler}, {"chat stream", true, false, OaiStreamHandler},
			{"responses", false, true, OaiChatToResponsesHandler}, {"responses stream", true, true, OaiChatToResponsesStreamHandler},
		} {
			t.Run(tc.name+"/"+route.name, func(t *testing.T) {
				body := `{"choices":[{"index":0,"message":` + tc.message + `}]` + tc.report + `}`
				if route.stream {
					body = "data: " + strings.Replace(body, `"message":`, `"delta":`, 1) + "\n\ndata: [DONE]\n\n"
				}
				c, w, resp, info := newResponsesChatTestContext(t, body, route.stream)
				info.RelayMode = relayconstant.RelayModeChatCompletions
				if route.convert {
					info.RelayMode = relayconstant.RelayModeResponses
					info.RelayFormat = types.RelayFormatOpenAIResponses
				}
				info.SetEstimatePromptTokens(11)
				u, failure := route.handler(c, info, resp)
				require.Nil(t, failure)
				want := service.CountTextToken(tc.text, info.UpstreamModelName) + tc.tools*7
				require.Equal(t, [3]int{11, want, 11 + want}, [3]int{u.PromptTokens, u.CompletionTokens, u.TotalTokens})
				require.Equal(t, tc.text != "", common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
				var wire gjson.Result
				for _, line := range strings.Split(w.Body.String(), "\n") {
					frame := gjson.Parse(strings.TrimPrefix(line, "data: "))
					if route.convert && route.stream {
						frame = frame.Get("response")
					}
					if raw := frame.Get("usage"); raw.IsObject() {
						wire = raw
					}
				}
				require.EqualValues(t, 11+want, wire.Get("total_tokens").Int(), w.Body.String())
			})
		}
	}
}

func TestChatConversionWithoutDeliverableOutput(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	for _, stream := range []bool{false, true} {
		for _, total := range []bool{false, true} {
			message := `{"audio":{"data":"Zm9v"}}`
			suffix := ""
			if total {
				message = `{"content":"hello"}`
				suffix = `,"usage":{"total_tokens":0}`
			}
			body := `{"choices":[{"message":` + message + `}]` + suffix + `}`
			handler := OaiChatToResponsesHandler
			if stream {
				handler = OaiChatToResponsesStreamHandler
				body = "data: " + strings.Replace(body, `"message":`, `"delta":`, 1) + "\n\ndata: [DONE]\n\n"
			}
			c, w, resp, info := newResponsesChatTestContext(t, body, stream)
			info.RelayMode = relayconstant.RelayModeResponses
			info.RelayFormat = types.RelayFormatOpenAIResponses
			info.SetEstimatePromptTokens(11)
			u, failure := handler(c, info, resp)
			require.False(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
			if total {
				require.Nil(t, failure)
				require.Zero(t, u.TotalTokens)
				require.Contains(t, w.Body.String(), "hello")
			} else {
				require.Nil(t, u)
				require.NotNil(t, failure)
				require.Equal(t, http.StatusBadGateway, failure.StatusCode)
				require.Empty(t, w.Body.String())
			}
		}
	}
}

func TestChatJSONEmptyResponsePolicy(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		mode       int
		legacy     bool
		want       int
	}{
		{"empty", `{"choices":[]}`, relayconstant.RelayModeChatCompletions, false, -1},
		{"empty body", `{}`, relayconstant.RelayModeChatCompletions, false, -1},
		{"blank tool", `{"choices":[{"message":{"tool_calls":[{"function":{"arguments":" "}}]}}]}`, relayconstant.RelayModeChatCompletions, false, -1},
		{"legacy", `{"choices":[]}`, relayconstant.RelayModeChatCompletions, true, 11},
		{"free", `{"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}`, relayconstant.RelayModeChatCompletions, false, 0},
		{"image", `{"choices":[{"message":{"images":[{"image_url":{"url":"https://example.test/image"}}]}}]}`, relayconstant.RelayModeChatCompletions, false, 11},
		{"embedding", `{"data":[{"embedding":[0.2]}]}`, relayconstant.RelayModeEmbeddings, false, 11},
		{"moderation", `{"results":[{"flagged":false}]}`, relayconstant.RelayModeModerations, false, 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, tc.body, false)
			info.RelayMode = tc.mode
			info.SetEstimatePromptTokens(11)
			if tc.legacy {
				info.ChannelSetting.NoChargeEmptyFailure = common.GetPointer(false)
			}
			u, failure := OpenaiHandler(c, info, resp)
			if tc.want < 0 {
				require.Nil(t, u)
				require.NotNil(t, failure)
				require.Equal(t, http.StatusBadGateway, failure.StatusCode)
				require.Empty(t, w.Body.String())
				require.False(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
				return
			}
			require.Nil(t, failure)
			require.Equal(t, tc.want, u.TotalTokens)
		})
	}
}

func TestChatToolFragmentsRespectMetadataAndUsage(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	const control = "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"repeat"}]}}]}` + "\n\n"
	const fragment = "data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"lookup","arguments":"{\"city\":\"New"}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":" "}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"York\"}"}}]}}]}` + "\n\n"
	for _, reported := range []bool{false, true} {
		body := control + control + fragment
		if reported {
			body += "data: " + `{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":0}}` + "\n\n"
		}
		c, w, resp, info := newResponsesChatTestContext(t, body+"data: [DONE]\n\n", true)
		info.RelayMode = relayconstant.RelayModeChatCompletions
		info.SetEstimatePromptTokens(11)
		u, failure := OaiStreamHandler(c, info, resp)
		require.Nil(t, failure)
		require.Equal(t, 1, strings.Count(w.Body.String(), `"id":"repeat"`))
		require.Contains(t, w.Body.String(), `"arguments":" "`)
		if reported {
			require.Zero(t, u.CompletionTokens)
		} else {
			require.Equal(t, service.CountTextToken(`lookup{"city":"New York"}`, info.UpstreamModelName)+7, u.CompletionTokens)
		}
		require.Equal(t, 11+u.CompletionTokens, u.TotalTokens)
	}
}

func TestImageCacheHintsRespectUsage(t *testing.T) {
	for _, tc := range []struct {
		name, report string
		want         int
	}{
		{"zero input", `{"input_tokens":0,"output_tokens":20}`, 0},
		{"zero cache", `{"input_tokens":10,"input_tokens_details":{"cached_tokens":0}}`, 0},
		{"zero cache alias", `{"input_tokens":10,"prompt_tokens_details":{"cached_tokens":0}}`, 0},
		{"valid hint", `{"input_tokens":10,"input_tokens_details":{"text_tokens":10}}`, 7},
		{"excess hint", `{"input_tokens":3}`, 3},
		{"native cache", `{"input_tokens":10,"input_tokens_details":{"cached_tokens":4}}`, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI}}
			body := []byte(`{"timings":{"cache_n":7},"data":[{"b64_json":"cG5n"}],"usage":` + tc.report + `}`)
			usage, failure := OpenaiImageResponseUsage(info, body, http.StatusOK)
			require.Nil(t, failure)
			require.Equal(t, tc.want, usage.PromptTokensDetails.CachedTokens)
			if usage.InputTokensDetails != nil {
				require.Equal(t, tc.want, usage.InputTokensDetails.CachedTokens)
			}
		})
	}
}

func TestChatComplementaryUsageAcrossConversions(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const input = `"prompt_tokens":12,"input_tokens":99,"prompt_tokens_details":{"cached_tokens":4},"input_tokens_details":{"image_tokens":7}`
	const output = `"output_tokens":15,"completion_tokens_details":{"reasoning_tokens":1,"audio_tokens":0},"output_tokens_details":{"image_tokens":10,"audio_tokens":3}`
	for _, tc := range []struct {
		name    string
		stream  bool
		handler func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
	}{
		{"chat", false, OpenaiHandler}, {"responses", false, OaiChatToResponsesHandler},
		{"chat stream", true, OaiStreamHandler}, {"responses stream", true, OaiChatToResponsesStreamHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"choices":[],"usage":{` + input + "," + output + `}}`
			if tc.stream {
				body = `data: {"choices":[],"usage":{` + input + `}}` + "\n\n" +
					`data: {"choices":[],"usage":{` + output + `}}` + "\n\n" +
					`data: {"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}` + "\n\ndata: [DONE]\n\n"
			}
			c, w, resp, info := newResponsesChatTestContext(t, body, tc.stream)
			usage, failure := tc.handler(c, info, resp)
			require.Nil(t, failure)
			require.NotNil(t, usage)
			require.Equal(t, 27, usage.TotalTokens)
			require.Equal(t, 12, usage.PromptTokens)
			require.Equal(t, 15, usage.CompletionTokens)
			require.Equal(t, 4, usage.PromptTokensDetails.CachedTokens)
			require.Equal(t, 7, usage.PromptTokensDetails.ImageTokens)
			require.Equal(t, 1, usage.CompletionTokenDetails.ReasoningTokens)
			require.Equal(t, 10, usage.CompletionTokenDetails.ImageTokens)
			require.Zero(t, usage.CompletionTokenDetails.AudioTokens)
			require.Contains(t, w.Body.String(), `"image_tokens":7`)
			require.Contains(t, w.Body.String(), `"image_tokens":10`)
		})
	}
}

func TestChatReportedDetailsBoundStreamUsage(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	for _, route := range []struct {
		name    string
		handler func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
	}{
		{"chat", OaiStreamHandler}, {"responses", OaiChatToResponsesStreamHandler},
	} {
		t.Run(route.name, func(t *testing.T) {
			body := `data: {"choices":[{"index":0,"delta":{"content":"ok"}}]}` + "\n\n" +
				`data: {"choices":[],"usage":{"prompt_tokens":12,"completion_tokens_details":{"reasoning_tokens":700}}}` + "\n\ndata: [DONE]\n\n"
			c, _, resp, info := newResponsesChatTestContext(t, body, true)
			usage, failure := route.handler(c, info, resp)
			require.Nil(t, failure)
			require.NotNil(t, usage)
			require.Equal(t, 700, usage.CompletionTokens)
			require.Equal(t, 712, usage.TotalTokens)
		})
	}
}

func TestConversionFailureUsesOnlyConfirmedReport(t *testing.T) {
	for _, route := range []struct {
		name, invalidField string
		handler            func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
	}{
		{"chat", `"choices":"invalid"`, OpenaiHandler},
		{"chat to responses", `"choices":"invalid"`, OaiChatToResponsesHandler},
		{"responses", `"output":"invalid"`, OaiResponsesHandler},
		{"responses to chat", `"output":"invalid"`, OaiResponsesToChatHandler},
	} {
		for _, tc := range []struct {
			name, suffix string
			billable     bool
		}{
			{"reported", `,"usage":{"input_tokens":17}}`, true},
			{"absent", `}`, false},
			{"truncated", `,"usage":{"input_tokens":17}`, false},
		} {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				c, w, resp, info := newResponsesChatTestContext(t, "{"+route.invalidField+tc.suffix, false)
				info.SetEstimatePromptTokens(500)
				usage, failure := route.handler(c, info, resp)
				require.NotNil(t, failure)
				require.Empty(t, w.Body.String())
				require.Equal(t, tc.billable, types.IsSkipRetryError(failure))
				if tc.billable {
					require.NotNil(t, usage)
					require.Equal(t, 17, usage.PromptTokens)
					require.Equal(t, 17, usage.TotalTokens)
				} else {
					require.Nil(t, usage)
				}
			})
		}
	}
}

func TestChatFailuresAcrossProtocols(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	for _, route := range []struct {
		name   string
		stream bool
		handle func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
	}{
		{"chat", false, OpenaiHandler}, {"responses", false, OaiChatToResponsesHandler},
		{"chat stream", true, OaiStreamHandler}, {"responses stream", true, OaiChatToResponsesStreamHandler},
	} {
		// Only the native Chat stream settled a typed error frame's own
		// Chat counters. JSON and the Responses conversion rejected it.
		nativeStream := route.name == "chat stream"
		for _, tc := range []struct {
			name, body string
			billable   bool
		}{
			{"rejected", `{"error":{"message":"busy","code":429}}`, false},
			{"zero overrides timing", `{"error":{"message":"busy","code":429},"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":0}},"timings":{"cache_n":99}}`, false},
			{"zero overrides cache alias", `{"error":{"message":"busy","code":429},"usage":{"prompt_tokens":0,"completion_tokens":0,"prompt_cache_hit_tokens":99}}`, false},
			{"reported", `{"error":{"type":"rate_limit_exceeded","message":"busy","code":429},"usage":{"prompt_tokens":12,"total_tokens":15}}`, nativeStream},
			{"native usage", `{"error":{"message":"busy","code":429},"usage":{"prompt_tokens":12,"total_tokens":15}}`, true},
			{"nested", `{"type":"response.failed","response":{"error":{"code":429,"message":"busy"},"usage":{"input_tokens":12,"output_tokens":3,"prompt_tokens":0,"completion_tokens":0}}}`, false},
			{"nested explicit zero", `{"type":"response.failed","response":{"error":{"code":429,"message":"busy"},"usage":{"input_tokens":0,"output_tokens":0,"prompt_tokens":12,"completion_tokens":3}}}`, false},
			{"nested zero overrides envelope", `{"type":"response.failed","response":{"error":{"code":429,"message":"busy"},"usage":{"input_tokens":0,"output_tokens":0}},"usage":{"input_tokens":999,"output_tokens":1}}`, false},
			{"nested zero overrides cache hint", `{"type":"response.failed","response":{"error":{"code":429,"message":"busy"},"usage":{"input_tokens":0,"output_tokens":0}},"timings":{"cache_n":99}}`, false},
			{"nested omits envelope details", `{"type":"response.failed","response":{"error":{"code":429,"message":"busy"},"usage":{"input_tokens":12,"output_tokens":3}},"usage":{"input_tokens":999,"input_tokens_details":{"cached_tokens":990}}}`, false},
			{"nested null uses envelope", `{"type":"response.failed","response":{"error":{"code":429,"message":"busy"},"usage":null},"usage":{"input_tokens":12,"output_tokens":3}}`, false},
		} {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				body := tc.body
				if route.stream {
					body = "data: " + body + "\n\ndata: [DONE]\n\n"
				}
				c, w, resp, info := newResponsesChatTestContext(t, body, route.stream)
				info.ChannelType = constant.ChannelTypeOpenAI
				info.SetEstimatePromptTokens(50)
				usage, failure := route.handle(c, info, resp)
				require.ErrorContains(t, failure, "busy")
				status := http.StatusTooManyRequests
				if tc.name == "reported" && !route.stream {
					status = http.StatusOK
				}
				require.Equal(t, status, failure.StatusCode)
				guarded := tc.name == "nested" || tc.name == "nested omits envelope details" || tc.name == "nested null uses envelope" ||
					(tc.name == "reported" && route.stream)
				require.Equal(t, tc.billable || guarded, types.IsSkipRetryError(failure))
				require.Empty(t, w.Body.String())
				if !tc.billable {
					require.Nil(t, usage)
					return
				}
				var marked *relaycommon.StreamUsageError
				require.ErrorAs(t, failure, &marked)
				require.Equal(t, 12, usage.PromptTokens)
				require.Equal(t, 3, usage.CompletionTokens)
				require.Equal(t, 15, usage.TotalTokens)
				require.Zero(t, usage.PromptTokensDetails.CachedTokens)
			})
		}
		for _, tc := range []struct {
			name, body string
			billable   bool
		}{
			{"failed", `{"object":"response","status":"failed","error":null,"usage":{"input_tokens":12,"output_tokens":3}}`, false},
			{"cancelled", `{"type":"response.cancelled","response":{"status":"cancelled","usage":{"input_tokens":12,"output_tokens":3}}}`, false},
			{"native counters", `{"status":"failed","usage":{"prompt_tokens":12,"completion_tokens":3}}`, true},
			{"canceled", `{"type":"response.canceled"}`, false},
			{"nested status", `{"type":"response.done","response":{"status":"canceled"}}`, false},
			{"top level status", `{"status":"failed"}`, false},
		} {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				body := tc.body
				if route.stream {
					body = "data: " + body + "\n\ndata: [DONE]\n\n"
				}
				c, w, resp, info := newResponsesChatTestContext(t, body, route.stream)
				info.SetEstimatePromptTokens(50)
				usage, failure := route.handle(c, info, resp)
				require.NotNil(t, failure)
				require.Equal(t, http.StatusBadGateway, failure.StatusCode)
				require.Empty(t, w.Body.String())
				require.Equal(t, tc.billable || tc.name == "cancelled" || tc.name == "failed", types.IsSkipRetryError(failure))
				require.False(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
				if tc.billable {
					require.NotNil(t, usage)
					require.Equal(t, 12, usage.PromptTokens)
					require.Equal(t, 3, usage.CompletionTokens)
				} else {
					require.Nil(t, usage)
				}
			})
		}
	}
}

func TestChatJSONUsageBeforeConversion(t *testing.T) {
	for _, counters := range []string{`"prompt_tokens":12,"total_tokens":15`, `"output_tokens":3,"total_tokens":15`, `"prompt_tokens":12,"completion_tokens":3`} {
		body := `{"choices":[{"index":0,"message":{"role":"assistant","content":"test"}}],"usage":{` + counters + `,"prompt_tokens_details":{"cached_tokens":2}}}`
		c, w, resp, info := newResponsesChatTestContext(t, body, false)
		info.SetEstimatePromptTokens(50)
		usage, failure := OaiChatToResponsesHandler(c, info, resp)
		require.Nil(t, failure)
		require.Equal(t, 12, usage.PromptTokens)
		require.Equal(t, 3, usage.CompletionTokens)
		require.Equal(t, 15, usage.TotalTokens)
		require.Equal(t, 12, usage.InputTokens)
		require.Equal(t, 3, usage.OutputTokens)
		require.Equal(t, 2, usage.PromptTokensDetails.CachedTokens)
		require.NotNil(t, usage.BillingUsage)
		require.EqualValues(t, 2, gjson.GetBytes(w.Body.Bytes(), "usage.input_tokens_details.cached_tokens").Int())
		require.EqualValues(t, 3, gjson.GetBytes(w.Body.Bytes(), "usage.output_tokens").Int())
	}
}

func TestStreamErrorEnvelopeStopsBeforeEstimatedUsage(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const rejection = `{"error":{"type":"invalid_request_error","message":"unsupported effort","param":"reasoning_effort","code":null}}`
	for name, handler := range map[string]func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError){
		"chat": OaiStreamHandler, "responses": OaiResponsesStreamHandler,
		"chat to responses": OaiChatToResponsesStreamHandler, "responses to chat": OaiResponsesToChatStreamHandler,
		"buffered responses to chat": OaiResponsesToChatBufferedStreamHandler,
	} {
		t.Run(name, func(t *testing.T) {
			body := ": PING\n\ndata: " + rejection + "\n\ndata: [DONE]\n\n"
			c, w, resp, info := newResponsesChatTestContext(t, body, true)
			info.SetEstimatePromptTokens(900)
			usage, failure := handler(c, info, resp)
			require.Nil(t, usage)
			require.ErrorContains(t, failure, "unsupported effort")
			require.Equal(t, http.StatusBadRequest, failure.StatusCode)
			require.Equal(t, "reasoning_effort", failure.ToOpenAIError().Param)
			require.False(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
			require.Empty(t, w.Body.String())
		})
	}
}

func TestStreamFailureRetryBeforeOutput(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const emptyChat = `{"error":{"code":429,"message":"retry later"},"usage":{}}`
	const emptyResponses = `{"type":"response.failed","response":{"error":{"code":"429","message":"retry later"},"usage":{}}}`
	const numeric = `{"type":"error","code":429,"message":"retry later"}`
	const zeroDetails = `{"error":{"code":429,"message":"retry later"},"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens_details":{"ttl_12h_tokens":0}},"output_tokens_details":{"image_tokens":0}}}`
	for _, tc := range []struct {
		name, frame string
		handler     func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
	}{
		{"chat", emptyChat, OaiStreamHandler},
		{"chat to responses", emptyChat, OaiChatToResponsesStreamHandler},
		{"responses", emptyResponses, OaiResponsesStreamHandler},
		{"responses to chat", emptyResponses, OaiResponsesToChatStreamHandler},
		{"buffered", emptyResponses, OaiResponsesToChatBufferedStreamHandler},
		{"numeric code", numeric, OaiResponsesStreamHandler},
		{"typed chat", numeric, OaiStreamHandler},
		{"typed chat to responses", numeric, OaiChatToResponsesStreamHandler},
		{"zero detail chat", zeroDetails, OaiStreamHandler},
		{"zero detail chat to responses", zeroDetails, OaiChatToResponsesStreamHandler},
		{"numeric converted", numeric, OaiResponsesToChatStreamHandler},
		{"numeric buffered", numeric, OaiResponsesToChatBufferedStreamHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, ": PING\n\ndata: "+tc.frame+"\n\n", true)
			info.SetEstimatePromptTokens(900)
			usage, failure := tc.handler(c, info, resp)
			require.Nil(t, usage)
			require.ErrorContains(t, failure, "retry later")
			require.Equal(t, http.StatusTooManyRequests, failure.StatusCode)
			require.False(t, types.IsSkipRetryError(failure))
			require.Empty(t, w.Body.String())
		})
	}
}

func TestResponsesStreamFailureRetainsCacheAndToolUsage(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	for _, tc := range []struct {
		name, frame, usage string
	}{
		{"cache only", "", `{"input_tokens_details":{"cached_tokens":50}}`},
		{"tool only", `data: {"type":"response.output_item.done","item":{"type":"web_search_call"}}` + "\n\n", `{}`},
		{"tool without snapshot", `data: {"type":"response.output_item.done","item":{"type":"web_search_call"}}` + "\n\n", `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.frame + `data: {"type":"response.failed","response":{"usage":` + tc.usage + `}}` + "\n\n"
			c, _, resp, info := newResponsesChatTestContext(t, body, true)
			usage, failure := OaiResponsesStreamHandler(c, info, resp)
			require.NotNil(t, usage)
			var billable *relaycommon.StreamUsageError
			require.ErrorAs(t, failure, &billable)
			require.True(t, types.IsSkipRetryError(failure))
		})
	}
}

func TestChatStreamFailureSettlesOnlyReportedUsage(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const body = "data: " + `{"error":null,"choices":[{"delta":{"content":"partial answer"}}],"usage":{"prompt_tokens":13}}` + "\n\n" +
		"data: " + `{"error":{"message":"upstream stopped"},"usage":{"completion_tokens":2}}` + "\n\n" +
		"data: " + `{"choices":[],"usage":{"total_tokens":999}}` + "\n\ndata: [DONE]\n\n"
	for _, handler := range []func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError){OaiStreamHandler, OaiChatToResponsesStreamHandler} {
		c, w, resp, info := newResponsesChatTestContext(t, body, true)
		info.SetEstimatePromptTokens(900)
		usage, failure := handler(c, info, resp)
		require.ErrorContains(t, failure, "upstream stopped")
		require.NotNil(t, usage)
		require.Equal(t, 13, usage.PromptTokens)
		require.Equal(t, 2, usage.CompletionTokens)
		require.Equal(t, 15, usage.TotalTokens)
		var billable *relaycommon.StreamUsageError
		require.ErrorAs(t, failure, &billable)
		require.Contains(t, w.Body.String(), "partial answer")
		require.NotContains(t, w.Body.String(), "[DONE]")
		require.NotContains(t, w.Body.String(), "response.completed")
	}
}

func TestZeroTrailerKeepsDetailOnlyUsage(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	for name, handler := range map[string]func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError){
		"chat": OaiStreamHandler, "responses": OaiResponsesStreamHandler, "buffered": OaiResponsesToChatBufferedStreamHandler,
	} {
		t.Run(name, func(t *testing.T) {
			first := `{"type":"response.in_progress","response":{"usage":{"input_tokens_details":{"cached_tokens":50}}}}`
			if name == "chat" {
				first = `{"choices":[],"usage":{"prompt_tokens_details":{"cached_tokens":50}}}`
			}
			body := "data: " + first + "\n\n" + `data: {"type":"response.failed","response":{"usage":{"input_tokens":0,"output_tokens":0,"input_tokens_details":{"cached_tokens":0}}}}` + "\n\n"
			c, _, resp, info := newResponsesChatTestContext(t, body, true)
			usage, failure := handler(c, info, resp)
			require.NotNil(t, failure)
			require.True(t, types.IsSkipRetryError(failure))
			require.NotNil(t, usage)
			require.Equal(t, 50, usage.PromptTokens)
			require.Equal(t, 50, usage.PromptTokensDetails.CachedTokens)
			require.Equal(t, 50, usage.TotalTokens)
		})
	}
}

func TestChatStreamFailureKeepsUsageOnEmptyTotal(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const body = "data: " + `{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}}` + "\n\n" +
		"data: " + `{"error":{"message":"stopped"},"usage":{"total_tokens":0}}` + "\n\n"
	for _, handler := range []func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError){OaiStreamHandler, OaiChatToResponsesStreamHandler} {
		c, _, resp, info := newResponsesChatTestContext(t, body, true)
		usage, failure := handler(c, info, resp)
		var billable *relaycommon.StreamUsageError
		require.ErrorAs(t, failure, &billable)
		require.True(t, types.IsSkipRetryError(failure))
		require.Equal(t, 110, usage.TotalTokens)
	}
}

func TestChatStreamResponsesFailureUsage(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const body = "data: " + `{"type":"chunk","response":"ok","choices":[{"delta":{"content":"partial"}}],"usage":{"prompt_tokens":13}}` + "\n\n" +
		"data: " + `{"type":"response.failed","response":{"error":{"code":429,"message":"stopped"},"usage":{"input_tokens_details":{"cached_tokens":5},"output_tokens":2}}}` + "\n\n"
	for _, handler := range []func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError){OaiStreamHandler, OaiChatToResponsesStreamHandler} {
		c, w, resp, info := newResponsesChatTestContext(t, body, true)
		usage, failure := handler(c, info, resp)
		require.ErrorContains(t, failure, "stopped")
		require.Equal(t, http.StatusTooManyRequests, failure.StatusCode)
		require.True(t, types.IsSkipRetryError(failure))
		require.Contains(t, w.Body.String(), "partial")
		require.NotNil(t, usage)
		require.Equal(t, 13, usage.PromptTokens)
		require.Equal(t, 5, usage.PromptTokensDetails.CachedTokens)
		require.Equal(t, 2, usage.CompletionTokens)
		require.Equal(t, 15, usage.TotalTokens)
	}
}

func TestOaiStreamHandlerCompletesReportedUsage(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	for _, tc := range []struct {
		name, counters string
		p, c, total    int
		audio          bool
	}{
		{"missing output", `"prompt_tokens":10,"total_tokens":110`, 10, 100, 110, false},
		{"missing input", `"completion_tokens":100,"total_tokens":110`, 10, 100, 110, false},
		{"missing total", `"prompt_tokens":10,"completion_tokens":100`, 10, 100, 110, false},
		{"explicit zero", `"prompt_tokens":0,"completion_tokens":0,"total_tokens":0`, 0, 0, 0, false},
		{"reported counts win", `"prompt_tokens":10,"completion_tokens":0,"total_tokens":110`, 10, 0, 110, false},
		{"null output", `"prompt_tokens":11,"total_tokens":1011,"completion_tokens":null`, 11, 1000, 1011, false},
		{"audio penultimate", `"prompt_tokens":10,"total_tokens":110`, 10, 100, 110, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := `{"choices":[],"usage":{` + tc.counters + `,"completion_tokens_details":{"audio_tokens":0,"extension":9007199254740993}}}`
			body := "data: " + frame + "\n\n"
			if tc.audio {
				body += "data: {\"choices\":[],\"usage\":null}\n\n"
			}
			ctx, rec, resp, info := newResponsesChatTestContext(t, body+"data: [DONE]\n\n", true)
			if tc.audio {
				info.UpstreamModelName = "gpt-audio"
			}
			info.SetEstimatePromptTokens(17)
			usage, err := OaiStreamHandler(ctx, info, resp)
			require.Nil(t, err)
			require.Equal(t, []int{tc.p, tc.c, tc.total}, []int{usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens})
			var count int
			for _, line := range strings.Split(rec.Body.String(), "\n") {
				raw := gjson.Get(strings.TrimPrefix(line, "data: "), "usage")
				if !raw.IsObject() {
					continue
				}
				count++
				for key, want := range map[string]int{"prompt_tokens": tc.p, "completion_tokens": tc.c, "total_tokens": tc.total} {
					require.Equal(t, gjson.Number, raw.Get(key).Type)
					require.EqualValues(t, want, raw.Get(key).Int())
				}
				require.Equal(t, "9007199254740993", raw.Get("completion_tokens_details.extension").Raw)
			}
			require.Equal(t, 1, count)
		})
	}
	t.Run("zero audio trailer keeps earlier usage for billing", func(t *testing.T) {
		body := "data: " + `{"choices":[],"usage":{"prompt_tokens":10,"total_tokens":110,"completion_tokens_details":{"audio_tokens":20}}}` + "\n\n" +
			"data: " + `{"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}` + "\n\ndata: [DONE]\n\n"
		ctx, _, resp, info := newResponsesChatTestContext(t, body, true)
		info.UpstreamModelName = "gpt-audio"
		usage, err := OaiStreamHandler(ctx, info, resp)
		require.Nil(t, err)
		require.Equal(t, 100, usage.CompletionTokens)
		require.Equal(t, 20, usage.CompletionTokenDetails.AudioTokens)
	})
}

func TestOaiStreamUsageIndependentOfFrameLayout(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const (
		input    = `{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":3,"extension":9007199254740993}}`
		output   = `{"completion_tokens":100,"prompt_tokens_details":{"audio_tokens":2}}`
		complete = `{"prompt_tokens":10,"completion_tokens":100,"total_tokens":110}`
		zero     = `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`
	)
	for _, tc := range []struct {
		name    string
		reports []string
		want    [3]int
		details bool
	}{
		{"usage before stop", []string{complete, "null", "null"}, [3]int{10, 100, 110}, false},
		{"input then output", []string{input, output}, [3]int{10, 100, 110}, true},
		{"repeated reversed snapshots", []string{output, input, input, output}, [3]int{10, 100, 110}, true},
		{"later explicit zero", []string{complete, `{"completion_tokens":0,"total_tokens":10}`}, [3]int{10, 0, 10}, false},
		{"null does not erase input", []string{input, `{"prompt_tokens":null,"completion_tokens":100,"prompt_tokens_details":{"audio_tokens":2}}`}, [3]int{10, 100, 110}, true},
		{"empty trailer", []string{complete, zero}, [3]int{10, 100, 110}, false},
		{"explicitly free", []string{zero}, [3]int{0, 0, 0}, false},
		{"updated snapshot without total", []string{complete, `{"completion_tokens":120}`}, [3]int{10, 120, 130}, false},
		{"new prompt and total replace old output", []string{`{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}`, `{"prompt_tokens":10,"total_tokens":110}`}, [3]int{10, 100, 110}, false},
		{"new output and total replace old prompt", []string{`{"prompt_tokens":2,"completion_tokens":100,"total_tokens":102}`, `{"completion_tokens":100,"total_tokens":110}`}, [3]int{10, 100, 110}, false},
		{"new output replaces subtotal inferred from old total", []string{`{"prompt_tokens":10,"total_tokens":14}`, output}, [3]int{10, 100, 110}, false},
		{"new prompt replaces inferred prompt", []string{`{"completion_tokens":100,"total_tokens":102}`, input}, [3]int{10, 100, 110}, false},
		{"new pair without total supersedes total", []string{complete, `{"prompt_tokens":11,"completion_tokens":101}`}, [3]int{11, 101, 112}, false},
		{"updated total alone keeps known prompt", []string{complete, `{"total_tokens":130}`}, [3]int{10, 120, 130}, false},
		{"new output after prompt was corrected by total", []string{`{"prompt_tokens":2,"completion_tokens":4,"total_tokens":6}`, `{"completion_tokens":4,"total_tokens":14}`, output}, [3]int{10, 100, 110}, false},
		{"superseding pair can imply zero", []string{complete, `{"prompt_tokens":10,"total_tokens":10}`}, [3]int{10, 0, 10}, false},
		{"no usage estimates prompt and tool", []string{"null"}, [3]int{17, 9, 26}, false},
	} {
		for _, include := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/include=%t", tc.name, include), func(t *testing.T) {
				var sse strings.Builder
				for i, report := range tc.reports {
					choices := `[]`
					if i == len(tc.reports)-1 {
						choices = `[{"delta":{"tool_calls":[{"index":0,"function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]`
					}
					fmt.Fprintf(&sse, "data: {\"choices\":%s,\"usage\":%s}\n\n", choices, report)
				}
				sse.WriteString("data: [DONE]\n\n")
				ctx, rec, resp, info := newResponsesChatTestContext(t, sse.String(), true)
				info.ShouldIncludeUsage = include
				info.SetEstimatePromptTokens(17)
				u, err := OaiStreamHandler(ctx, info, resp)
				require.Nil(t, err)
				require.Equal(t, tc.want, [3]int{u.PromptTokens, u.CompletionTokens, u.TotalTokens})
				require.Equal(t, 1, strings.Count(rec.Body.String(), `"lookup"`))
				require.Equal(t, 1, strings.Count(rec.Body.String(), "[DONE]"))
				var reports []gjson.Result
				for _, line := range strings.Split(rec.Body.String(), "\n") {
					if raw := gjson.Get(strings.TrimPrefix(line, "data: "), "usage"); raw.IsObject() {
						reports = append(reports, raw)
					}
				}
				if !include {
					require.Empty(t, reports)
					return
				}
				require.Len(t, reports, 1)
				for i, key := range []string{"prompt_tokens", "completion_tokens", "total_tokens"} {
					require.Equal(t, gjson.Number, reports[0].Get(key).Type)
					require.EqualValues(t, tc.want[i], reports[0].Get(key).Int())
				}
				if tc.details {
					require.Equal(t, 3, u.PromptTokensDetails.CachedTokens)
					require.Equal(t, 2, u.PromptTokensDetails.AudioTokens)
					require.Equal(t, "9007199254740993", reports[0].Get("prompt_tokens_details.extension").Raw)
				}
			})
		}
	}
}

// A complete old snapshot must not affect any counter determined by a new pair.
func FuzzChatUsageSupersedingPair(f *testing.F) {
	f.Add(uint16(10), uint16(4), uint16(10), uint16(100))
	f.Add(uint16(2), uint16(100), uint16(10), uint16(100))
	f.Add(uint16(90), uint16(30), uint16(0), uint16(0))
	f.Fuzz(func(t *testing.T, oldP, oldC, newP, newC uint16) {
		p0, c0, t0 := int(oldP), int(oldC), int(oldP)+int(oldC)
		p, c, total := int(newP), int(newC), int(newP)+int(newC)
		previous := chatTokenCounts{&p0, &c0, &t0}
		want := chatTokenCounts{&p, &c, &total}
		for _, pair := range []chatTokenCounts{{&p, &c, nil}, {&p, nil, &total}, {nil, &c, &total}} {
			require.Equal(t, want, pair.merge(previous))
		}
	})
}

func TestOaiStreamUsageWithConvertedTerminalChoice(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	body := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"first text"}}],"usage":{"prompt_tokens":10}}`,
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		`data: {"choices":[],"usage":{"completion_tokens":100}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	for _, format := range []types.RelayFormat{types.RelayFormatClaude, types.RelayFormatGemini} {
		t.Run(string(format), func(t *testing.T) {
			ctx, rec, resp, info := newResponsesChatTestContext(t, body, true)
			info.RelayFormat = format
			u, err := OaiStreamHandler(ctx, info, resp)
			require.Nil(t, err)
			require.Equal(t, [3]int{10, 100, 110}, [3]int{u.PromptTokens, u.CompletionTokens, u.TotalTokens})
			wire := rec.Body.String()
			require.Equal(t, 1, strings.Count(wire, "first text"))
			if format == types.RelayFormatClaude {
				require.Equal(t, 1, strings.Count(wire, `"type":"message_start"`))
				require.Equal(t, 1, strings.Count(wire, `"type":"message_stop"`))
				require.Contains(t, wire, `"input_tokens":10`)
				require.Contains(t, wire, `"output_tokens":100`)
			} else {
				require.Contains(t, wire, `"finishReason":"STOP"`)
				require.Contains(t, wire, `"totalTokenCount":110`)
			}
		})
	}
}

func TestOpenaiHandlerPreservesUpstreamChatUsage(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	body := `{
		"id":"resp_test",
		"object":"chat.completion",
		"created":1,
		"model":"gpt-test",
		"choices":[],
		"usage":{
			"prompt_tokens":100,
			"completion_tokens":20,
			"total_tokens":120,
			"prompt_tokens_details":{"cached_tokens":80,"audio_tokens":0},
			"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":0,"accepted_prediction_tokens":3,"rejected_prediction_tokens":4},
			"upstream_extension":"preserved"
		}
	}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
	info := &relaycommon.RelayInfo{
		RelayFormat: types.RelayFormatOpenAI,
		ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI},
	}

	usage, err := OpenaiHandler(c, info, resp)

	require.Nil(t, err)
	require.Equal(t, 100, usage.PromptTokens)
	require.JSONEq(t, body, recorder.Body.String())
}

func TestOpenaiHandlerModelFallbackPreservesUpstreamChatUsage(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	body := `{
		"id":"resp_test",
		"object":"chat.completion",
		"created":1,
		"model":"fallback-model",
		"choices":[],
		"usage":{
			"prompt_tokens":100,
			"completion_tokens":20,
			"total_tokens":120,
			"completion_tokens_details":{"accepted_prediction_tokens":3,"rejected_prediction_tokens":4},
			"upstream_extension":"preserved"
		}
	}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
	info := &relaycommon.RelayInfo{
		OriginModelName:        "requested-model",
		ModelFallbackAttempted: true,
		RelayFormat:            types.RelayFormatOpenAI,
		ChannelMeta:            &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI},
	}

	_, err := OpenaiHandler(c, info, resp)
	require.Nil(t, err)

	var payload map[string]any
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
	require.Equal(t, "requested-model", payload["model"])
	usage := payload["usage"].(map[string]any)
	require.Equal(t, "preserved", usage["upstream_extension"])
	require.NotContains(t, usage, "claude_cache_creation_5_m_tokens")
	require.NotContains(t, usage, "input_tokens")
	completionDetails := usage["completion_tokens_details"].(map[string]any)
	require.EqualValues(t, 3, completionDetails["accepted_prediction_tokens"])
	require.EqualValues(t, 4, completionDetails["rejected_prediction_tokens"])
}

func TestOpenaiHandlerEstimatedUsageUsesChatCompletionSchema(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	body := `{
		"id":"resp_test",
		"object":"chat.completion",
		"created":1,
		"model":"gpt-test",
		"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],
		"usage":{"completion_tokens":2}
	}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
	info := &relaycommon.RelayInfo{
		RelayFormat: types.RelayFormatOpenAI,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:       constant.ChannelTypeOpenAI,
			UpstreamModelName: "gpt-test",
		},
	}

	info.SetEstimatePromptTokens(17)
	actual, err := OpenaiHandler(c, info, resp)
	require.Nil(t, err)
	require.Equal(t, 17, actual.PromptTokens)
	require.Equal(t, 19, actual.TotalTokens)

	var payload map[string]any
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
	usage := payload["usage"].(map[string]any)
	require.Len(t, usage, 3)
	require.Contains(t, usage, "prompt_tokens")
	require.Contains(t, usage, "completion_tokens")
	require.Contains(t, usage, "total_tokens")
	require.NotContains(t, usage, "claude_cache_creation_5_m_tokens")
	require.NotContains(t, usage, "input_tokens")
	require.NotContains(t, usage, "prompt_tokens_details")
}

func TestOpenaiHandlerFillsMissingCountersWithoutDroppingDetails(t *testing.T) {
	for _, tc := range []struct {
		name, counters string
		p, c, total    int
	}{
		{"explicit zero input", `"prompt_tokens":0,"completion_tokens":100,"total_tokens":100`, 0, 100, 100},
		{"missing input, reported total", `"completion_tokens":100,"total_tokens":113`, 13, 100, 113},
		{"missing input and total", `"completion_tokens":100`, 17, 100, 117},
		{"missing output", `"prompt_tokens":0,"total_tokens":100`, 0, 100, 100},
		{"positive input, missing output", `"prompt_tokens":10,"total_tokens":110`, 10, 100, 110},
		{"positive input, missing total", `"prompt_tokens":10,"completion_tokens":100`, 10, 100, 110},
		{"positive input, null output", `"prompt_tokens":10,"completion_tokens":null,"total_tokens":110`, 10, 100, 110},
		{"explicit zero output", `"prompt_tokens":10,"completion_tokens":0`, 10, 0, 10},
		{"positive input only, estimate reply", `"prompt_tokens":10`, 10, 1, 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			audio := 0
			if tc.c >= 20 {
				audio = 20
			}
			body := fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":"hello"}}],"usage":{%s,"completion_tokens_details":{"audio_tokens":%d,"custom_count":9007199254740993}}}`, tc.counters, audio)
			info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatOpenAI, ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI, UpstreamModelName: "gpt-4o"}}
			info.SetEstimatePromptTokens(17)
			usage, err := OpenaiHandler(c, info, &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))})
			require.Nil(t, err)
			require.Equal(t, tc.p, usage.PromptTokens)
			require.Equal(t, tc.c, usage.CompletionTokens)
			require.Equal(t, tc.total, usage.TotalTokens)
			require.Equal(t, audio, usage.CompletionTokenDetails.AudioTokens)
			wire := gjson.GetBytes(rec.Body.Bytes(), "usage")
			for _, key := range []string{"prompt_tokens", "completion_tokens", "total_tokens"} {
				require.Equal(t, gjson.Number, wire.Get(key).Type, key)
			}
			require.Equal(t, int64(tc.p), wire.Get("prompt_tokens").Int())
			require.Equal(t, int64(tc.c), wire.Get("completion_tokens").Int())
			require.Equal(t, int64(tc.total), wire.Get("total_tokens").Int())
			require.Equal(t, int64(audio), wire.Get("completion_tokens_details.audio_tokens").Int())
			require.Equal(t, "9007199254740993", wire.Get("completion_tokens_details.custom_count").Raw)
		})
	}
}

func TestOpenaiHandlerEstimatesUnreportedUsageButRespectsReportedZeros(t *testing.T) {
	for _, suffix := range []string{"", `,"usage":null`, `,"usage":{}`, `,"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatOpenAI, ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI, UpstreamModelName: "gpt-4o"}}
		info.SetEstimatePromptTokens(17)
		body := `{"model":"gpt-4o","choices":[{"message":{"role":"assistant","content":"hello"}}]` + suffix + "}"
		usage, err := OpenaiHandler(c, info, &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))})
		require.Nil(t, err)
		if strings.Contains(suffix, "prompt_tokens") {
			require.Zero(t, usage.PromptTokens)
			require.Zero(t, usage.CompletionTokens)
			require.JSONEq(t, body, rec.Body.String())
		} else {
			require.Equal(t, 17, usage.PromptTokens)
			require.Positive(t, usage.CompletionTokens)
			require.Equal(t, 17+usage.CompletionTokens, usage.TotalTokens)
			require.EqualValues(t, usage.TotalTokens, gjson.GetBytes(rec.Body.Bytes(), "usage.total_tokens").Int())
		}
	}
}

func TestOaiResponsesToChatHandlerSeparatesPublicAndBillingUsage(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	body := `{
		"id":"resp_test",
		"object":"response",
		"created_at":1,
		"model":"gpt-test",
		"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],
		"usage":{
			"input_tokens":100,
			"output_tokens":20,
			"total_tokens":120,
			"input_tokens_details":{"cached_tokens":80},
			"output_tokens_details":{"reasoning_tokens":5}
		}
	}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
	info := &relaycommon.RelayInfo{
		RelayFormat: types.RelayFormatOpenAI,
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
	}

	usage, err := OaiResponsesToChatHandler(c, info, resp)
	require.Nil(t, err)
	require.Equal(t, 100, usage.InputTokens)
	require.Equal(t, 20, usage.OutputTokens)

	var payload map[string]any
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
	publicUsage := payload["usage"].(map[string]any)
	require.EqualValues(t, 100, publicUsage["prompt_tokens"])
	require.EqualValues(t, 20, publicUsage["completion_tokens"])
	require.NotContains(t, publicUsage, "input_tokens")
	require.NotContains(t, publicUsage, "output_tokens")
	require.NotContains(t, publicUsage, "input_tokens_details")
	require.NotContains(t, publicUsage, "output_tokens_details")
	require.NotContains(t, publicUsage, "claude_cache_creation_5_m_tokens")
	require.EqualValues(t, 80, publicUsage["prompt_tokens_details"].(map[string]any)["cached_tokens"])
	require.EqualValues(t, 5, publicUsage["completion_tokens_details"].(map[string]any)["reasoning_tokens"])
}

func TestOpenaiHandlerWithUsageMapsOutputTokenDetails(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	body := `{
		"created": 1710000000,
		"data": [{"url":"https://example.com/image.png"}],
		"usage": {
			"input_tokens": 12,
			"output_tokens": 1764,
			"total_tokens": 1776,
			"input_tokens_details": {
				"text_tokens": 10,
				"image_tokens": 2
			},
			"output_tokens_details": {
				"image_tokens": 1764,
				"text_tokens": 0
			}
		}
	}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}

	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI},
	}

	usage, err := OpenaiHandlerWithUsage(c, info, resp)

	require.Nil(t, err)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, 12, usage.PromptTokens)
	require.Equal(t, 1764, usage.CompletionTokens)
	require.Equal(t, 2, usage.PromptTokensDetails.ImageTokens)
	require.Equal(t, 10, usage.PromptTokensDetails.TextTokens)
	require.Equal(t, 1764, usage.CompletionTokenDetails.ImageTokens)
	require.Equal(t, 0, usage.CompletionTokenDetails.TextTokens)
}

func TestChatStreamClientCancelPreservesCompletionEstimate(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		completion  int
	}{
		{"unreported", "", 2},
		{"reported", `,"usage":{"prompt_tokens":12,"completion_tokens":7,"total_tokens":19}`, 7},
		{"explicit zero", `,"usage":{"prompt_tokens":12,"completion_tokens":0,"total_tokens":12}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, "", true)
			info.UpstreamModelName = "gpt-4o-mini"
			info.RelayMode = relayconstant.RelayModeChatCompletions
			info.SetEstimatePromptTokens(12)
			ctx, cancel := context.WithCancel(c.Request.Context())
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
			c.Writer = &imageCancelWriter{ResponseWriter: c.Writer, cancel: cancel, needle: `"content":"ok"`}
			reader, writer := io.Pipe()
			defer writer.Close()
			resp.Body = reader
			go func() {
				_, _ = io.WriteString(writer, `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"ok"}}]`+tc.usage+"}\n\n")
			}()
			u, failure := OaiStreamHandler(c, info, resp)
			require.Nil(t, failure)
			require.Equal(t, relaycommon.StreamEndReasonClientGone, info.StreamStatus.EndReason)
			require.Contains(t, w.Body.String(), `"content":"ok"`)
			require.Equal(t, 12, u.PromptTokens)
			require.Equal(t, tc.completion, u.CompletionTokens)
			require.Equal(t, 12+tc.completion, u.TotalTokens)
		})
	}
}
