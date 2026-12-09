package router

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

func setupSandGatewayRoutes(t *testing.T) (*gorm.DB, func() *gin.Engine) {
	t.Helper()
	return setupSandGatewayDatabase(t, openSandRouteDB(t), true)
}

func setupSandGatewayDatabase(t *testing.T, db *gorm.DB, seed bool) (*gorm.DB, func() *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())
	require.NoError(t, db.AutoMigrate(&model.Token{}, &model.ConfigurableResourceState{}, &model.Task{}, &model.SystemTask{}, &model.AccountLedgerEntry{}, &model.BillingUsageItem{}, &model.RetryRouteEvent{}))
	oldCache := common.MemoryCacheEnabled
	oldGroups := setting.UserUsableGroups2JSONString()
	oldRatios := ratio_setting.GroupRatio2JSONString()
	oldPrices := ratio_setting.ModelPrice2JSONString()
	common.MemoryCacheEnabled = false
	t.Cleanup(func() {
		common.MemoryCacheEnabled = oldCache
		_ = setting.UpdateUserUsableGroupsByJSONString(oldGroups)
		_ = ratio_setting.UpdateGroupRatioByJSONString(oldRatios)
		_ = ratio_setting.UpdateModelPriceByJSONString(oldPrices)
	})
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"default"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"magi-2":0.001,"star-video":0.001,"magi-second":0.001}`))
	service.InitHttpClient()
	if seed {
		adminToken := sandTestAdminKey
		require.NoError(t, db.Create(&model.User{Id: 1, Role: common.RoleRootUser, AccessToken: &adminToken, Username: "asset-root", AffCode: "asset1", Group: "default", Status: common.UserStatusEnabled, Quota: 10000000}).Error)
		require.NoError(t, db.Create(&model.User{Id: 2, Role: common.RoleCommonUser, Username: "asset-foreign", AffCode: "asset2", Group: "default", Status: common.UserStatusEnabled, Quota: 10000000}).Error)
		for i, uid := range []int{1, 1, 2} {
			require.NoError(t, db.Create(&model.Token{Id: i + 1, UserId: uid, Name: "test", Key: fmt.Sprintf("sandassetkey%d", i+1), Group: "default", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)
		}
	}
	gateway := func() *gin.Engine {
		r := gin.New()
		r.Use(sessions.Sessions("session", cookie.NewStore([]byte("test"))), middleware.RequestId())
		SetApiRouter(r)
		SetDashboardRouter(r)
		SetRelayRouter(r)
		SetVideoRouter(r)
		return r
	}
	return db, gateway
}

const sandTestAdminKey = "sand-asset-admin"

func TestSandAssetGateway(t *testing.T) {
	db, gateway := setupSandGatewayRoutes(t)
	r := gateway()
	adminToken := sandTestAdminKey
	call := func(method, path, key, body, contentType string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Authorization", "Bearer "+key)
		if key == adminToken {
			req.Header.Set("New-Api-User", "1")
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	const receipt = "9007199254740993"
	const key = "sandassetkey1"
	var videoCalls, queryCalls atomic.Int32
	serve := func(expectedKey, expectedModel string, migrated bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			credential := req.Header.Get("Authorization")
			if !migrated || credential != "Bearer rotated-key" {
				require.Equal(t, "Bearer "+expectedKey, credential)
			}
			w.Header().Set("Content-Type", "application/json")
			switch req.Method + " " + req.URL.Path {
			case "POST /base/files", "POST /base/v1/assets":
				require.Equal(t, expectedModel, req.URL.Query().Get("model"))
				file, h, err := req.FormFile("file")
				require.NoError(t, err)
				defer file.Close()
				require.Equal(t, "x.png", h.Filename)
				contents, err := io.ReadAll(file)
				require.NoError(t, err)
				require.Equal(t, "reference", string(contents))
				fmt.Fprintf(w, `{"id":%s}`, receipt)
			case "GET /base/v1/assets/" + receipt, "GET /base/lookup/" + receipt, "DELETE /base/v1/assets/" + receipt, "DELETE /base/remove/" + receipt:
				require.Equal(t, expectedModel, req.URL.Query().Get("model"))
				fmt.Fprintf(w, `{"id":%s,"url":"https://media.test/asset"}`, receipt)
			case "GET /base/new/" + receipt:
				require.True(t, migrated)
				if credential == "Bearer rotated-key" {
					fmt.Fprintf(w, `{"id":%s,"url":"https://media.test/same-id-different-account"}`, receipt)
					return
				}
				fmt.Fprintf(w, `{"id":%s,"url":"https://media.test/new"}`, receipt)
			case "POST /base/v2/generations":
				videoCalls.Add(1)
				b, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.Equal(t, receipt, gjson.GetBytes(b, "parts.1.image.assetId").String(), string(b))
				w.WriteHeader(202)
				io.WriteString(w, `{"id":"123"}`)
			case "POST /base/compatible/ark/api/v3/contents/generations/tasks":
				videoCalls.Add(1)
				b, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				if expectedKey != "second-org-key" {
					require.Equal(t, "asset://"+receipt, gjson.GetBytes(b, "content.1.image_url.url").String(), string(b))
				}
				io.WriteString(w, `{"id":"task_X9"}`)
			case "GET /base/v2/generations/123":
				queryCalls.Add(1)
				w.Header().Set("Retry-After", "25")
				w.WriteHeader(429)
				io.WriteString(w, `{"code":"rate_limit_exceeded"}`)
			default:
				t.Errorf("unexpected request %s %s", req.Method, req.URL)
				w.WriteHeader(404)
			}
		}))
	}
	aTestID := common.GetUUID()
	add := func(id int, profile, publicModel, key string, server *httptest.Server) *model.Channel {
		base := server.URL + "/base"
		ch := &model.Channel{Id: id, Type: constant.ChannelTypeConfigurable, Status: common.ChannelStatusEnabled, Name: profile, Group: "default", Models: publicModel, Key: key, BaseURL: &base}
		p := &dto.ChannelProtocolSettings{ProfileID: profile, Sand: &dto.SandSettings{AccountID: key + "-" + aTestID, ArkEnabled: common.GetPointer(true)}}
		if profile == relaycommon.XinglangMagiProfileID {
			m := `{"star-video":"xinglang3.5"}`
			ch.ModelMapping = &m
			p.Sand.Paths = map[string]string{"asset_upload": "/files", "asset_query": "/lookup/{id}", "asset_delete": "/remove/{id}"}
		}
		ch.SetSetting(dto.ChannelSettings{Protocol: p})
		require.NoError(t, db.Create(ch).Error)
		require.NoError(t, db.Create(&model.Ability{ChannelId: id, Group: "default", Model: publicModel, Enabled: true}).Error)
		return ch
	}
	a := serve("org-official", "", false)
	defer a.Close()
	b := serve("org-star", "xinglang3.5", false)
	defer b.Close()
	off := add(14, relaycommon.OfficialMagiProfileID, "magi-2", "org-official", a)
	add(15, relaycommon.XinglangMagiProfileID, "star-video", "org-star", b)
	upload := func(path string) string {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("file", "x.png")
		require.NoError(t, err)
		_, err = io.WriteString(part, "reference")
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		code, data := call("POST", path, key, body.String(), writer.FormDataContentType())
		require.Equal(t, 200, code, data)
		publicID := gjson.Get(data, "id")
		require.Equal(t, gjson.Number, publicID.Type)
		// JavaScript JSON.parse and stringify use binary64 for numbers.
		n, err := strconv.ParseFloat(publicID.Raw, 64)
		require.NoError(t, err)
		require.Equal(t, publicID.Raw, strconv.FormatFloat(n, 'f', 0, 64))
		return publicID.Raw
	}
	official := upload("/v1/assets")
	star := upload("/v1/assets?model=star-video")
	require.NotEqual(t, official, star)
	code, data := call("GET", "/v1/assets/"+official, key, "", "")
	require.Equal(t, 200, code, data)
	require.Equal(t, official, gjson.Get(data, "id").Raw)
	code, data = call("GET", "/v1/assets/"+star+"?model=star-video", key, "", "")
	require.Equal(t, 200, code, data)
	code, _ = call("GET", "/v1/assets/"+star, key, "", "")
	require.Equal(t, 400, code)
	for _, foreign := range []string{"sandassetkey2", "sandassetkey3"} {
		code, _ = call("DELETE", "/v1/assets/"+official, foreign, "", "")
		require.Equal(t, 403, code)
	}
	native := fmt.Sprintf(`{"model":"magi-2","duration":5,"aspectRatio":"16:9","parts":[{"type":"text","text":"scene"},{"type":"reference_image","image":{"assetId":"%s"}}]}`, official)
	code, data = call("POST", "/v2/generations", key, native, "application/json")
	require.Equal(t, 202, code, data)
	nativeTask := gjson.Get(data, "id").Str
	ark := fmt.Sprintf(`{"model":"star-video","duration":5,"ratio":"16:9","content":[{"type":"text","text":"scene"},{"type":"image_url","role":"reference_image","image_url":{"url":"asset://%s"}}]}`, star)
	code, data = call("POST", relaycommon.SandArkTasksPath, key, ark, "application/json")
	require.Equal(t, 200, code, data)
	code, _ = call("POST", relaycommon.SandArkTasksPath, key, strings.ReplaceAll(ark, star, official), "application/json")
	require.GreaterOrEqual(t, code, 400)
	require.Equal(t, int32(2), videoCalls.Load())
	// Two official credentials share the organization's native/Ark read
	// limit; a signed-link refresh must honor the same Retry-After too.
	secondAPI := serve("second-org-key", "", false)
	defer secondAPI.Close()
	second := add(16, relaycommon.OfficialMagiProfileID, "magi-second", "second-org-key", secondAPI)
	ss := second.GetSetting()
	ss.Protocol.Sand.AccountID = "org-official-" + aTestID
	second.SetSetting(ss)
	require.NoError(t, db.Model(second).Update("setting", second.Setting).Error)
	code, data = call("POST", relaycommon.SandArkTasksPath, key, `{"model":"magi-second","content":[{"type":"text","text":"test"}],"duration":5,"ratio":"16:9"}`, "application/json")
	require.Equal(t, 200, code, data)
	arkTask := gjson.Get(data, "id").Str
	for _, path := range []string{"/v2/generations/" + nativeTask, relaycommon.SandArkTasksPath + "/" + arkTask} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, 429, w.Code, w.Body.String())
		require.Equal(t, "25", w.Header().Get("Retry-After"))
	}
	require.Equal(t, int32(1), queryCalls.Load())
	c := serve("org-official", "", true)
	defer c.Close()
	s := off.GetSetting()
	s.Protocol.Sand.Paths = map[string]string{"asset_query": "/new/{id}"}
	off.SetSetting(s)
	require.NoError(t, db.Model(off).Updates(map[string]any{"base_url": c.URL + "/base", "setting": off.Setting}).Error)
	r = gateway()
	code, data = call("GET", "/v1/assets/"+official, key, "", "")
	require.Equal(t, 200, code, data)
	require.Equal(t, "https://media.test/asset", gjson.Get(data, "url").Str)
	foreignDestination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer account-with-matching-id" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprintf(w, `{"id":%s,"url":""}`, receipt)
	}))
	defer foreignDestination.Close()
	require.NoError(t, db.Model(off).Updates(map[string]any{"base_url": foreignDestination.URL, "key": "account-with-matching-id"}).Error)
	code, data = call("POST", "/api/channel/14/sand/migrate-read", adminToken, `{"kind":"asset","id":"`+official+`"}`, "application/json")
	require.False(t, gjson.Get(data, "success").Bool(), data)
	code, data = call("GET", "/v1/assets/"+official, key, "", "")
	require.Equal(t, 200, code, data)
	require.Equal(t, "https://media.test/asset", gjson.Get(data, "url").Str)
	require.NoError(t, db.Model(off).Updates(map[string]any{"base_url": c.URL + "/base", "key": "rotated-key"}).Error)
	code, data = call("POST", "/api/channel/14/sand/migrate-read", adminToken, `{"kind":"asset","id":"`+official+`"}`, "application/json")
	require.Equal(t, 200, code, data)
	require.True(t, gjson.Get(data, "success").Bool(), data)
	code, data = call("GET", "/v1/assets/"+official, key, "", "")
	require.Equal(t, 200, code, data)
	require.Equal(t, "https://media.test/new", gjson.Get(data, "url").Str)
	for _, path := range []string{"/v1/assets/" + official, "/v1/assets/" + star + "?model=star-video"} {
		code, data = call("DELETE", path, key, "", "")
		require.Equal(t, 200, code, data)
		code, data = call("GET", path, key, "", "")
		require.Equal(t, 404, code, data)
	}
	code, _ = call("POST", "/v2/generations", key, native, "application/json")
	require.GreaterOrEqual(t, code, 400)
	require.Equal(t, int32(3), videoCalls.Load())
}
