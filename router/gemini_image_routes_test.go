package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNativeGeminiImageRoutePreservesMaskAndOutputConfig(t *testing.T) {
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())
	db := openChannelRouteAuthTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Token{}, &model.RetryRouteEvent{}, &model.SystemTask{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
	oldCache := common.MemoryCacheEnabled
	settings := model_setting.GetGlobalSettings()
	oldPassThrough := settings.PassThroughRequestEnabled
	oldPrices := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() {
		common.MemoryCacheEnabled = oldCache
		settings.PassThroughRequestEnabled = oldPassThrough
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(oldPrices))
	})
	common.MemoryCacheEnabled = false
	settings.PassThroughRequestEnabled = false
	const modelName = "gemini-nano-banana-3"
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"`+modelName+`":0}`))
	service.InitHttpClient()

	user := model.User{Username: "gemini-image-user", Group: "default", Status: common.UserStatusEnabled, Quota: 1000000}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "geminiimagetoken", Group: "default", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
	require.NoError(t, db.Create(&token).Error)

	const path = "/v1beta/models/" + modelName + ":generateContent"
	const reply = `{"candidates":[{"content":{"role":"model","parts":[{"fileData":{"mimeType":"image/png","fileUri":"gs://test-output/result.png"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1,"totalTokenCount":3}}`
	bodies := make(chan []byte, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case bodies <- body:
		default:
			http.Error(w, "unexpected extra request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(upstream.Close)
	channel := model.Channel{Type: constant.ChannelTypeGemini, Name: "native-gemini", Group: "default", Models: modelName,
		Key: "mock-api-key", BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled,
		Setting: common.GetPointer(`{"protocol":{"native_modes":["gemini.generate_content"]},"pass_through_body_enabled":false}`)}
	require.NoError(t, channel.Insert())
	engine := gin.New()
	SetRelayRouter(engine)

	const pngData = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	const masked = `{"contents":[{"parts":[
		{"text":"Recolor the masked area"},
		{"fileData":{"mimeType":"image/png","fileUri":"gs://test-input/base.png"},"imageMetadata":{"referenceType":"BASE_IMAGE"}},
		{"inlineData":{"mimeType":"image/png","data":"` + pngData + `"},"imageMetadata":{"referenceType":"MASK"}}
	]}],"generationConfig":{"responseModalities":["IMAGE"]},"outputConfig":{"outputUriPrefix":"gs://test-output/"}}`
	const legacy = `{"contents":[{"parts":[{"text":"Recolor the image"},{"inlineData":{"mimeType":"image/png","data":"` + pngData + `"}}]}],"generationConfig":{"responseModalities":["IMAGE"]}}`
	snake := strings.NewReplacer(`"outputConfig"`, `"output_config"`, `"imageMetadata"`, `"image_metadata"`).Replace(masked)
	for _, tc := range []struct{ name, input, canonical string }{
		{"masked edit", masked, masked},
		{"snake case edit", snake, masked},
		{"legacy image", legacy, legacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.input))
			req.Header.Set("x-goog-api-key", token.Key)
			req.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, req)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.JSONEq(t, reply, recorder.Body.String())
			select {
			case body := <-bodies:
				out := gjson.ParseBytes(body)
				want := gjson.Parse(tc.canonical)
				// The adaptor supplies the role when it reserializes a native request.
				require.Equal(t, "user", out.Get("contents.0.role").String())
				require.JSONEq(t, want.Get("contents.0.parts").Raw, out.Get("contents.0.parts").Raw)
				require.JSONEq(t, want.Get("generationConfig.responseModalities").Raw, out.Get("generationConfig.responseModalities").Raw)
				if output := want.Get("outputConfig"); output.Exists() {
					require.JSONEq(t, output.Raw, out.Get("outputConfig").Raw)
				} else {
					require.False(t, out.Get("outputConfig").Exists())
				}
				require.False(t, out.Get("output_config").Exists())
			default:
				t.Fatal("no request reached the Gemini upstream")
			}
		})
	}
}
