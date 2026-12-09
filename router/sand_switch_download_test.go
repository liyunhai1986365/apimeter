package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type sandTestCDNTransport func(*http.Request) (*http.Response, error)

func (f sandTestCDNTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSandDownloadAfterInFlightSupplierSwitch(t *testing.T) {
	db, gateway := setupSandGatewayRoutes(t)
	const key = "sandassetkey1"
	received, release := make(chan struct{}), make(chan struct{})
	releaseA := sync.OnceFunc(func() { close(release) })
	var createsA, createsB, readsA, readsB atomic.Int32
	var privateLink atomic.Bool
	provider := func(name, id string, creates, reads *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "Bearer org-"+name, r.Header.Get("Authorization"))
			switch r.Method + " " + r.URL.Path {
			case "POST /prefix-" + name + "/create-" + name:
				creates.Add(1)
				if name == "a" {
					close(received)
					<-release
				}
				fmt.Fprintf(w, `{"id":%q}`, id)
			case "GET /prefix-" + name + "/query-" + name + "/" + id:
				n := reads.Add(1)
				uri := fmt.Sprintf("https://cdn-%s.example.test/video?signature=%d", name, n)
				if privateLink.Load() {
					uri = "http://127.0.0.1/private"
				}
				fmt.Fprintf(w, `{"id":%q,"status":"succeeded","output":{"videoUrl":%q,"urlExpiresAt":"2099-04-05T00:00:00Z"}}`, id, uri)
			default:
				t.Errorf("unexpected %s request %s", name, r.URL)
				w.WriteHeader(400)
			}
		}))
	}
	a := provider("a", "task_AbC123", &createsA, &readsA)
	defer a.Close()
	b := provider("b", "task_bCd567", &createsB, &readsB)
	defer b.Close()
	defer releaseA()
	setting := func(name string) dto.ChannelSettings {
		return dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: relaycommon.XinglangMagiProfileID, Sand: &dto.SandSettings{AccountID: "org-for-switch", ArkEnabled: common.GetPointer(false), Paths: map[string]string{"native_create": "/create-" + name, "native_query": "/query-" + name + "/{id}"}}}}
	}
	aURL := a.URL + "/prefix-a"
	ch := &model.Channel{Id: 24, Type: constant.ChannelTypeConfigurable, Name: "Switch", Key: "org-a", BaseURL: &aURL, Status: common.ChannelStatusEnabled, Group: "default", Models: "magi-2"}
	ch.SetSetting(setting("a"))
	require.NoError(t, db.Create(ch).Error)
	require.NoError(t, db.Create(&model.Ability{ChannelId: 24, Model: "magi-2", Group: "default", Enabled: true}).Error)
	cdn := service.GetSSRFProtectedHTTPClient()
	original := cdn.Transport
	t.Cleanup(func() { cdn.Transport = original })
	var downloads atomic.Int32
	cdn.Transport = sandTestCDNTransport(func(req *http.Request) (*http.Response, error) {
		name := map[string]string{"cdn-a.example.test": "a", "cdn-b.example.test": "b"}[req.URL.Host]
		if name == "" {
			return nil, fmt.Errorf("unexpected CDN host %q", req.URL.Host)
		}
		if req.Header.Get("Authorization") != "" {
			return nil, fmt.Errorf("upstream credential reached CDN")
		}
		downloads.Add(1)
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "video/mp4")
		fmt.Fprintf(w, "video-%s-signature-%s", name, req.URL.Query().Get("signature"))
		return w.Result(), nil
	})

	r := gateway()
	result := make(chan *httptest.ResponseRecorder, 1)
	const input = `{"model":"magi-2","prompt":"coast"}`
	go func() { result <- sandVideoCall(r, "POST", "/v1/videos", key, input) }()
	select {
	case <-received:
	case w := <-result:
		t.Fatalf("A not reached: %d %s", w.Code, w.Body)
	case <-time.After(10 * time.Second):
		t.Fatal("A was never reached")
	}
	settings, err := common.Marshal(setting("b"))
	require.NoError(t, err)
	payload, err := common.Marshal(map[string]any{"id": 24, "type": constant.ChannelTypeConfigurable, "key": "org-b", "models": "magi-2", "group": "default", "base_url": b.URL + "/prefix-b", "name": "Switch", "setting": string(settings)})
	require.NoError(t, err)
	update := sandVideoCall(r, "PUT", "/api/channel/", sandTestAdminKey, string(payload))
	require.True(t, gjson.GetBytes(update.Body.Bytes(), "success").Bool(), update.Body.String())
	releaseA()
	first := <-result
	require.Equal(t, 200, first.Code, first.Body.String())
	aid := gjson.GetBytes(first.Body.Bytes(), "id").Str
	require.NotEmpty(t, aid)
	r = gateway()
	second := sandVideoCall(r, "POST", "/v1/videos", key, input)
	require.Equal(t, 200, second.Code, second.Body.String())
	bid := gjson.GetBytes(second.Body.Bytes(), "id").Str
	require.NotEqual(t, aid, bid)
	for name, id := range map[string]string{"a": aid, "b": bid} {
		q := sandVideoCall(r, "GET", "/v1/videos/"+id, key, "")
		require.Equal(t, 200, q.Code, q.Body.String())
		for n := 2; n <= 3; n++ {
			down := sandVideoCall(r, "GET", "/v1/videos/"+id+"/content", key, "")
			require.Equal(t, 200, down.Code, down.Body.String())
			require.Equal(t, "video-"+name+"-signature-"+strconv.Itoa(n), down.Body.String())
		}
	}
	require.Equal(t, int32(1), createsA.Load())
	require.Equal(t, int32(1), createsB.Load())
	require.Equal(t, int32(3), readsA.Load())
	require.Equal(t, int32(3), readsB.Load())
	require.Equal(t, int32(4), downloads.Load())
	privateLink.Store(true)
	denied := sandVideoCall(r, "GET", "/v1/videos/"+aid+"/content", key, "")
	require.Equal(t, 403, denied.Code, denied.Body.String())
	require.Equal(t, int32(4), downloads.Load())
}

