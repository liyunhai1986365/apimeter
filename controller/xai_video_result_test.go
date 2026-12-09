package controller

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestXAIVideoLegacyModerationResult(t *testing.T) {
	data := []byte(`{"status":"done","video":{"respect_moderation":false,"url":"https://media.invalid/blocked.mp4"}}`)
	task := model.Task{
		Platform: constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeXai)), Status: model.TaskStatusSuccess, Data: data,
		PrivateData: model.TaskPrivateData{UpstreamTaskID: "xai:job", ResultURL: "/v1/videos/old/content"},
	}
	view := relay.TaskModel2Dto(&task)
	require.Empty(t, view.ResultURL)
	require.Equal(t, model.XAIVideoModerationNotice, view.FailReason)
	require.False(t, gjson.GetBytes(view.Data, "video.url").Exists())
	require.Equal(t, "moderation_blocked", task.ToOpenAIVideo().Error.Code)
	require.Empty(t, task.ToOpenAIVideo().VideoURL)
	require.Equal(t, "/v1/videos/old/content", task.PrivateData.ResultURL)
	require.Equal(t, data, []byte(task.Data))
}

func TestXAIVideoMediaReferences(t *testing.T) {
	const name = "grok-imagine-video-1.5"
	const image = "https://media.invalid/frame.png"
	for _, tc := range []struct{ name, fields, path, want string }{
		{"image", `"image":{"url":"https://media.invalid/frame.png"}`, "image.url", image},
		{"keyframe", `"keyframes":[{"image":{"url":"https://media.invalid/frame.png"},"timestamp_s":2.5}]`, "keyframes.0.timestamp_s", "2.5"},
		{"zero timestamp", `"metadata":{"keyframes":[{"image":{"url":"https://media.invalid/frame.png"},"timestamp_s":0}]}`, "keyframes.0.timestamp_s", "0"},
		{"legacy timed frame", `"keyframes":[{"url":"https://media.invalid/frame.png","time":2}]`, "keyframes.0.timestamp_s", "2"},
		{"audio URL", `"reference_audios":[{"url":"https://media.invalid/song.mp3"}]`, "reference_audios.0.url", "https://media.invalid/song.mp3"},
		{"preset voice", `"reference_audios":[{"voice_id":"UrSa"}]`, "reference_audios.0.voice_id", "ursa"},
		{"private voice", `"reference_audios":[{"voice_id":"demo-voice"}]`, "", ""},
		{"private image", `"keyframes":[{"image":{"file_id":"private"},"timestamp_s":0}]`, "", ""},
		{"missing timestamp", `"keyframes":[{"image":{"url":"https://media.invalid/frame.png"}}]`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := submissionTestRouter(t, name, constant.ChannelTypeXai, "mock", false)
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("base_url", "https://api.x.ai").Error)
			var wire []byte
			useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
				var err error
				wire, err = io.ReadAll(req.Body)
				require.NoError(t, err)
				return tokenStackTestResponse(`{"request_id":"job"}`), nil
			})
			res := seedanceCall(router, http.MethodPost, "/v1/videos", fmt.Sprintf(`{"model":%q,"prompt":"scene",%s}`, name, tc.fields), 1)
			if tc.path == "" {
				require.Equal(t, 400, res.Code, res.Body.String())
				require.Empty(t, wire)
				return
			}
			require.Equal(t, 200, res.Code, res.Body.String())
			require.Equal(t, tc.want, gjson.GetBytes(wire, tc.path).String())
			if gjson.GetBytes(wire, "keyframes").Exists() {
				require.Equal(t, image, gjson.GetBytes(wire, "keyframes.0.image.url").Str)
			}
		})
	}
}

