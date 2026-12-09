package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// These two providers share both the native creation routes and the status
// endpoint with each other, and the public magi-2 model with Sand channels.
func TestMagiLegacySharedGatewayRoutes(t *testing.T) {
	for _, tc := range []struct{ profile, auth string }{
		{relaycommon.HiggsfieldMagiProfileID, "Key test:key"},
		{relaycommon.ModelSellMagiProfileID, "Bearer test:key"},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			db, gateway := setupSandGatewayRoutes(t)
			var creates, reads atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, tc.auth, r.Header.Get("Authorization"))
				if r.Method == http.MethodPost {
					id := creates.Add(1)
					fmt.Fprintf(w, `{"request_id":"legacy-%d","status":"queued"}`, id)
					return
				}
				reads.Add(1)
				parts := strings.Split(r.URL.Path, "/")
				require.Len(t, parts, 4)
				require.Equal(t, "requests", parts[1])
				require.Equal(t, "status", parts[3])
				fmt.Fprintf(w, `{"request_id":%q,"status":"completed","video":{"url":"https://cdn.example.com/legacy.mp4"}}`, parts[2])
			}))
			defer up.Close()
			for i, profile := range []string{tc.profile, relaycommon.OfficialMagiProfileID} {
				ch := &model.Channel{Id: 31 + i, Type: constant.ChannelTypeConfigurable, Name: profile, Key: "test:key", BaseURL: &up.URL, Status: common.ChannelStatusEnabled, Group: "default", Models: "magi-2", Priority: common.GetPointer(int64(i + 1))}
				ch.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: profile}})
				require.NoError(t, db.Create(ch).Error)
				require.NoError(t, db.Create(&model.Ability{ChannelId: ch.Id, Model: "magi-2", Group: "default", Enabled: true, Priority: ch.Priority}).Error)
			}
			r := gateway()
			call := func(method, path, body string) []byte {
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer sandassetkey1")
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				require.Equal(t, 200, w.Code, w.Body.String())
				result, err := io.ReadAll(w.Result().Body)
				require.NoError(t, err)
				return result
			}
			for _, input := range []struct{ mode, body string }{
				{"text-to-video", `{"prompt":"coast","duration":5}`},
				{"image-to-video", `{"image_url":"https://cdn.example.com/image.png","duration":5}`},
				{"reference-to-video", `{"image_urls":["https://cdn.example.com/ref.png"],"duration":5}`},
			} {
				created := call("POST", "/sand/magi-2/"+input.mode, input.body)
				id := gjson.GetBytes(created, "request_id").Str
				require.NotEmpty(t, id, string(created))
				result := call("GET", "/requests/"+id+"/status", "")
				require.Equal(t, id, gjson.GetBytes(result, "request_id").Str)
				require.Equal(t, "completed", gjson.GetBytes(result, "status").Str)
				require.Equal(t, "https://cdn.example.com/legacy.mp4", gjson.GetBytes(result, "video.url").Str)
			}
			require.EqualValues(t, 3, creates.Load())
			require.EqualValues(t, 3, reads.Load())
		})
	}
}
