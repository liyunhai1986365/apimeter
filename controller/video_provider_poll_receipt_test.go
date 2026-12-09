package controller

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestVideoProviderPollReceiptOwnership(t *testing.T) {
	const operation = "models/veo-3.0-generate-001/operations/"
	for _, tc := range []struct {
		name        string
		channel     int
		createReply string
		success     string
		failure     string
	}{
		{"MiniMax-H3", constant.ChannelTypeMiniMax, `{"task_id":"%s"}`,
			`{"task":{"id":"%s","status":"succeeded","content":{"url":"https://cdn.invalid/%s"}}}`,
			`{"task":{"id":"%s","status":"failed","error":{"message":"render failure"}}}`},
		{"veo-3.0-generate-001", constant.ChannelTypeGemini, `{"name":"` + operation + `%s"}`,
			`{"name":"` + operation + `%s","done":true,"response":{"generateVideoResponse":{"generatedSamples":[{"video":{"uri":"data:video/mp4;base64,%s"}}]}}}`,
			`{"name":"` + operation + `%s","done":true,"error":{"message":"render failure"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := submissionTestRouter(t, tc.name, tc.channel, "local", false)
			r.GET("/v1/videos/:task_id/content", middleware.TokenAuth(), VideoProxy)
			original := service.GetTaskAdaptorFunc
			service.GetTaskAdaptorFunc = func(p constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(p) }
			t.Cleanup(func() { service.GetTaskAdaptorFunc = original })

			owner, reply := "A", ""
			useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost {
					return tokenStackTestResponse(fmt.Sprintf(tc.createReply, owner)), nil
				}
				require.True(t, strings.HasSuffix(req.URL.Path, "/"+owner), req.URL.Path)
				return tokenStackTestResponse(reply), nil
			})
			create := func(id int, name string) model.Task {
				t.Helper()
				owner = name
				created := seedanceCall(r, "POST", "/v1/videos", fmt.Sprintf(`{"model":%q,"prompt":"video","duration":5}`, tc.name), id)
				require.Equal(t, http.StatusOK, created.Code, created.Body.String())
				var task model.Task
				require.NoError(t, model.DB.Where("task_id = ?", gjson.GetBytes(created.Body.Bytes(), "id").Str).Take(&task).Error)
				return task
			}
			a, b := create(1, "A"), create(2, "B")
			load := func(task model.Task) model.Task {
				t.Helper()
				var saved model.Task
				require.NoError(t, model.DB.First(&saved, task.ID).Error)
				return saved
			}
			type account struct {
				wallet, key int
				logs        []model.Log
			}
			balance := func(id int) account {
				t.Helper()
				var u model.User
				var token model.Token
				var logs []model.Log
				require.NoError(t, model.DB.First(&u, id).Error)
				require.NoError(t, model.DB.First(&token, id).Error)
				require.NoError(t, model.LOG_DB.Where("user_id = ?", id).Order("id").Find(&logs).Error)
				return account{u.Quota, token.RemainQuota, logs}
			}
			initialA, initialB := balance(1), balance(2)
			require.Equal(t, 500, a.Quota)
			require.Equal(t, 500, b.Quota)
			poll := func(task model.Task, background bool) {
				t.Helper()
				id := task.GetUpstreamTaskID()
				channels := map[int][]string{task.ChannelId: {id}}
				tasks := map[string]*model.Task{id: &task}
				if background {
					require.NoError(t, service.UpdateVideoTasks(t.Context(), task.Platform, channels, tasks))
				} else {
					require.NoError(t, UpdateVideoTaskAll(t.Context(), task.Platform, channels, tasks))
				}
			}
			owner = "A"
			foreign := fmt.Sprintf(tc.success, "B", "Qg==")
			unrelated := []string{foreign, fmt.Sprintf(tc.failure, "B")}
			if tc.channel == constant.ChannelTypeMiniMax {
				unrelated = append(unrelated, `{"task":{"id":"B"},"error":{"code":400,"message":"rejected B"}}`)
				require.JSONEq(t, `{"task_id":"A"}`, string(a.Data))
				require.JSONEq(t, string(a.Data), string(relay.TaskModel2Dto(&a).Data))
			}
			for i, body := range unrelated {
				reply = body
				poll(a, i == 0)
				got := seedanceCall(r, "GET", "/v1/videos/"+a.TaskID, "", 1)
				require.Equal(t, http.StatusOK, got.Code)
				require.Equal(t, a.Status.ToVideoStatus(), gjson.GetBytes(got.Body.Bytes(), "status").Str)
				require.Empty(t, gjson.GetBytes(got.Body.Bytes(), "metadata.url").Str)
				require.Equal(t, a, load(a))
				require.Equal(t, b, load(b))
				require.Equal(t, initialA, balance(1))
				require.Equal(t, initialB, balance(2))
			}
			if tc.channel == constant.ChannelTypeMiniMax {
				// The same query is retried after rate limiting and then delivers A.
				reply = `{"error":{"code":429,"message":"rate limited"}}`
				poll(a, false)
				require.Equal(t, a, load(a))
				require.Equal(t, initialA, balance(1))
			}
			reply = fmt.Sprintf(tc.success, "A", "QQ==")
			poll(a, true)
			got := seedanceCall(r, "GET", "/v1/videos/"+a.TaskID, "", 1)
			require.Equal(t, "completed", gjson.GetBytes(got.Body.Bytes(), "status").Str)
			require.EqualValues(t, model.TaskStatusSuccess, load(a).Status)
			require.Equal(t, initialA.wallet, balance(1).wallet)
			require.Equal(t, initialA.key, balance(1).key)
			if tc.channel == constant.ChannelTypeMiniMax {
				require.Equal(t, "https://cdn.invalid/QQ==", gjson.GetBytes(got.Body.Bytes(), "metadata.url").Str)
			} else {
				out := seedanceCall(r, "GET", "/v1/videos/"+a.TaskID+"/content", "", 1)
				require.Equal(t, http.StatusOK, out.Code)
				require.Equal(t, "A", out.Body.String())
			}
			// Older workers may already have saved the foreign response. Details
			// and downloads must never serve the URL in that row.
			completed := load(a)
			require.NoError(t, model.DB.Model(&model.Task{}).Where("id = ?", a.ID).Update("data", []byte(foreign)).Error)
			saved := load(a)
			view := relay.TaskModel2Dto(&saved)
			require.Empty(t, view.Data)
			require.Empty(t, view.ResultURL)
			reply = foreign
			out := seedanceCall(r, "GET", "/v1/videos/"+a.TaskID+"/content", "", 1)
			require.Equal(t, http.StatusBadGateway, out.Code, out.Body.String())
			if tc.channel == constant.ChannelTypeGemini {
				reply = fmt.Sprintf(tc.success, "A", "QQ==")
				out = seedanceCall(r, "GET", "/v1/videos/"+a.TaskID+"/content", "", 1)
				require.Equal(t, http.StatusOK, out.Code, out.Body.String())
				require.Equal(t, "A", out.Body.String())
			}
			require.NoError(t, model.DB.Model(&model.Task{}).Where("id = ?", a.ID).Update("data", completed.Data).Error)

			owner, reply = "B", fmt.Sprintf(tc.failure, "B")
			poll(b, false)
			require.EqualValues(t, model.TaskStatusFailure, load(b).Status)
			refunded := balance(2)
			require.Equal(t, initialB.wallet+b.Quota, refunded.wallet)
			require.Equal(t, initialB.key+b.Quota, refunded.key)
			afterA := balance(1)
			// Replay a stale worker's observation of B from before the refund.
			poll(b, true)
			require.Equal(t, refunded, balance(2))
			require.Equal(t, afterA, balance(1))
			finalA := load(a)
			require.Equal(t, completed.TaskID, finalA.TaskID)
			require.Equal(t, completed.GetResultURL(), finalA.GetResultURL())
		})
	}
}

func TestGeminiImageDetailsKeepNativeResult(t *testing.T) {
	task := &model.Task{
		TaskID: "task_image", Platform: constant.TaskPlatform(fmt.Sprint(constant.ChannelTypeGemini)), Status: model.TaskStatusSuccess,
		PrivateData: model.TaskPrivateData{AsyncImage: true, UpstreamTaskID: "image-receipt", ResultURL: "https://cdn.invalid/image"},
		Data:        []byte(`{"id":"image-receipt","data":[{"url":"https://cdn.invalid/image"}]}`),
	}
	view := relay.TaskModel2Dto(task)
	require.Equal(t, task.GetResultURL(), view.ResultURL)
	require.JSONEq(t, string(task.Data), string(view.Data))
}

func TestH3TransientPollCodes(t *testing.T) {
	for _, body := range []string{
		`{"id":"B","error":{"code":400,"message":"invalid"}}`,
		`{"task_id":"B","task":{"id":"A","status":"queued"}}`,
		`{"task":{"id":null,"status":"queued"}}`,
	} {
		_, err := service.ReadVideoTaskResponse(strings.NewReader(body), constant.ChannelTypeMiniMax, "h3:A")
		require.Error(t, err, body)
	}
	for _, body := range []string{
		`{"id":"A","status":"running"}`,
		`{"task":{"status":"queued"}}`,
	} {
		got, err := service.ReadVideoTaskResponse(strings.NewReader(body), constant.ChannelTypeMiniMax, "h3:A")
		require.NoError(t, err, body)
		require.JSONEq(t, body, string(got))
	}
	adaptor := relay.GetTaskAdaptor(constant.TaskPlatform(fmt.Sprint(constant.ChannelTypeMiniMax)))
	for _, fields := range []string{`"code":408`, `"code":429`, `"code":"503"`, `"http_code":"429","code":"1002"`, `"http_code":0,"code":500`} {
		info, err := adaptor.ParseTaskResult([]byte(`{"error":{` + fields + `,"message":"temporary"}}`))
		require.Error(t, err, fields)
		require.Nil(t, info)
	}
	for _, body := range []string{
		`{"error":{"http_code":400,"code":503,"message":"terminal"}}`,
		`{"id":"A","status":"failed","error":{"code":"503","message":"terminal"}}`,
	} {
		info, err := adaptor.ParseTaskResult([]byte(body))
		require.NoError(t, err)
		require.Equal(t, model.TaskStatusFailure, info.Status)
		require.Equal(t, "terminal", info.Reason)
	}
}
