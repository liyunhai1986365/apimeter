package router

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSandBatchGatewayContracts(t *testing.T) {
	for _, tc := range []struct {
		name, profile, receipt, reason string
		official                       bool
		finalSeconds                   int
	}{
		{"official_recovered", relaycommon.OfficialMagiProfileID, "987654321", "completed", true, 8},
		{"official_expired", relaycommon.OfficialMagiProfileID, "987654321", "expired", true, 8},
		{"xinglang_partial", relaycommon.XinglangMagiProfileID, "task_AbC123", "completed", false, 8},
		{"xinglang_expired", relaycommon.XinglangMagiProfileID, "task_AbC123", "expired", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recovery := tc.name == "official_recovered"
			firstSeconds := 5
			if recovery {
				firstSeconds = 31
			}
			reservedSeconds := firstSeconds + 8
			gin.SetMode(gin.TestMode)
			require.NoError(t, i18n.Init())
			service.InitHttpClient()
			db := openSandRouteDB(t)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			require.NoError(t, db.AutoMigrate(&model.Task{}, &model.Token{}, &model.ConfigurableResourceState{}, &model.SystemTask{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
			oldGroups, oldRatios, oldPrices := setting.UserUsableGroups2JSONString(), ratio_setting.GroupRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
			oldCache, oldLogs := common.MemoryCacheEnabled, common.LogConsumeEnabled
			t.Cleanup(func() {
				common.MemoryCacheEnabled, common.LogConsumeEnabled = oldCache, oldLogs
				_ = setting.UpdateUserUsableGroupsByJSONString(oldGroups)
				_ = ratio_setting.UpdateGroupRatioByJSONString(oldRatios)
				_ = ratio_setting.UpdateModelPriceByJSONString(oldPrices)
			})
			common.MemoryCacheEnabled = false
			common.LogConsumeEnabled = true
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"default"}`))
			require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
			name := "magi-2-batch"
			if tc.official {
				name = "magi-2"
			}
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(fmt.Sprintf(`{%q:0.001}`, name)))
			const initialQuota = 100000
			for i := 1; i <= 2; i++ {
				require.NoError(t, db.Create(&model.User{Id: i, Username: fmt.Sprint("batch-user", i), AffCode: fmt.Sprint("batch", i), Role: common.RoleCommonUser, Group: "default", Status: common.UserStatusEnabled, Quota: initialQuota}).Error)
				require.NoError(t, db.Create(&model.Token{Id: i, UserId: i, Name: "batch", Key: fmt.Sprint("batchkey", i), Group: "default", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: initialQuota}).Error)
			}
			var done, badResults, duplicateStatus atomic.Bool
			var resultOverride atomic.Value
			resultOverride.Store("")
			var creates atomic.Int32
			const manifest = "{\"custom_id\":\"b\",\"status\":\"succeeded\",\"output\":{\"videoUrl\":\"https://media.test/b\"}}\n{\"custom_id\":\"a\",\"status\":\"failed\",\"error\":{\"code\":\"batch_expired\"}}\n"
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "Bearer upstream-key", r.Header.Get("Authorization"))
				switch r.URL.Path {
				case "/base/submit":
					require.Equal(t, "POST", r.Method)
					creates.Add(1)
					require.NoError(t, r.ParseMultipartForm(1<<20))
					defer r.MultipartForm.RemoveAll()
					f, _, e := r.FormFile("file")
					require.NoError(t, e)
					data, e := io.ReadAll(f)
					f.Close()
					require.NoError(t, e)
					if tc.official {
						require.Equal(t, "72h", r.FormValue("completionWindow"))
						require.Empty(t, r.FormValue("model"))
						require.Contains(t, string(data), `"model":"magi-2"`)
						require.Equal(t, "once-A", r.Header.Get("Idempotency-Key"))
						w.Header().Set("Location", "/v2/batches/"+tc.receipt)
						w.WriteHeader(202)
					} else {
						require.Equal(t, "72", r.FormValue("completion_window"))
						require.Equal(t, name, r.FormValue("model"))
						require.Empty(t, r.Header.Get("Idempotency-Key"))
					}
					if recovery && creates.Load() == 1 {
						fmt.Fprintf(w, `{"status":"running","id":%q,"id":"999999999"}`, tc.receipt)
						return
					}
					fmt.Fprintf(w, `{"id":%q,"status":"running"}`, tc.receipt)
				case "/base/progress/" + tc.receipt:
					if duplicateStatus.Load() {
						fmt.Fprintf(w, `{"id":%q,"status":"finished","status":"running","finishReason":%q,"result":{"succeededSeconds":8}}`, tc.receipt, tc.reason)
						return
					}
					if !done.Load() {
						fmt.Fprintf(w, `{"id":%q,"status":"running","pause":{"reason":"insufficient_credits"}}`, tc.receipt)
						return
					}
					fmt.Fprintf(w, `{"id":%q,"status":"finished","finishReason":%q,"result":{"succeededSeconds":8}}`, tc.receipt, tc.reason)
				case "/base/results/" + tc.receipt:
					if data := resultOverride.Load().(string); data != "" {
						io.WriteString(w, data)
						return
					}
					if badResults.Load() {
						io.WriteString(w, `{"custom_id":"b","status":"succeeded"}`)
						return
					}
					if done.Load() {
						io.WriteString(w, manifest)
					}
				default:
					t.Errorf("unexpected upstream path %q", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			base := upstream.URL + "/base"
			ch := &model.Channel{Id: 20, Type: constant.ChannelTypeConfigurable, Name: "batch supplier", Key: "upstream-key", BaseURL: &base, Group: "default", Models: name, Status: common.ChannelStatusEnabled}
			ch.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: tc.profile, Sand: &dto.SandSettings{AccountID: "organization-a", Paths: map[string]string{"batch_create": "/submit", "batch_query": "/progress/{id}", "batch_result": "/results/{id}"}}}})
			require.NoError(t, db.Create(ch).Error)
			require.NoError(t, db.Create(&model.Ability{ChannelId: 20, Group: "default", Model: name, Enabled: true}).Error)
			gateway := func() *gin.Engine { r := gin.New(); r.Use(middleware.RequestId()); SetVideoRouter(r); return r }
			r := gateway()
			call := func(method, path string, body io.Reader, content string, user int) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, body)
				req.Header.Set("Authorization", fmt.Sprint("Bearer batchkey", user))
				req.Header.Set("Content-Type", content)
				req.Header.Set("Idempotency-Key", "once-A")
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				return w
			}
			create := func(user int) *httptest.ResponseRecorder {
				var body bytes.Buffer
				form := multipart.NewWriter(&body)
				modelField := ""
				if tc.official {
					require.NoError(t, form.WriteField("completionWindow", "72h"))
					modelField = `"model":"magi-2",`
				} else {
					require.NoError(t, form.WriteField("completion_window", "72"))
					require.NoError(t, form.WriteField("model", name))
				}
				f, e := form.CreateFormFile("file", "batch.jsonl")
				require.NoError(t, e)
				for i, s := range []int{firstSeconds, 8} {
					fmt.Fprintf(f, "{\"custom_id\":%q,\"body\":{%s\"duration\":%d,\"aspectRatio\":\"16:9\",\"prompt\":\"scene\"}}\n", []string{"a", "b"}[i], modelField, s)
				}
				require.NoError(t, form.Close())
				return call("POST", "/v2/batches", &body, form.FormDataContentType(), user)
			}
			created := create(1)
			if recovery {
				require.Equal(t, 502, created.Code, created.Body.String())
				var user model.User
				require.NoError(t, db.First(&user, 1).Error)
				require.Equal(t, initialQuota-reservedSeconds*int(common.QuotaPerUnit*0.001), user.Quota)
				require.NoError(t, db.Model(ch).Update("base_url", "http://127.0.0.1:1/new").Error)
				r = gateway()
				created = create(1)
			}
			expect := 200
			if tc.official {
				expect = 202
			}
			require.Equal(t, expect, created.Code, created.Body.String())
			id := gjson.Get(created.Body.String(), "id").Str
			require.NotEmpty(t, id)
			require.NotEqual(t, tc.receipt, id)
			price := int(common.QuotaPerUnit * 0.001)
			balance := func(seconds int) {
				var u model.User
				var token model.Token
				require.NoError(t, db.First(&u, 1).Error)
				require.NoError(t, db.First(&token, 1).Error)
				require.Equal(t, initialQuota-seconds*price, u.Quota)
				require.Equal(t, u.Quota, token.RemainQuota)
			}
			balance(reservedSeconds)
			path := "/v2/batches/" + id
			require.Equal(t, 404, call("GET", path, nil, "", 2).Code)
			get := func(suffix string) *httptest.ResponseRecorder { return call("GET", path+suffix, nil, "", 1) }
			require.Equal(t, "insufficient_credits", gjson.Get(get("").Body.String(), "pause.reason").Str)
			if tc.official {
				for range 2 {
					w := get("/result")
					require.Equal(t, 200, w.Code)
					require.Empty(t, w.Body.String())
				}
				repeat := create(1)
				require.Equal(t, 202, repeat.Code, repeat.Body.String())
				require.Equal(t, id, gjson.Get(repeat.Body.String(), "id").Str)
				require.Equal(t, 409, create(2).Code)
			} else {
				require.Equal(t, 409, get("/result").Code)
			}
			// The new gateway has the persisted database, while the channel now points elsewhere.
			alternate := "http://127.0.0.1:1"
			require.NoError(t, db.Model(ch).Update("base_url", alternate).Error)
			r = gateway()
			done.Store(true)
			duplicateStatus.Store(true)
			require.Equal(t, 502, get("").Code)
			duplicateStatus.Store(false)
			balance(reservedSeconds)
			const ambiguousRow = `{"custom_id":"b","custom_id":"a","status":"succeeded"}`
			const failedRow = `{"custom_id":"a","status":"failed"}`
			if tc.finalSeconds > 0 {
				badResults.Store(true)
				require.Equal(t, 502, get("").Code)
				badResults.Store(false)
				resultOverride.Store(ambiguousRow + "\n" + failedRow + "\n")
				require.Equal(t, 502, get("").Code)
				resultOverride.Store("")
				balance(reservedSeconds)
			}
			var wg sync.WaitGroup
			saved, ok, err := model.GetByTaskId(1, id)
			require.NoError(t, err)
			require.True(t, ok)
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := service.PollSandBatch(t.Context(), saved)
				if err != nil {
					t.Errorf("worker poll failed: %v", err)
				}
			}()
			w := get("")
			wg.Wait()
			require.Equal(t, 200, w.Code, w.Body.String())
			for range 2 {
				w = get("/result")
				require.Equal(t, 200, w.Code, w.Body.String())
				require.Equal(t, manifest, w.Body.String())
				require.True(t, strings.HasPrefix(w.Header().Get("Content-Type"), "application/x-ndjson"))
				require.Equal(t, 200, get("").Code)
			}
			resultOverride.Store(ambiguousRow)
			invalid := get("/result")
			require.Equal(t, 502, invalid.Code)
			require.Contains(t, invalid.Header().Get("Content-Type"), "application/json")
			require.NotContains(t, invalid.Body.String(), "custom_id")
			// Once a valid row has been flushed, a later malformed row must
			// produce a transport error instead of a successful partial file.
			resultOverride.Store(failedRow + "\n" + ambiguousRow + "\n")
			httpGateway := httptest.NewServer(r)
			defer httpGateway.Close()
			req, err := http.NewRequest("GET", httpGateway.URL+path+"/result", nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer batchkey1")
			resp, err := httpGateway.Client().Do(req)
			require.NoError(t, err)
			prefix, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.Error(t, err)
			require.Equal(t, failedRow+"\n", string(prefix))
			resultOverride.Store("")
			if tc.official {
				replay := create(1)
				require.Equal(t, 202, replay.Code, replay.Body.String())
				require.Equal(t, "finished", gjson.Get(replay.Body.String(), "status").Str)
			}
			balance(tc.finalSeconds)
			expectedPosts := int32(1)
			if recovery {
				expectedPosts = 2
			}
			require.Equal(t, expectedPosts, creates.Load())
			saved, ok, err = model.GetByTaskId(1, id)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, tc.finalSeconds*price, saved.Quota)
			var logs []model.Log
			require.NoError(t, db.Where("user_id = ? AND type IN ?", 1, []int{model.LogTypeConsume, model.LogTypeRefund}).Order("id").Find(&logs).Error)
			require.Len(t, logs, 2)
			require.Equal(t, reservedSeconds*price, logs[0].Quota)
			require.Equal(t, (reservedSeconds-tc.finalSeconds)*price, logs[1].Quota)
			for _, l := range logs {
				require.Equal(t, id, gjson.Get(l.Other, "task_id").Str)
			}
		})
	}
}

func TestSandBatchReadMigration(t *testing.T) {
	db, gateway := setupSandGatewayRoutes(t)
	r := gateway()
	const receipt, createdAt = "987654321", "2026-12-08T01:00:00Z"
	const oldKey, activeKey = "old-batch-key", "rotated-batch-key"
	var rejectOld, differentTime atomic.Bool
	var originalReads, rotatedReads atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		require.Equal(t, "GET", req.Method)
		require.Equal(t, "/destination/read/"+receipt, req.URL.Path)
		stamp := createdAt
		switch req.Header.Get("Authorization") {
		case "Bearer " + oldKey:
			originalReads.Add(1)
			if rejectOld.Load() {
				w.WriteHeader(403)
				return
			}
		case "Bearer " + activeKey:
			rotatedReads.Add(1)
			if differentTime.Load() {
				stamp = "2026-12-09T01:00:00Z"
			}
		default:
			t.Error("unexpected batch credential")
			w.WriteHeader(403)
			return
		}
		fmt.Fprintf(w, `{"id":%q,"status":"running","createdAt":%q}`, receipt, stamp)
	}))
	defer destination.Close()
	base := destination.URL + "/destination"
	ch := &model.Channel{Id: 22, Type: constant.ChannelTypeConfigurable, Name: "batch destination", Key: activeKey, BaseURL: &base, Models: "magi-2", Group: "default", Status: common.ChannelStatusEnabled}
	ch.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: relaycommon.OfficialMagiProfileID, Sand: &dto.SandSettings{AccountID: "same-org", Paths: map[string]string{"batch_query": "/read/{id}", "batch_result": "/results/{id}"}}}})
	require.NoError(t, db.Create(ch).Error)
	read := model.SandBatchRead{Models: []string{"magi-2"}, Profile: relaycommon.OfficialMagiProfileID, Contract: model.SandOfficialBatch, Account: model.SandAccountScope("same-org", oldKey), BaseURL: "http://127.0.0.1:1/retired", QueryPath: "/old/{id}", ResultPath: "/old/{id}/result"}
	task := model.Task{TaskID: "batch-migration", Platform: model.SandBatchPlatform, UserId: 1, TokenId: 1, ChannelId: 22, Status: model.TaskStatusQueued, Data: []byte(`{"createdAt":"` + createdAt + `"}`), PrivateData: model.TaskPrivateData{UpstreamTaskID: receipt, Key: oldKey, SandBatch: &read}}
	require.NoError(t, db.Create(&task).Error)
	migrate := func() bool {
		w := sandVideoCall(r, "POST", "/api/channel/22/sand/migrate-read", sandTestAdminKey, `{"kind":"batch","id":"batch-migration"}`)
		return gjson.GetBytes(w.Body.Bytes(), "success").Bool()
	}
	rejectOld.Store(true)
	require.False(t, migrate())
	require.EqualValues(t, 0, rotatedReads.Load())
	rejectOld.Store(false)
	differentTime.Store(true)
	require.False(t, migrate())
	require.EqualValues(t, 1, rotatedReads.Load())
	var saved model.Task
	require.NoError(t, db.First(&saved, task.ID).Error)
	require.Equal(t, read.BaseURL, saved.PrivateData.SandBatch.BaseURL)
	differentTime.Store(false)
	require.True(t, migrate())
	require.NoError(t, db.First(&saved, task.ID).Error)
	require.Equal(t, oldKey, saved.PrivateData.Key)
	require.Equal(t, base, saved.PrivateData.SandBatch.BaseURL)
	require.Equal(t, "/results/{id}", saved.PrivateData.SandBatch.ResultPath)
	w := sandVideoCall(gateway(), "GET", "/v2/batches/"+task.TaskID, "sandassetkey1", "")
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Equal(t, task.TaskID, gjson.GetBytes(w.Body.Bytes(), "id").Str)
	require.EqualValues(t, 4, originalReads.Load())
	require.EqualValues(t, 2, rotatedReads.Load())
}
