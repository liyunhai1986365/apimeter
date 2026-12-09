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
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const vertexVeoOperation = "projects/demo/locations/us-central1/publishers/google/models/veo-3.0-generate-001/operations/old-job"

func vertexVeoResult(operation string) string {
	return fmt.Sprintf(`{"name":%q,"done":true,"response":{"videos":[{"mimeType":"video/mp4","bytesBase64Encoded":"dmVv"}]}}`, operation)
}

func TestVertexOmniInteractionOwnership(t *testing.T) {
	const name = "gemini-omni-1.2-flash"
	r := submissionTestRouter(t, name, constant.ChannelTypeVertexAi, vertexTestCredentials(t), false)
	r.GET("/v1/videos/:task_id/content", middleware.TokenAuth(), VideoProxy)
	tokenStackTestPrice(t, name, `tier("video", c)`)
	const veoModel = "veo-3.0-generate-001"
	createConfigurableResourceAbility(t, model.DB, 20, veoModel, true, 1)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"gemini-omni-1.2-flash":0.001,"veo-3.0-generate-001":0.001}`))
	original := service.GetTaskAdaptorFunc
	service.GetTaskAdaptorFunc = func(p constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(p) }
	t.Cleanup(func() { service.GetTaskAdaptorFunc = original })

	interaction, reply := "", ""
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "www.googleapis.com" {
			return tokenStackTestResponse(`{"access_token":"demo","expires_in":3600}`), nil
		}
		if req.Method == http.MethodPost {
			if strings.HasSuffix(req.URL.Path, ":predictLongRunning") {
				return tokenStackTestResponse(`{"name":"` + vertexVeoOperation + `"}`), nil
			}
			return tokenStackTestResponse(fmt.Sprintf(`{"id":%q}`, interaction)), nil
		}
		require.True(t, strings.HasSuffix(req.URL.Path, "/interactions/"+interaction), req.URL.Path)
		return tokenStackTestResponse(reply), nil
	})
	create := func(user int, modelName, id string) model.Task {
		t.Helper()
		interaction = id
		res := seedanceCall(r, "POST", "/v1/videos", fmt.Sprintf(`{"model":%q,"prompt":"scene"}`, modelName), user)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var task model.Task
		require.NoError(t, model.DB.Where("task_id = ?", gjson.GetBytes(res.Body.Bytes(), "id").Str).First(&task).Error)
		return task
	}
	a, b := create(1, name, "A"), create(2, name, "B")
	veo := create(2, veoModel, "")
	type account struct {
		Wallet, Token int
		Logs          []model.Log
	}
	readAccount := func(id int) account {
		t.Helper()
		var user model.User
		var token model.Token
		var logs []model.Log
		require.NoError(t, model.DB.First(&user, id).Error)
		require.NoError(t, model.DB.First(&token, id).Error)
		require.NoError(t, model.LOG_DB.Where("user_id = ?", id).Order("id").Find(&logs).Error)
		return account{user.Quota, token.RemainQuota, logs}
	}
	checkUnchanged := func(original model.Task, initial account) {
		t.Helper()
		var saved model.Task
		require.NoError(t, model.DB.First(&saved, original.ID).Error)
		require.Equal(t, original, saved)
		require.Equal(t, initial, readAccount(saved.UserId))
	}
	success := `"object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"type":"video","mime_type":"video/mp4","data":"dmlkZW8="}]}],"usage":{"total_output_tokens":8}`
	failure := `"object":"interaction","status":"failed","errors":[{"message":"fixture failure"}]`
	beforeA, beforeB := readAccount(1), readAccount(2)
	require.Positive(t, a.Quota)
	require.NotEqual(t, 4, a.Quota)
	interaction = "A"
	unrelated := []string{`{"id":"B",` + success + `}`, `{"id":"B",` + failure + `}`, vertexVeoResult(vertexVeoOperation)}
	for _, receipt := range unrelated {
		reply = receipt
		status := seedanceCall(r, "GET", "/v1/videos/"+a.TaskID, "", 1)
		require.Equal(t, http.StatusOK, status.Code, status.Body.String())
		require.Equal(t, a.Status.ToVideoStatus(), gjson.GetBytes(status.Body.Bytes(), "status").Str)
		require.Empty(t, gjson.GetBytes(status.Body.Bytes(), "metadata.url").Str)
		taskID := a.GetUpstreamTaskID()
		for _, worker := range []func() error{
			func() error {
				return service.UpdateVideoTasks(t.Context(), a.Platform, map[int][]string{a.ChannelId: {taskID}}, map[string]*model.Task{taskID: &a})
			},
			func() error {
				return UpdateVideoTaskAll(t.Context(), a.Platform, map[int][]string{a.ChannelId: {taskID}}, map[string]*model.Task{taskID: &a})
			},
		} {
			originalTask := a
			require.NoError(t, worker())
			require.Equal(t, originalTask, a)
		}
		checkUnchanged(a, beforeA)
		checkUnchanged(b, beforeB)
		checkUnchanged(veo, beforeB)
	}
	reply = `{"id":"A",` + success + `}`
	get := seedanceCall(r, "GET", "/v1/videos/"+a.TaskID, "", 1)
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	require.Equal(t, "completed", gjson.GetBytes(get.Body.Bytes(), "status").Str)
	var completed model.Task
	require.NoError(t, model.DB.First(&completed, a.ID).Error)
	require.Equal(t, 4, completed.Quota)
	settledA := readAccount(1)
	require.Equal(t, beforeA.Wallet+a.Quota-4, settledA.Wallet)
	require.Equal(t, beforeA.Token+a.Quota-4, settledA.Token)
	checkUnchanged(b, beforeB)
	for _, receipt := range unrelated {
		reply = receipt
		content := seedanceCall(r, "GET", "/v1/videos/"+a.TaskID+"/content", "", 1)
		require.Equal(t, http.StatusBadGateway, content.Code, content.Body.String())
		checkUnchanged(completed, settledA)
		checkUnchanged(b, beforeB)
		checkUnchanged(veo, beforeB)
	}
	// Older interaction responses can omit the ID on a successful download.
	reply = `{` + success + `}`
	content := seedanceCall(r, "GET", "/v1/videos/"+a.TaskID+"/content", "", 1)
	require.Equal(t, http.StatusOK, content.Code, content.Body.String())
	require.Equal(t, "video", content.Body.String())
	interaction, reply = "B", `{"id":"B",`+failure+`}`
	get = seedanceCall(r, "GET", "/v1/videos/"+b.TaskID, "", 2)
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	require.Equal(t, "failed", gjson.GetBytes(get.Body.Bytes(), "status").Str)
	refundedB := readAccount(2)
	require.Equal(t, beforeB.Wallet+b.Quota, refundedB.Wallet)
	require.Equal(t, beforeB.Token+b.Quota, refundedB.Token)
	checkUnchanged(completed, settledA)
}

