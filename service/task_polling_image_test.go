package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/stretchr/testify/require"
)

func TestUpdateImageTasksFetchesImageTaskEndpoint(t *testing.T) {
	truncate(t)

	upstreamTaskID := "7154f43c-7765-4e77-d51e-0db4eee107b0"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/tasks/"+upstreamTaskID, r.URL.Path)
		require.Equal(t, "Bearer sk-upstream", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"7154f43c-7765-4e77-d51e-0db4eee107b0","state":"succeeded","progress":0,"create_time":1779125744,"update_time":1779125807,"action":"generate","data":{"images":[{"url":"https://cdn3.dmiapi.com/20260519/6a0b4e2e6925c.png","file_name":"output.png"}]}}`))
	}))
	defer upstream.Close()

	require.NoError(t, model.DB.Create(&model.Channel{
		Id:      11,
		Type:    constant.ChannelTypeOpenAI,
		Key:     "sk-upstream",
		BaseURL: &upstream.URL,
		Status:  common.ChannelStatusEnabled,
		Name:    "async-image",
	}).Error)

	now := time.Now().Unix()
	task := &model.Task{
		TaskID:     upstreamTaskID,
		UserId:     7,
		ChannelId:  11,
		Action:     constant.TaskActionGenerate,
		Status:     model.TaskStatusSubmitted,
		Progress:   "0%",
		CreatedAt:  now,
		UpdatedAt:  now,
		SubmitTime: now,
		Platform:   constant.TaskPlatform("1"),
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: upstreamTaskID,
			AsyncImage:     true,
		},
	}
	require.NoError(t, model.DB.Create(task).Error)

	err := UpdateImageTasks(context.Background(), map[int][]string{11: []string{upstreamTaskID}}, map[string]*model.Task{upstreamTaskID: task})
	require.NoError(t, err)

	var reloaded model.Task
	require.NoError(t, model.DB.Where("task_id = ?", upstreamTaskID).First(&reloaded).Error)
	require.Equal(t, model.TaskStatus(model.TaskStatusSuccess), reloaded.Status)
	require.Equal(t, "100%", reloaded.Progress)
	require.Equal(t, "https://cdn3.dmiapi.com/20260519/6a0b4e2e6925c.png", reloaded.PrivateData.ResultURL)
}

func TestIsImageAsyncTaskMatchesLegacyOpenAITaskID(t *testing.T) {
	task := &model.Task{
		TaskID:   "7154f43c-7765-4e77-d51e-0db4eee107b0",
		Platform: constant.TaskPlatform("1"),
		Action:   constant.TaskActionGenerate,
		Properties: model.Properties{
			OriginModelName: "gpt-image-2",
		},
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: "7154f43c-7765-4e77-d51e-0db4eee107b0",
		},
	}
	require.True(t, IsImageAsyncTask(task))
}

func TestUpdateImageTasksUsesConfigurableImageFetcher(t *testing.T) {
	truncate(t)

	originFetcher := ConfigurableImageTaskFetcher
	called := false
	ConfigurableImageTaskFetcher = func(_ context.Context, ch *model.Channel, task *model.Task, taskID, key, proxy string) ([]byte, int, bool, error) {
		called = true
		require.Equal(t, constant.ChannelTypeConfigurable, ch.Type)
		require.Equal(t, "apixo-task", taskID)
		require.Equal(t, "sk-apixo", key)
		require.Equal(t, "", proxy)
		return []byte(`{"id":"apixo-task","state":"success","progress":100,"data":{"images":[{"url":"https://file.apixo.ai/output.png"}]}}`), http.StatusOK, true, nil
	}
	t.Cleanup(func() { ConfigurableImageTaskFetcher = originFetcher })

	channel := model.Channel{
		Id:      901,
		Type:    constant.ChannelTypeConfigurable,
		Key:     "sk-apixo",
		BaseURL: common.GetPointer("https://api.apixo.ai"),
		Status:  common.ChannelStatusEnabled,
		Name:    "apixo-image",
		Models:  "gpt-image-2",
		Group:   "default",
	}
	channel.SetSetting(dto.ChannelSettings{
		Protocol: &dto.ChannelProtocolSettings{
			ProfileID: "apixo-gpt-image-2",
		},
	})
	require.NoError(t, model.DB.Create(&channel).Error)

	now := time.Now().Unix()
	task := &model.Task{
		TaskID:     "apixo-task",
		UserId:     7,
		ChannelId:  channel.Id,
		Action:     constant.TaskActionGenerate,
		Status:     model.TaskStatusSubmitted,
		Progress:   "0%",
		CreatedAt:  now,
		UpdatedAt:  now,
		SubmitTime: now,
		Platform:   constant.TaskPlatform("999"),
		Properties: model.Properties{
			OriginModelName: "gpt-image-2",
		},
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: "apixo-task",
			AsyncImage:     true,
		},
	}
	require.NoError(t, model.DB.Create(task).Error)

	err := UpdateImageTasks(context.Background(), map[int][]string{channel.Id: []string{"apixo-task"}}, map[string]*model.Task{"apixo-task": task})
	require.NoError(t, err)
	require.True(t, called)

	var reloaded model.Task
	require.NoError(t, model.DB.Where("task_id = ?", task.TaskID).First(&reloaded).Error)
	require.Equal(t, model.TaskStatus(model.TaskStatusSuccess), reloaded.Status)
	require.Equal(t, "100%", reloaded.Progress)
	require.Equal(t, "https://file.apixo.ai/output.png", reloaded.PrivateData.ResultURL)
}

func TestRunTaskPollingOnceSkipsLocalAsyncImageTaskWithoutUpstreamID(t *testing.T) {
	truncate(t)
	originLimit := constant.TaskQueryLimit
	constant.TaskQueryLimit = 10
	t.Cleanup(func() { constant.TaskQueryLimit = originLimit })

	now := time.Now().Unix()
	require.NoError(t, model.DB.Create(&model.Task{
		TaskID:     "task_local_image",
		UserId:     7,
		ChannelId:  11,
		Action:     constant.TaskActionGenerate,
		Status:     model.TaskStatusSubmitted,
		Progress:   "0%",
		CreatedAt:  now,
		UpdatedAt:  now,
		SubmitTime: now,
		Platform:   constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeOpenAI)),
		PrivateData: model.TaskPrivateData{
			AsyncImage: true,
		},
		Data: []byte(`{"model":"gpt-image-2","prompt":"cat"}`),
	}).Error)

	result := RunTaskPollingOnce(context.Background(), func(processed, total int) {})
	require.Equal(t, 1, result["total_tasks"])
	require.Equal(t, 0, result["processed_channels"])
	require.Equal(t, 0, result["total_channels"])

	var reloaded model.Task
	require.NoError(t, model.DB.Where("task_id = ?", "task_local_image").First(&reloaded).Error)
	require.Equal(t, model.TaskStatus(model.TaskStatusSubmitted), reloaded.Status)
}

func TestUpdateImageTasksSettlesActualUsageAgainstPreConsume(t *testing.T) {
	tests := []struct {
		name              string
		inputTokens       int
		outputTokens      int
		completionRatio   float64
		expectedQuota     int
		expectedUserQuota int
		expectedToken     int
	}{
		{
			name:              "refunds over pre-consume",
			inputTokens:       100,
			outputTokens:      200,
			completionRatio:   1,
			expectedQuota:     300,
			expectedUserQuota: 9700,
			expectedToken:     4700,
		},
		{
			name:              "charges under pre-consume",
			inputTokens:       500,
			outputTokens:      1000,
			completionRatio:   1,
			expectedQuota:     1500,
			expectedUserQuota: 8500,
			expectedToken:     3500,
		},
	}

	for index, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			truncate(t)
			upstreamTaskID := fmt.Sprintf("usage-image-task-%d", index)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{
					"id":%q,
					"state":"succeeded",
					"progress":100,
					"data":{"images":[{"url":"https://cdn.example.com/output.png"}]},
					"usage":{"input_tokens":%d,"output_tokens":%d,"total_tokens":%d}
				}`, upstreamTaskID, tt.inputTokens, tt.outputTokens, tt.inputTokens+tt.outputTokens)
			}))
			defer upstream.Close()

			const userID, tokenID, channelID = 701, 702, 703
			require.NoError(t, model.DB.Create(&model.User{
				Id: userID, Username: "image-usage-user", Quota: 9000, Status: common.UserStatusEnabled,
			}).Error)
			require.NoError(t, model.DB.Create(&model.Token{
				Id: tokenID, UserId: userID, Name: "image-usage-token", Key: "sk-token",
				Status: common.TokenStatusEnabled, RemainQuota: 4000,
			}).Error)
			require.NoError(t, model.DB.Create(&model.Channel{
				Id: channelID, Type: constant.ChannelTypeOpenAI, Key: "sk-upstream",
				BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled, Name: "usage-image",
			}).Error)

			now := time.Now().Unix()
			task := &model.Task{
				TaskID: upstreamTaskID, UserId: userID, ChannelId: channelID, TokenId: tokenID,
				Action: constant.TaskActionGenerate, Status: model.TaskStatusSubmitted, Progress: "0%",
				CreatedAt: now, UpdatedAt: now, SubmitTime: now, Quota: 1000,
				Platform:   constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeOpenAI)),
				Properties: model.Properties{OriginModelName: "usage-image-model"},
				PrivateData: model.TaskPrivateData{
					UpstreamTaskID: upstreamTaskID, AsyncImage: true,
					BillingSource: BillingSourceWallet, TokenId: tokenID,
					BillingContext: &model.TaskBillingContext{
						OriginModelName: "usage-image-model", ModelRatio: 1, GroupRatio: 1,
						CompletionRatio: tt.completionRatio,
					},
				},
			}
			require.NoError(t, model.DB.Create(task).Error)

			err := UpdateImageTasks(context.Background(), map[int][]string{
				channelID: {upstreamTaskID},
			}, map[string]*model.Task{upstreamTaskID: task})
			require.NoError(t, err)

			var reloaded model.Task
			require.NoError(t, model.DB.Where("task_id = ?", upstreamTaskID).First(&reloaded).Error)
			require.Equal(t, model.TaskStatus(model.TaskStatusSuccess), reloaded.Status)
			require.Equal(t, tt.expectedQuota, reloaded.Quota)
			require.NotNil(t, reloaded.PrivateData.BillingContext)

			var user model.User
			require.NoError(t, model.DB.Where("id = ?", userID).First(&user).Error)
			require.Equal(t, tt.expectedUserQuota, user.Quota)
			var token model.Token
			require.NoError(t, model.DB.Where("id = ?", tokenID).First(&token).Error)
			require.Equal(t, tt.expectedToken, token.RemainQuota)

			var channel model.Channel
			require.NoError(t, model.DB.Where("id = ?", channelID).First(&channel).Error)
			require.Equal(t, int64(tt.expectedQuota), channel.UsedQuota)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("user_id = ? AND type = ?", userID, model.LogTypeConsume).Find(&logs).Error)
			require.Len(t, logs, 1)
			require.Equal(t, tt.expectedQuota, logs[0].Quota)
			require.Equal(t, tt.inputTokens, logs[0].PromptTokens)
			require.Equal(t, tt.outputTokens, logs[0].CompletionTokens)

			// Reprocessing the same terminal payload must not bill twice.
			require.NoError(t, UpdateImageTasks(context.Background(), map[int][]string{
				channelID: {upstreamTaskID},
			}, map[string]*model.Task{upstreamTaskID: &reloaded}))
			var afterRepeat model.User
			require.NoError(t, model.DB.Where("id = ?", userID).First(&afterRepeat).Error)
			require.Equal(t, tt.expectedUserQuota, afterRepeat.Quota)
			var logsAfterRepeat int64
			require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("user_id = ? AND type = ?", userID, model.LogTypeConsume).Count(&logsAfterRepeat).Error)
			require.Equal(t, int64(1), logsAfterRepeat)
		})
	}
}

