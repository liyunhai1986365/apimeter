package vidu

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestViduNormalizedPayload(t *testing.T) {
	for _, tc := range []struct {
		name, model, fields, action string
		images                      int
		audio                       string
		valid                       bool
	}{
		{"q4 text", "viduq4-preview", "", constant.TaskActionTextGenerate, 0, "", true},
		{"q4 single", "viduq4-preview", `,"images":["a"]`, constant.TaskActionGenerate, 1, "", true},
		{"q4 first last", "viduq4-preview", `,"images":["a","b"]`, constant.TaskActionFirstTailGenerate, 2, "", true},
		{"q4 refs", "viduq4-preview", `,"reference_images":[{"url":"a"},{"url":"b"},{"url":"c"}]`, constant.TaskActionReferenceGenerate, 3, "", true},
		{"q4 same aliases", "viduq4-preview", `,"images":["a"],"reference_images":[{"url":"a"}]`, constant.TaskActionGenerate, 1, "", true},
		{"q4 conflicting aliases", "viduq4-preview", `,"images":["a"],"reference_images":[{"url":"b"}]`, "", 0, "", false},
		{"q4 empty reference", "viduq4-preview", `,"reference_images":[{}]`, "", 0, "", false},
		{"q3 no audio preference", "viduq3-pro", "", constant.TaskActionTextGenerate, 0, "", true},
		{"q3 muted", "viduq3-pro", `,"metadata":{"audio":false}`, constant.TaskActionTextGenerate, 0, "false", true},
		{"q3 audio", "viduq3-pro", `,"metadata":{"audio":true}`, constant.TaskActionTextGenerate, 0, "true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest("POST", "/v1/videos", strings.NewReader(`{"prompt":"test","model":"`+tc.model+`"`+tc.fields+`}`))
			ctx.Request.Header.Set("Content-Type", "application/json")
			t.Cleanup(func() { common.CleanupBodyStorage(ctx) })
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeVidu, UpstreamModelName: tc.model}, TaskRelayInfo: &relaycommon.TaskRelayInfo{}}
			a := &TaskAdaptor{}
			problem := a.ValidateRequestAndSetAction(ctx, info)
			if !tc.valid {
				require.NotNil(t, problem)
				return
			}
			require.Nil(t, problem)
			require.Equal(t, tc.action, info.Action)
			body, err := a.BuildRequestBody(ctx, info)
			require.NoError(t, err)
			wire, err := io.ReadAll(body)
			require.NoError(t, err)
			require.Len(t, gjson.GetBytes(wire, "images").Array(), tc.images)
			require.Equal(t, tc.audio, gjson.GetBytes(wire, "audio").Raw)
		})
	}
}
