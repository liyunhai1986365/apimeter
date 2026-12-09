package controller

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const tokenStackUpstream = "/api/v1/private/sd2/generations/tasks"
const tokenStackArk = "/api/v3/contents/generations/tasks"

func tokenStackTestRouter(t *testing.T, publicModel, upstreamModel string, transport arkLiveTransport) *gin.Engine {
	t.Helper()
	r := seedanceTestRouter(t, "https://tokenstack.invalid", "mock-account", publicModel)
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	ch.Type = constant.ChannelTypeConfigurable
	mapping := common.GetJsonString(map[string]string{publicModel: upstreamModel})
	ch.ModelMapping = &mapping
	ch.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: relaycommon.TokenStackProfileID}})
	require.NoError(t, model.DB.Save(ch).Error)
	r.POST("/v1/videos", middleware.TokenAuth(), middleware.Distribute(), RelayTask)
	r.GET("/v1/videos/:task_id", middleware.TokenAuth(), middleware.DistributeVideoTaskFetch(), RelayTaskFetch)
	client := service.GetHttpClient()
	old := client.Transport
	t.Cleanup(func() { client.Transport = old })
	client.Transport = transport
	return r
}

func tokenStackTestResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func tokenStackTestPrice(t *testing.T, modelName, expr string) {
	t.Helper()
	oldMode, oldExpr := common.GetJsonString(billing_setting.GetBillingModeCopy()), common.GetJsonString(billing_setting.GetBillingExprCopy())
	t.Cleanup(func() {
		billing_setting.UpdateBillingField("billing_mode", oldMode)
		billing_setting.UpdateBillingField("billing_expr", oldExpr)
	})
	require.NoError(t, billing_setting.SmokeTestExpr(expr))
	billing_setting.UpdateBillingField("billing_mode", common.GetJsonString(map[string]string{modelName: "tiered_expr"}))
	billing_setting.UpdateBillingField("billing_expr", common.GetJsonString(map[string]string{modelName: expr}))
}