func TestUpdateImageTasksUsesFrozenCompletionRatio(t *testing.T) {
	truncate(t)
	upstreamTaskID := "usage-image-completion-ratio"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"usage-image-completion-ratio","state":"succeeded","progress":100,
			"data":{"images":[{"url":"https://cdn.example.com/output.png"}]},
			"usage":{"input_tokens":100,"output_tokens":200,"total_tokens":300}
		}`))
	}))
	defer upstream.Close()

	const userID, tokenID, channelID = 711, 712, 713
	require.NoError(t, model.DB.Create(&model.User{Id: userID, Username: "ratio-user", Quota: 9000, Status: common.UserStatusEnabled}).Error)
	require.NoError(t, model.DB.Create(&model.Token{Id: tokenID, UserId: userID, Name: "ratio-token", Key: "sk-token", Status: common.TokenStatusEnabled, RemainQuota: 4000}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: channelID, Type: constant.ChannelTypeOpenAI, Key: "sk-upstream", BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled, Name: "ratio-image"}).Error)

	now := time.Now().Unix()
	task := &model.Task{
		TaskID: upstreamTaskID, UserId: userID, ChannelId: channelID, TokenId: tokenID,
		Action: constant.TaskActionGenerate, Status: model.TaskStatusSubmitted, Progress: "0%",
		CreatedAt: now, UpdatedAt: now, SubmitTime: now, Quota: 1000,
		Platform:   constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeOpenAI)),
		Properties: model.Properties{OriginModelName: "usage-image-model"},
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: upstreamTaskID, AsyncImage: true, BillingSource: BillingSourceWallet, TokenId: tokenID,
			BillingContext: &model.TaskBillingContext{OriginModelName: "usage-image-model", ModelRatio: 1, GroupRatio: 1, CompletionRatio: 2},
		},
	}
	require.NoError(t, model.DB.Create(task).Error)
	require.NoError(t, UpdateImageTasks(context.Background(), map[int][]string{channelID: {upstreamTaskID}}, map[string]*model.Task{upstreamTaskID: task}))

	var reloaded model.Task
	require.NoError(t, model.DB.Where("task_id = ?", upstreamTaskID).First(&reloaded).Error)
	require.Equal(t, 500, reloaded.Quota)
}

func TestUpdateVideoTasksPollsConfigurableProfile(t *testing.T) {
	truncate(t)

	upstreamTaskID := "dashscope-task"
	originGetTaskAdaptorFunc := GetTaskAdaptorFunc
	adaptor := &profileAwarePollingAdaptor{}
	GetTaskAdaptorFunc = func(platform constant.TaskPlatform) TaskPollingAdaptor {
		require.Equal(t, constant.TaskPlatform("41"), platform)
		return adaptor
	}
	t.Cleanup(func() { GetTaskAdaptorFunc = originGetTaskAdaptorFunc })

	channel := model.Channel{
		Id:      901,
		Type:    constant.ChannelTypeConfigurable,
		Key:     "sk-upstream",
		BaseURL: common.GetPointer("https://dashscope.aliyuncs.com"),
		Status:  common.ChannelStatusEnabled,
		Name:    "happyhorse",
		Models:  "happyhorse-1.0-t2v",
		Group:   "default",
	}
	channel.SetSetting(dto.ChannelSettings{
		Protocol: &dto.ChannelProtocolSettings{
			ProfileID: "happyhorse-video",
		},
	})
	require.NoError(t, model.DB.Create(&channel).Error)

	now := time.Now().Unix()
	task := &model.Task{
		TaskID:     "task_public",
		UserId:     7,
		ChannelId:  channel.Id,
		Action:     constant.TaskActionGenerate,
		Status:     model.TaskStatusSubmitted,
		Progress:   "0%",
		CreatedAt:  now,
		UpdatedAt:  now,
		SubmitTime: now,
		Platform:   constant.TaskPlatform("41"),
		Properties: model.Properties{
			OriginModelName:   "happyhorse-1.0-t2v",
			UpstreamModelName: "happyhorse-1.0-t2v",
		},
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: upstreamTaskID,
		},
	}
	require.NoError(t, model.DB.Create(task).Error)

	err := UpdateVideoTasks(context.Background(), task.Platform, map[int][]string{channel.Id: []string{upstreamTaskID}}, map[string]*model.Task{upstreamTaskID: task})
	require.NoError(t, err)

	var reloaded model.Task
	require.NoError(t, model.DB.Where("task_id = ?", task.TaskID).First(&reloaded).Error)
	require.Equal(t, model.TaskStatus(model.TaskStatusSuccess), reloaded.Status)
	require.Equal(t, "100%", reloaded.Progress)
	require.Equal(t, "https://dashscope-result/video.mp4", reloaded.PrivateData.ResultURL)
	require.Contains(t, string(reloaded.Data), `"request_id":"req-1"`)
	require.Equal(t, "happyhorse-video", adaptor.profileID)
	require.Equal(t, constant.ChannelTypeConfigurable, adaptor.channelType)
}

type fakeSunoPollingAdaptor struct {
	response string
}

type profileAwarePollingAdaptor struct {
	profileID    string
	channelType  int
	baseURL      string
	key          string
	fetchTaskID  string
	parseProfile string
}

func (a *profileAwarePollingAdaptor) Init(info *relaycommon.RelayInfo) {
	if info != nil && info.ChannelMeta != nil {
		a.channelType = info.ChannelMeta.ChannelType
		a.baseURL = info.ChannelMeta.ChannelBaseUrl
		a.key = info.ChannelMeta.ApiKey
		if info.ChannelMeta.ChannelSetting.Protocol != nil {
			a.profileID = info.ChannelMeta.ChannelSetting.Protocol.ProfileID
		}
	}
}

func (a *profileAwarePollingAdaptor) FetchTask(baseURL string, key string, body map[string]any, proxy string) (*http.Response, error) {
	a.baseURL = baseURL
	a.key = key
	a.fetchTaskID, _ = body["task_id"].(string)
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"request_id":"req-1","output":{"task_id":"dashscope-task","task_status":"SUCCEEDED","video_url":"https://dashscope-result/video.mp4"},"usage":{"duration":5,"ratio":"16:9"}}`)),
	}, nil
}

