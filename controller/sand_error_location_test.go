package controller

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSandCreateErrorLocation(t *testing.T) {
	const generic = "/v1/videos"
	const genericInput = `{"model":"magi-2","seconds":"5","prompt":"scene"}`
	const arkInput = `{"model":"magi-2","duration":5,"ratio":"16:9","content":[{"type":"text","text":"scene"}]}`
	const receipt = "987654321098765432"
	for _, tc := range []struct {
		name, entry, input string
		status             int
		withReceipt        bool
	}{
		{"generic_429", generic, genericInput, 429, true},
		{"generic_503", generic, genericInput, 503, true},
		{"native_429", relaycommon.SandGenerationsPath, sandTestRequest, 429, true},
		{"native_503", relaycommon.SandGenerationsPath, sandTestRequest, 503, true},
		{"ark_503", relaycommon.SandArkTasksPath, arkInput, 503, true},
		{"unconfirmed", generic, genericInput, 503, false},
		{"rejected", relaycommon.SandGenerationsPath, sandTestRequest, 429, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := sandTestRouter(t, "https://sand.invalid")
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = 2").Update("user_id", 1).Error)
			upstreamBody := `{"code":"unavailable","message":"unavailable"}`
			if tc.withReceipt {
				upstreamBody = fmt.Sprintf(`{"code":"unavailable","message":"unavailable","details":{"generation_id":%q}}`, receipt)
			}
			posts, polls := 0, 0
			useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost {
					posts++
					resp := tokenStackTestResponse(upstreamBody)
					resp.StatusCode = tc.status
					return resp, nil
				}
				polls++
				require.Equal(t, http.MethodGet, req.Method)
				require.Contains(t, req.URL.Path, "/"+receipt)
				return tokenStackTestResponse(fmt.Sprintf(`{"id":%q,"status":"failed","error":{"code":"test","message":"failed"}}`, receipt)), nil
			})

			created := seedanceCall(r, http.MethodPost, tc.entry, tc.input, 1)
			require.Equal(t, tc.status, created.Code, created.Body.String())
			require.Equal(t, 1, posts)
			if tc.entry != generic {
				require.Equal(t, upstreamBody, created.Body.String())
			} else if tc.withReceipt {
				require.Equal(t, "fail_to_fetch_task", gjson.Get(created.Body.String(), "code").Str)
			}
			location := created.Header().Get("Location")
			wallet, key, tasks, consumes, _ := submissionTestBalances(t)
			if !tc.withReceipt {
				require.Empty(t, location)
				require.False(t, gjson.Get(created.Body.String(), "data.task_id").Exists())
				require.Zero(t, tasks)
				require.Zero(t, consumes)
				return
			}
			require.EqualValues(t, 1, tasks)
			require.EqualValues(t, 1, consumes)
			require.Less(t, wallet, 10000000)
			require.Equal(t, wallet, key)
			require.NotEmpty(t, location, "the client only knows the HTTP response")
			var task model.Task
			require.NoError(t, model.DB.First(&task).Error)
			require.Equal(t, tc.entry+"/"+task.TaskID, location)
			if tc.entry == generic {
				require.Equal(t, task.TaskID, gjson.Get(created.Body.String(), "data.task_id").Str)
				if tc.status == http.StatusTooManyRequests {
					require.NotContains(t, gjson.Get(created.Body.String(), "message").Str, "请稍后再试")
				}
			}
			require.Equal(t, http.StatusNotFound, seedanceCall(r, http.MethodGet, location, "", 2).Code)
			require.Zero(t, polls)
			for range 2 {
				fetched := seedanceCall(r, http.MethodGet, location, "", 1)
				require.Equal(t, http.StatusOK, fetched.Code, fetched.Body.String())
				require.Equal(t, "failed", gjson.Get(fetched.Body.String(), "status").Str)
				wallet, key, tasks, consumes, _ = submissionTestBalances(t)
				require.Equal(t, 10000000, wallet)
				require.Equal(t, wallet, key)
				require.EqualValues(t, 1, tasks)
				require.EqualValues(t, 1, consumes)
			}
			require.Equal(t, 1, posts)
		})
	}
}

func TestSandErrorLocationExistingTask(t *testing.T) {
	const entry = "/v1/videos"
	const input = `{"model":"magi-2","seconds":"5","prompt":"scene"}`
	const upstreamID = "975351"
	r := sandTestRouter(t, "https://sand.invalid")
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = 2").Update("user_id", 1).Error)
	posts := 0
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			require.Equal(t, relaycommon.SandGenerationsPath+"/"+upstreamID, req.URL.Path)
			return tokenStackTestResponse(`{"id":"975351","status":"running"}`), nil
		}
		posts++
		if posts == 1 {
			resp := tokenStackTestResponse(`{"id":"975351"}`)
			resp.StatusCode = http.StatusAccepted
			return resp, nil
		}
		resp := tokenStackTestResponse(`{"code":"service_unavailable","details":{"generation_id":"975351"}}`)
		resp.StatusCode = http.StatusServiceUnavailable
		return resp, nil
	})
	first := seedanceCall(r, http.MethodPost, entry, input, 1)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	id := gjson.Get(first.Body.String(), "id").Str
	require.NotEmpty(t, id)
	require.NotEqual(t, upstreamID, id)
	require.Equal(t, http.StatusOK, seedanceCall(r, http.MethodGet, entry+"/"+id, "", 1).Code)
	wallet, key, _, _, _ := submissionTestBalances(t)
	conflict := seedanceCall(r, http.MethodPost, entry, input, 2)
	require.Equal(t, http.StatusConflict, conflict.Code)
	require.Empty(t, conflict.Header().Get("Location"))
	require.False(t, gjson.Get(conflict.Body.String(), "data.task_id").Exists())
	replay := seedanceCall(r, http.MethodPost, entry, input, 1)
	require.Equal(t, http.StatusServiceUnavailable, replay.Code)
	require.Equal(t, entry+"/"+id, replay.Header().Get("Location"))
	require.Equal(t, id, gjson.Get(replay.Body.String(), "data.task_id").Str)
	fetched := seedanceCall(r, http.MethodGet, replay.Header().Get("Location"), "", 1)
	require.Equal(t, http.StatusOK, fetched.Code, fetched.Body.String())
	require.Equal(t, id, gjson.Get(fetched.Body.String(), "id").Str)
	finalWallet, finalKey, tasks, consumes, _ := submissionTestBalances(t)
	require.Equal(t, wallet, finalWallet)
	require.Equal(t, key, finalKey)
	require.EqualValues(t, 1, tasks)
	require.EqualValues(t, 1, consumes)
	require.Equal(t, 3, posts)
}
