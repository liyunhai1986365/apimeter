package relay

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestProviderVideoLifecycle(t *testing.T) {
	tests := []struct {
		name                                                                string
		channel                                                             int
		base, key, request, path, field, value, submit, terminal, resultURL string
		tokens                                                              int
	}{
		{"MiniMax-H3-Max", constant.ChannelTypeMiniMax, "https://minimax.invalid", "test", `"duration":5,"metadata":{"resolution":"480P"}`, "/v2/video_generation", "resolution", "480P", `{"task_id":"a"}`, `{"task":{"status":"succeeded","content":{"url":"https://cdn.invalid/h3"},"usage":{"output_seconds":5}}}`, "https://cdn.invalid/h3", 0},
		{"kling-4.0", constant.ChannelTypeKling, "https://kling.invalid", "test", `"duration":4,"size":"1200x900"`, "/text-to-video/kling-4.0", "settings.aspect_ratio", "4:3", `{"code":0,"data":{"id":"b"}}`, `{"data":[{"id":"b","status":"succeeded","billing":[{"charge_type":"cash","amount":"1","list_price":"7"}],"outputs":[{"type":"video","url":"https://cdn.invalid/k"}]}]}`, "https://cdn.invalid/k", 7},
		{"gemini-omni-1.2-flash", constant.ChannelTypeVertexAi, "https://vertex.invalid", `{"project_id":"p"}`, `"seconds":"11"`, "/v1beta1/projects/p/locations/global/interactions", "response_format.0.duration", "11s", `{"id":"c","object":"interaction"}`, `{"object":"interaction","status":"completed","usage":{"total_input_tokens":6,"total_thought_tokens":2,"output_tokens_by_modality":[{"modality":"video","tokens":4}]},"steps":[{"type":"model_output","content":[{"type":"video","uri":"https://cdn.invalid/o"}]}]}`, "https://cdn.invalid/o", 12},
		{"grok-imagine-video-1.5-lite", constant.ChannelTypeXai, "https://api.x.ai", "test", `"seconds":"6","resolution":"1080p"`, "/v1/videos/generations", "duration", "6", `{"request_id":"d"}`, `{"status":"done","video":{"url":"https://cdn.invalid/x","duration":6}}`, "https://cdn.invalid/x", 0},
		{"viduq4-preview", constant.ChannelTypeVidu, "https://vidu.invalid", "test", `"image":"https://img.invalid/p","duration":8,"metadata":{"resolution":"4K"}`, "/ent/v2/img2video", "resolution", "4K", `{"task_id":"e","state":"created"}`, `{"state":"success","credits":8,"creations":[{"url":"https://cdn.invalid/v"}]}`, "https://cdn.invalid/v", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(`{"model":"`+tc.name+`","prompt":"test",`+tc.request+`}`))
			c.Request.Header.Set("Content-Type", "application/json")
			info := &relaycommon.RelayInfo{OriginModelName: tc.name, ChannelMeta: &relaycommon.ChannelMeta{ChannelType: tc.channel, ChannelBaseUrl: tc.base, ApiKey: tc.key, UpstreamModelName: tc.name}, TaskRelayInfo: &relaycommon.TaskRelayInfo{PublicTaskID: "task_public"}}
			platform := constant.TaskPlatform(strconv.Itoa(tc.channel))
			a := GetTaskAdaptor(platform)
			a.Init(info)
			require.Nil(t, a.ValidateRequestAndSetAction(c, info))
			r, err := a.BuildRequestBody(c, info)
			require.NoError(t, err)
			data, err := io.ReadAll(r)
			require.NoError(t, err)
			require.Equal(t, tc.value, gjson.GetBytes(data, tc.field).String())
			endpoint, err := a.BuildRequestURL(info)
			require.NoError(t, err)
			require.Equal(t, tc.base+tc.path, endpoint)
			id, _, submitErr := a.DoResponse(c, &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.submit))}, info)
			require.Nil(t, submitErr)
			require.NotEmpty(t, id)
			fresh := GetTaskAdaptor(platform)
			result, err := fresh.ParseTaskResult([]byte(tc.terminal))
			require.NoError(t, err)
			require.Equal(t, model.TaskStatusSuccess, result.Status)
			require.Equal(t, tc.resultURL, result.Url)
			require.Equal(t, tc.tokens, result.TotalTokens)
			require.NotEmpty(t, result.BillingResponse)
			if tc.channel != constant.ChannelTypeVertexAi {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch tc.channel {
					case constant.ChannelTypeMiniMax:
						require.Equal(t, "/v2/query/video_generation/a", r.URL.Path)
					case constant.ChannelTypeKling:
						require.Equal(t, "/tasks", r.URL.Path)
						require.Equal(t, "b", r.URL.Query().Get("task_ids"))
					case constant.ChannelTypeXai:
						require.Equal(t, "/v1/videos/d", r.URL.Path)
					case constant.ChannelTypeVidu:
						require.Equal(t, "/ent/v2/tasks/e/creations", r.URL.Path)
					}
					_, _ = io.Copy(w, bytes.NewBufferString(tc.terminal))
				}))
				defer srv.Close()
				resp, err := fresh.FetchTask(srv.URL, tc.key, map[string]any{"task_id": id, "action": info.Action}, "")
				require.NoError(t, err)
				defer resp.Body.Close()
				require.Equal(t, 200, resp.StatusCode)
			}
		})
	}
}
