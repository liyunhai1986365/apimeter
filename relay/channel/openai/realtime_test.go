package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func realtimeTestPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			accepted <- ws
		}
	}))
	t.Cleanup(server.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	peer := <-accepted
	for _, conn := range []*websocket.Conn{client, peer} {
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(15*time.Second)))
		require.NoError(t, conn.SetWriteDeadline(time.Now().Add(15*time.Second)))
	}
	return client, peer
}

func TestRealtimeForwardsBothDirections(t *testing.T) {
	client, downstream := realtimeTestPair(t)
	upstream, target := realtimeTestPair(t)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
	info := &relaycommon.RelayInfo{ClientWs: downstream, TargetWs: upstream, UsePrice: true, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "test"}}
	result := make(chan *dto.RealtimeUsage, 1)
	go func() {
		err, usage := OpenaiRealtimeHandler(c, info)
		if err != nil {
			t.Errorf("unexpected relay error: %v", err)
		}
		result <- usage
	}()
	payload := "small"
	if os.Getenv("REALTIME_STRESS") == "1" {
		payload = strings.Repeat("x", 128<<10)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	began := time.Now()
	transfer := func(src, dest *websocket.Conn, body string) {
		t.Helper()
		require.NoError(t, src.WriteMessage(websocket.TextMessage, []byte(body)))
		kind, data, err := dest.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, websocket.TextMessage, kind)
		require.Equal(t, body, string(data))
	}
	// Cross the old per-direction queue capacity and verify every frame.
	for i := 0; i < 110; i++ {
		transfer(client, target, fmt.Sprintf(`{"type":"response.create","event_id":"c%d","padding":"%s"}`, i, payload))
		transfer(target, client, fmt.Sprintf(`{"type":"response.created","event_id":"t%d","padding":"%s"}`, i, payload))
	}
	transfer(target, client, `{"type":"response.done","response":{"usage":{"total_tokens":17,"input_tokens":12,"output_tokens":5}}}`)
	elapsed := time.Since(began)
	runtime.GC()
	runtime.ReadMemStats(&after)
	t.Logf("open connection: retainedHeapDelta=%.2fMiB elapsed=%v", (float64(after.HeapAlloc)-float64(before.HeapAlloc))/(1<<20), elapsed)
	require.NoError(t, target.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")))
	select {
	case usage := <-result:
		require.NotNil(t, usage)
		require.EqualValues(t, 17, usage.TotalTokens)
		require.EqualValues(t, 12, usage.InputTokens)
		require.EqualValues(t, 5, usage.OutputTokens)
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not finish after close")
	}
}

func TestRealtimeConcurrentUsage(t *testing.T) {
	client, downstream := realtimeTestPair(t)
	upstream, target := realtimeTestPair(t)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
	info := &relaycommon.RelayInfo{ClientWs: downstream, TargetWs: upstream, UsePrice: true, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "test"}}
	result := make(chan *dto.RealtimeUsage, 1)
	go func() { _, usage := OpenaiRealtimeHandler(c, info); result <- usage }()
	const n = 48
	done := make(chan error, 2)
	exchange := func(src, dest *websocket.Conn, frame string) {
		for i := 0; i < n; i++ {
			if err := src.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
				done <- err
				return
			}
			_, data, err := dest.ReadMessage()
			if err != nil {
				done <- err
				return
			}
			if string(data) != frame {
				done <- fmt.Errorf("unexpected frame %q", data)
				return
			}
		}
		done <- nil
	}
	go exchange(client, target, `{"type":"response.create"}`)
	go exchange(target, client, `{"type":"response.done","response":{"usage":{"total_tokens":17,"input_tokens":12,"output_tokens":5}}}`)
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	require.NoError(t, client.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")))
	select {
	case usage := <-result:
		require.NotNil(t, usage)
		require.EqualValues(t, 17*n, usage.TotalTokens)
		require.EqualValues(t, 12*n, usage.InputTokens)
		require.EqualValues(t, 5*n, usage.OutputTokens)
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not finish after client close")
	}
}

