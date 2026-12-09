package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/driver/mysql"
)

// SAND_LEGACY_TEST_BIN points to controller/testdata/sand_legacy_node_test.go
// compiled with the f4653e863 source tree. Both processes use one isolated schema.
func TestTaskLifecycleSandRollout(t *testing.T) {
	for _, oldFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("old_first_%t", oldFirst), func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					posts.Add(1)
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(w, `{"code":"service_unavailable","details":{"generation_id":"9202"}}`)
				} else {
					fmt.Fprint(w, `{"id":"9202","status":"running"}`)
				}
			}))
			defer server.Close()
			r := sandTestRouter(t, server.URL)
			save := common.LogConsumeEnabled
			common.LogConsumeEnabled = true
			t.Cleanup(func() { common.LogConsumeEnabled = save })
			legacy := os.Getenv("SAND_LEGACY_TEST_BIN")
			old := func(accept bool) {
				t.Helper()
				db, ok := model.DB.Dialector.(*mysql.Dialector)
				require.True(t, ok, "legacy process fixture needs an isolated MySQL schema")
				cmd := exec.CommandContext(t.Context(), legacy, "-test.run=^TestSandLegacyNode$", "-test.count=1", "-test.v")
				cmd.Env = append(os.Environ(), "SAND_FIXTURE_DSN="+db.DSN)
				if accept {
					cmd.Env = append(cmd.Env, "SAND_FIXTURE_ACCEPT=1")
				}
				output, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s", output)
				require.Contains(t, string(output), "--- PASS: TestSandLegacyNode")
			}
			if oldFirst {
				if legacy == "" {
					t.Skip("set SAND_LEGACY_TEST_BIN for the archived gateway")
				}
				old(true)
				require.EqualValues(t, 1, posts.Load())
			}
			ch, err := model.GetChannelById(20, true)
			require.NoError(t, err)
			settings := ch.GetSetting()
			settings.Protocol.ProfileID = relaycommon.SandReceiptProfileID
			ch.SetSetting(settings)
			require.NoError(t, model.DB.Save(ch).Error)
			repeat := func() {
				res := seedanceCall(r, "POST", relaycommon.SandGenerationsPath, sandTestRequest, 1)
				require.Equal(t, 503, res.Code, res.Body.String())
				require.Contains(t, res.Body.String(), "9202")
			}
			require.NoError(t, model.BackfillSandTaskReceipts())
			repeat()
			before := posts.Load()
			if legacy != "" {
				old(false)
				require.Equal(t, before, posts.Load(), "the legacy node reached the provider")
			}
			repeat()
			require.Equal(t, before+1, posts.Load())
			res := seedanceCall(r, "GET", relaycommon.SandGenerationsPath+"/9202", "", 1)
			require.Equal(t, 200, res.Code, res.Body.String())
			w, k, n, logs, _ := submissionTestBalances(t)
			require.EqualValues(t, 1, n)
			require.EqualValues(t, 1, logs)
			require.Equal(t, 9999500, w)
			require.Equal(t, w, k)
		})
	}
}

// A released process creates and bills two in-flight tasks, warms Redis, and exits.
// The new gateway then migrates the task tables and handles success and failure.
func TestTaskLifecycleReleasedVideoCutover(t *testing.T) {
	release := os.Getenv("TASK_RELEASE_TEST_BIN")
	if release == "" {
		t.Skip("set TASK_RELEASE_TEST_BIN for the released gateway")
	}
	require.NotEmpty(t, os.Getenv("TASK_TEST_REDIS_ADDR"), "released and new gateways must share Redis")
	const name = "doubao-seedance-test"
	r := submissionTestRouter(t, name, constant.ChannelTypeVolcEngine, "unit", false)
	db := model.DB
	mysqlDB, ok := db.Dialector.(*mysql.Dialector)
	require.True(t, ok)
	// The released process builds its own task table with the released schema.
	require.NoError(t, db.Migrator().DropTable(&model.Task{}, &model.SystemTask{}))
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodPost:
			fmt.Fprintf(w, `{"id":"cgt-rollout-%d"}`, posts.Add(1))
		case strings.HasSuffix(req.URL.Path, "/cgt-rollout-1"):
			fmt.Fprint(w, `{"id":"cgt-rollout-1","status":"succeeded","content":{"video_url":"https://media.invalid/output.mp4"}}`)
		case strings.HasSuffix(req.URL.Path, "/cgt-rollout-2"):
			fmt.Fprint(w, `{"id":"cgt-rollout-2","status":"failed","error":{"message":"generation failed"}}`)
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 20).UpdateColumn("base_url", server.URL).Error)
	cmd := exec.CommandContext(t.Context(), release, "-test.run=^TestReleasedVideoSubmit$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), "SAND_FIXTURE_DSN="+mysqlDB.DSN, "TASK_TEST_CRYPTO_SECRET="+common.CryptoSecret)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.Contains(t, string(output), "--- PASS: TestReleasedVideoSubmit")
	require.EqualValues(t, 2, posts.Load())
	require.False(t, db.Migrator().HasColumn(&model.Task{}, "billing_status"))
	require.NoError(t, db.AutoMigrate(&model.Task{}, &model.SystemTask{}))
	require.NoError(t, model.BackfillSandTaskReceipts())
	require.False(t, db.Migrator().HasColumn(&model.Task{}, "billing_status"))
	useTaskTestRedis(t, 14)
	tokenKey := "token:" + common.GenerateHMAC("seedancetest1")
	check := func(expected int) {
		t.Helper()
		w, k, rows, logs, _ := submissionTestBalances(t)
		require.EqualValues(t, 2, rows)
		require.EqualValues(t, 2, logs)
		require.Equal(t, expected, w)
		require.Equal(t, expected, k)
		require.Equal(t, fmt.Sprint(expected), common.RDB.HGet(t.Context(), "user:1", "Quota").Val())
		require.Equal(t, fmt.Sprint(expected), common.RDB.HGet(t.Context(), tokenKey, "RemainQuota").Val())
		require.Equal(t, "9999000", common.RDB.Get(t.Context(), "released-task-sentinel").Val())
	}
	check(9999000)
	var tasks []model.Task
	require.NoError(t, db.Order("id").Find(&tasks).Error)
	for i, want := range []string{"succeeded", "failed"} {
		row := tasks[i]
		require.EqualValues(t, model.TaskStatusNotStart, row.Status)
		require.Equal(t, fmt.Sprintf("cgt-rollout-%d", i+1), row.GetUpstreamTaskID())
		for range 2 {
			res := seedanceCall(r, http.MethodGet, "/api/v3/contents/generations/tasks/"+row.TaskID, "", 1)
			require.Equal(t, http.StatusOK, res.Code, res.Body.String())
			require.Equal(t, want, gjson.Get(res.Body.String(), "status").Str)
			require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
		}
		wantQuota := 9999000 + i*500
		check(wantQuota)
		require.NoError(t, db.First(&row, row.ID).Error)
		status := model.TaskStatusSuccess
		if i == 1 {
			status = model.TaskStatusFailure
		}
		require.EqualValues(t, status, row.Status)
	}
	var issues int64
	require.NoError(t, submissionTestRows(db).Count(&issues).Error)
	require.Zero(t, issues)
	require.EqualValues(t, 2, posts.Load())
}