func TestTokenStackGatewayBilling(t *testing.T) {
	const public = "customer-video"
	// TokenStack and the gateway can both issue IDs with a task_ prefix.
	const platform = "task_tokenstack_platform"
	const official = "cgt-film"
	const tokens = `(p+c) * (param("tokenstack.has_video_input") == true ? 2 : 4)`
	const seconds = `(response("duration") ?? param("tokenstack.duration") ?? 5) * (param("tokenstack.resolution") == "1080p" ? 0.08 : 0.04) * 1000000`
	for _, tc := range []struct {
		name, modelName, entry, input, wire, expr, terminal string
		reserve, final                                      int
		hasOfficial                                         bool
	}{
		{"standard_generic", "doubao-seedance-2-0-260128", "/v1/videos", `"prompt":"scene","image":"https://example.invalid/frame","metadata":{"duration":5,"resolution":"720p","seed":0,"watermark":false},"tokenstack":{"has_video_input":true}`, `"content":[{"type":"text","text":"scene"},{"type":"image_url","image_url":{"url":"https://example.invalid/frame"},"role":"first_frame"}],"duration":5,"resolution":"720p","seed":0,"watermark":false`, tokens, `"status":"succeeded","content":{"video_url":"https://example.invalid/video"},"usage":{"total_tokens":100000,"completion_tokens":100000}`, 217800, 200000, true},
		{"max_native_reference", "dreamina-seedance-2-5-260628-max", tokenStackArk, `"content":[{"type":"video_url","role":"reference_video","video_url":{"url":"https://example.invalid/in"}}],"duration":4,"resolution":"720p","generate_audio":false,"priority":0`, `"content":[{"type":"video_url","role":"reference_video","video_url":{"url":"https://example.invalid/in"}}],"duration":4,"resolution":"720p","generate_audio":false,"priority":0`, tokens, `"status":"succeeded","content":{"video_url":"https://example.invalid/video"},"usage":{"total_tokens":173700,"completion_tokens":87300}`, 87300, 173700, true},
		{"tx_generic", "tx-seedance-2-5", "/v1/videos", `"prompt":"scene","metadata":{"duration":12,"resolution":"1080p"}`, `"content":[{"type":"text","text":"scene"}],"duration":12,"resolution":"1080p"`, seconds, `"status":"succeeded","duration":12,"resolution":"1080p","content":{"video_url":"https://example.invalid/video"}`, 480000, 480000, false},
		{"failed_refund", "tx-seedance-2-0", tokenStackArk, `"content":[{"type":"text","text":"scene"}]`, `"content":[{"type":"text","text":"scene"}]`, seconds, `"status":"failed","error":{"code":"InvalidAsset","message":"asset expired"}`, 100000, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			fetch := fmt.Sprintf(`{"id":%q,"platform_task_id":%q,"task_id":%q,"volc_task_id":null,"status":"queued"}`, platform, platform, platform)
			r := tokenStackTestRouter(t, public, tc.modelName, func(req *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, "Bearer mock-account", req.Header.Get("Authorization"))
				if req.Method == http.MethodPost {
					require.Equal(t, tokenStackUpstream, req.URL.Path)
					body, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					require.JSONEq(t, fmt.Sprintf(`{"model":%q,%s}`, tc.modelName, tc.wire), string(body))
					return tokenStackTestResponse(fmt.Sprintf(`{"id":%q}`, platform)), nil
				}
				require.Equal(t, http.MethodGet, req.Method)
				require.Equal(t, tokenStackUpstream+"/"+platform, req.URL.Path)
				return tokenStackTestResponse(fetch), nil
			})
			tokenStackTestPrice(t, public, tc.expr)
			resp := seedanceCall(r, "POST", tc.entry, fmt.Sprintf(`{"model":%q,%s}`, public, tc.input), 1)
			require.Equal(t, 200, resp.Code, resp.Body.String())
			id := gjson.GetBytes(resp.Body.Bytes(), "id").String()
			require.NotEmpty(t, id)
			if tc.entry == tokenStackArk {
				require.Equal(t, platform, id)
			} else {
				require.True(t, strings.HasPrefix(id, "task_"))
			}
			task, found, err := model.GetByTaskIDOrUpstreamID(1, platform)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, tc.reserve, task.Quota)
			checkBalance := func(spend int) {
				t.Helper()
				var user model.User
				var token model.Token
				require.NoError(t, model.DB.First(&user, 1).Error)
				require.NoError(t, model.DB.First(&token, 1).Error)
				require.Equal(t, 10000000-spend, user.Quota)
				require.Equal(t, user.Quota, token.RemainQuota)
			}
			checkBalance(tc.reserve)
			denied := seedanceCall(r, "GET", tc.entry+"/"+id, "", 2)
			require.NotEqual(t, 200, denied.Code)
			require.Equal(t, 1, calls)
			first := seedanceCall(r, "GET", tc.entry+"/"+id, "", 1)
			require.Equal(t, 200, first.Code, first.Body.String())
			stale, _, err := model.GetByTaskId(1, task.TaskID)
			require.NoError(t, err)
			display, volc := platform, "null"
			if tc.hasOfficial {
				display, volc = official, fmt.Sprintf("%q", official)
				fetch = fmt.Sprintf(`{"id":%q,"platform_task_id":%q,"task_id":%q,"volc_task_id":%s,"status":"queued"}`, display, platform, platform, volc)
				learned := seedanceCall(r, "GET", tokenStackArk+"/"+platform, "", 1)
				require.Equal(t, 200, learned.Code, learned.Body.String())
				require.Equal(t, official, gjson.GetBytes(learned.Body.Bytes(), "id").String())
				require.Equal(t, platform, gjson.GetBytes(learned.Body.Bytes(), "platform_task_id").String())
				require.False(t, gjson.GetBytes(learned.Body.Bytes(), "task_id").Exists())
				byID, ok, err := model.GetByTaskIDOrUpstreamID(1, official)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, task.TaskID, byID.TaskID)
				won, err := stale.UpdateWithStatus(stale.Status)
				require.NoError(t, err)
				require.False(t, won, "stale same-status writer cannot erase official ID")
			}
			fetch = fmt.Sprintf(`{"id":%q,"platform_task_id":%q,"volc_task_id":%s,"task_id":"task_supplier","billing":{"charged":9999},%s}`, display, platform, volc, tc.terminal)
			for _, path := range []string{tc.entry + "/" + id, tokenStackArk + "/" + display, "/v1/videos/" + task.TaskID} {
				res := seedanceCall(r, "GET", path, "", 1)
				require.Equal(t, 200, res.Code, res.Body.String())
				require.NotContains(t, res.Body.String(), "charged")
				require.NotContains(t, res.Body.String(), "task_supplier")
				if tc.final > 0 {
					require.Contains(t, res.Body.String(), "https://example.invalid/video")
				} else {
					require.Contains(t, res.Body.String(), "asset expired")
				}
				saved, _, err := model.GetByTaskId(1, task.TaskID)
				require.NoError(t, err)
				require.Equal(t, tc.final, saved.Quota)
				require.NotContains(t, string(saved.Data), "charged")
				require.Equal(t, platform, gjson.GetBytes(saved.Data, "platform_task_id").String())
				require.False(t, gjson.GetBytes(saved.Data, "task_id").Exists())
				checkBalance(tc.final)
			}
		})
	}
}

