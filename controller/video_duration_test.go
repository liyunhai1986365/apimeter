package controller

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSeedanceDurationAtVideoEndpoints(t *testing.T) {
	const name = "doubao-seedance-2-5-260628"
	const media = "https://example.invalid/scene.mp4"
	for _, supplier := range []string{"direct", "tokenstack"} {
		t.Run(supplier, func(t *testing.T) {
			var posted []string
			transport := func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost {
					body, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					posted = append(posted, gjson.GetBytes(body, "duration").Raw)
					return tokenStackTestResponse(fmt.Sprintf(`{"id":"cgt-%d"}`, len(posted))), nil
				}
				id := fmt.Sprintf("cgt-%d", len(posted))
				return tokenStackTestResponse(fmt.Sprintf(`{"id":%q,"platform_task_id":%q,"volc_task_id":%q,"status":"succeeded","content":{"video_url":%q},"usage":{"completion_tokens":5,"total_tokens":5}}`, id, id, id, media)), nil
			}
			var r *gin.Engine
			if supplier == "direct" {
				r = submissionTestRouter(t, name, constant.ChannelTypeVolcEngine, "demo", false)
				useSubmissionTransport(t, transport)
			} else {
				r = tokenStackTestRouter(t, name, name, transport)
			}
			for _, tc := range []struct {
				label, fields, duration string
				native, invalid         bool
			}{
				{"omitted", "", "", false, false},
				{"null", `,"duration":null`, "", false, false},
				{"zero", `,"duration":0`, "", false, true},
				{"zero_seconds", `,"seconds":"0"`, "", false, true},
				{"automatic", `,"duration":-1`, "-1", false, false},
				{"positive", `,"duration":5`, "5", false, false},
				{"null_seconds", `,"duration":5,"seconds":null`, "5", false, false},
				{"whole_decimal", `,"duration":5.0`, "5", false, false},
				{"metadata_fraction", `,"metadata":{"duration":5.0000000000000001}`, "", false, true},
				{"encoded_metadata_fraction", `,"metadata":"{\"duration\":5.0000000000000001}"`, "", false, true},
				{"metadata_whole", `,"metadata":{"duration":"5.0"}`, "5", false, false},
				{"native_zero", `,"duration":0`, "", true, true},
				{"native_positive", `,"duration":5`, "5", true, false},
			} {
				t.Run(tc.label, func(t *testing.T) {
					path, input := "/v1/videos", `"prompt":"scene"`
					if tc.native {
						path, input = tokenStackArk, `"content":[{"type":"text","text":"scene"}]`
					}
					wallet, key, tasks, charges, _ := submissionTestBalances(t)
					before := len(posted)
					res := seedanceCall(r, "POST", path, fmt.Sprintf(`{"model":%q,%s%s}`, name, input, tc.fields), 1)
					if tc.invalid {
						require.Equal(t, http.StatusBadRequest, res.Code, res.Body.String())
						require.Len(t, posted, before)
						w, k, taskCount, chargeCount, _ := submissionTestBalances(t)
						require.Equal(t, wallet, w)
						require.Equal(t, key, k)
						require.Equal(t, tasks, taskCount)
						require.Equal(t, charges, chargeCount)
						return
					}
					require.Equal(t, http.StatusOK, res.Code, res.Body.String())
					require.Equal(t, []string{tc.duration}, posted[before:])
					id := gjson.GetBytes(res.Body.Bytes(), "id").String()
					require.NotEmpty(t, id)
					if supplier == "direct" && !tc.native {
						task, found, err := model.GetByTaskId(1, id)
						require.NoError(t, err)
						require.True(t, found)
						upstreamID := task.GetUpstreamTaskID()
						require.NoError(t, UpdateVideoTaskAll(t.Context(), task.Platform, map[int][]string{task.ChannelId: {upstreamID}}, map[string]*model.Task{upstreamID: task}))
					}
					for range 2 {
						res = seedanceCall(r, "GET", path+"/"+id, "", 1)
						require.Equal(t, http.StatusOK, res.Code, res.Body.String())
						require.Contains(t, res.Body.String(), media)
						task, found, err := model.GetByTaskIDOrUpstreamID(1, id)
						require.NoError(t, err)
						require.True(t, found)
						require.EqualValues(t, model.TaskStatusSuccess, task.Status)
						require.Positive(t, task.Quota)
						w, k, taskCount, chargeCount, _ := submissionTestBalances(t)
						require.Equal(t, wallet-task.Quota, w)
						require.Equal(t, key-task.Quota, k)
						require.Equal(t, tasks+1, taskCount)
						require.Equal(t, charges+1, chargeCount)
					}
				})
			}
		})
	}
}

