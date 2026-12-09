package controller

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const sandTestSetting = `{"protocol":{"profile_id":"sandai-official-magi-2"}}`
const sandTestRequest = `{"model":"magi-2","parts":[{"type":"text","text":"scene"}],"duration":5,"aspectRatio":"16:9"}`

func sandTestRouter(t *testing.T, baseURL string) *gin.Engine {
	t.Helper()
	r := seedanceTestRouter(t, baseURL, "sand-test-key", relaycommon.MagiModel)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Updates(map[string]any{"type": constant.ChannelTypeConfigurable, "setting": sandTestSetting}).Error)
	for _, path := range []string{relaycommon.SandGenerationsPath, relaycommon.SandArkTasksPath} {
		r.POST(path, middleware.ConfigurableNativeProfile(relaycommon.OfficialMagiProfileID, relayconstant.RelayModeVideoSubmit), middleware.TokenAuth(), middleware.Distribute(), RelayTask)
		r.GET(path+"/:task_id", middleware.ConfigurableNativeProfile(relaycommon.OfficialMagiProfileID, relayconstant.RelayModeVideoFetchByID), middleware.TokenAuth(), middleware.DistributeVideoTaskFetch(), RelayTaskFetch)
	}
	r.POST("/v1/videos", middleware.TokenAuth(), middleware.Distribute(), RelayTask)
	r.GET("/v1/videos/:task_id", middleware.TokenAuth(), middleware.DistributeVideoTaskFetch(), RelayTaskFetch)
	r.GET("/v1/videos/:task_id/content", middleware.TokenOrUserAuth(), VideoProxy)
	return r
}

func sandTestPrice(t *testing.T, expr string) {
	t.Helper()
	oldMode := common.GetJsonString(billing_setting.GetBillingModeCopy())
	oldExpr := common.GetJsonString(billing_setting.GetBillingExprCopy())
	t.Cleanup(func() {
		billing_setting.UpdateBillingField("billing_mode", oldMode)
		billing_setting.UpdateBillingField("billing_expr", oldExpr)
	})
	billing_setting.UpdateBillingField("billing_mode", `{"magi-2":"tiered_expr"}`)
	billing_setting.UpdateBillingField("billing_expr", common.GetJsonString(map[string]string{relaycommon.MagiModel: expr}))
}

func sandTestConsumeLogs(t *testing.T) []*model.Log {
	t.Helper()
	logs, _, err := model.GetUserLogs(1, model.LogTypeConsume, 0, 0, relaycommon.MagiModel, "", 0, 10, "", "", "", "", nil)
	require.NoError(t, err)
	return logs
}