func (a *profileAwarePollingAdaptor) ParseTaskResult(body []byte) (*relaycommon.TaskInfo, error) {
	a.parseProfile = a.profileID
	if a.profileID != "happyhorse-video" {
		return relaycommon.FailTaskInfo("missing configurable profile"), nil
	}
	return &relaycommon.TaskInfo{
		TaskID:   a.fetchTaskID,
		Status:   string(model.TaskStatusSuccess),
		Url:      "https://dashscope-result/video.mp4",
		Progress: "100%",
	}, nil
}

func (a *profileAwarePollingAdaptor) AdjustBillingOnComplete(task *model.Task, taskResult *relaycommon.TaskInfo) int {
	return 0
}

func (a fakeSunoPollingAdaptor) Init(info *relaycommon.RelayInfo) {}

func (a fakeSunoPollingAdaptor) FetchTask(baseURL string, key string, body map[string]any, proxy string) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(a.response)),
	}, nil
}

func (a fakeSunoPollingAdaptor) ParseTaskResult(body []byte) (*relaycommon.TaskInfo, error) {
	return nil, nil
}

func (a fakeSunoPollingAdaptor) AdjustBillingOnComplete(task *model.Task, taskResult *relaycommon.TaskInfo) int {
	return 0
}

func TestUpdateSunoTasksKeepsMultiOutputTaskPendingUntilAllChildrenSucceed(t *testing.T) {
	truncate(t)

	upstreamOne := "upstream_1"
	upstreamTwo := "upstream_2"
	now := time.Now().Unix()
	baseURL := "https://api.wike.cc"
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:      35,
		Type:    constant.ChannelTypeSunoAPI,
		Key:     "suno-key",
		BaseURL: &baseURL,
		Status:  common.ChannelStatusEnabled,
		Name:    "suno",
	}).Error)

	task := &model.Task{
		TaskID:    "task_public",
		UserId:    7,
		ChannelId: 35,
		Action:    constant.SunoActionMusic,
		Status:    model.TaskStatusQueued,
		Progress:  "0%",
		CreatedAt: now,
		UpdatedAt: now,
		Platform:  constant.TaskPlatformSuno,
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: upstreamOne + "," + upstreamTwo,
		},
		Data: []byte(`null`),
	}
	require.NoError(t, model.DB.Create(task).Error)

	originGetTaskAdaptorFunc := GetTaskAdaptorFunc
	GetTaskAdaptorFunc = func(platform constant.TaskPlatform) TaskPollingAdaptor {
		require.Equal(t, constant.TaskPlatformSuno, platform)
		return fakeSunoPollingAdaptor{response: `{"code":"success","data":[{"task_id":"upstream_1","status":"SUCCESS","data":[{"id":"song_1","audio_url":"https://cdn.example/song1.mp3"}]},{"task_id":"upstream_2","status":"QUEUED","data":null}]}`}
	}
	t.Cleanup(func() { GetTaskAdaptorFunc = originGetTaskAdaptorFunc })

	err := UpdateSunoTasks(context.Background(), map[int][]string{35: []string{upstreamOne, upstreamTwo}}, map[string]*model.Task{
		upstreamOne: task,
		upstreamTwo: task,
	})
	require.NoError(t, err)

	var reloaded model.Task
	require.NoError(t, model.DB.Where("task_id = ?", "task_public").First(&reloaded).Error)
	require.Equal(t, model.TaskStatus(model.TaskStatusQueued), reloaded.Status)
	require.NotEqual(t, "100%", reloaded.Progress)
	require.Zero(t, reloaded.FinishTime)

	var songs []dto.SunoSong
	require.NoError(t, common.Unmarshal(reloaded.Data, &songs))
	require.Len(t, songs, 1)
	require.Equal(t, "song_1", songs[0].ID)
}