func TestTokenStackPollingIdentity(t *testing.T) {
	const platform = "platform-1"
	var fetch string
	calls := 0
	tokenStackTestRouter(t, "public", "doubao-seedance-2-0-260128", func(req *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, tokenStackUpstream+"/"+platform, req.URL.Path)
		return tokenStackTestResponse(fetch), nil
	})
	original := service.GetTaskAdaptorFunc
	service.GetTaskAdaptorFunc = func(_ constant.TaskPlatform) service.TaskPollingAdaptor { return &configurable.TaskAdaptor{} }
	t.Cleanup(func() { service.GetTaskAdaptorFunc = original })
	for _, worker := range []string{"service", "controller"} {
		t.Run(worker, func(t *testing.T) {
			task := &model.Task{TaskID: "task_" + worker, UserId: 1, ChannelId: 20, Status: model.TaskStatusQueued, Quota: 123, Properties: model.Properties{UpstreamModelName: "doubao-seedance-2-0-260128"}, PrivateData: model.TaskPrivateData{TokenStack: &relaycommon.TokenStackVideoOptions{Duration: 5, Resolution: "720p"}, UpstreamTaskID: platform, Key: "mock-account", BillingContext: &model.TaskBillingContext{PerCallBilling: true}}}
			require.NoError(t, task.Insert())
			poll := func() {
				t.Helper()
				before := calls
				const p = constant.TaskPlatform("999")
				groups := map[int][]string{20: {platform}}
				tasks := map[string]*model.Task{platform: task}
				if worker == "service" {
					require.NoError(t, service.UpdateVideoTasks(context.Background(), p, groups, tasks))
				} else {
					require.NoError(t, UpdateVideoTaskAll(context.Background(), p, groups, tasks))
				}
				require.Equal(t, before+1, calls)
				var saved model.Task
				require.NoError(t, model.DB.First(&saved, task.ID).Error)
				task = &saved
			}
			for _, invalid := range []string{`{"id":"platform-1","status":"succeeded"}`, `{"id":"cgt-wrong","platform_task_id":"other","volc_task_id":"cgt-wrong","status":"failed"}`, `{"id":"cgt-conflict","platform_task_id":"platform-1","volc_task_id":"cgt-first","status":"running"}`, `{"id":"platform-1","platform_task_id":"platform-1","volc_task_id":null,"status":"succeeded","content":{"video_url":"https://example.invalid/video"},"usage":{"completion_tokens":1}}`} {
				fetch = invalid
				poll()
				require.EqualValues(t, model.TaskStatusQueued, task.Status)
				require.Empty(t, task.PrivateData.OfficialTaskID)
				require.Equal(t, 123, task.Quota)
			}
			fetch = `{"id":"cgt-first","volc_task_id":"cgt-first","platform_task_id":"platform-1","status":"running"}`
			poll()
			require.Equal(t, "cgt-first", task.PrivateData.OfficialTaskID)
			fetch = `{"id":"cgt-other","volc_task_id":"cgt-other","platform_task_id":"platform-1","status":"failed"}`
			poll()
			require.EqualValues(t, model.TaskStatusInProgress, task.Status)
			require.Equal(t, "cgt-first", task.PrivateData.OfficialTaskID)
			fetch = `{"id":"cgt-first","volc_task_id":"cgt-first","platform_task_id":"platform-1","status":"succeeded","content":{"video_url":"https://example.invalid/video"},"usage":{"total_tokens":12},"billing":{"charged":888}}`
			poll()
			require.EqualValues(t, model.TaskStatusSuccess, task.Status)
			require.NotContains(t, string(task.Data), "charged")
		})
	}
}