func TestSandGenerationGateway(t *testing.T) {
	const v2, ark = relaycommon.SandGenerationsPath, relaycommon.SandArkTasksPath
	for _, tc := range []struct {
		name, entry, upstream, input, wire, outcome string
		duration                                    int
	}{
		{"native", v2, v2, `{"parts":[{"type":"reference_video","video":{"url":"https://media.test/v"}},{"type":"text","text":"scene"}],"aspectRatio":"16:9","duration":6,"seed":0,"generateAudio":false}`, "", "succeeded", 6},
		{"ark-suffix", ark, ark, `{"content":[{"type":"text","text":"scene --rt 16:9 --dur 7 --rs 1080p"}],"generate_audio":false,"seed":-1}`, "", "succeeded", 7},
		{"ark-refund", ark, ark, `{"content":[{"type":"audio_url","audio_url":{"url":"https://media.test/a"},"role":"reference_audio"}],"ratio":"1:1","duration":8}`, "", "failed", 8},
		{"generic-frames", "/v1/videos", ark, `{"image_url":"https://media.test/i","end_image_url":"https://media.test/e","generate_audio":false}`, `{"model":"magi-2","duration":5,"ratio":"16:9","content":[{"type":"image_url","role":"first_frame","image_url":{"url":"https://media.test/i"}},{"type":"image_url","role":"last_frame","image_url":{"url":"https://media.test/e"}}],"generate_audio":false}`, "succeeded", 5},
		{"generic-references", "/v1/videos", v2, `{"prompt":"scene","image_urls":["https://media.test/i"],"audio_urls":["https://media.test/a"],"seconds":"9","seed":0}`, `{"model":"magi-2","duration":9,"aspectRatio":"16:9","parts":[{"type":"text","text":"scene"},{"type":"reference_image","image":{"url":"https://media.test/i"}},{"type":"reference_audio","audio":{"url":"https://media.test/a"}}],"seed":0}`, "succeeded", 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := `{"model":"magi-2",` + tc.input[1:]
			const upstreamID = "987654321"
			var polls atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "Bearer sand-test-key", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					require.Equal(t, tc.upstream, r.URL.Path)
					b, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					want := tc.wire
					if want == "" {
						want = input
						if tc.name == "ark-suffix" {
							want = strings.TrimSuffix(want, "}") + `,"duration":7}`
						}
					}
					require.JSONEq(t, want, string(b))
					if tc.upstream == v2 {
						w.WriteHeader(http.StatusAccepted)
					}
					fmt.Fprintf(w, `{"id":"%s"}`, upstreamID)
					return
				}
				require.Equal(t, tc.upstream+"/"+upstreamID, r.URL.Path)
				url := fmt.Sprintf("https://media.test/output?signature=%d", polls.Add(1))
				details := fmt.Sprintf(`"content":{"video_url":%q}`, url)
				if tc.upstream == v2 {
					details = fmt.Sprintf(`"createdAt":"2026-11-01T02:00:00.000Z","output":{"videoUrl":%q,"urlExpiresAt":"2026-11-01T03:00:00.000Z"},"error":null`, url)
				}
				if tc.outcome == "failed" {
					details = `"error":{"code":"test_error","message":"generation failed"}`
				}
				fmt.Fprintf(w, `{"id":"%s","status":"%s",%s}`, upstreamID, tc.outcome, details)
			}))
			defer api.Close()
			r := sandTestRouter(t, api.URL)
			sandTestPrice(t, `tier("base",param("duration") * 0.1 * 1000000)`)
			submit := seedanceCall(r, "POST", tc.entry, input, 1)
			status := 200
			if tc.entry == v2 {
				status = 202
			}
			require.Equal(t, status, submit.Code, submit.Body.String())
			id := gjson.Get(submit.Body.String(), "id").String()
			require.NotEmpty(t, id)
			require.NotEqual(t, upstreamID, id)
			if tc.entry != "/v1/videos" {
				_, err := strconv.ParseInt(id, 10, 64)
				require.NoError(t, err)
				require.Equal(t, 404, seedanceCall(r, "GET", tc.entry+"/"+id, "", 2).Code)
			}
			if tc.entry == v2 {
				require.Equal(t, v2+"/"+id, submit.Header().Get("Location"))
			}
			task, exists, err := model.GetByTaskId(1, id)
			require.NoError(t, err)
			require.True(t, exists)
			logs := sandTestConsumeLogs(t)
			require.Len(t, logs, 1)
			require.Equal(t, id, gjson.Get(logs[0].Other, "task_id").Str)
			require.Empty(t, task.PrivateData.BillingContext.BillingRequestInput.Headers)
			require.Equal(t, tc.upstream == ark, task.PrivateData.SandArk)
			charge := int(float64(tc.duration) * common.QuotaPerUnit / 10)
			require.Equal(t, charge, task.Quota)
			for i := range 2 {
				result := seedanceCall(r, "GET", tc.entry+"/"+id, "", 1)
				require.Equal(t, 200, result.Code, result.Body.String())
				require.Equal(t, id, gjson.Get(result.Body.String(), "id").String())
				if tc.entry != "/v1/videos" {
					require.Equal(t, tc.outcome, gjson.Get(result.Body.String(), "status").String())
				}
				if tc.outcome == "succeeded" {
					path := "metadata.url"
					switch tc.entry {
					case v2:
						path = "output.videoUrl"
					case ark:
						path = "content.video_url"
					}
					require.Equal(t, fmt.Sprintf("https://media.test/output?signature=%d", i+1), gjson.Get(result.Body.String(), path).String())
				}
			}
			if tc.outcome == "failed" {
				charge = 0
			}
			var user model.User
			require.NoError(t, model.DB.First(&user, 1).Error)
			require.Equal(t, 10000000-charge, user.Quota)
		})
	}
}