func TestUpdateSunoTasksMergesAllSuccessfulChildOutputs(t *testing.T) {
	truncate(t)

	upstreamOne := "upstream_1"
	upstreamTwo := "upstream_2"
	now := time.Now().Unix()
	baseURL := "https://api.wike.cc"
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:      35,
		Type:    constant.ChannelTypeSunoAPI,
		Key:     "suno-key",
		BaseURL: &baseURL,
		Status:  common.ChannelStatusEnabled,
		Name:    "suno",
	}).Error)

	task := &model.Task{
		TaskID:    "task_public_success",
		UserId:    7,
		ChannelId: 35,
		Action:    constant.SunoActionMusic,
		Status:    model.TaskStatusQueued,
		Progress:  "0%",
		CreatedAt: now,
		UpdatedAt: now,
		Platform:  constant.TaskPlatformSuno,
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: upstreamOne + "," + upstreamTwo,
		},
		Data: []byte(`null`),
	}
	require.NoError(t, model.DB.Create(task).Error)

	originGetTaskAdaptorFunc := GetTaskAdaptorFunc
	GetTaskAdaptorFunc = func(platform constant.TaskPlatform) TaskPollingAdaptor {
		require.Equal(t, constant.TaskPlatformSuno, platform)
		return fakeSunoPollingAdaptor{response: `{"code":"success","data":[{"task_id":"upstream_1","status":"SUCCESS","finish_time":111,"data":[{"id":"song_1","audio_url":"https://cdn.example/song1.mp3"}]},{"task_id":"upstream_2","status":"SUCCESS","finish_time":222,"data":[{"id":"song_2","audio_url":"https://cdn.example/song2.mp3"}]}]}`}
	}
	t.Cleanup(func() { GetTaskAdaptorFunc = originGetTaskAdaptorFunc })

	err := UpdateSunoTasks(context.Background(), map[int][]string{35: []string{upstreamOne, upstreamTwo}}, map[string]*model.Task{
		upstreamOne: task,
		upstreamTwo: task,
	})
	require.NoError(t, err)

	var reloaded model.Task
	require.NoError(t, model.DB.Where("task_id = ?", "task_public_success").First(&reloaded).Error)
	require.Equal(t, model.TaskStatus(model.TaskStatusSuccess), reloaded.Status)
	require.Equal(t, "100%", reloaded.Progress)
	require.EqualValues(t, 222, reloaded.FinishTime)

	var songs []dto.SunoSong
	require.NoError(t, common.Unmarshal(reloaded.Data, &songs))
	require.Len(t, songs, 2)
	require.Equal(t, "song_1", songs[0].ID)
	require.Equal(t, "song_2", songs[1].ID)
}