func sandVideoCall(r *gin.Engine, method, path, k, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+k)
	req.Header.Set("Content-Type", "application/json")
	if k == sandTestAdminKey {
		req.Header.Set("New-Api-User", "1")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestSandMigrateVideoRead(t *testing.T) {
	const receipt = "Task_Shared"
	const userKey = "sandassetkey1"
	const oldKey, newKey = "key-original", "key-replacement"
	for _, ark := range []bool{false, true} {
		entry := relaycommon.SandGenerationsPath
		body := `{"model":"magi-2","parts":[{"type":"text","text":"scene"}]}`
		op := "native_query"
		if ark {
			entry = relaycommon.SandArkTasksPath
			body = `{"model":"magi-2","content":[{"type":"text","text":"scene"}]}`
			op = "ark_query"
		}
		t.Run(op, func(t *testing.T) {
			db, gateway := setupSandGatewayRoutes(t)
			r := gateway()
			reply := func(id, status string, delta int) string {
				created := time.Date(2026, 11, 9, 2, 3, 4+delta, 0, time.UTC)
				if ark {
					return fmt.Sprintf(`{"id":%q,"status":%q,"created_at":%d,"content":{"video_url":"https://media.test/clip"}}`, id, status, created.Unix())
				}
				return fmt.Sprintf(`{"id":%q,"status":%q,"createdAt":%q,"output":{"videoUrl":"https://media.test/clip"}}`, id, status, created.Format(time.RFC3339))
			}
			old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				require.Equal(t, "Bearer "+oldKey, req.Header.Get("Authorization"))
				switch req.Method + " " + req.URL.Path {
				case "POST " + entry:
					fmt.Fprintf(w, `{"id":%q}`, receipt)
				case "GET /old/" + receipt:
					fmt.Fprint(w, reply(receipt, "succeeded", 0))
				default:
					t.Errorf("unexpected original request %s %s", req.Method, req.URL)
					w.WriteHeader(404)
				}
			}))
			defer old.Close()
			type response struct {
				old, new  string
				oldStatus int
			}
			var replies atomic.Value
			var mu sync.Mutex
			var seen []string
			dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				require.Equal(t, "GET /new-prefix/read/"+receipt, req.Method+" "+req.URL.Path)
				credential := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
				mu.Lock()
				seen = append(seen, credential)
				mu.Unlock()
				resp := replies.Load().(response)
				switch credential {
				case oldKey:
					w.WriteHeader(resp.oldStatus)
					fmt.Fprint(w, resp.old)
				case newKey:
					fmt.Fprint(w, resp.new)
				default:
					t.Errorf("unknown credential %q", credential)
					w.WriteHeader(403)
				}
			}))
			defer dest.Close()
			config := func(account, path string) dto.ChannelSettings {
				return dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: relaycommon.XinglangMagiProfileID, Sand: &dto.SandSettings{AccountID: account, ArkEnabled: common.GetPointer(ark), Paths: map[string]string{op: path}}}}
			}
			ch := &model.Channel{Id: 26, Type: constant.ChannelTypeConfigurable, Name: "migrate", Key: oldKey, BaseURL: &old.URL, Status: common.ChannelStatusEnabled, Group: "default", Models: "magi-2"}
			ch.SetSetting(config("org", "/old/{id}"))
			require.NoError(t, db.Create(ch).Error)
			require.NoError(t, db.Create(&model.Ability{ChannelId: ch.Id, Model: "magi-2", Group: "default", Enabled: true}).Error)
			create := sandVideoCall(r, "POST", entry, userKey, body)
			require.Equal(t, 200, create.Code, create.Body.String())
			id := gjson.GetBytes(create.Body.Bytes(), "id").String()
			require.NotEmpty(t, id)
			get := sandVideoCall(r, "GET", entry+"/"+id, userKey, "")
			require.Equal(t, 200, get.Code, get.Body.String())
			readTask := func() model.Task {
				var target model.Task
				require.NoError(t, db.Where("task_id = ?", id).Take(&target).Error)
				return target
			}
			before := readTask()
			require.NotEmpty(t, before.Data)
			update := func(account string) {
				settings, err := common.Marshal(config(account, "/read/{id}"))
				require.NoError(t, err)
				payload, err := common.Marshal(map[string]any{"id": ch.Id, "type": ch.Type, "key": newKey, "models": ch.Models, "group": ch.Group, "base_url": dest.URL + "/new-prefix", "name": ch.Name, "setting": string(settings)})
				require.NoError(t, err)
				res := sandVideoCall(r, "PUT", "/api/channel/", sandTestAdminKey, string(payload))
				require.True(t, gjson.GetBytes(res.Body.Bytes(), "success").Bool(), res.Body.String())
			}
			migrate := func(key string) *httptest.ResponseRecorder {
				return sandVideoCall(r, "POST", "/api/channel/26/sand/migrate-read", key, fmt.Sprintf(`{"kind":"video","id":%q}`, id))
			}
			update("other-org")
			require.False(t, gjson.GetBytes(migrate(sandTestAdminKey).Body.Bytes(), "success").Bool())
			update("org")
			require.False(t, gjson.GetBytes(migrate("sandassetkey3").Body.Bytes(), "success").Bool())
			noChanges := func() {
				after := readTask()
				require.Equal(t, before.ImageBase64Version, after.ImageBase64Version)
				require.Equal(t, before.PrivateData.SandBaseURL, after.PrivateData.SandBaseURL)
				require.Equal(t, before.PrivateData.SandQueryPath, after.PrivateData.SandQueryPath)
				require.Equal(t, oldKey, after.PrivateData.Key)
			}
			observed := func() []string {
				mu.Lock()
				defer mu.Unlock()
				keys := seen
				seen = nil
				return keys
			}
			require.Empty(t, observed())
			noChanges()
			good := reply(receipt, "queued", 0)
			normal := reply(receipt, "processing", 0)
			for _, tc := range []struct {
				name string
				rsp  response
				want []string
			}{
				{"only replacement can read", response{"", normal, 403}, []string{oldKey}},
				{"different tasks share an ID", response{good, reply(receipt, "processing", 1), 200}, []string{oldKey, newKey}},
				{"different ID", response{good, reply("Task_other", "processing", 0), 200}, []string{oldKey, newKey}},
				{"missing creation time", response{good, `{"id":"Task_Shared","status":"processing"}`, 200}, []string{oldKey, newKey}},
				{"old task snapshot disagrees", response{reply(receipt, "queued", 1), reply(receipt, "processing", 1), 200}, []string{oldKey}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					replies.Store(tc.rsp)
					res := migrate(sandTestAdminKey)
					require.False(t, gjson.GetBytes(res.Body.Bytes(), "success").Bool(), res.Body.String())
					require.Equal(t, tc.want, observed())
					noChanges()
				})
			}
			var balance int
			require.NoError(t, db.Model(&model.User{}).Where("id = ?", 1).Select("quota").Scan(&balance).Error)
			countCharges := func() int64 {
				var n int64
				require.NoError(t, db.Model(&model.Log{}).Where("user_id = ? AND type = ?", 1, model.LogTypeConsume).Count(&n).Error)
				return n
			}
			charges := countCharges()
			replies.Store(response{good, normal, 200})
			ok := migrate(sandTestAdminKey)
			require.True(t, gjson.GetBytes(ok.Body.Bytes(), "success").Bool(), ok.Body.String())
			require.Equal(t, []string{oldKey, newKey}, observed())
			after := readTask()
			require.Equal(t, dest.URL+"/new-prefix", after.PrivateData.SandBaseURL)
			require.Equal(t, "/read/{id}", after.PrivateData.SandQueryPath)
			require.Equal(t, oldKey, after.PrivateData.Key)
			r = gateway()
			get = sandVideoCall(r, "GET", entry+"/"+id, userKey, "")
			require.Equal(t, 200, get.Code, get.Body.String())
			require.Equal(t, id, gjson.GetBytes(get.Body.Bytes(), "id").String())
			require.Equal(t, []string{oldKey}, observed())
			var afterBalance int
			require.NoError(t, db.Model(&model.User{}).Where("id = ?", 1).Select("quota").Scan(&afterBalance).Error)
			require.Equal(t, balance, afterBalance)
			require.Equal(t, charges, countCharges())
		})
	}
}

