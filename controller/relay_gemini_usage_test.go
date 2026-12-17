package controller

import (
	"encoding/base64"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func geminiStreamBillingRouter(t *testing.T, modelName, body string) *gin.Engine {
	t.Helper()
	r := streamBillingRouter(t, modelName, "text/event-stream", body)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Updates(map[string]any{
		"type":    constant.ChannelTypeGemini,
		"setting": `{"protocol":{"native_modes":["gemini.generate_content"]},"pass_through_body_enabled":false}`,
	}).Error)
	r.POST("/v1beta/models/*path", middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) { Relay(c, types.RelayFormatGemini) })
	useStreamTestTokenPricing(t)
	return r
}

func checkGeminiStreamBilling(t *testing.T, input, output, charge int) model.Log {
	t.Helper()
	var user model.User
	var token model.Token
	var logs []model.Log
	require.NoError(t, model.DB.First(&user, 1).Error)
	require.NoError(t, model.DB.First(&token, 1).Error)
	require.NoError(t, model.LOG_DB.Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Equal(t, model.LogTypeConsume, logs[0].Type)
	require.Equal(t, input, logs[0].PromptTokens)
	require.Equal(t, output, logs[0].CompletionTokens)
	require.Equal(t, charge, logs[0].Quota)
	require.Equal(t, charge, user.UsedQuota)
	require.Equal(t, rejectionTestQuota-charge, user.Quota)
	require.Equal(t, user.Quota, token.RemainQuota)
	return logs[0]
}

func TestGeminiPartialUsageSettlement(t *testing.T) {
	const modelName = "gemini-nano-banana-3"
	const request = `{"contents":[{"role":"user","parts":[{"text":"hello my friend"}]}],"generationConfig":{"imageConfig":{"task":"SVG_LAYERING"},"responseModalities":["IMAGE"]}}`
	const counters = `"promptTokenCount":5,"candidatesTokenCount":1120`
	const tools = `"toolUsePromptTokensDetails":[{"modality":"TEXT","tokenCount":3}]`
	const image = `"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}]`
	const prompt = `"promptTokensDetails":[{"modality":"TEXT","tokenCount":5}]`
	svg := base64.StdEncoding.EncodeToString([]byte(`<svg><text>Hello</text></svg>`))
	for _, tc := range []struct {
		name, metadata, trailer string
		input, output           int
	}{
		{"tool details together", counters + "," + tools, "", 8, 1120},
		{"tool details separate", counters, tools, 8, 1120},
		{"zero image with text", prompt + `,"totalTokenCount":36,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":0}]`, "", 5, 31},
		{"image and text", prompt + `,"totalTokenCount":1156`, image, 5, 1151},
		{"exhausted output budget", `"promptTokenCount":5,"totalTokenCount":5`, image, 5, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `data: {"candidates":[{"index":0,"finishReason":"STOP","content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/svg+xml","data":"` + svg + `"}}]}}],"usageMetadata":{` + tc.metadata + "}}\n\n"
			if tc.trailer != "" {
				body += `data: {"usageMetadata":{` + tc.trailer + "}}\n\n"
			}
			r := geminiStreamBillingRouter(t, modelName, body)
			// Charging output at twice the input rate makes a wrong split visible.
			require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"gemini-nano-banana-3":2}`))
			resp := seedanceCall(r, http.MethodPost, "/v1beta/models/"+modelName+":streamGenerateContent?alt=sse", request, 1)
			require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
			require.Contains(t, resp.Body.String(), svg)
			checkGeminiStreamBilling(t, tc.input, tc.output, tc.input+tc.output*2)
		})
	}
}

func TestGeminiToolInputSettlement(t *testing.T) {
	const modelName = "gemini-2.5-flash"
	const request = `{"contents":[{"role":"user","parts":[{"text":"hello my friend"}]}]}`
	const tool = `"toolUsePromptTokenCount":3`
	const text = `"toolUsePromptTokensDetails":[{"modality":"TEXT","tokenCount":3}]`
	const image = `"toolUsePromptTokensDetails":[{"modality":"IMAGE","tokenCount":1120}]`
	const full = `"candidatesTokenCount":3,"totalTokenCount":11`
	for _, tc := range []struct {
		name, metadata    string
		estimated, tiered bool
	}{
		{"tool total", tool, true, false},
		{"tool details", text, true, false},
		{"tool total and details", tool + "," + text, true, false},
		{"complete text", tool + "," + text + "," + full, false, false},
		{"oversized image", tool + "," + image + "," + full, false, true},
		{"oversized image with estimated output", tool + "," + image, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `data: {"candidates":[{"index":0,"finishReason":"STOP","content":{"role":"model","parts":[{"text":"hello world"}]}}],"usageMetadata":{"promptTokenCount":5,` + tc.metadata + "}}\n\n"
			r := geminiStreamBillingRouter(t, modelName, body)
			const ratio = `{"gemini-2.5-flash":1}`
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(ratio))
			require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(ratio))
			charge := 11
			if tc.tiered {
				tokenStackTestPrice(t, modelName, "p * 2 + c * 2 + img * 4")
				charge = 14
			}
			resp := seedanceCall(r, http.MethodPost, "/v1beta/models/"+modelName+":streamGenerateContent?alt=sse", request, 1)
			require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
			require.Contains(t, resp.Body.String(), "hello world")
			log := checkGeminiStreamBilling(t, 8, 3, charge)
			require.Equal(t, tc.estimated, gjson.Get(log.Other, "admin_info.local_count_tokens").Bool())
			if tc.tiered {
				require.Equal(t, int64(8), gjson.Get(log.Other, "tiered_token_params.len").Int())
				require.Equal(t, int64(5), gjson.Get(log.Other, "tiered_token_params.p").Int())
				require.Equal(t, int64(3), gjson.Get(log.Other, "tiered_token_params.img").Int())
			}
		})
	}
}
