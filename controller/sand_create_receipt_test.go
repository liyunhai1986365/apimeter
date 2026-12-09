package controller

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSandCreateReceiptAfterShortRead(t *testing.T) {
	const path = relaycommon.SandGenerationsPath
	const id = "98765431"
	const location = path + "/" + id
	const errorReceipt = `{"code":"service_unavailable","details":{"generation_id":"98765431"}}`
	for _, tc := range []struct {
		name, location, body string
		status               int
		short, confirmed     bool
	}{
		{"truncated_body_with_location", location, `{"id":"98`, 202, true, true},
		{"whitespace_matching_prefix", location, "{\n  \"id\" : \"987", 202, true, true},
		{"conflicting_prefix_in_truncated_id", location, `{"id":"12`, 202, true, false},
		{"non_numeric_body_id_without_location", "", `{"id":"not-a-generation"}`, 202, false, false},
		{"zero_body_id", "", `{"id":"0"}`, 202, false, false},
		{"leading_zero_body_id", "", `{"id":"098765431"}`, 202, false, false},
		{"overflow_body_id", "", `{"id":"9223372036854775808"}`, 202, false, false},
		{"empty_body_with_location", location, "", 202, false, true},
		{"missing_body_id_with_location", location, "{}", 202, false, true},
		{"duplicate_conflicting_id", "", `{"id":"98765431","id":"1234"}`, 202, false, false},
		{"empty_body_without_location", "", "", 202, false, false},
		{"same_origin_absolute_location", "absolute", "", 202, false, true},
		{"complete_body_short_read", "", `{"id":"98765431"}`, 202, true, true},
		{"complete_error_short_read", "", errorReceipt, 503, true, true},
		{"conflicting_header_and_body", location, `{"id":"1234"}`, 202, false, false},
		{"conflicting_header_and_truncated_body", location, `{"id":"1234",`, 202, true, false},
		{"normal_matching_header_and_body", location, `{"id":"98765431"}`, 202, false, true},
		{"foreign_location", "https://another.invalid" + location, "", 202, false, false},
		{"wrong_location_path", "/other" + location, "", 202, false, false},
		{"incomplete_error_without_receipt", "", `{"details":{"generation_id":"98`, 503, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, polls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					posts.Add(1)
					if tc.location == "absolute" {
						w.Header().Set("Location", "http://"+r.Host+location)
					} else if tc.location != "" {
						w.Header().Set("Location", tc.location)
					}
					if tc.short {
						w.Header().Set("Content-Length", strconv.Itoa(len(tc.body)+5))
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
					return
				}
				polls.Add(1)
				require.Equal(t, location, r.URL.Path)
				fmt.Fprintf(w, `{"id":%q,"status":"succeeded","output":{"videoUrl":"https://media.test/video.mp4"}}`, id)
			}))
			defer upstream.Close()
			router := sandTestRouter(t, upstream.URL)
			common.RetryTimes = 2
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = 2").Update("user_id", 1).Error)
			submit := seedanceCall(router, http.MethodPost, path, sandTestRequest, 1)
			require.EqualValues(t, 1, posts.Load())
			var tasks []model.Task
			require.NoError(t, model.DB.Find(&tasks).Error)
			if !tc.confirmed {
				expectedStatus := http.StatusBadGateway
				if tc.status >= 400 {
					expectedStatus = tc.status
				}
				require.Equal(t, expectedStatus, submit.Code)
				require.Empty(t, submit.Header().Get("Location"))
				require.Empty(t, tasks)
				require.Empty(t, sandTestConsumeLogs(t))
				issue := submissionByRequest(t, model.DB, submit.Header().Get(common.RequestIdKey))
				require.Equal(t, model.TaskSubmissionUnconfirmed, issue.Status)
				require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
				wallet, key, taskCount, consumes, _ := submissionTestBalances(t)
				require.Positive(t, issue.ReservedQuota)
				require.Equal(t, 10000000-issue.ReservedQuota, wallet)
				require.Equal(t, wallet, key)
				require.Zero(t, taskCount)
				require.Zero(t, consumes)
				require.EqualValues(t, 1, posts.Load())
				return
			}
			require.Equal(t, tc.status, submit.Code, submit.Body.String())
			require.Len(t, tasks, 1)
			require.Equal(t, id, tasks[0].GetUpstreamTaskID())
			require.Positive(t, tasks[0].Quota)
			wallet, _, _, _, _ := submissionTestBalances(t)
			require.Equal(t, 10000000-tasks[0].Quota, wallet)
			require.Len(t, sandTestConsumeLogs(t), 1)
			publicID := gjson.Get(submit.Body.String(), "id").Str
			if tc.status == 503 {
				require.Equal(t, errorReceipt, submit.Body.String())
				publicID = gjson.Get(submit.Body.String(), "details.generation_id").Str
			} else {
				require.Equal(t, path+"/"+publicID, submit.Header().Get("Location"))
			}
			require.Equal(t, 404, seedanceCall(router, http.MethodGet, path+"/"+publicID, "", 2).Code)
			for range 2 {
				poll := seedanceCall(router, http.MethodGet, path+"/"+publicID, "", 1)
				require.Equal(t, 200, poll.Code, poll.Body.String())
				require.Equal(t, publicID, gjson.Get(poll.Body.String(), "id").Str)
				require.Equal(t, "succeeded", gjson.Get(poll.Body.String(), "status").Str)
				require.Equal(t, "https://media.test/video.mp4", gjson.Get(poll.Body.String(), "output.videoUrl").Str)
			}
			require.EqualValues(t, 2, polls.Load())
			finalWallet, finalKey, taskCount, consumes, _ := submissionTestBalances(t)
			require.Equal(t, wallet, finalWallet)
			require.Equal(t, wallet, finalKey)
			require.EqualValues(t, 1, taskCount)
			require.EqualValues(t, 1, consumes)
		})
	}
}

