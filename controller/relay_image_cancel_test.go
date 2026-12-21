package controller

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/conversion"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type disconnectOnImageWrite struct {
	*httptest.ResponseRecorder
	disconnect context.CancelFunc
}

func (w *disconnectOnImageWrite) Write([]byte) (int, error) {
	w.disconnect()
	return 0, syscall.EPIPE
}

func TestSyncImageCancelBetweenRetries(t *testing.T) {
	db := openRelayRetryEventTestDB(t)
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "image-retry"}).Error)
	previous := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = true
	t.Cleanup(func() { constant.ErrorLogEnabled = previous })
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil).WithContext(ctx)
	c.Set(common.RequestIdKey, "image-wait-cancel")
	common.SetContextKey(c, constant.ContextKeyUserId, 1)
	info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeImagesGenerations}
	info.TrackSyncImageClient(c)
	apiErr := types.NewError(io.ErrUnexpectedEOF, types.ErrorCodeBadResponse)
	id := service.RecordRelayErrorLog(c, &types.ChannelError{ChannelId: 3}, apiErr)
	require.Positive(t, id)
	cancel()
	require.Equal(t, id, service.RecordRelayErrorLog(c, nil, apiErr))
	service.FinalizeImageCancellation(c, true)
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Equal(t, 3, logs[0].ChannelId)
	require.True(t, gjson.Get(logs[0].Other, "admin_info.client_canceled").Bool())
	require.Equal(t, "/v1/images/generations", gjson.Get(logs[0].Other, "request_path").String())
}