func TestXAIVideoTerminalDeliveryAndFee(t *testing.T) {
	const name = "grok-imagine-video"
	const violation = `{"status":"failed","error":{"message":"Content violates usage guidelines"},"usage":{"cost_in_usd_ticks":120}}`
	const moderated = `{"status":"done","video":{"respect_moderation":false,"url":"https://media.invalid/blocked.mp4","duration":8},"usage":{"cost_in_usd_ticks":120}}`
	for _, tc := range []struct {
		name, receipt, status string
		enabled, legacyPoller bool
		price                 float64
		charge                int
	}{
		{"charged failure", violation, "failed", true, false, 0.001, 500},
		{"smaller fee", violation, "failed", true, true, 0.0005, 250},
		{"larger fee", violation, "failed", true, false, 0.002, 1000},
		{"disabled", violation, "failed", false, false, 0.001, 0},
		{"uncharged violation", `{"status":"failed","error":{"message":"Content violates usage guidelines"},"usage":{"cost_in_usd_ticks":0}}`, "failed", true, false, 0.001, 0},
		{"ordinary failure", `{"status":"failed","error":{"message":"could not render"}}`, "failed", true, true, 0.001, 0},
		{"filtered", moderated, "completed", true, false, 0.001, 500},
		{"filtered legacy poller", moderated, "completed", true, true, 0.001, 500},
		{"rendered", `{"status":"done","video":{"url":"https://media.invalid/done.mp4","duration":8}}`, "completed", true, false, 0.001, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := submissionTestRouter(t, name, constant.ChannelTypeXai, "mock", false)
			router.GET("/v1/videos/:task_id/content", middleware.TokenAuth(), VideoProxy)
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("base_url", "https://api.x.ai").Error)
			settings := model_setting.GetGrokSettings()
			saved := *settings
			t.Cleanup(func() { *settings = saved })
			settings.ViolationDeductionEnabled, settings.ViolationDeductionAmount = tc.enabled, tc.price
			originalAdaptor := service.GetTaskAdaptorFunc
			service.GetTaskAdaptorFunc = func(p constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(p) }
			t.Cleanup(func() { service.GetTaskAdaptorFunc = originalAdaptor })
			useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost {
					return tokenStackTestResponse(`{"request_id":"job"}`), nil
				}
				require.Equal(t, "/v1/videos/job", req.URL.Path)
				return tokenStackTestResponse(tc.receipt), nil
			})
			before, keyBefore, _, _, _ := submissionTestBalances(t)
			response := seedanceCall(router, http.MethodPost, "/v1/videos", fmt.Sprintf(`{"model":%q,"prompt":"scene"}`, name), 1)
			require.Equal(t, 200, response.Code, response.Body.String())
			id := gjson.GetBytes(response.Body.Bytes(), "id").Str
			var task model.Task
			require.NoError(t, model.DB.Where("task_id = ?", id).Take(&task).Error)
			require.Equal(t, 500, task.Quota)
			old := task
			up := task.GetUpstreamTaskID()
			for _, snapshot := range []*model.Task{&task, &old} {
				groups := map[int][]string{20: {up}}
				rows := map[string]*model.Task{up: snapshot}
				if tc.legacyPoller {
					require.NoError(t, UpdateVideoTaskAll(t.Context(), task.Platform, groups, rows))
				} else {
					require.NoError(t, service.UpdateVideoTasks(t.Context(), task.Platform, groups, rows))
				}
			}
			result := seedanceCall(router, http.MethodGet, "/v1/videos/"+id, "", 1)
			require.Equal(t, 200, result.Code, result.Body.String())
			body := result.Body.Bytes()
			require.Equal(t, tc.status, gjson.GetBytes(body, "status").Str)
			var stored model.Task
			require.NoError(t, model.DB.First(&stored, task.ID).Error)
			require.Equal(t, tc.charge, stored.Quota)
			after, keyAfter, _, _, _ := submissionTestBalances(t)
			require.Equal(t, tc.charge, before-after)
			require.Equal(t, tc.charge, keyBefore-keyAfter)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("user_id = ?", 1).Find(&logs).Error)
			var net, fees int
			for _, entry := range logs {
				switch entry.Type {
				case model.LogTypeConsume:
					net += entry.Quota
				case model.LogTypeRefund:
					net -= entry.Quota
				}
				if gjson.Get(entry.Other, "violation_fee").Bool() {
					fees++
					require.EqualValues(t, tc.charge, gjson.Get(entry.Other, "actual_quota").Int())
				}
			}
			require.Equal(t, tc.charge, net)
			if tc.receipt == violation && tc.enabled {
				require.Equal(t, 1, fees)
				require.Equal(t, "Content violates usage guidelines", gjson.GetBytes(body, "error.message").Str)
			} else {
				require.Zero(t, fees)
			}
			switch tc.receipt {
			case moderated:
				require.False(t, gjson.GetBytes(body, "metadata.url").Exists())
				require.False(t, gjson.GetBytes(body, "video_url").Exists())
				require.Equal(t, "moderation_blocked", gjson.GetBytes(body, "error.code").Str)
				require.Empty(t, stored.PrivateData.ResultURL)
				require.False(t, gjson.GetBytes(stored.Data, "video.url").Exists())
				content := seedanceCall(router, http.MethodGet, "/v1/videos/"+id+"/content", "", 1)
				require.Equal(t, 404, content.Code, content.Body.String())
				require.Equal(t, "moderation_blocked", gjson.GetBytes(content.Body.Bytes(), "error.type").Str)
			default:
				if tc.status == "completed" {
					require.Equal(t, "https://media.invalid/done.mp4", gjson.GetBytes(body, "video_url").Str)
				}
			}
		})
	}
}