func TestImagePollBatchChannelIsolationAndRelease(t *testing.T) {
	truncate(t)
	oldLimit, oldTimeout, oldFetch := constant.TaskQueryLimit, constant.TaskTimeoutMinutes, ConfigurableImageTaskFetcher
	constant.TaskQueryLimit, constant.TaskTimeoutMinutes = 100, 0
	t.Cleanup(func() {
		constant.TaskQueryLimit, constant.TaskTimeoutMinutes, ConfigurableImageTaskFetcher = oldLimit, oldTimeout, oldFetch
	})
	for _, id := range []int{41, 42} {
		require.NoError(t, model.DB.Create(&model.Channel{Id: id, Type: constant.ChannelTypeConfigurable, Name: fmt.Sprint(id), Key: "channel", Status: common.ChannelStatusEnabled}).Error)
	}
	seen := map[string]int{}
	ConfigurableImageTaskFetcher = func(ctx context.Context, ch *model.Channel, task *model.Task, id, key, proxy string) ([]byte, int, bool, error) {
		require.Equal(t, "same-id", id)
		require.Equal(t, task.ChannelId, ch.Id)
		require.Equal(t, "key-"+task.TaskID, key)
		seen[task.TaskID]++
		return []byte(fmt.Sprintf(`{"state":"succeeded","data":{"images":[{"url":"https://example.org/%s.png"}]}}`, task.TaskID)), 200, true, nil
	}
	const n = 67
	for i := range n {
		id := fmt.Sprint(i)
		require.NoError(t, model.DB.Create(&model.Task{TaskID: id, Status: model.TaskStatusSubmitted, ChannelId: 41 + i%2, PrivateData: model.TaskPrivateData{AsyncImage: true, UpstreamTaskID: "same-id", Key: "key-" + id}}).Error)
	}
	progress := 0
	result := RunTaskPollingOnce(t.Context(), func(done, total int) { require.Greater(t, done, progress); require.Equal(t, n, total); progress = done })
	require.Equal(t, n, progress)
	require.Equal(t, 2, result["total_channels"])
	require.Equal(t, 2, result["processed_channels"])
	var tasks []*model.Task
	require.NoError(t, model.DB.Find(&tasks).Error)
	require.Len(t, tasks, n)
	for _, task := range tasks {
		require.Equal(t, 1, seen[task.TaskID])
		require.EqualValues(t, model.TaskStatusSuccess, task.Status)
		require.Equal(t, "https://example.org/"+task.TaskID+".png", task.PrivateData.ResultURL)
	}
	// The poller must release only its own references after a completed CAS.
	group := []*model.Task{tasks[0]}
	require.NoError(t, updateImageTasks(t.Context(), group[0].ChannelId, group))
	require.Nil(t, group[0])
	require.NotEmpty(t, tasks[0].Data)
}