func TestRealtimeDisconnectDoesNotRetryFailedUsage(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	oldDB := model.DB
	model.DB = db
	defer func() { model.DB = oldDB }()
	var attempts atomic.Int32
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:quota_error", func(tx *gorm.DB) {
		attempts.Add(1)
		tx.AddError(errors.New("injected quota lookup failure"))
	}))
	_, downstream := realtimeTestPair(t)
	upstream, target := realtimeTestPair(t)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
	info := &relaycommon.RelayInfo{ClientWs: downstream, TargetWs: upstream, ChannelMeta: &relaycommon.ChannelMeta{}}
	require.NoError(t, target.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.done","response":{"usage":{"total_tokens":7,"input_tokens":7}}}`)))
	_, usage := OpenaiRealtimeHandler(c, info)
	require.EqualValues(t, 1, attempts.Load())
	require.EqualValues(t, 7, usage.TotalTokens)
}

func TestRealtimeWalletDebitOnDisconnect(t *testing.T) {
	oldDB, oldLog, oldEnabled := model.DB, model.LOG_DB, common.LogConsumeEnabled
	t.Cleanup(func() { model.LOG_DB, common.LogConsumeEnabled = oldLog, oldEnabled })
	oldModels := ratio_setting.ModelRatio2JSONString()
	oldGroups := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		model.DB = oldDB
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldModels))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldGroups))
	})
	model.InitColForTest()
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"ws-check":1}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
	for _, tc := range []struct {
		name      string
		turns     int
		failToken bool
	}{
		{"normal_close", 3, false},
		{"token_write_fails_after_wallet_debit", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			require.NoError(t, err)
			model.DB, model.LOG_DB, common.LogConsumeEnabled = db, db, true
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			defer pool.Close()
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.SystemTask{}, &model.Channel{}, &model.Log{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}, &model.BillingStatementEvent{}))
			require.NoError(t, db.Create(&model.User{Id: 1, Username: "test-user", Quota: 10000, Group: "default", Status: common.UserStatusEnabled}).Error)
			require.NoError(t, db.Create(&model.Token{Id: 2, UserId: 1, Key: "ws-check", Name: "test", RemainQuota: 10000, Status: common.TokenStatusEnabled}).Error)
			var attempts atomic.Int32
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:token_write", func(tx *gorm.DB) {
				if tx.Statement.Table == "tokens" {
					attempts.Add(1)
					if tc.failToken {
						tx.AddError(errors.New("injected token write error"))
					}
				}
			}))
			client, downstream := realtimeTestPair(t)
			upstream, target := realtimeTestPair(t)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
			info := &relaycommon.RelayInfo{
				ClientWs: downstream, TargetWs: upstream, UserId: 1, TokenId: 2, TokenKey: "ws-check",
				UserGroup: "default", UsingGroup: "default", TokenGroup: "default", OriginModelName: "ws-check",
				ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "ws-check"},
			}
			if !tc.failToken {
				info.ForcePreConsume, info.WalletUsageRequest, info.RequestId, info.StartTime = true, true, common.NewRequestId(), time.Now()
				c.Set(common.RequestIdKey, info.RequestId)
				require.Nil(t, service.PreConsumeBilling(c, 40, info))
			}
			result := make(chan *dto.RealtimeUsage, 1)
			go func() { _, usage := OpenaiRealtimeHandler(c, info); result <- usage }()
			for i := 0; i < tc.turns; i++ {
				for n := 0; n < 2; n++ {
					row := fmt.Sprintf(`{"type":"response.done","event_id":"%d-%d","response":{"id":"turn-%d","usage":{"total_tokens":100,"input_tokens":100,"input_token_details":{"text_tokens":100}}}}`, i, n, i)
					require.NoError(t, target.WriteMessage(websocket.TextMessage, []byte(row)))
					if tc.failToken {
						break
					}
					_, _, err = client.ReadMessage()
					require.NoError(t, err)
				}
			}
			if !tc.failToken {
				require.NoError(t, client.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")))
			}
			select {
			case usage := <-result:
				require.EqualValues(t, tc.turns*100, usage.TotalTokens)
				if !tc.failToken {
					service.PostWssConsumeQuota(c, info, "ws-check", usage, "")
					var logs []model.Log
					require.NoError(t, db.Find(&logs).Error)
					require.Len(t, logs, 1)
					require.Equal(t, tc.turns*100, logs[0].Quota)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("handler did not exit after settlement")
			}
			var user model.User
			var token model.Token
			require.NoError(t, db.First(&user, 1).Error)
			require.NoError(t, db.First(&token, 2).Error)
			expected := tc.turns
			if !tc.failToken {
				expected++
			} // plus the initial reservation
			require.EqualValues(t, expected, attempts.Load())
			require.Equal(t, user.Quota, token.RemainQuota)
			if tc.failToken {
				require.Equal(t, 10000, user.Quota)
			} else {
				require.Equal(t, 10000-tc.turns*100, user.Quota)
				require.Equal(t, user.Quota, token.RemainQuota)
				require.Equal(t, tc.turns*100, token.UsedQuota)
			}
		})
	}
}