func TestXAIVideoViolationFeeAfterSubscriptionRefill(t *testing.T) {
	const name = "grok-imagine-video"
	router := submissionTestRouter(t, name, constant.ChannelTypeXai, "mock", false)
	db := model.DB
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 20).Update("base_url", "https://api.x.ai").Error)
	sub := useTaskTestSubscription(t)
	require.NoError(t, db.Model(sub).UpdateColumn("amount_total", 600).Error)
	settings := model_setting.GetGrokSettings()
	saved := *settings
	t.Cleanup(func() { *settings = saved })
	settings.ViolationDeductionEnabled, settings.ViolationDeductionAmount = true, 0.002
	original := service.GetTaskAdaptorFunc
	service.GetTaskAdaptorFunc = func(p constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(p) }
	t.Cleanup(func() { service.GetTaskAdaptorFunc = original })
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			return tokenStackTestResponse(`{"request_id":"job"}`), nil
		}
		return tokenStackTestResponse(`{"status":"failed","error":{"message":"Content violates usage guidelines"},"usage":{"cost_in_usd_ticks":42}}`), nil
	})
	wallet, key, _, _, _ := submissionTestBalances(t)
	res := seedanceCall(router, http.MethodPost, "/v1/videos", fmt.Sprintf(`{"model":%q,"prompt":"scene"}`, name), 1)
	require.Equal(t, 200, res.Code, res.Body.String())
	var task model.Task
	require.NoError(t, db.First(&task).Error)
	id := task.GetUpstreamTaskID()
	require.NoError(t, service.UpdateVideoTasks(t.Context(), task.Platform, map[int][]string{20: {id}}, map[string]*model.Task{id: &task}))
	require.NoError(t, db.First(&task, task.ID).Error)
	require.EqualValues(t, model.TaskStatusInProgress, task.Status)
	require.NotNil(t, task.PrivateData.PendingVideoSettlement)
	require.Equal(t, 500, task.Quota)
	require.True(t, task.PrivateData.PendingVideoSettlement.Failed)
	require.Equal(t, 1000, task.PrivateData.PendingVideoSettlement.Quota)
	require.NoError(t, db.Model(sub).UpdateColumn("amount_total", 5000).Error)
	require.NoError(t, db.Model(&task).UpdateColumn("updated_at", 1).Error)
	settings.ViolationDeductionEnabled = false
	for range 2 {
		got := seedanceCall(router, http.MethodGet, "/v1/videos/"+task.TaskID, "", 1)
		require.Equal(t, 200, got.Code, got.Body.String())
		require.Equal(t, "failed", gjson.GetBytes(got.Body.Bytes(), "status").Str)
		require.Equal(t, "Content violates usage guidelines", gjson.GetBytes(got.Body.Bytes(), "error.message").Str)
	}
	require.NoError(t, db.First(sub, sub.Id).Error)
	require.EqualValues(t, 1000, sub.AmountUsed)
	walletAfter, keyAfter, _, _, _ := submissionTestBalances(t)
	require.Equal(t, wallet, walletAfter)
	require.Equal(t, 1000, key-keyAfter)
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("user_id = ?", 1).Find(&logs).Error)
	var fees int
	for _, entry := range logs {
		if gjson.Get(entry.Other, "violation_fee").Bool() {
			fees++
			require.Equal(t, 500, entry.Quota)
		}
	}
	require.Equal(t, 1, fees)
}