func TestSandConflictingPrefixKeepsReceiptAvailableToItsOwner(t *testing.T) {
	const entry = relaycommon.SandGenerationsPath
	const receipt = "98765431"
	const link = "https://media.test/request-b.mp4"
	var posts, polls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.Header().Set("Location", entry+"/"+receipt)
			if posts.Add(1) == 1 {
				w.Header().Set("Content-Length", "30")
				w.WriteHeader(http.StatusAccepted)
				fmt.Fprint(w, `{"id":"12`)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprintf(w, `{"id":%q}`, receipt)
			return
		}
		polls.Add(1)
		require.Equal(t, entry+"/"+receipt, r.URL.Path)
		fmt.Fprintf(w, `{"id":%q,"status":"succeeded","output":{"videoUrl":%q}}`, receipt, link)
	}))
	defer upstream.Close()
	router := sandTestRouter(t, upstream.URL)
	common.RetryTimes = 2
	requestA := seedanceCall(router, http.MethodPost, entry, sandTestRequest, 1)
	require.Equal(t, http.StatusBadGateway, requestA.Code, requestA.Body.String())
	requestB := seedanceCall(router, http.MethodPost, entry, sandTestRequest, 2)
	require.Equal(t, http.StatusAccepted, requestB.Code, requestB.Body.String())
	require.Equal(t, http.StatusNotFound, seedanceCall(router, http.MethodGet, entry+"/"+receipt, "", 1).Code)
	require.Zero(t, polls.Load())
	for range 2 {
		result := seedanceCall(router, http.MethodGet, requestB.Header().Get("Location"), "", 2)
		require.Equal(t, http.StatusOK, result.Code, result.Body.String())
		require.Equal(t, "succeeded", gjson.Get(result.Body.String(), "status").Str)
		require.Equal(t, link, gjson.Get(result.Body.String(), "output.videoUrl").Str)
	}
	require.EqualValues(t, 2, posts.Load())
	require.EqualValues(t, 2, polls.Load())
	require.Empty(t, sandTestConsumeLogs(t))
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Equal(t, 2, logs[0].UserId)
	require.Equal(t, 2, logs[0].TokenId)
	require.Equal(t, 500, logs[0].Quota)
}