func TestVertexVeoOperationStillDeliversContent(t *testing.T) {
	const name = "veo-3.0-generate-001"
	r := submissionTestRouter(t, name, constant.ChannelTypeVertexAi, vertexTestCredentials(t), false)
	r.GET("/v1/videos/:task_id/content", middleware.TokenAuth(), VideoProxy)
	var fetches int
	reply := vertexVeoResult(vertexVeoOperation)
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "www.googleapis.com" {
			return tokenStackTestResponse(`{"access_token":"demo","expires_in":3600}`), nil
		}
		require.Equal(t, http.MethodPost, req.Method)
		if strings.HasSuffix(req.URL.Path, ":predictLongRunning") {
			return tokenStackTestResponse(`{"name":"` + vertexVeoOperation + `"}`), nil
		}
		require.True(t, strings.HasSuffix(req.URL.Path, ":fetchPredictOperation"), req.URL.Path)
		fetches++
		return tokenStackTestResponse(reply), nil
	})
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"veo-3.0-generate-001","prompt":"scene"}`, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	taskID := gjson.GetBytes(res.Body.Bytes(), "id").Str
	path := "/v1/videos/" + taskID
	res = seedanceCall(r, "GET", path, "", 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.Equal(t, "completed", gjson.GetBytes(res.Body.Bytes(), "status").Str)
	balance, token, _, charges, _ := submissionTestBalances(t)
	denied := seedanceCall(r, "GET", path+"/content", "", 2)
	require.Equal(t, http.StatusNotFound, denied.Code, denied.Body.String())
	require.Equal(t, 1, fetches)
	res = seedanceCall(r, "GET", path+"/content", "", 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.Equal(t, "veo", res.Body.String())
	require.Equal(t, 2, fetches)
	for _, other := range []string{
		vertexVeoResult(vertexVeoOperation + "-other"),
		`{"done":true,"response":{"video":"dmVv"}}`,
		`{"id":"A","object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"type":"video","data":"dmlkZW8="}]}]}`,
	} {
		reply = other
		res = seedanceCall(r, "GET", path+"/content", "", 1)
		require.Equal(t, http.StatusBadGateway, res.Code, res.Body.String())
	}
	// A receipt saved by an earlier version can contain inline media. Check its
	// identity before serving the cache and recover by fetching the right task.
	cached := `{"name":"another-operation","done":true,"response":{"video":"b2xk"}}`
	require.NoError(t, model.DB.Model(&model.Task{}).Where("task_id = ?", taskID).
		Update("data", []byte(cached)).Error)
	priorFetches := fetches
	reply = vertexVeoResult(vertexVeoOperation)
	res = seedanceCall(r, "GET", path+"/content", "", 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.Equal(t, "veo", res.Body.String())
	require.Equal(t, priorFetches+1, fetches)
	after, afterToken, _, afterCharges, _ := submissionTestBalances(t)
	require.Equal(t, balance, after)
	require.Equal(t, token, afterToken)
	require.Equal(t, charges, afterCharges)
}