func TestRealtimeCancellationJoinsIdleReaders(t *testing.T) {
	client, downstream := realtimeTestPair(t)
	upstream, target := realtimeTestPair(t)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Request = httptest.NewRequestWithContext(ctx, "GET", "/v1/realtime", nil)
	info := &relaycommon.RelayInfo{ClientWs: downstream, TargetWs: upstream, UsePrice: true, ChannelMeta: &relaycommon.ChannelMeta{}}
	result := make(chan *dto.RealtimeUsage, 1)
	go func() { _, usage := OpenaiRealtimeHandler(c, info); result <- usage }()
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
	_, _, err := target.ReadMessage()
	require.NoError(t, err)
	cancel()
	select {
	case usage := <-result:
		require.Zero(t, usage.TotalTokens)
	case <-time.After(time.Second):
		t.Fatal("idle readers did not exit")
	}
}

func TestRealtimeLocalEstimateIsDetachedOnce(t *testing.T) {
	var accounting realtimeAccounting
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
	info := &relaycommon.RelayInfo{IsFirstRequest: true, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "test"}}
	accounting.local = dto.RealtimeUsage{TotalTokens: 12, InputTokens: 10, OutputTokens: 2}
	completed, err := accounting.record(c, info, dto.RealtimeEvent{Type: dto.RealtimeEventTypeResponseDone, Response: &dto.RealtimeResponse{}}, false)
	require.NoError(t, err)
	require.EqualValues(t, 12, completed.TotalTokens)
	require.Zero(t, accounting.local.TotalTokens)
	require.False(t, info.IsFirstRequest)
	accounting.local.TotalTokens = 5
	require.EqualValues(t, 12, completed.TotalTokens)
	_, err = accounting.record(c, info, dto.RealtimeEvent{Type: dto.RealtimeEventTypeResponseDone}, false)
	require.Error(t, err)
	require.EqualValues(t, 5, accounting.local.TotalTokens)
}

func TestRealtimeResponseIdentityScopedToConnection(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{}
	for range 2 {
		var accounting realtimeAccounting
		for i, payload := range []string{
			`{"type":"response.done","event_id":"a","response":{"id":"turn1","usage":{"total_tokens":100}}}`,
			`{"type":"response.done","event_id":"b","response":{"id":"turn1","usage":{"total_tokens":100}}}`,
			`{"type":"response.done","event_id":"c","response":{"usage":{"total_tokens":80}}}`,
			`{"type":"response.done","event_id":"c","response":{"usage":{"total_tokens":80}}}`,
		} {
			var event dto.RealtimeEvent
			require.NoError(t, common.UnmarshalJsonStr(payload, &event))
			usage, err := accounting.record(c, info, event, false)
			require.NoError(t, err)
			require.Equal(t, i%2 == 0, usage != nil)
		}
	}
}

func TestRealtimeLongSessionExactReplay(t *testing.T) {
	var ids realtimeIDs
	// Deliberately use the same bucket to exercise collisions.
	digest := func(n int) (id [32]byte) {
		id[30], id[31] = byte(n>>8), byte(n)
		return
	}
	for i := 0; i < realtimeMemoryIDs+40; i++ {
		added, err := ids.add(digest(i))
		require.NoError(t, err)
		require.True(t, added)
	}
	require.Len(t, ids.first, realtimeMemoryIDs)
	require.NotNil(t, ids.spill)
	name := ids.spill.file.Name()
	for _, n := range []int{0, realtimeMemoryIDs - 1, realtimeMemoryIDs, realtimeMemoryIDs + 20, realtimeMemoryIDs + 39} {
		added, err := ids.add(digest(n))
		require.NoError(t, err)
		require.False(t, added)
	}
	require.EqualValues(t, 40*40, ids.spill.size)
	require.NoError(t, ids.close())
	_, statErr := os.Stat(name)
	require.ErrorIs(t, statErr, os.ErrNotExist)
	// A failed lookup must never turn an unknown ID into a fresh charge.
	added, err := ids.add(digest(realtimeMemoryIDs + 40))
	require.Error(t, err)
	require.False(t, added)
}