func TestSandCreateErrorDoesNotResubmit(t *testing.T) {
	const id = "987654321098765432"
	for _, tc := range []struct {
		name, entry, payload, details, outcome string
	}{
		{"native_success", relaycommon.SandGenerationsPath, sandTestRequest, `{"generation_id":"` + id + `"}`, "succeeded"},
		{"ark_failure", relaycommon.SandArkTasksPath, `{"model":"magi-2","duration":5,"ratio":"16:9","content":[{"type":"text","text":"scene"}]}`, `{"generation_id":"` + id + `"}`, "failed"},
		{"generic_success", "/v1/videos", `{"model":"magi-2","seconds":"5","prompt":"scene"}`, `{"generation_id":"` + id + `"}`, "succeeded"},
		{"no_id", relaycommon.SandGenerationsPath, sandTestRequest, `{}`, ""},
		{"invalid_id", relaycommon.SandGenerationsPath, sandTestRequest, `{"generation_id":"invalid"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, polls atomic.Int32
			upstreamError := `{"code":"service_unavailable","message":"dispatch unconfirmed","details":` + tc.details + `}`
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "Bearer sand-test-key", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					posts.Add(1)
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(w, upstreamError)
					return
				}
				path := relaycommon.SandGenerationsPath
				if tc.entry == relaycommon.SandArkTasksPath {
					path = tc.entry
				}
				require.Equal(t, path+"/"+id, r.URL.Path)
				polls.Add(1)
				fmt.Fprintf(w, `{"id":"%s","status":%q,"usage":{"total_tokens":10}}`, id, tc.outcome)
			}))
			defer api.Close()
			r := sandTestRouter(t, api.URL)
			sandTestPrice(t, `tier("base", param("duration") * 10000 + c)`)
			errorLog := constant.ErrorLogEnabled
			constant.ErrorLogEnabled = true
			t.Cleanup(func() { constant.ErrorLogEnabled = errorLog })
			common.RetryTimes = 2
			var backup model.Channel
			require.NoError(t, model.DB.First(&backup, 20).Error)
			backup.Id, backup.Key, backup.Name = 21, "backup-key", "backup"
			require.NoError(t, model.DB.Create(&backup).Error)
			createConfigurableResourceAbility(t, model.DB, 21, relaycommon.MagiModel, true, 0)
			res := seedanceCall(r, http.MethodPost, tc.entry, tc.payload, 1)
			require.Equal(t, http.StatusServiceUnavailable, res.Code, res.Body.String())
			if tc.entry == "/v1/videos" {
				require.Contains(t, res.Body.String(), "fail_to_fetch_task")
			} else {
				require.Equal(t, upstreamError, res.Body.String())
			}
			require.EqualValues(t, 1, posts.Load())
			requestID := res.Header().Get(common.RequestIdKey)
			require.NotEmpty(t, requestID)
			admin, _, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 20, "", requestID, "")
			require.NoError(t, err)
			require.Len(t, admin, 1)
			userErrors, _, err := model.GetUserLogs(1, model.LogTypeError, 0, 0, "", "", 0, 10, "", requestID, "", "", nil)
			require.NoError(t, err)
			require.Len(t, userErrors, 1)
			require.Contains(t, userErrors[0].Content, "503")
			var rows []model.Task
			require.NoError(t, model.DB.Find(&rows).Error)
			logs := sandTestConsumeLogs(t)
			if tc.outcome == "" {
				require.Empty(t, rows)
				require.Empty(t, logs)
				issue := submissionByRequest(t, model.DB, requestID)
				require.Equal(t, model.TaskSubmissionUnconfirmed, issue.Status)
				require.Positive(t, issue.ReservedQuota)
				wallet, token, _, _, _ := submissionTestBalances(t)
				require.Equal(t, 10000000-issue.ReservedQuota, wallet)
				require.Equal(t, wallet, token)
				return
			}
			require.Len(t, rows, 1)
			require.Len(t, logs, 1)
			require.Equal(t, id, rows[0].TaskID)
			require.Equal(t, rows[0].TaskID, gjson.Get(logs[0].Other, "task_id").Str)
			require.Equal(t, id, rows[0].GetUpstreamTaskID())
			require.Equal(t, 20, rows[0].ChannelId)
			require.Equal(t, 1, rows[0].TokenId)
			require.Equal(t, tc.entry == relaycommon.SandArkTasksPath, rows[0].PrivateData.SandArk)
			checkBalances := func(quota int) {
				t.Helper()
				var user model.User
				var key model.Token
				require.NoError(t, model.DB.First(&user, 1).Error)
				require.NoError(t, model.DB.First(&key, 1).Error)
				require.Equal(t, 10000000-quota, user.Quota)
				require.Equal(t, 10000000-quota, key.RemainQuota)
			}
			estimated := int(300000 * common.QuotaPerUnit / 1000000)
			require.Equal(t, estimated, rows[0].Quota)
			checkBalances(estimated)
			for range 2 {
				poll := seedanceCall(r, http.MethodGet, tc.entry+"/"+id, "", 1)
				require.Equal(t, http.StatusOK, poll.Code, poll.Body.String())
				require.Equal(t, id, gjson.Get(poll.Body.String(), "id").String())
				actual := 0
				if tc.outcome == "succeeded" {
					actual = int(50010 * common.QuotaPerUnit / 1000000)
				}
				checkBalances(actual)
			}
			require.EqualValues(t, 2, polls.Load())
		})
	}
}

func TestSandRepeatedRecoveryChargesOnce(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(503)
		fmt.Fprint(w, `{"code":"service_unavailable","details":{"generation_id":"975351"}}`)
	}))
	defer upstream.Close()
	router := sandTestRouter(t, upstream.URL)
	backup, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	backup.Id = 21
	require.NoError(t, model.DB.Create(backup).Error)
	createConfigurableResourceAbility(t, model.DB, 21, relaycommon.MagiModel, true, 0)
	var balances []int
	for attempt := range 2 {
		if attempt == 1 {
			require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = ?", 20).Update("enabled", false).Error)
		}
		rr := seedanceCall(router, http.MethodPost, relaycommon.SandGenerationsPath, sandTestRequest, 1)
		require.Equal(t, 503, rr.Code)
		var user model.User
		require.NoError(t, model.DB.First(&user, 1).Error)
		balances = append(balances, user.Quota)
	}
	var rows []model.Task
	require.NoError(t, model.DB.Where("task_id = ?", "975351").Find(&rows).Error)

	require.Len(t, rows, 1)
	require.Len(t, sandTestConsumeLogs(t), 1)
	require.Equal(t, balances[0], balances[1])
}

func TestSandLegacyReceiptScope(t *testing.T) {
	db := openConfigurableResourceTestDB(t)
	base := "https://SAND.invalid:443/team/"
	require.NoError(t, db.Create(&model.Channel{Id: 20, Type: constant.ChannelTypeConfigurable, BaseURL: &base}).Error)
	makeTask := func(channelID int, publicID, endpoint, key string) *model.Task {
		return &model.Task{ChannelId: channelID, UserId: 1, TokenId: 1, TokenName: "test", TaskID: publicID,
			PrivateData: model.TaskPrivateData{MagiProfileID: relaycommon.OfficialMagiProfileID, SandBaseURL: endpoint, Key: key, UpstreamTaskID: "1234"}}
	}
	var older []model.Task
	for i := range 260 {
		task := makeTask(20, fmt.Sprintf("task_old_%d", i), "", "account-a")
		task.PrivateData.UpstreamTaskID = strconv.Itoa(10000 + i)
		older = append(older, *task)
	}
	require.NoError(t, db.CreateInBatches(&older, 20).Error)
	legacy := makeTask(20, "task_legacy", "", "account-a")
	require.NoError(t, db.Create(legacy).Error)
	// Preserve historical JSON fields not understood by the current typed DTO.
	raw, err := common.Marshal(legacy.PrivateData)
	require.NoError(t, err)
	var private map[string]any
	require.NoError(t, common.Unmarshal(raw, &private))
	private["old_marker"] = "keep"
	raw, err = common.Marshal(private)
	require.NoError(t, err)
	require.NoError(t, db.Model(legacy).UpdateColumn("private_data", string(raw)).Error)
	require.NoError(t, model.BackfillSandTaskReceipts())
	var saved string
	require.NoError(t, db.Model(legacy).Select("private_data").Scan(&saved).Error)
	require.Equal(t, "keep", gjson.Get(saved, "old_marker").String())
	require.Equal(t, "https://sand.invalid/team", gjson.Get(saved, "sand_base_url").String())
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 20).Update("base_url", "https://other.invalid").Error)
	existing, err := model.InsertSandTask(makeTask(21, "task_new", "https://sand.invalid/team", "account-a"))
	require.NoError(t, err)
	require.NotNil(t, existing)
	require.Equal(t, legacy.ID, existing.ID)
	for _, distinct := range []*model.Task{
		makeTask(22, "task_other_endpoint", "https://sand.invalid/another-team", "account-a"),
		makeTask(21, "task_other_key", "https://sand.invalid/team", "account-b"),
	} {
		existing, err = model.InsertSandTask(distinct)
		require.NoError(t, err)
		require.Nil(t, existing)
	}
}

func TestSandLongCaseSensitiveReceipts(t *testing.T) {
	db := openConfigurableResourceTestDB(t)
	task := func(public, receipt string) *model.Task {
		return &model.Task{TaskID: public, UserId: 1, TokenId: 1, ChannelId: 20, PrivateData: model.TaskPrivateData{
			MagiProfileID: relaycommon.OfficialMagiProfileID, SandBaseURL: "https://sand.invalid", UpstreamTaskID: receipt, Key: "test",
		}}
	}
	prefix := strings.Repeat("a", 192)
	legacy := task("old", prefix+"X")
	require.NoError(t, db.Create(legacy).Error)
	require.False(t, db.Migrator().HasColumn(&model.Task{}, "sand_receipt_id"))
	require.False(t, db.Migrator().HasIndex(&model.Task{}, "idx_tasks_sand_receipt"))
	other := task("other", prefix+"x")
	prior, err := model.InsertSandTask(other)
	require.NoError(t, err)
	require.Nil(t, prior)
	for _, want := range []*model.Task{legacy, other} {
		prior, err = model.InsertSandTask(task("repeat", want.GetUpstreamTaskID()))
		require.NoError(t, err)
		require.Equal(t, want.ID, prior.ID)
	}
}

func TestSandDuplicateHistoricalOwners(t *testing.T) {
	const base = "https://sand.invalid"
	router := sandTestRouter(t, base)
	db := model.DB
	for _, token := range []int{1, 1, 2} {
		task := model.Task{UserId: 1, TokenId: token, ChannelId: 20, TaskID: model.GenerateTaskID(), PrivateData: model.TaskPrivateData{
			MagiProfileID: relaycommon.OfficialMagiProfileID, SandBaseURL: base, Key: "sand-test-key", UpstreamTaskID: "9876",
		}}
		require.NoError(t, db.Create(&task).Error)
	}
	result, found, err := model.GetNumericVideoTask(1, 2, "9876", false)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, 2, result.TokenId)
	get := seedanceCall(router, http.MethodGet, relaycommon.SandGenerationsPath+"/9876", "", 1)
	require.Equal(t, http.StatusConflict, get.Code, get.Body.String())
	before, keyBefore, rows, logs, _ := submissionTestBalances(t)
	useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
		response := tokenStackTestResponse(`{"id":"9876"}`)
		response.StatusCode = http.StatusAccepted
		return response, nil
	})
	create := seedanceCall(router, http.MethodPost, relaycommon.SandGenerationsPath, sandTestRequest, 1)
	require.Equal(t, http.StatusConflict, create.Code, create.Body.String())
	wallet, key, afterRows, afterLogs, _ := submissionTestBalances(t)
	require.Equal(t, before, wallet)
	require.Equal(t, keyBefore, key)
	require.Equal(t, rows, afterRows)
	require.Equal(t, logs, afterLogs)
}

func TestVideoRetryRecoveredWithoutConsumeLog(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			w.WriteHeader(429)
			fmt.Fprint(w, `{"code":"busy","message":"try later"}`)
			return
		}
		w.WriteHeader(202)
		fmt.Fprint(w, `{"id":"975350"}`)
	}))
	defer upstream.Close()
	router := sandTestRouter(t, upstream.URL)
	errLogs, consumeLogs := constant.ErrorLogEnabled, common.LogConsumeEnabled
	constant.ErrorLogEnabled, common.LogConsumeEnabled = true, false
	t.Cleanup(func() { constant.ErrorLogEnabled, common.LogConsumeEnabled = errLogs, consumeLogs })
	common.RetryTimes = 2
	var backup model.Channel
	require.NoError(t, model.DB.First(&backup, 20).Error)
	backup.Id, backup.Name = 21, "backup"
	require.NoError(t, model.DB.Create(&backup).Error)
	createConfigurableResourceAbility(t, model.DB, 21, relaycommon.MagiModel, true, 0)
	res := seedanceCall(router, http.MethodPost, relaycommon.SandGenerationsPath, sandTestRequest, 1)
	require.Equal(t, 202, res.Code, res.Body.String())
	logs, _, err := model.GetUserLogs(1, model.LogTypeError, 0, 0, "", "", 0, 10, "", "", "", "", nil)
	require.NoError(t, err)

	require.Empty(t, logs)
	_, total, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 20, "", "", "")
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
}

func TestSandReceiptAcrossSubmitFormats(t *testing.T) {
	const id = "975352"
	const failure = `{"code":"service_unavailable","details":{"generation_id":"975352"}}`
	var submissions atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"id":"975352","status":"running"}`)
			return
		}
		if submissions.Add(1) == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, failure)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"id":"975352"}`)
	}))
	defer upstream.Close()
	router := sandTestRouter(t, upstream.URL)
	generic := seedanceCall(router, http.MethodPost, "/v1/videos", `{"model":"magi-2","prompt":"scene","seconds":"5"}`, 1)
	require.Equal(t, http.StatusOK, generic.Code, generic.Body.String())
	nativePath := relaycommon.SandGenerationsPath
	recovery := seedanceCall(router, http.MethodPost, nativePath, sandTestRequest, 1)
	require.Equal(t, http.StatusServiceUnavailable, recovery.Code)
	require.JSONEq(t, failure, recovery.Body.String())
	replay := seedanceCall(router, http.MethodPost, nativePath, sandTestRequest, 1)
	require.Equal(t, http.StatusAccepted, replay.Code)
	require.Equal(t, nativePath+"/"+id, replay.Header().Get("Location"))
	get := seedanceCall(router, http.MethodGet, replay.Header().Get("Location"), "", 1)
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	require.Equal(t, id, gjson.Get(get.Body.String(), "id").Str)
	require.Equal(t, http.StatusNotFound, seedanceCall(router, http.MethodGet, nativePath+"/"+id, "", 2).Code)
	require.Len(t, sandTestConsumeLogs(t), 1)
	var count int64
	require.NoError(t, model.DB.Model(&model.Task{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
	var user model.User
	var token model.Token
	require.NoError(t, model.DB.First(&user, 1).Error)
	require.NoError(t, model.DB.First(&token, 1).Error)
	require.Equal(t, 10000000-500, user.Quota)
	require.Equal(t, 10000000-500, token.RemainQuota)
}

func TestSandConcurrentReceiptRegistration(t *testing.T) {
	openConfigurableResourceTestDB(t)
	start := make(chan struct{})
	type claim struct {
		taskID  int64
		created bool
		err     error
	}
	const workers = 8
	claims := make(chan claim, workers)
	for i := range workers {
		go func() {
			task := &model.Task{TaskID: "975353", UserId: 1, ChannelId: 20 + i%2, TokenId: 1, TokenName: "test",
				PrivateData: model.TaskPrivateData{MagiProfileID: relaycommon.OfficialMagiProfileID, SandBaseURL: "https://sand.invalid", Key: "test", UpstreamTaskID: "975353"}}
			<-start
			existing, err := model.InsertSandTask(task)
			if existing != nil {
				claims <- claim{taskID: existing.ID, err: err}
			} else {
				claims <- claim{taskID: task.ID, created: true, err: err}
			}
		}()
	}
	close(start)
	var results []claim
	for range workers {
		results = append(results, <-claims)
	}
	created := 0
	for _, result := range results {
		require.NoError(t, result.err)
		require.Equal(t, results[0].taskID, result.taskID)
		if result.created {
			created++
		}
	}
	require.Equal(t, 1, created)
}

func TestH3IncompleteAcknowledgementStopsRetry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantCode   string
	}{
		{"incomplete_200", 200, `{}`, 502, "task_submission_unconfirmed"},
		{"incomplete_202", 202, `{}`, 502, "task_submission_unconfirmed"},
		{"blank_id", 200, `{"task_id":"   "}`, 502, "task_submission_unconfirmed"},
		{"truncated_response", 200, `{"task_id":`, 502, "task_submission_unconfirmed"},
		{"explicit_rejection", 200, `{"task_id":" ","base_resp":{"status_code":1004,"status_msg":"rejected"}}`, 400, "1004"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var submits atomic.Int32
			const name = "MiniMax-H3"
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if submits.Add(1) == 1 {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
					return
				}
				fmt.Fprint(w, `{"task_id":"second-submit"}`)
			}))
			defer upstream.Close()
			router := seedanceTestRouter(t, upstream.URL, "local-mock", name)
			router.POST("/v1/videos", middleware.TokenAuth(), middleware.Distribute(), RelayTask)
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 20).Update("type", constant.ChannelTypeMiniMax).Error)
			var backup model.Channel
			require.NoError(t, model.DB.First(&backup, 20).Error)
			backup.Id, backup.Name = 21, "backup"
			require.NoError(t, model.DB.Create(&backup).Error)
			createConfigurableResourceAbility(t, model.DB, 21, name, true, 0)
			common.RetryTimes = 1
			rr := seedanceCall(router, "POST", "/v1/videos", `{"model":"MiniMax-H3","prompt":"scene","duration":5}`, 1)

			require.Equal(t, tc.wantStatus, rr.Code, rr.Body.String())
			require.Equal(t, tc.wantCode, gjson.Get(rr.Body.String(), "code").String())
			require.EqualValues(t, 1, submits.Load())
			wantBalance := 10000000
			if tc.wantCode == "task_submission_unconfirmed" {
				wantBalance -= int(0.001 * common.QuotaPerUnit)
			}
			require.Eventually(t, func() bool {
				var user model.User
				var token model.Token
				return model.DB.First(&user, 1).Error == nil && model.DB.First(&token, 1).Error == nil &&
					user.Quota == wantBalance && token.RemainQuota == wantBalance
			}, 3*time.Second, 5*time.Millisecond)
		})
	}
}

func TestSandFixedPriceInlineImage(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 256, 256))
	_, err := rand.New(rand.NewSource(12)).Read(img.Pix)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	media := "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	payload := fmt.Sprintf(`{"model":"magi-2","duration":5,"ratio":"16:9","content":[{"type":"image_url","role":"first_frame","image_url":{"url":%q}}]}`, media)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, media, gjson.GetBytes(body, "content.0.image_url.url").String())
		fmt.Fprint(w, `{"id":"1234"}`)
	}))
	defer api.Close()
	r := sandTestRouter(t, api.URL)
	res := seedanceCall(r, http.MethodPost, relaycommon.SandArkTasksPath, payload, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	require.Nil(t, task.PrivateData.BillingContext.BillingRequestInput)
	require.Equal(t, int(0.001*common.QuotaPerUnit), task.Quota)
	raw, err := common.Marshal(task.PrivateData)
	require.NoError(t, err)
	require.Less(t, len(raw), 2048)
}

func TestSandRecoveryPersistenceFailure(t *testing.T) {
	var posts atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"details":{"generation_id":"3456"}}`)
	}))
	defer api.Close()
	r := sandTestRouter(t, api.URL)
	common.RetryTimes = 2
	require.NoError(t, model.DB.Migrator().DropTable(&model.Task{}))
	res := seedanceCall(r, http.MethodPost, relaycommon.SandGenerationsPath, sandTestRequest, 1)
	require.Equal(t, http.StatusInternalServerError, res.Code, res.Body.String())
	require.Equal(t, "task_persistence_failed", gjson.Get(res.Body.String(), "code").String())
	require.Contains(t, gjson.Get(res.Body.String(), "message").String(), "3456")
	require.EqualValues(t, 1, posts.Load())
}