func TestImagePollCanceledOrOversizedKeepsOriginal(t *testing.T) {
	truncate(t)
	started := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/tasks/too-large" {
			w.Header().Set("Content-Length", "99999999999")
			w.WriteHeader(http.StatusOK)
			return
		}
		close(started)
		<-r.Context().Done()
	}))
	defer upstream.Close()
	ch := &model.Channel{Id: 19, Type: constant.ChannelTypeOpenAI, Key: "key", BaseURL: &upstream.URL}
	for _, id := range []string{"too-large", "cancel"} {
		task := &model.Task{TaskID: id, ChannelId: 19, Quota: 30, Data: []byte(`{"keep":true}`), Status: model.TaskStatusSubmitted, PrivateData: model.TaskPrivateData{UpstreamTaskID: id, AsyncImage: true}}
		require.NoError(t, model.DB.Create(task).Error)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		done := make(chan error, 1)
		go func() { done <- updateImageSingleTask(ctx, ch, task) }()
		if id == "cancel" {
			select {
			case <-started:
			case <-ctx.Done():
				cancel()
				t.Fatal("no poll request")
			}
			cancel()
		}
		err := <-done
		cancel()
		if id == "cancel" {
			require.ErrorIs(t, err, context.Canceled)
		} else {
			require.ErrorIs(t, err, common.ErrImageResponseTooLarge)
		}
		var saved model.Task
		require.NoError(t, model.DB.First(&saved, task.ID).Error)
		require.Equal(t, id, saved.PrivateData.UpstreamTaskID)
		require.JSONEq(t, `{"keep":true}`, string(saved.Data))
		require.EqualValues(t, model.TaskStatusSubmitted, saved.Status)
		require.Equal(t, 30, saved.Quota)
	}
	require.Zero(t, countLogs(t))
}