func TestVideoSubmissionOptionalDuration(t *testing.T) {
	for _, provider := range []struct {
		model, field, fallback, minimum, suffix, receipt string
		channel                                          int
	}{
		{"grok-imagine-video", "duration", "8", "1", "", `{"request_id":"job"}`, constant.ChannelTypeXai},
		{"MiniMax-H3", "duration", "5", "4", "", `{"task_id":"job"}`, constant.ChannelTypeMiniMax},
		{"gemini-omni-1.2-flash", "response_format.0.duration", "8", "3", "s", `{"id":"job","object":"interaction"}`, constant.ChannelTypeVertexAi},
		{"viduq3-pro", "duration", "5", "1", "", `{"task_id":"job","state":"created"}`, constant.ChannelTypeVidu},
		{"kling-4.0", "settings.duration", "", "3", "", `{"code":0,"data":{"id":"job"}}`, constant.ChannelTypeKling},
	} {
		t.Run(provider.model, func(t *testing.T) {
			key := "demo"
			if provider.channel == constant.ChannelTypeVertexAi {
				key = vertexTestCredentials(t)
			}
			r := submissionTestRouter(t, provider.model, provider.channel, key, false)
			if provider.channel == constant.ChannelTypeXai {
				require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("base_url", "https://api.x.ai").Error)
			}
			var sent []string
			useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "www.googleapis.com" {
					return tokenStackTestResponse(`{"access_token":"demo","expires_in":3600}`), nil
				}
				body, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				sent = append(sent, gjson.GetBytes(body, provider.field).String())
				return tokenStackTestResponse(provider.receipt), nil
			})
			for _, tc := range []struct {
				name, fields, expected string
				valid                  bool
			}{
				{"omitted", "", provider.fallback + provider.suffix, true},
				{"null", `,"duration":null`, provider.fallback + provider.suffix, true},
				{"zero", `,"duration":0`, "", false},
				{"string zero", `,"duration":"0"`, "", false},
				{"zero seconds", `,"seconds":"0"`, "", false},
				{"zero conflicts with seconds", `,"duration":0,"seconds":"5"`, "", false},
				{"minimum", `,"duration":` + provider.minimum, provider.minimum + provider.suffix, true},
				{"agreeing fields", `,"duration":5,"seconds":"5"`, "5" + provider.suffix, true},
				{"integral JSON number", `,"duration":5.0,"seconds":"5"`, "5" + provider.suffix, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					wallet, token, tasks, charges, errors := submissionTestBalances(t)
					before := len(sent)
					body := fmt.Sprintf(`{"model":%q,"prompt":"scene"%s}`, provider.model, tc.fields)
					res := seedanceCall(r, http.MethodPost, "/v1/videos", body, 1)
					if tc.valid {
						require.Equal(t, http.StatusOK, res.Code, res.Body.String())
						require.Equal(t, []string{tc.expected}, sent[before:])
						require.NotEmpty(t, gjson.GetBytes(res.Body.Bytes(), "id").String())
						return
					}
					require.Equal(t, http.StatusBadRequest, res.Code, res.Body.String())
					require.Equal(t, "invalid_request", gjson.GetBytes(res.Body.Bytes(), "code").Str)
					require.Len(t, sent, before)
					endWallet, endToken, endTasks, endCharges, endErrors := submissionTestBalances(t)
					require.Equal(t, wallet, endWallet)
					require.Equal(t, token, endToken)
					require.Equal(t, tasks, endTasks)
					require.Equal(t, charges, endCharges)
					require.Equal(t, errors, endErrors)
				})
			}
		})
	}
}

func TestMultipartVideoDuration(t *testing.T) {
	const name = "MiniMax-H3"
	r := submissionTestRouter(t, name, constant.ChannelTypeMiniMax, "test", false)
	var sent []int64
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		sent = append(sent, gjson.GetBytes(body, "duration").Int())
		return tokenStackTestResponse(`{"task_id":"job"}`), nil
	})
	for _, tc := range []struct {
		field, value string
		status       int
	}{
		{"duration", "0", 400},
		{"seconds", "0", 400},
		{"", "", 200},
		{"seconds", "4", 200},
		{"duration", "5.0", 200},
		{"duration", "4.5", 400},
	} {
		var data bytes.Buffer
		writer := multipart.NewWriter(&data)
		require.NoError(t, writer.WriteField("model", name))
		require.NoError(t, writer.WriteField("prompt", "scene"))
		if tc.field != "" {
			require.NoError(t, writer.WriteField(tc.field, tc.value))
		}
		require.NoError(t, writer.Close())
		req := httptest.NewRequest(http.MethodPost, "/v1/videos", &data)
		req.Header.Set("Authorization", "Bearer seedancetest1")
		req.Header.Set("Content-Type", writer.FormDataContentType())
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, tc.status, w.Code, w.Body.String())
	}
	require.Equal(t, []int64{5, 4, 5}, sent)
}