func TestSandTaskBillingHeaders(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer sand-test-key", r.Header.Get("Authorization"))
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprint(w, `{"id":"1234"}`)
			return
		}
		fmt.Fprint(w, `{"id":"1234","status":"succeeded","usage":{"total_tokens":10}}`)
	}))
	defer api.Close()
	r := sandTestRouter(t, api.URL)
	sandTestPrice(t, `tier("base", param("duration") * (header("X-Billing-Class") == "premium" && header("Authorization") == "" ? 20000 : 10000) + c)`)
	req := httptest.NewRequest(http.MethodPost, relaycommon.SandGenerationsPath, strings.NewReader(sandTestRequest))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Billing-Class", "premium")
	req.Header.Set("Authorization", "Bearer seedancetest1")
	for _, header := range []string{"Cookie", "Proxy-Authorization", "X-API-Key", "X-Goog-API-Key", "MJ-Api-Secret"} {
		req.Header.Set(header, "private-test-value")
	}
	res := httptest.NewRecorder()
	r.ServeHTTP(res, req)
	require.Equal(t, http.StatusAccepted, res.Code, res.Body.String())
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	input := task.PrivateData.BillingContext.BillingRequestInput
	require.Equal(t, "premium", input.Headers["X-Billing-Class"])
	require.Equal(t, int(350000*common.QuotaPerUnit/1000000), task.Quota)
	raw, err := common.Marshal(task.PrivateData)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "seedancetest1")
	require.NotContains(t, string(raw), "private-test-value")
	require.Equal(t, "sand-test-key", task.PrivateData.Key)
	poll := seedanceCall(r, http.MethodGet, relaycommon.SandGenerationsPath+"/"+task.TaskID, "", 1)
	require.Equal(t, http.StatusOK, poll.Code, poll.Body.String())
	require.NoError(t, model.DB.First(&task, task.ID).Error)
	require.Equal(t, int(100010*common.QuotaPerUnit/1000000), task.Quota)
}

