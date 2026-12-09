package relay

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relay/channel/ali"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

type videoTestTransport func(*http.Request) (*http.Response, error)

func TestFailedKling4VideoReturnsErrorWithoutMediaURL(t *testing.T) {
	task := &model.Task{TaskID: "task_public", Status: model.TaskStatusFailure, FailReason: "render failed",
		PrivateData: model.TaskPrivateData{UpstreamTaskID: "k4:provider-job"}}
	adaptor := GetTaskAdaptor(constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeKling)))
	converter := adaptor.(interface {
		ConvertToOpenAIVideo(*model.Task) ([]byte, error)
	})
	body, err := converter.ConvertToOpenAIVideo(task)
	require.NoError(t, err)
	require.Equal(t, "failed", gjson.GetBytes(body, "status").Str)
	require.Equal(t, task.FailReason, gjson.GetBytes(body, "error.message").Str)
	require.False(t, gjson.GetBytes(body, "metadata.url").Exists())
	require.False(t, gjson.GetBytes(body, "video_url").Exists())

	// Historical successful tasks keep their download URL in fail_reason.
	task.Status, task.FailReason = model.TaskStatusSuccess, "https://video.invalid/completed"
	body, err = converter.ConvertToOpenAIVideo(task)
	require.NoError(t, err)
	require.Equal(t, task.FailReason, gjson.GetBytes(body, "video_url").Str)
	require.False(t, gjson.GetBytes(body, "error").Exists())
}