func TestTokenStackMappedDurationValidation(t *testing.T) {
	for _, tc := range []struct{ name, upstream, path, fields string }{
		{"tx-auto-generic", "tx-seedance-2-5", "/v1/videos", `"prompt":"scene","metadata":{"duration":-1}`},
		{"tx-auto-native", "tx-seedance-2-0", tokenStackArk, `"content":[{"type":"text","text":"scene"}],"duration":-1`},
		{"standard-2.0-max-duration", "doubao-seedance-2-0-260128", "/v1/videos", `"prompt":"scene","seconds":"16"`},
		{"2.5-invalid-duration", "doubao-seedance-2-5-260628", "/v1/videos", `"prompt":"scene","metadata":{"duration":31}`},
		{"fractional-metadata-duration", "doubao-seedance-2-5-260628", "/v1/videos", `"prompt":"scene","metadata":{"duration":5.2}`},
		{"zero-duration", "doubao-seedance-2-5-260628", tokenStackArk, `"content":[{"type":"text","text":"scene"}],"duration":0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tokenStackTestRouter(t, "video-alias", tc.upstream, func(*http.Request) (*http.Response, error) { t.Fatal("invalid job reached upstream"); return nil, nil })
			res := seedanceCall(r, "POST", tc.path, `{"model":"video-alias",`+tc.fields+`}`, 1)
			require.Equal(t, http.StatusBadRequest, res.Code, res.Body.String())
			var taskCount int64
			require.NoError(t, model.DB.Model(&model.Task{}).Count(&taskCount).Error)
			require.Zero(t, taskCount)
			var user model.User
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.Equal(t, 10000000, user.Quota)
		})
	}
}

func TestTokenStackPromoteDraft(t *testing.T) {
	const upstreamModel = "doubao-seedance-2-5-260628"
	calls := 0
	r := tokenStackTestRouter(t, "public", upstreamModel, func(req *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "Bearer mock-account", req.Header.Get("Authorization"))
		if req.Method == http.MethodGet {
			require.Equal(t, tokenStackUpstream+"/platform-draft", req.URL.Path)
			return tokenStackTestResponse(`{"id":"cgt-draft","volc_task_id":"cgt-draft","platform_task_id":"platform-draft","status":"succeeded","draft":true,"duration":7,"content":{"video_url":"https://example.invalid/draft"},"usage":{"total_tokens":20000}}`), nil
		}
		require.Equal(t, tokenStackUpstream, req.URL.Path)
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		if calls == 1 {
			require.JSONEq(t, `{"model":"doubao-seedance-2-5-260628","draft":true,"duration":-1,"content":[{"type":"video_url","role":"reference_video","video_url":{"url":"https://example.invalid/in"}}]}`, string(body))
			return tokenStackTestResponse(`{"id":"platform-draft"}`), nil
		}
		require.JSONEq(t, `{"model":"doubao-seedance-2-5-260628","content":[{"type":"draft_task","draft_task":{"id":"platform-draft"}}],"watermark":false}`, string(body))
		return tokenStackTestResponse(`{"id":"platform-final"}`), nil
	})
	makeDraft := seedanceCall(r, "POST", tokenStackArk, `{"model":"public","draft":true,"duration":-1,"content":[{"type":"video_url","role":"reference_video","video_url":{"url":"https://example.invalid/in"}}]}`, 1)
	require.Equal(t, 200, makeDraft.Code, makeDraft.Body.String())
	fetched := seedanceCall(r, "GET", tokenStackArk+"/platform-draft", "", 1)
	require.Equal(t, 200, fetched.Code, fetched.Body.String())
	draft, ok, err := model.GetByTaskIDOrUpstreamID(1, "cgt-draft")
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, draft.PrivateData.SeedanceDraft)
	promote := `{"model":"public","metadata":{"content":[{"type":"draft_task","draft_task":{"id":"` + draft.TaskID + `"}}],"watermark":false}}`
	rejected := seedanceCall(r, "POST", "/v1/videos", promote, 2)
	require.Equal(t, http.StatusNotFound, rejected.Code, rejected.Body.String())
	require.Equal(t, 2, calls)
	// The first authorized group can serve the model on a different channel.
	// Promotion must pin the original channel under the later authorized group.
	db := model.DB
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	ch.Id, ch.Group, ch.Key = 21, "first", "other-account"
	require.NoError(t, db.Create(ch).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "first", Model: "public", ChannelId: 21, Enabled: true}).Error)
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"first":"first","default":"default"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"first":3,"default":1}`))
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 1).Update("group_policy", `{"type":"ordered","groups":["first","default"]}`).Error)
	result := seedanceCall(r, "POST", "/v1/videos", promote, 1)
	require.Equal(t, 200, result.Code, result.Body.String())
	require.Equal(t, 3, calls)
	final, ok, err := model.GetByTaskIDOrUpstreamID(1, "platform-final")
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, final.PrivateData.SeedanceDraft)
	require.Equal(t, 20, final.ChannelId)
	require.Equal(t, "default", final.Group)
	require.Equal(t, float64(1), final.PrivateData.BillingContext.GroupRatio)
	require.Equal(t, &relaycommon.TokenStackVideoOptions{Duration: 7, Resolution: "1080p", HasVideoInput: true}, final.PrivateData.TokenStack)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("key", "rotated-account").Error)
	rejected = seedanceCall(r, "POST", "/v1/videos", promote, 1)
	require.Equal(t, http.StatusNotFound, rejected.Code, rejected.Body.String())
	require.Equal(t, 3, calls)
}

