package controller

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSandSupplierVideoEntrypoints(t *testing.T) {
	const native = relaycommon.SandGenerationsPath
	const ark = relaycommon.SandArkTasksPath
	for _, provider := range []struct {
		profile, receipt string
		official         bool
	}{
		{relaycommon.OfficialMagiProfileID, "987654321", true},
		{relaycommon.XinglangMagiProfileID, "task_AbC123/Case+2", false},
	} {
		for _, entry := range []string{native, ark, "/api/v3/contents/generations/tasks", "/v1/videos", "/v1/video/generations"} {
			t.Run(provider.profile+entry, func(t *testing.T) {
				usingArk := entry == ark || entry == "/api/v3/contents/generations/tasks"
				createPath, readPath := "/create-native", "/read-native/"
				if usingArk {
					createPath, readPath = "/create-ark", "/read-ark/"
				}
				var creates, reads atomic.Int32
				var body []byte
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Authorization") != "Bearer sand-test-key" {
						t.Errorf("wrong upstream credential")
						w.WriteHeader(403)
						return
					}
					if r.Method == "POST" {
						creates.Add(1)
						if r.URL.Path != "/tenant"+createPath {
							t.Errorf("wrong create path %s", r.URL.Path)
							w.WriteHeader(404)
							return
						}
						body, _ = io.ReadAll(r.Body)
						if provider.official && !usingArk {
							w.WriteHeader(202)
						}
						fmt.Fprintf(w, `{"id":%q}`, provider.receipt)
						return
					}
					reads.Add(1)
					if r.URL.EscapedPath() != "/tenant"+readPath+strings.ReplaceAll(provider.receipt, "/", "%2F") {
						t.Errorf("wrong read path %s", r.URL.EscapedPath())
						w.WriteHeader(404)
						return
					}
					response := `"output":{"videoUrl":"https://media.test/video","urlExpiresAt":"2099-01-01T00:00:00Z"}`
					if usingArk {
						response = `"content":{"video_url":"https://media.test/video"}`
					}
					fmt.Fprintf(w, `{"id":%q,"status":"succeeded",%s}`, provider.receipt, response)
				}))
				defer api.Close()
				r := sandTestRouter(t, api.URL+"/tenant")
				r.POST("/v1/video/generations", middleware.TokenAuth(), middleware.Distribute(), RelayTask)
				r.GET("/v1/video/generations/:task_id", middleware.TokenAuth(), middleware.DistributeVideoTaskFetch(), RelayTaskFetch)
				settings := fmt.Sprintf(`{"protocol":{"profile_id":%q,"sand":{"ark_enabled":%t,"account_id":"one","paths":{"native_create":"/create-native","native_query":"/read-native/{id}","ark_create":"/create-ark","ark_query":"/read-ark/{id}"}}}}`, provider.profile, usingArk)
				require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("setting", settings).Error)
				sandTestPrice(t, `tier("base",param("duration") * 0.1 * 1000000)`)
				options := ""
				if provider.official {
					options = `,"duration":5,"aspectRatio":"16:9"`
					if usingArk {
						options = `,"duration":5,"ratio":"16:9"`
					}
				}
				input := fmt.Sprintf(`{"model":"magi-2","parts":[{"type":"reference_image","image":{"url":"https://media.test/i"}},{"type":"text","text":"scene"}],"generateAudio":false,"seed":0,"watermark":false%s}`, options)
				if usingArk {
					input = fmt.Sprintf(`{"model":"magi-2","content":[{"type":"text","text":"scene"}],"generate_audio":false,"seed":0,"watermark":false%s}`, options)
				}
				if strings.HasPrefix(entry, "/v1/") {
					input = `{"model":"magi-2","prompt":"scene","image_urls":["https://media.test/i"],"generate_audio":false,"seed":0,"watermark":false}`
				}
				rr := seedanceCall(r, "POST", entry, input, 1)
				status := 200
				if provider.official && entry == native {
					status = 202
				}
				require.Equal(t, status, rr.Code, rr.Body.String())
				id := gjson.Get(rr.Body.String(), "id").Str
				require.NotEmpty(t, id)
				require.NotEqual(t, provider.receipt, id)
				require.Equal(t, "5", gjson.GetBytes(body, "duration").Raw)
				require.Equal(t, "0", gjson.GetBytes(body, "seed").Raw)
				require.Equal(t, provider.official, gjson.GetBytes(body, "watermark").Exists())
				if usingArk {
					require.Equal(t, "16:9", gjson.GetBytes(body, "ratio").Str)
					require.Equal(t, "false", gjson.GetBytes(body, "generate_audio").Raw)
				} else {
					require.Equal(t, "16:9", gjson.GetBytes(body, "aspectRatio").Str)
					require.Equal(t, "false", gjson.GetBytes(body, "generateAudio").Raw)
					if entry == native {
						require.Equal(t, "reference_image", gjson.GetBytes(body, "parts.0.type").Str)
					}
				}
				task, exists, err := model.GetByTaskId(1, id)
				require.NoError(t, err)
				require.True(t, exists)
				require.Equal(t, provider.receipt, task.GetUpstreamTaskID())
				require.Equal(t, int(common.QuotaPerUnit/2), task.Quota)
				require.NotEqual(t, 200, seedanceCall(r, "GET", entry+"/"+id, "", 2).Code)
				for _, view := range []struct{ path, field string }{{native, "output.videoUrl"}, {ark, "content.video_url"}} {
					rr = seedanceCall(r, "GET", view.path+"/"+id, "", 1)
					require.Equal(t, 200, rr.Code, rr.Body.String())
					require.Equal(t, id, gjson.Get(rr.Body.String(), "id").Str)
					require.Equal(t, "https://media.test/video", gjson.Get(rr.Body.String(), view.field).Str, rr.Body.String())
				}
				rr = seedanceCall(r, "GET", entry+"/"+id, "", 1)
				require.Equal(t, 200, rr.Code, rr.Body.String())
				require.EqualValues(t, 1, creates.Load())
				require.EqualValues(t, 3, reads.Load())
				var net, charges int
				for _, row := range sandTestConsumeLogs(t) {
					t.Logf("quota=%d, message=%s", row.Quota, row.Content)
					require.Equal(t, id, gjson.Get(row.Other, "task_id").Str)
					net += row.Quota
					if row.Quota != 0 {
						charges++
					}
				}
				require.Equal(t, 1, charges)
				require.Equal(t, task.Quota, net)
				var user model.User
				require.NoError(t, model.DB.First(&user, 1).Error)
				require.Equal(t, 10000000-task.Quota, user.Quota)
			})
		}
	}
}