func (f videoTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVertexOmniQuerySettlesActualUsage(t *testing.T) {
	for _, content := range []struct{ name, video, url string }{
		{"uri", `{"type":"video","uri":"https://media.invalid/video"}`, "https://media.invalid/video"},
		{"inline", `{"type":"video","mime_type":"video/mp4","data":"YWJj"}`, taskcommon.BuildProxyURL("task_omni")},
	} {
		t.Run(content.name, func(t *testing.T) {
			testVertexOmniQuery(t, content.video, content.url)
		})
	}
}

func testVertexOmniQuery(t *testing.T, video, expectedURL string) {
	setupRelayTaskTestDB(t)
	require.NoError(t, model.DB.Create(&model.User{Id: 7, Username: "review", Quota: 1000000, Status: common.UserStatusEnabled}).Error)
	require.NoError(t, model.DB.Create(&model.Token{Id: 97, UserId: 7, Name: "review", Key: "unit-test", Status: common.TokenStatusEnabled, RemainQuota: 1000000}).Error)
	service.InitHttpClient()
	client := service.GetHttpClient()
	previous := client.Transport
	t.Cleanup(func() { client.Transport = previous })
	client.Transport = videoTestTransport(func(req *http.Request) (*http.Response, error) {
		body := `{"access_token":"local","expires_in":3600}`
		if req.URL.Host == "vertex.invalid" {
			body = `{"object":"interaction","status":"completed","usage":{"total_input_tokens":4,"total_output_tokens":8},"steps":[{"type":"model_output","content":[` + video + `]}]}`
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(privateKey)
	require.NoError(t, err)
	key, err := common.Marshal(map[string]string{"project_id": "test", "client_email": "test@example.invalid", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	require.NoError(t, err)
	ch := model.Channel{Id: 17, Type: constant.ChannelTypeVertexAi, Key: string(key), BaseURL: common.GetPointer("https://vertex.invalid"), Status: common.ChannelStatusEnabled}
	require.NoError(t, model.DB.Create(&ch).Error)
	expr := `tier("test", c * 1000)`
	snap := &billingexpr.BillingSnapshot{
		BillingMode: "tiered_expr", ExprString: expr, ExprHash: billingexpr.ExprHashString(expr),
		ExprVersion: billingexpr.ExprVersion(expr), ModelName: "gemini-omni-1.2-flash",
		EstimatedQuotaAfterGroup: 125000, QuotaPerUnit: 500000, GroupRatio: 1,
	}
	task := model.Task{
		TaskID: "task_omni", ChannelId: ch.Id, UserId: 7, TokenId: 97, Group: "default",
		Status: model.TaskStatusInProgress, Progress: "50%", Quota: 125000,
		Properties: model.Properties{OriginModelName: snap.ModelName, UpstreamModelName: snap.ModelName},
		Platform:   constant.TaskPlatform(strconv.Itoa(ch.Type)),
		PrivateData: model.TaskPrivateData{
			BillingSource: service.BillingSourceWallet, TokenId: 97, UpstreamTaskID: taskcommon.EncodeLocalTaskID("interaction:a"),
			BillingContext: &model.TaskBillingContext{GroupRatio: 1, OriginModelName: snap.ModelName, TieredBillingSnapshot: snap},
		},
	}
	require.NoError(t, model.DB.Create(&task).Error)
	query := func() []byte {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/v1/videos/"+task.TaskID, nil)
		c.Set("id", task.UserId)
		c.Set("task_id", task.TaskID)
		response, taskErr := videoFetchByIDRespBodyBuilder(c)
		require.Nil(t, taskErr)
		return response
	}
	check := func(status model.TaskStatus, quota, balance int) {
		var saved model.Task
		var user model.User
		var token model.Token
		require.NoError(t, model.DB.First(&saved, task.ID).Error)
		require.NoError(t, model.DB.First(&user, task.UserId).Error)
		require.NoError(t, model.DB.First(&token, task.TokenId).Error)
		require.Equal(t, status, saved.Status)
		if status == model.TaskStatusSuccess {
			require.Equal(t, expectedURL, saved.GetResultURL())
		}
		require.Equal(t, quota, saved.Quota)
		require.Equal(t, balance, user.Quota)
		require.Equal(t, balance, token.RemainQuota)
	}
	failOnce := true
	updates := model.DB.Callback().Update()
	require.NoError(t, updates.Before("gorm:update").Register("test:omni_token_write", func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" && failOnce {
			failOnce = false
			tx.AddError(errors.New("injected token write failure"))
		}
	}))
	t.Cleanup(func() { _ = updates.Remove("test:omni_token_write") })
	query()
	require.False(t, failOnce)
	check(model.TaskStatusInProgress, 125000, 1000000)
	require.Equal(t, expectedURL, gjson.GetBytes(query(), "metadata.url").Str)
	check(model.TaskStatusSuccess, 4000, 1121000)
	// A polling worker may already have fetched the old, in-progress row.
	task.Status = model.TaskStatusSuccess
	won, err := service.PersistVideoTaskResult(context.Background(), GetTaskAdaptor(task.Platform), &task, model.TaskStatusInProgress, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess, PromptTokens: 4, CompletionTokens: 8, TotalTokens: 12})
	require.NoError(t, err)
	require.False(t, won)
	require.Equal(t, expectedURL, gjson.GetBytes(query(), "metadata.url").Str)
	check(model.TaskStatusSuccess, 4000, 1121000)
}

func TestAliMultimodalEmbeddingBase64(t *testing.T) {
	const name = "qwen3-vl-embedding"
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/embeddings", nil)
	request := &dto.EmbeddingRequest{Model: name, Input: "test", EncodingFormat: "base64"}
	info := &relaycommon.RelayInfo{Request: request, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: name}}
	adaptor := new(ali.Adaptor)
	_, err := adaptor.ConvertEmbeddingRequest(c, info, *request)
	require.NoError(t, err)
	resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"output":{"embeddings":[{"index":0,"embedding":[0.5]}]},"usage":{"input_tokens":1}}`))}
	apiErr, _ := ali.MultimodalEmbeddingHandler(c, resp, info)
	require.Nil(t, apiErr)
	vector := gjson.GetBytes(w.Body.Bytes(), "data.0.embedding")

	require.Equal(t, gjson.String, vector.Type)
	require.Equal(t, "AAAAPw==", vector.Str)
}

func TestVideoProviderInputThroughValidation(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		channel    int
	}{
		{"grok-imagine-video", `{"model":"grok-imagine-video","prompt":"animate","image":{"url":"https://media.invalid/cat.png"}}`, constant.ChannelTypeXai},
		{"MiniMax-H3", `{"model":"MiniMax-H3","metadata":{"content":[{"type":"text","text":"scene"}]}}`, constant.ChannelTypeMiniMax},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/videos", strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			info := &relaycommon.RelayInfo{OriginModelName: tc.name, ChannelMeta: &relaycommon.ChannelMeta{ChannelType: tc.channel, UpstreamModelName: tc.name}, TaskRelayInfo: &relaycommon.TaskRelayInfo{}}
			adaptor := GetTaskAdaptor(constant.TaskPlatform(strconv.Itoa(tc.channel)))
			adaptor.Init(info)
			result := adaptor.ValidateRequestAndSetAction(c, info)
			require.Nil(t, result)
			body, err := adaptor.BuildRequestBody(c, info)
			require.NoError(t, err)
			wire, err := io.ReadAll(body)
			require.NoError(t, err)
			if tc.channel == constant.ChannelTypeXai {
				require.Equal(t, "https://media.invalid/cat.png", gjson.GetBytes(wire, "image.url").String())
			} else {
				require.Equal(t, "scene", gjson.GetBytes(wire, "content.0.text").String())
				require.Len(t, gjson.GetBytes(wire, "content").Array(), 1)
			}
		})
	}
}