func TestImagePollCompetingSettlement(t *testing.T) {
	truncate(t)
	const user, token, channel = 711, 712, 713
	seedUser(t, user, 90000)
	seedToken(t, token, user, "poll-competition", 90000)
	seedChannel(t, channel)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token).Update("used_quota", 10000).Error)
	task := makeTask(user, channel, 10000, token, BillingSourceWallet, 0)
	task.PrivateData.AsyncImage = true
	task.PrivateData.BillingContext = nil
	task.PrivateData.PendingImageSettlement = &model.ImageSettlement{Quota: 6000, Usage: &dto.Usage{InputTokens: 20, OutputTokens: 40}, Data: []byte(`{"state":"succeeded","receipt":"preserve"}`)}
	require.NoError(t, model.DB.Create(task).Error)
	// Two independent readers see the same version before they compete.
	page, err := new(model.TaskPollCursor).NextPage(t.Context(), 5)
	require.NoError(t, err)
	require.Len(t, page, 1)
	arrived, release, done := make(chan bool, 2), make(chan struct{}), make(chan error, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for range 2 {
		go func() {
			done <- page.Walk(ctx, func(rows []*model.Task) {
				arrived <- len(rows) == 1
				select {
				case <-release:
				case <-ctx.Done():
					return
				}
				pollTaskBatch(ctx, rows, map[pollChannel]bool{})
			})
		}()
	}
	for range 2 {
		select {
		case valid := <-arrived:
			require.True(t, valid)
		case <-ctx.Done():
			t.Fatal("pollers stalled")
		}
	}
	close(release)
	for range 2 {
		require.NoError(t, <-done)
	}
	var saved model.Task
	require.NoError(t, model.DB.First(&saved, task.ID).Error)
	require.JSONEq(t, `{"state":"succeeded","receipt":"preserve"}`, string(saved.Data))
	require.Nil(t, saved.PrivateData.PendingImageSettlement)
	require.EqualValues(t, model.TaskStatusSuccess, saved.Status)
	require.Equal(t, 6000, saved.Quota)
	require.Equal(t, 94000, getUserQuota(t, user))
	require.Equal(t, 94000, getTokenRemainQuota(t, token))
	require.EqualValues(t, 1, countLogs(t))
}