func TestTokenStackAssetsAndVideoReference(t *testing.T) {
	const assetPath = "/api/v1/private/sd2/assets"
	r := assetSecurityRouter(t, "https://sample.invalid", configurable.ArkCompatibleAssetBackend, "")
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	setting := ch.GetSetting()
	setting.Protocol.ProfileID = relaycommon.TokenStackProfileID
	setting.Protocol.ProjectName = ""
	setting.Protocol.AssetLibrary.ArkCompatible = &relaydto.ArkCompatibleAssetSettings{EndpointPath: assetPath, Pagination: "page", APIVersion: "2024-01-01"}
	ch.SetSetting(setting)
	require.NoError(t, validateAssetLibrary(ch, nil))
	require.NoError(t, model.DB.Save(ch).Error)
	cases := []struct{ action, body, result string }{
		{"CreateAssetGroup", `{"Name":"example","GroupType":"AIGC"}`, `{"Id":"group-ts-1"}`},
		{"GetAssetGroup", `{"Id":"group-ts-1"}`, `{"Id":"group-ts-1","GroupType":"AIGC"}`},
		{"ListAssetGroups", `{"PageNumber":1,"PageSize":20,"Filter":{"GroupType":"AIGC"}}`, `{"Items":[{"Id":"group-ts-1","GroupType":"AIGC"}],"TotalCount":1}`},
		{"UpdateAssetGroup", `{"Id":"group-ts-1","Name":"changed"}`, `{}`},
		{"CreateAsset", `{"GroupId":"group-ts-1","URL":"https://example.invalid/img.png","AssetType":"Image"}`, `{"Id":"asset-ts-1"}`},
		{"GetAsset", `{"Id":"asset-ts-1"}`, `{"Id":"asset-ts-1","GroupId":"group-ts-1","AssetType":"Image","Status":"Active","URL":"https://example.invalid/img.png"}`},
		{"ListAssets", `{"PageNumber":1,"PageSize":20,"Filter":{"GroupIds":["group-ts-1"]}}`, `{"Items":[{"Id":"asset-ts-1","GroupId":"group-ts-1","Status":"Active"}],"TotalCount":1}`},
		{"UpdateAsset", `{"Id":"asset-ts-1","Name":"changed"}`, `{}`},
		{"DeleteAsset", `{"Id":"asset-ts-1"}`, `{}`},
		{"DeleteAssetGroup", `{"Id":"group-ts-1"}`, `{}`},
	}
	client := service.GetHttpClient()
	saved := client.Transport
	t.Cleanup(func() { client.Transport = saved })
	index, calls, videoCalls := 0, 0, 0
	client.Transport = arkLiveTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == tokenStackUpstream {
			require.Equal(t, http.MethodPost, req.Method)
			require.Equal(t, "Bearer account-a", req.Header.Get("Authorization"))
			data, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, "asset://asset-ts-1", gjson.GetBytes(data, "content.0.image_url.url").String())
			videoCalls++
			return tokenStackTestResponse(`{"id":"platform-asset-video"}`), nil
		}
		tc := cases[index]
		require.Equal(t, "sample.invalid", req.URL.Host)
		require.Equal(t, "POST", req.Method)
		require.Equal(t, assetPath, req.URL.Path)
		require.Len(t, req.URL.Query(), 2)
		require.Equal(t, tc.action, req.URL.Query().Get("Action"))
		require.Equal(t, "2024-01-01", req.URL.Query().Get("Version"))
		require.Equal(t, "Bearer account-a", req.Header.Get("Authorization"))
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.False(t, gjson.GetBytes(body, "ProjectName").Exists())
		if strings.HasPrefix(tc.action, "List") {
			require.EqualValues(t, 1, gjson.GetBytes(body, "PageNumber").Int())
			require.EqualValues(t, 100, gjson.GetBytes(body, "PageSize").Int())
			require.JSONEq(t, gjson.Get(tc.body, "Filter").Raw, gjson.GetBytes(body, "Filter").Raw)
		} else {
			require.JSONEq(t, tc.body, string(body))
		}
		calls++
		envelope := fmt.Sprintf(`{"ResponseMetadata":{"RequestId":"sample","Action":%q,"Version":"2024-01-01","Service":"ark","Region":"cn-beijing"},"Result":%s}`, tc.action, tc.result)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(envelope)), Request: req}, nil
	})
	for i, tc := range cases {
		index = i
		if tc.action == "DeleteAsset" {
			payload := fmt.Sprintf(`{"model":%q,"content":[{"type":"image_url","role":"first_frame","image_url":{"url":"asset://asset-ts-1"}}]}`, tgxRegressionModel)
			rejected := seedanceCall(r, http.MethodPost, tokenStackArk, payload, 2)
			require.Equal(t, http.StatusNotFound, rejected.Code, rejected.Body.String())
			require.Zero(t, videoCalls)
			allowed := seedanceCall(r, http.MethodPost, tokenStackArk, payload, 1)
			require.Equal(t, http.StatusOK, allowed.Code, allowed.Body.String())
			require.Equal(t, 1, videoCalls)
		}
		out := seedanceCall(r, "POST", "/?Action="+tc.action+"&Version=2024-01-01", tc.body, 1)
		require.Equal(t, http.StatusOK, out.Code, "%s: %s", tc.action, out.Body.String())
		require.Equal(t, tc.action, gjson.GetBytes(out.Body.Bytes(), "ResponseMetadata.Action").String())
		if tc.action == "GetAsset" {
			require.Equal(t, "Active", gjson.GetBytes(out.Body.Bytes(), "Result.Status").String())
		}
	}
	require.Equal(t, len(cases), calls)
	t.Logf("%d group and asset calls matched", calls)
}