func TestSandContentRefreshAndOwnership(t *testing.T) {
	for _, entry := range []string{relaycommon.SandGenerationsPath, relaycommon.SandArkTasksPath} {
		t.Run(entry, func(t *testing.T) {
			var polls, downloads atomic.Int32
			var mode atomic.Value
			mode.Store("available")
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, entry+"/4321", r.URL.Path)
				require.Equal(t, "Bearer original-channel-key", r.Header.Get("Authorization"))
				n := polls.Add(1)
				link := fmt.Sprintf("https://cdn.example.test/file/%04d", n)
				expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
				id := "4321"
				switch mode.Load().(string) {
				case "withdrawn":
					link = ""
				case "blocked":
					link = "http://localhost/file"
				case "expired":
					expires = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
				case "wrong_id":
					id = "9876"
				case "unavailable":
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if entry == relaycommon.SandArkTasksPath {
					fmt.Fprintf(w, `{"id":%q,"status":"succeeded","content":{"video_url":%q}}`, id, link)
				} else {
					fmt.Fprintf(w, `{"id":%q,"status":"succeeded","output":{"videoUrl":%q,"urlExpiresAt":%q}}`, id, link, expires)
				}
			}))
			defer api.Close()
			r := sandTestRouter(t, api.URL)
			r.GET("/suno/fetch/:id", middleware.TokenAuth(), middleware.Distribute(), RelayTaskFetch)
			r.POST("/suno/fetch", middleware.TokenAuth(), middleware.Distribute(), RelayTaskFetch)
			cdn := service.GetSSRFProtectedHTTPClient()
			oldTransport := cdn.Transport
			t.Cleanup(func() { cdn.Transport = oldTransport })
			cdn.Transport = draftChannelTestTransport(func(req *http.Request) (*http.Response, error) {
				downloads.Add(1)
				require.Equal(t, "cdn.example.test", req.URL.Host)
				require.Empty(t, req.Header.Get("Authorization"))
				require.Equal(t, "bytes=0-3", req.Header.Get("Range"))
				w := httptest.NewRecorder()
				w.Header().Set("Content-Range", "bytes 0-3/4")
				w.WriteHeader(http.StatusPartialContent)
				fmt.Fprint(w, strings.TrimPrefix(req.URL.Path, "/file/"))
				return w.Result(), nil
			})
			// Old terminal row with a stale URL and the pre-backfill token field.
			task := &model.Task{TaskID: "7654", UserId: 1, ChannelId: 20, Platform: constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeConfigurable)), Status: model.TaskStatusSuccess,
				Properties: model.Properties{OriginModelName: relaycommon.MagiModel},
				PrivateData: model.TaskPrivateData{TokenId: 1, MagiProfileID: relaycommon.OfficialMagiProfileID, SandArk: entry == relaycommon.SandArkTasksPath,
					UpstreamTaskID: "4321", ResultURL: api.URL + "/file/stale", Key: "original-channel-key"}}
			require.NoError(t, model.DB.Create(task).Error)
			require.NoError(t, model.BackfillSandTaskReceipts())
			require.NoError(t, model.DB.Create(&model.Token{Id: 3, UserId: 1, Name: "same user", Key: "seedancetest3", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 10000, Group: "default"}).Error)
			const content = "/v1/videos/7654/content"
			for _, restricted := range []bool{false, true} {
				require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 3).Updates(map[string]any{"model_limits_enabled": restricted, "model_limits": "unrelated"}).Error)
				for _, path := range []string{relaycommon.SandGenerationsPath + "/7654", relaycommon.SandArkTasksPath + "/7654", "/v1/videos/7654", content, "/v1/videos/4321/content"} {
					require.Equal(t, http.StatusNotFound, seedanceCall(r, http.MethodGet, path, "", 3).Code, path)
				}
			}
			require.Equal(t, http.StatusNotFound, seedanceCall(r, http.MethodGet, content, "", 2).Code)
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 3).Update("model_limits_enabled", false).Error)
			require.Equal(t, http.StatusNotFound, seedanceCall(r, http.MethodGet, "/suno/fetch/7654", "", 3).Code)
			batch := seedanceCall(r, http.MethodPost, "/suno/fetch", `{"ids":["7654"]}`, 3)
			require.Equal(t, http.StatusOK, batch.Code, batch.Body.String())
			require.NotContains(t, batch.Body.String(), task.TaskID)
			require.Contains(t, seedanceCall(r, http.MethodPost, "/suno/fetch", `{"ids":["7654"]}`, 1).Body.String(), task.TaskID)
			require.Zero(t, polls.Load())
			require.Zero(t, downloads.Load())
			for range 2 {
				res := seedanceCall(r, http.MethodGet, entry+"/7654", "", 1)
				require.Equal(t, http.StatusOK, res.Code, res.Body.String())
			}
			require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}))
			session, err := service.CreateLoginSession(1, "password", "127.0.0.1", "sand-content-test")
			require.NoError(t, err)
			for i, credential := range []string{"seedancetest1", session.AccessToken} {
				req := httptest.NewRequest(http.MethodGet, content, nil)
				req.Header.Set("Authorization", "Bearer "+credential)
				req.Header.Set("Range", "bytes=0-3")
				res := httptest.NewRecorder()
				r.ServeHTTP(res, req)
				require.Equal(t, http.StatusPartialContent, res.Code, res.Body.String())
				require.Equal(t, fmt.Sprintf("%04d", i+3), res.Body.String())
			}
			for _, state := range []string{"withdrawn", "wrong_id", "unavailable", "expired"} {
				if state == "expired" && entry == relaycommon.SandArkTasksPath {
					continue // Ark omits the expiry field.
				}
				mode.Store(state)
				res := seedanceCall(r, http.MethodGet, content, "", 1)
				require.Equal(t, http.StatusBadGateway, res.Code, state)
			}
			require.EqualValues(t, 2, downloads.Load())
			mode.Store("blocked")
			require.Equal(t, http.StatusForbidden, seedanceCall(r, http.MethodGet, content, "", 1).Code)
			require.EqualValues(t, 2, downloads.Load())
		})
	}
}