func TestSandArkCompleteReceiptAfterShortRead(t *testing.T) {
	const ark = relaycommon.SandArkTasksPath
	const opaque = " ark/Job,part #1?25% "
	const nativeInput = `{"model":"magi-2","duration":5,"ratio":"16:9","content":[{"type":"text","text":"scene"}]}`
	const frameInput = `{"model":"magi-2","image_url":"https://media.test/start","end_image_url":"https://media.test/end"}`
	const link = "https://media.test/ark.mp4"
	for _, tc := range []struct {
		name, entry, input, id, status, resultPath string
		short                                      bool
	}{
		{"normal", ark, nativeInput, "98765431", "succeeded", "content.video_url", false},
		{"native_short", ark, nativeInput, "98765431", "succeeded", "content.video_url", true},
		{"generic_frames_short", "/v1/videos", frameInput, "98765431", "completed", "metadata.url", true},
		{"native_opaque_short", ark, nativeInput, opaque, "succeeded", "content.video_url", true},
		{"generic_frames_opaque_short", "/v1/videos", frameInput, opaque, "completed", "metadata.url", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := fmt.Sprintf(`{"id":%q}`, tc.id)
			var posts, polls atomic.Int32
			var mismatched atomic.Bool
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					posts.Add(1)
					require.Equal(t, ark, r.URL.Path)
					data, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					require.NotEmpty(t, gjson.GetBytes(data, "ratio").Str)
					if tc.short {
						w.Header().Set("Content-Length", strconv.Itoa(len(receipt)+5))
					}
					fmt.Fprint(w, receipt)
					return
				}
				polls.Add(1)
				require.Equal(t, ark+"/"+url.PathEscape(tc.id), r.URL.EscapedPath())
				require.Empty(t, r.URL.RawQuery)
				id := tc.id
				if mismatched.Load() {
					id += "-different"
				}
				fmt.Fprintf(w, `{"id":%q,"status":"succeeded","content":{"video_url":%q}}`, id, link)
			}))
			defer upstream.Close()
			router := sandTestRouter(t, upstream.URL)
			common.RetryTimes = 2
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = 2").Update("user_id", 1).Error)
			created := seedanceCall(router, http.MethodPost, tc.entry, tc.input, 1)
			require.Equal(t, http.StatusOK, created.Code, created.Body.String())
			publicID := gjson.Get(created.Body.String(), "id").Str
			require.NotEmpty(t, publicID)
			require.EqualValues(t, 1, posts.Load())
			path := tc.entry + "/" + publicID
			require.Equal(t, http.StatusNotFound, seedanceCall(router, http.MethodGet, path, "", 2).Code)
			require.Zero(t, polls.Load())
			mismatched.Store(true)
			wrong := seedanceCall(router, http.MethodGet, path, "", 1)
			require.Equal(t, http.StatusBadGateway, wrong.Code, wrong.Body.String())
			mismatched.Store(false)
			original := service.GetTaskAdaptorFunc
			previousLimit := constant.TaskQueryLimit
			constant.TaskQueryLimit = 10
			service.GetTaskAdaptorFunc = func(p constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(p) }
			t.Cleanup(func() {
				service.GetTaskAdaptorFunc = original
				constant.TaskQueryLimit = previousLimit
			})
			service.RunTaskPollingOnce(t.Context(), nil)
			require.EqualValues(t, 2, polls.Load(), "one mismatched GET and one background GET for this task")
			for range 2 {
				poll := seedanceCall(router, http.MethodGet, path, "", 1)
				require.Equal(t, http.StatusOK, poll.Code, poll.Body.String())
				require.Equal(t, publicID, gjson.Get(poll.Body.String(), "id").Str)
				require.Equal(t, tc.status, gjson.Get(poll.Body.String(), "status").Str)
				require.Equal(t, link, gjson.Get(poll.Body.String(), tc.resultPath).Str)
			}
			replay := seedanceCall(router, http.MethodPost, ark, nativeInput, 1)
			require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
			require.Equal(t, publicID, gjson.Get(replay.Body.String(), "id").Str)
			require.EqualValues(t, 2, posts.Load())
			var task model.Task
			require.NoError(t, model.DB.First(&task).Error)
			require.Equal(t, model.TaskStatus(model.TaskStatusSuccess), task.Status)
			require.Equal(t, tc.id, task.GetUpstreamTaskID())
			require.True(t, task.PrivateData.SandArk)
			wallet, key, tasks, consumes, _ := submissionTestBalances(t)
			require.EqualValues(t, 1, tasks)
			require.EqualValues(t, 1, consumes)
			require.Equal(t, 9999500, wallet)
			require.Equal(t, wallet, key)
		})
	}
}