func TestTokenStackConcurrentSettlementAndLateOfficialID(t *testing.T) {
	const platform = "platform-concurrent"
	media := "https://example.invalid/refreshed"
	fetches := make(chan struct{}, 2)
	release := make(chan struct{})
	official := false
	r := tokenStackTestRouter(t, "alias", "doubao-seedance-2-5-260628", func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			return tokenStackTestResponse(`{"id":"platform-concurrent"}`), nil
		}
		require.Equal(t, tokenStackUpstream+"/"+platform, req.URL.Path)
		if official {
			return tokenStackTestResponse(fmt.Sprintf(`{"id":"cgt-late","platform_task_id":"platform-concurrent","volc_task_id":"cgt-late","status":"succeeded","content":{"video_url":%q},"usage":{"total_tokens":5000}}`, media)), nil
		}
		fetches <- struct{}{}
		<-release
		return tokenStackTestResponse(`{"id":"platform-concurrent","platform_task_id":"platform-concurrent","volc_task_id":null,"status":"succeeded","content":{"video_url":"https://example.invalid/original"},"usage":{"total_tokens":5000}}`), nil
	})
	tokenStackTestPrice(t, "alias", `(p+c)*4`)
	r.GET("/v1/videos/:task_id/content", middleware.TokenOrUserAuth(), VideoProxy)
	submit := seedanceCall(r, "POST", "/v1/videos", `{"model":"alias","prompt":"scene"}`, 1)
	require.Equal(t, 200, submit.Code, submit.Body.String())
	public := gjson.GetBytes(submit.Body.Bytes(), "id").String()
	done := make(chan int, 2)
	for _, path := range []string{"/v1/videos/" + public, tokenStackArk + "/" + platform} {
		go func(path string) { done <- seedanceCall(r, "GET", path, "", 1).Code }(path)
	}
	// Both queries have loaded the same nonterminal row before either can settle.
	for i := 0; i < 2; i++ {
		select {
		case <-fetches:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("concurrent polls did not reach upstream")
		}
	}
	close(release)
	for i := 0; i < 2; i++ {
		require.Equal(t, 200, <-done)
	}
	official = true
	refreshed := seedanceCall(r, "GET", "/v1/videos/"+public, "", 1)
	require.Equal(t, 200, refreshed.Code, refreshed.Body.String())
	require.Equal(t, "https://example.invalid/refreshed", gjson.GetBytes(refreshed.Body.Bytes(), "metadata.url").String())
	saved, exists, err := model.GetByTaskIDOrUpstreamID(1, "cgt-late")
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, public, saved.TaskID)
	require.Equal(t, media, saved.GetResultURL())
	media = "https://example.invalid/rotated"
	native := seedanceCall(r, "GET", tokenStackArk+"/cgt-late", "", 1)
	require.Equal(t, http.StatusOK, native.Code, native.Body.String())
	require.Equal(t, media, gjson.GetBytes(native.Body.Bytes(), "content.video_url").Str)
	cdn := service.GetSSRFProtectedHTTPClient()
	original := cdn.Transport
	t.Cleanup(func() { cdn.Transport = original })
	cdn.Transport = arkLiveTransport(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, media, req.URL.String())
		return tokenStackTestResponse("video bytes"), nil
	})
	content := seedanceCall(r, "GET", "/v1/videos/"+public+"/content", "", 1)
	require.Equal(t, http.StatusOK, content.Code, content.Body.String())
	require.Equal(t, "video bytes", content.Body.String())
	require.Equal(t, 10000, saved.Quota)
	var user model.User
	var token model.Token
	require.NoError(t, model.DB.First(&user, 1).Error)
	require.NoError(t, model.DB.First(&token, 1).Error)
	require.Equal(t, 10000000-saved.Quota, user.Quota)
	require.Equal(t, user.Quota, token.RemainQuota)
}