func TestSandAccountReceiptBilling(t *testing.T) {
	var reply atomic.Value
	reply.Store("task_AbC123")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("unexpected upstream request %s %s", r.Method, r.URL)
			w.WriteHeader(404)
			return
		}
		fmt.Fprintf(w, `{"id":%q}`, reply.Load())
	}))
	defer api.Close()
	r := sandTestRouter(t, api.URL)
	const request = `{"model":"magi-2","prompt":"scene"}`
	setAccount := func(account, key, prefix string) {
		require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Updates(map[string]any{
			"setting": fmt.Sprintf(`{"protocol":{"profile_id":%q,"sand":{"account_id":%q}}}`, relaycommon.XinglangMagiProfileID, account), "key": key, "base_url": api.URL + prefix,
		}).Error)
	}
	submit := func(user int, status int) string {
		rr := seedanceCall(r, "POST", "/v1/videos", request, user)
		require.Equal(t, status, rr.Code, rr.Body.String())
		return gjson.Get(rr.Body.String(), "id").Str
	}
	check := func(count int64) {
		var tasks, charged int64
		require.NoError(t, model.DB.Model(&model.Task{}).Count(&tasks).Error)
		require.NoError(t, model.DB.Model(&model.Log{}).Where("type = ? AND quota > 0", model.LogTypeConsume).Count(&charged).Error)
		require.Equal(t, count, tasks)
		require.Equal(t, count, charged)
		for i := 1; i <= 2; i++ {
			var user model.User
			var token model.Token
			require.NoError(t, model.DB.First(&user, i).Error)
			require.NoError(t, model.DB.First(&token, i).Error)
			expected := 10000000
			if i == 1 {
				expected -= int(count) * int(common.QuotaPerUnit*0.001)
			}
			require.Equal(t, expected, user.Quota)
			require.Equal(t, expected, token.RemainQuota)
		}
	}
	setAccount("team-a", "key1", "/old")
	first := submit(1, 200)
	check(1)
	setAccount("team-a", "key2", "/new")
	require.Equal(t, first, submit(1, 200))
	require.Empty(t, submit(2, 409))
	check(1)
	setAccount("team-b", "key3", "/new")
	require.NotEqual(t, first, submit(1, 200))
	check(2)
	reply.Store("task_abc123")
	require.NotEqual(t, first, submit(1, 200))
	check(3)
	// Even a unique provider receipt cannot address a Xinglang job through
	// the shared Ark alias. Sand clients always use the gateway's public ID.
	require.NotEqual(t, 200, seedanceCall(r, "GET", "/api/v3/contents/generations/tasks/task_abc123", "", 1).Code)
	reply.Store("975331")
	submit(1, 200)
	check(4)
	require.NotEqual(t, 200, seedanceCall(r, "GET", "/api/v3/contents/generations/tasks/975331", "", 1).Code)
}

func TestSandSubmissionTimeoutRetainsReservation(t *testing.T) {
	for _, profile := range []string{relaycommon.OfficialMagiProfileID, relaycommon.XinglangMagiProfileID} {
		t.Run(profile, func(t *testing.T) {
			var posts atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
				}
				w.WriteHeader(http.StatusRequestTimeout)
			}))
			defer upstream.Close()
			gateway := sandTestRouter(t, upstream.URL)
			setting := fmt.Sprintf(`{"protocol":{"profile_id":%q,"sand":{"account_id":"test-account"}}}`, profile)
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("setting", setting).Error)
			sandTestPrice(t, `tier("base", param("duration") * 100000)`)
			common.RetryTimes = 2
			response := seedanceCall(gateway, "POST", "/v1/videos", `{"model":"magi-2","prompt":"scene","duration":5}`, 1)
			require.Equal(t, http.StatusBadGateway, response.Code, response.Body.String())
			require.EqualValues(t, 1, posts.Load())
			issue := submissionByRequest(t, model.DB, response.Header().Get(common.RequestIdKey))
			require.Equal(t, model.TaskSubmissionUnconfirmed, issue.Status)
			require.Positive(t, issue.ReservedQuota)
			wallet, token, _, _, _ := submissionTestBalances(t)
			require.Equal(t, 10000000-issue.ReservedQuota, wallet)
			require.Equal(t, wallet, token)
		})
	}
}
