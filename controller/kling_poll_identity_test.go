package controller

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestTaskLifecycleKling4RejectsDifferentReceipt(t *testing.T) {
	for _, worker := range []string{"service", "controller"} {
		t.Run(worker, func(t *testing.T) {
			const name = "kling-4.0"
			r := submissionTestRouter(t, name, constant.ChannelTypeKling, "unit", false)
			result := "9007199254740994"
			useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost {
					return tokenStackTestResponse(`{"code":0,"data":{"id":9007199254740993}}`), nil
				}
				require.Equal(t, "9007199254740993", req.URL.Query().Get("task_ids"))
				return tokenStackTestResponse(fmt.Sprintf(`{"code":0,"data":[{"id":%s,"status":"succeeded","outputs":[{"type":"video","url":"https://media.invalid/%s"}]}]}`, result, result)), nil
			})
			resp := seedanceCall(r, http.MethodPost, "/v1/videos", `{"model":"kling-4.0","prompt":"scene"}`, 1)
			require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
			var task model.Task
			require.NoError(t, model.DB.First(&task).Error)
			id := task.GetUpstreamTaskID()
			require.Equal(t, "k4:9007199254740993", id)
			old := service.GetTaskAdaptorFunc
			service.GetTaskAdaptorFunc = func(p constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(p) }
			t.Cleanup(func() { service.GetTaskAdaptorFunc = old })
			poll := func() {
				t.Helper()
				channels := map[int][]string{task.ChannelId: {id}}
				tasks := map[string]*model.Task{id: &task}
				var err error
				if worker == "service" {
					err = service.UpdateVideoTasks(t.Context(), task.Platform, channels, tasks)
				} else {
					err = UpdateVideoTaskAll(t.Context(), task.Platform, channels, tasks)
				}
				require.NoError(t, err)
				require.NoError(t, model.DB.First(&task, task.ID).Error)
			}
			before := task.Status
			w, k, _, logs, _ := submissionTestBalances(t)
			poll()
			require.Equal(t, before, task.Status)
			require.Empty(t, task.PrivateData.ResultURL)
			w2, k2, _, logs2, _ := submissionTestBalances(t)
			require.Equal(t, w, w2)
			require.Equal(t, k, k2)
			require.Equal(t, logs, logs2)
			result = "9007199254740993"
			poll()
			require.EqualValues(t, model.TaskStatusSuccess, task.Status)
			require.Equal(t, "https://media.invalid/"+result, task.PrivateData.ResultURL)
		})
	}
}

func TestTaskAccountingKlingHistoricalExternalID(t *testing.T) {
	r := klingLifecycleRouter(t, "")
	r.GET("/kling/tasks", middleware.ConfigurableResource("", ""), middleware.TokenAuth(), RelayConfigurableResource)
	for i, id := range []string{"string-A", "9007199254740993", "18446744073709551615"} {
		encoded := id
		if i == 0 {
			encoded = fmt.Sprintf("%q", id)
		}
		alias := fmt.Sprintf("order-%d", i)
		body := fmt.Sprintf(`{"code":0,"data":[{"id":"unrelated","external_id":"other"},{"id":%s,"external_id":%q,"status":"succeeded"}]}`, encoded, alias)
		task := model.Task{TaskID: "public-" + id, UserId: 1, ChannelId: 20, Platform: constant.TaskPlatform(fmt.Sprint(constant.ChannelTypeConfigurable)), Action: "kling-turbo", Status: model.TaskStatusSuccess, Properties: model.Properties{OriginModelName: "kling-3.0-turbo"}, PrivateData: model.TaskPrivateData{UpstreamTaskID: id}, Data: []byte(body)}
		require.NoError(t, model.DB.Create(&task).Error)
	}
	for alias, want := range map[string]int{"order-0": 1, "order-1": 1, "order-2": 1, "order-0,order-1": 2, "other": 0, "Order-0": 0} {
		res := seedanceCall(r, http.MethodGet, "/kling/tasks?external_task_ids="+alias, "", 1)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		require.Len(t, gjson.GetBytes(res.Body.Bytes(), "data").Array(), want)
	}
}