func TestSandVideoOutageKeepsReserveUntilMigration(t *testing.T) {
	for _, profile := range []string{relaycommon.OfficialMagiProfileID, relaycommon.XinglangMagiProfileID} {
		t.Run(profile, func(t *testing.T) {
			db, gateway := setupSandGatewayRoutes(t)
			getAdaptor, timeout, limit := service.GetTaskAdaptorFunc, constant.TaskTimeoutMinutes, constant.TaskQueryLimit
			service.GetTaskAdaptorFunc = func(constant.TaskPlatform) service.TaskPollingAdaptor { return &configurable.TaskAdaptor{} }
			constant.TaskTimeoutMinutes, constant.TaskQueryLimit = 1, 10
			t.Cleanup(func() {
				service.GetTaskAdaptorFunc, constant.TaskTimeoutMinutes, constant.TaskQueryLimit = getAdaptor, timeout, limit
			})
			var creates, oldReads, newReads atomic.Int32
			old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "Bearer org-outage", r.Header.Get("Authorization"))
				if r.Method == "POST" {
					require.Equal(t, "/v2/generations", r.URL.Path)
					if profile == relaycommon.OfficialMagiProfileID {
						w.WriteHeader(202)
					}
					fmt.Fprintf(w, `{"id":"%d"}`, creates.Add(1))
					return
				}
				oldReads.Add(1)
				if r.URL.Path == "/v2/generations/1" {
					fmt.Fprint(w, `{"id":"1","status":"succeeded","output":{"videoUrl":"https://media.test/1"}}`)
					return
				}
				w.WriteHeader(503)
			}))
			defer old.Close()
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "GET", r.Method)
				require.Equal(t, "Bearer org-outage", r.Header.Get("Authorization"))
				newReads.Add(1)
				switch r.URL.Path {
				case "/after/2":
					fmt.Fprint(w, `{"id":"2","status":"succeeded","output":{"videoUrl":"https://media.test/2"}}`)
				case "/after/3":
					fmt.Fprint(w, `{"id":"3","status":"failed","error":{"message":"generation failed"}}`)
				default:
					t.Errorf("unexpected migrated path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer target.Close()
			p := &dto.ChannelProtocolSettings{ProfileID: profile, Sand: &dto.SandSettings{AccountID: "outage-" + profile}}
			ch := &model.Channel{Id: 25, Type: constant.ChannelTypeConfigurable, Key: "org-outage", Name: "outage", BaseURL: &old.URL, Status: common.ChannelStatusEnabled, Group: "default", Models: "magi-2"}
			ch.SetSetting(dto.ChannelSettings{Protocol: p})
			require.NoError(t, db.Create(ch).Error)
			require.NoError(t, db.Create(&model.Ability{ChannelId: ch.Id, Model: "magi-2", Group: "default", Enabled: true}).Error)
			r := gateway()
			const userKey = "sandassetkey1"
			var ids []string
			for i := 0; i < 3; i++ {
				w := sandVideoCall(r, "POST", "/v1/videos", userKey, `{"model":"magi-2","prompt":"frame"}`)
				require.Equal(t, 200, w.Code, w.Body.String())
				ids = append(ids, gjson.GetBytes(w.Body.Bytes(), "id").String())
			}
			checkTask := func(i int, status model.TaskStatus, quota int) {
				t.Helper()
				var task model.Task
				require.NoError(t, db.Where("task_id = ?", ids[i]).First(&task).Error)
				require.EqualValues(t, status, task.Status)
				require.Equal(t, quota, task.Quota)
			}
			checkWallet := func(balance int, failed string) {
				t.Helper()
				var user model.User
				require.NoError(t, db.First(&user, 1).Error)
				require.Equal(t, balance, user.Quota)
				var logs []model.Log
				require.NoError(t, db.Where("type IN ?", []int{model.LogTypeConsume, model.LogTypeRefund}).Find(&logs).Error)
				counts := map[string][]int{}
				for _, row := range logs {
					id := gjson.Get(row.Other, "task_id").Str
					require.Equal(t, 1, row.UserId)
					require.Equal(t, 1, row.TokenId)
					require.Equal(t, 500, row.Quota)
					counts[id] = append(counts[id], row.Type)
				}
				require.Len(t, counts, 3)
				for _, id := range ids {
					want := []int{model.LogTypeConsume}
					if failed == id {
						want = append(want, model.LogTypeRefund)
					}
					require.ElementsMatch(t, want, counts[id])
				}
			}
			for i := range ids {
				checkTask(i, model.TaskStatusNotStart, 500)
			}
			checkWallet(10000000-1500, "")
			require.NoError(t, db.Model(&model.Task{}).Where("task_id IN ?", ids).UpdateColumn("submit_time", time.Now().Add(-time.Hour).Unix()).Error)
			p.Sand.Paths = map[string]string{"native_query": "/after/{id}"}
			settings, err := common.Marshal(dto.ChannelSettings{Protocol: p})
			require.NoError(t, err)
			payload, err := common.Marshal(map[string]any{"id": ch.Id, "type": ch.Type, "key": ch.Key, "models": ch.Models, "group": ch.Group, "base_url": target.URL, "name": ch.Name, "setting": string(settings)})
			require.NoError(t, err)
			update := sandVideoCall(r, "PUT", "/api/channel/", sandTestAdminKey, string(payload))
			require.True(t, gjson.GetBytes(update.Body.Bytes(), "success").Bool(), update.Body.String())
			service.RunTaskPollingOnce(t.Context(), nil)
			checkTask(0, model.TaskStatusSuccess, 500)
			checkTask(1, model.TaskStatusNotStart, 500)
			checkTask(2, model.TaskStatusNotStart, 500)
			checkWallet(10000000-1500, "")
			require.EqualValues(t, 0, newReads.Load())
			require.EqualValues(t, 3, oldReads.Load())
			for _, id := range ids[1:] {
				w := sandVideoCall(r, "POST", "/api/channel/25/sand/migrate-read", sandTestAdminKey, fmt.Sprintf(`{"kind":"video","id":%q}`, id))
				require.True(t, gjson.GetBytes(w.Body.Bytes(), "success").Bool(), w.Body.String())
			}
			checkWallet(10000000-1500, "")
			service.RunTaskPollingOnce(t.Context(), nil)
			service.RunTaskPollingOnce(t.Context(), nil)
			checkTask(0, model.TaskStatusSuccess, 500)
			checkTask(1, model.TaskStatusSuccess, 500)
			checkTask(2, model.TaskStatusFailure, 0)
			checkWallet(10000000-1000, ids[2])
			require.EqualValues(t, 3, creates.Load())
			require.EqualValues(t, 3, oldReads.Load())
			require.EqualValues(t, 4, newReads.Load())
		})
	}
}
