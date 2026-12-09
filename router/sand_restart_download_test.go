package router

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

// The mock suppliers live in the parent. The gateway that receives A's create
// reply exits before the second gateway opens the same SQLite file.
func TestSandProcessRestartDownload(t *testing.T) {
	if phase := os.Getenv("SAND_DOWNLOAD_TEST_PHASE"); phase != "" {
		sandRestartGateway(t, phase, os.Getenv("SAND_DOWNLOAD_TEST_DIR"), os.Getenv("SAND_DOWNLOAD_TEST_UPSTREAM"))
		return
	}
	dir := t.TempDir()
	var aCreates, aReads, bCreates atomic.Int32
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "POST /new/create", r.Method+" "+r.URL.Path)
		require.Equal(t, "Bearer key-b", r.Header.Get("Authorization"))
		bCreates.Add(1)
		fmt.Fprint(w, `{"id":"task_B"}`)
	}))
	defer b.Close()
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer key-a", r.Header.Get("Authorization"))
		switch r.Method + " " + r.URL.Path {
		case "POST /old/v2/generations":
			aCreates.Add(1)
			gateway, err := os.ReadFile(filepath.Join(dir, "gateway"))
			require.NoError(t, err)
			settings, err := common.Marshal(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: relaycommon.XinglangMagiProfileID, Sand: &dto.SandSettings{Paths: map[string]string{"native_create": "/create", "native_query": "/read/{id}"}}}})
			require.NoError(t, err)
			payload, err := common.Marshal(map[string]any{"id": 36, "type": constant.ChannelTypeConfigurable, "key": "key-b", "models": "magi-2", "group": "default", "base_url": b.URL + "/new", "name": "restart", "setting": string(settings)})
			require.NoError(t, err)
			update := sandRestartHTTP(t, "PUT", string(gateway)+"/api/channel/", sandTestAdminKey, payload)
			require.True(t, gjson.GetBytes(update, "success").Bool(), string(update))
			fmt.Fprint(w, `{"id":"task_AbC123"}`)
		case "GET /old/v2/generations/task_AbC123":
			n := aReads.Add(1)
			fmt.Fprintf(w, `{"id":"task_AbC123","status":"succeeded","output":{"videoUrl":"https://video-cdn.example.test/original.mp4?signature=%d","urlExpiresAt":"2099-01-01T00:00:00Z"}}`, n)
		default:
			t.Errorf("unexpected A request %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	defer a.Close()
	var pids []int
	for _, phase := range []string{"submit", "read"} {
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSandProcessRestartDownload$", "-test.v")
		cmd.Env = append(os.Environ(), "SAND_DOWNLOAD_TEST_PHASE="+phase, "SAND_DOWNLOAD_TEST_DIR="+dir, "SAND_DOWNLOAD_TEST_UPSTREAM="+a.URL)
		output, err := cmd.CombinedOutput()
		cancel()
		require.NoError(t, err, "%s child: %s", phase, output)
		pids = append(pids, cmd.Process.Pid)
		t.Logf("gateway %s pid=%d exit=%d\n%s", phase, cmd.Process.Pid, cmd.ProcessState.ExitCode(), output)
	}
	require.NotEqual(t, pids[0], pids[1])
	require.EqualValues(t, 1, aCreates.Load())
	require.EqualValues(t, 2, aReads.Load())
	require.EqualValues(t, 1, bCreates.Load())
}

func sandRestartHTTP(t *testing.T, method, url, key string, body []byte) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	if key == sandTestAdminKey {
		req.Header.Set("New-Api-User", "1")
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, 200, resp.StatusCode, string(data))
	return data
}

func sandRestartGateway(t *testing.T, phase, dir, base string) {
	raw, err := gorm.Open(sqlite.Open(filepath.Join(dir, "gateway.sqlite")), &gorm.Config{})
	require.NoError(t, err)
	db, gateway := setupSandGatewayDatabase(t, setupChannelRouteTestDB(t, raw), phase == "submit")
	server := httptest.NewServer(gateway())
	defer server.Close()
	const token = "sandassetkey1"
	body := []byte(`{"model":"magi-2","prompt":"ocean"}`)
	idFile := filepath.Join(dir, "public-id")
	if phase == "submit" {
		old := base + "/old"
		ch := &model.Channel{Id: 36, Name: "restart", Type: constant.ChannelTypeConfigurable, Status: common.ChannelStatusEnabled, Key: "key-a", BaseURL: &old, Group: "default", Models: "magi-2"}
		ch.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: relaycommon.XinglangMagiProfileID}})
		require.NoError(t, db.Create(ch).Error)
		require.NoError(t, db.Create(&model.Ability{ChannelId: ch.Id, Group: "default", Model: "magi-2", Enabled: true}).Error)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "gateway"), []byte(server.URL), 0600))
		first := sandRestartHTTP(t, "POST", server.URL+"/v1/videos", token, body)
		id := gjson.GetBytes(first, "id").Str
		require.NotEmpty(t, id)
		require.NotEqual(t, "task_AbC123", id)
		require.NoError(t, os.WriteFile(idFile, []byte(id), 0600))
		return
	}
	require.Equal(t, "read", phase)
	id, err := os.ReadFile(idFile)
	require.NoError(t, err)
	path := server.URL + "/v1/videos/" + string(id)
	result := sandRestartHTTP(t, "GET", path, token, nil)
	require.Equal(t, string(id), gjson.GetBytes(result, "id").Str)
	// Accept only the refreshed signed URL. The public GET just received
	// signature=1; serving that cached URL instead must fail this download.
	const clip = "\x00\x00\x00\x18ftypmp42\x00upstream-A\xff"
	cdn := service.GetSSRFProtectedHTTPClient()
	previous := cdn.Transport
	defer func() { cdn.Transport = previous }()
	var downloads atomic.Int32
	cdn.Transport = sandTestCDNTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != "GET" || req.URL.String() != "https://video-cdn.example.test/original.mp4?signature=2" || req.Header.Get("Authorization") != "" {
			return nil, fmt.Errorf("invalid signed URL, method, or authorization for CDN download")
		}
		downloads.Add(1)
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "video/mp4")
		w.Write([]byte(clip))
		return w.Result(), nil
	})
	require.Equal(t, []byte(clip), sandRestartHTTP(t, "GET", path+"/content", token, nil))
	require.EqualValues(t, 1, downloads.Load())
	second := sandRestartHTTP(t, "POST", server.URL+"/v1/videos", token, body)
	secondID := gjson.GetBytes(second, "id").Str
	require.NotEmpty(t, secondID)
	require.NotEqual(t, string(id), secondID)
	var user model.User
	require.NoError(t, db.First(&user, 1).Error)
	require.Equal(t, 10000000-2*500, user.Quota)
}