func TestXAIVideoMetadataDuration(t *testing.T) {
	const name = "grok-imagine-video"
	r := submissionTestRouter(t, name, constant.ChannelTypeXai, "test", false)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("base_url", "https://api.x.ai").Error)
	var sent []int64
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		sent = append(sent, gjson.GetBytes(body, "duration").Int())
		return tokenStackTestResponse(fmt.Sprintf(`{"request_id":"job-%d"}`, len(sent))), nil
	})
	for _, tc := range []struct {
		params string
		want   int64 // zero means the gateway must reject this request
	}{
		{`"metadata":{"duration":null}`, 8},
		{`"metadata":{"duration":0}`, 0},
		{`"metadata":{"duration":5}`, 5},
		{`"metadata":{"duration":"5.0"}`, 5},
		{`"metadata":{"duration":4.5}`, 0},
		{`"metadata":{"duration":5.0000000000000001}`, 0},
		{`"metadata":"{\"duration\":5.0000000000000001}"`, 0},
		{`"duration":5.0000000000000001`, 0},
		{`"metadata":{"duration":false}`, 0},
		{`"metadata":{"seconds":"4"}`, 4},
		{`"metadata":{"duration":0},"duration":4`, 4},
		{`"metadata":{"duration":4},"duration":0`, 0},
		{`"metadata":{"duration":0},"seconds":"4"`, 4},
		{`"metadata":{"duration":5},"duration":null`, 5},
	} {
		t.Run(tc.params, func(t *testing.T) {
			before := len(sent)
			wallet, key, tasks, charges, _ := submissionTestBalances(t)
			res := seedanceCall(r, http.MethodPost, "/v1/videos", fmt.Sprintf(`{"model":%q,"prompt":"scene",%s}`, name, tc.params), 1)
			if tc.want == 0 {
				require.Equal(t, http.StatusBadRequest, res.Code, res.Body.String())
				require.Len(t, sent, before)
				endWallet, endKey, endTasks, endCharges, _ := submissionTestBalances(t)
				require.Equal(t, wallet, endWallet)
				require.Equal(t, key, endKey)
				require.Equal(t, tasks, endTasks)
				require.Equal(t, charges, endCharges)
				return
			}
			require.Equal(t, http.StatusOK, res.Code, res.Body.String())
			require.Equal(t, []int64{tc.want}, sent[before:])
			require.Equal(t, tc.want, gjson.Get(res.Header().Get("X-New-Api-Other-Ratios"), "seconds").Int())
			var task model.Task
			require.NoError(t, model.DB.Where("task_id = ?", gjson.GetBytes(res.Body.Bytes(), "id").String()).Take(&task).Error)
			require.NotNil(t, task.PrivateData.BillingContext)
			require.Equal(t, float64(tc.want), task.PrivateData.BillingContext.OtherRatios["seconds"])
		})
	}
}

func TestXAIVideoActionDuration(t *testing.T) {
	const name = "grok-imagine-video"
	r := submissionTestRouter(t, name, constant.ChannelTypeXai, "test", false)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("base_url", "https://api.x.ai").Error)
	var sent []string
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		sent = append(sent, req.URL.Path+" "+gjson.GetBytes(body, "duration").Raw)
		return tokenStackTestResponse(`{"request_id":"job"}`), nil
	})
	for _, tc := range []struct {
		action, fields string
		status         int
	}{
		{"video_extension", `,"duration":0`, 400},
		{"video_extension", `,"duration":1`, 400},
		{"video_extension", "", 200},
		{"video_extension", `,"duration":2`, 200},
		{"video_edit", `,"duration":0`, 200}, // Edits take their duration from the video itself.
	} {
		body := fmt.Sprintf(`{"model":%q,"prompt":"scene","metadata":{"action":%q,"video":{"url":"https://media.invalid/input.mp4"}}%s}`, name, tc.action, tc.fields)
		res := seedanceCall(r, http.MethodPost, "/v1/videos", body, 1)
		require.Equal(t, tc.status, res.Code, res.Body.String())
	}
	require.Equal(t, []string{"/v1/videos/extensions 6", "/v1/videos/extensions 2", "/v1/videos/edits "}, sent)
}