func TestSyncImageDisconnectSettlement(t *testing.T) {
	const modelName = "gpt-image-2"
	const initialQuota = 100000
	const generation = "/v1/images/generations"
	const edit = "/v1/images/edits"
	for _, tc := range []struct {
		name, path, upstreamPath string
		completed                bool
	}{
		{"text", generation, generation, false},
		{"reference", generation, edit, false},
		{"multipart", edit, edit, false},
		{"partial", generation, generation, false},
		{"completed", generation, generation, true},
		{"delivery", generation, generation, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, disconnect := context.WithCancel(context.Background())
			defer disconnect()
			var calls atomic.Int32
			canceled := make(chan struct{}, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				assert.Equal(t, tc.upstreamPath, r.URL.Path)
				if tc.upstreamPath == edit {
					assert.Contains(t, r.Header.Get("Content-Type"), "multipart/form-data")
				}
				if tc.name == "partial" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"data":[{"b64_json":"unfinished`)
					w.(http.Flusher).Flush()
				}
				disconnect()
				select {
				case <-r.Context().Done():
					canceled <- struct{}{}
				case <-time.After(2 * time.Second):
					t.Error("upstream still connected after client cancellation")
				}
			}))
			defer upstream.Close()
			router := seedanceTestRouter(t, upstream.URL, "local", modelName)
			if tc.completed {
				// A fully buffered response can still be read after transport cancellation.
				client := service.GetHttpClient()
				previous := client.Transport
				t.Cleanup(func() { client.Transport = previous })
				client.Transport = draftChannelTestTransport(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					body := bytes.NewBufferString(`{"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}],"usage":{"input_tokens":123,"output_tokens":456,"total_tokens":579}}`)
					if tc.name == "completed" {
						disconnect()
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(body), Request: r}, nil
				})
			}
			router.POST(tc.path, middleware.TokenAuth(), middleware.Distribute(), func(c *gin.Context) {
				Relay(c, types.RelayFormatOpenAIImage)
			})
			oldConsume, oldError := common.LogConsumeEnabled, constant.ErrorLogEnabled
			common.LogConsumeEnabled, constant.ErrorLogEnabled = true, true
			t.Cleanup(func() { common.LogConsumeEnabled, constant.ErrorLogEnabled = oldConsume, oldError })
			require.NoError(t, model.DB.AutoMigrate(&model.BillingStatementEvent{}))
			channel := model.Channel{Id: 20, Type: constant.ChannelTypeOpenAI}
			channel.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{
				NativeModes: []string{string(conversion.RequestModeOpenAIImageGenerations), string(conversion.RequestModeOpenAIImageEdits)},
			}})
			require.NoError(t, model.DB.Model(&channel).Select("type", "setting").Updates(&channel).Error)
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 1).Update("quota", initialQuota).Error)
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Update("remain_quota", initialQuota).Error)

			var body bytes.Buffer
			contentType := "application/json"
			switch tc.name {
			case "text", "partial", "completed", "delivery":
				body.WriteString(`{"model":"gpt-image-2","prompt":"landscape","stream":false}`)
			case "reference":
				body.WriteString(`{"model":"gpt-image-2","prompt":"landscape","image":["data:image/png;base64,ZmFrZQ=="]}`)
			case "multipart":
				form := multipart.NewWriter(&body)
				require.NoError(t, form.WriteField("model", modelName))
				require.NoError(t, form.WriteField("prompt", "landscape"))
				file, err := form.CreateFormFile("image", "input.png")
				require.NoError(t, err)
				_, err = io.WriteString(file, "fake")
				require.NoError(t, err)
				require.NoError(t, form.Close())
				contentType = form.FormDataContentType()
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, &body).WithContext(ctx)
			req.Header.Set("Content-Type", contentType)
			req.Header.Set("Authorization", "Bearer seedancetest1")
			recorder := httptest.NewRecorder()
			var writer http.ResponseWriter = recorder
			if tc.name == "delivery" {
				writer = &disconnectOnImageWrite{recorder, disconnect}
			}
			router.ServeHTTP(writer, req)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.EqualValues(t, 1, calls.Load(), recorder.Body.String())
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("type IN ?", []int{model.LogTypeConsume, model.LogTypeError}).Find(&logs).Error)
			require.Len(t, logs, 1, recorder.Body.String())
			row := logs[0]
			require.True(t, gjson.Get(row.Other, "admin_info.client_canceled").Bool(), row.Other)
			require.NotContains(t, row.Content, "canceled")
			if !tc.completed {
				select {
				case <-canceled:
				case <-time.After(3 * time.Second):
					t.Fatal("upstream did not observe cancellation")
				}
				require.Equal(t, http.StatusRequestTimeout, recorder.Code)
				require.Equal(t, model.LogTypeError, row.Type)
				require.Zero(t, row.Quota)
			} else {
				require.Empty(t, recorder.Body.String())
				require.Equal(t, model.LogTypeConsume, row.Type)
				require.Positive(t, row.Quota)
				require.Equal(t, 123, row.PromptTokens)
				require.Equal(t, 456, row.CompletionTokens)
			}
			require.Eventually(t, func() bool {
				var user model.User
				var token model.Token
				return model.DB.First(&user, 1).Error == nil && model.DB.First(&token, 1).Error == nil &&
					user.Quota == initialQuota-row.Quota && user.UsedQuota == row.Quota && token.RemainQuota == initialQuota-row.Quota
			}, 3*time.Second, 10*time.Millisecond)
			self, _, err := model.GetUserLogs(1, row.Type, 0, 0, "", "", 0, 10, "", "", "", "", nil)
			require.NoError(t, err)
			byToken, err := model.GetLogByTokenId(1)
			require.NoError(t, err)
			for _, view := range [][]*model.Log{self, byToken} {
				require.Len(t, view, 1)
				require.NotContains(t, view[0].Other, "client_canceled")
				require.Equal(t, row.Quota, view[0].Quota)
			}
		})
	}
}

func TestImageBusyBeforeValidationAndBilling(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer server.Close()
	router := seedanceTestRouter(t, server.URL, "key", "gpt-image-2")
	old := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = false
	t.Cleanup(func() { constant.ErrorLogEnabled = old })
	work, err := common.TryImageWork(1 << 62)
	require.NoError(t, err)
	defer work.Release()
	for _, path := range []string{"/v1/images/generations", "/v1/images/edits"} {
		router.POST(path, func(c *gin.Context) {
			common.SetContextKey(c, constant.ContextKeyUserId, 1)
			Relay(c, types.RelayFormatOpenAIImage)
		})
		// Even a malformed body cannot enter the second multipart/JSON parse.
		result := seedanceCall(router, http.MethodPost, path, "{", 1)
		require.Equal(t, http.StatusServiceUnavailable, result.Code, result.Body.String())
		require.True(t, gjson.GetBytes(result.Body.Bytes(), "error.message").Exists())
	}
	require.Zero(t, calls.Load())
	var user model.User
	require.NoError(t, model.DB.First(&user, 1).Error)
	require.Equal(t, 10000000, user.Quota)
	require.Zero(t, user.UsedQuota)
}
