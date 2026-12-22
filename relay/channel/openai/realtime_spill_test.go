package openai

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRealtimeSpillCreateFailureSettlesLastFrame(t *testing.T) {
	// Use a regular file instead of a directory. No disk filling or permission changes.
	bad := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(bad, nil, 0600))
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, bad)
	}
	client, downstream := realtimeTestPair(t)
	upstream, target := realtimeTestPair(t)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
	info := &relaycommon.RelayInfo{ClientWs: downstream, TargetWs: upstream, UsePrice: true, ChannelMeta: &relaycommon.ChannelMeta{}}
	result := make(chan *dto.RealtimeUsage, 1)
	go func() { _, u := OpenaiRealtimeHandler(c, info); result <- u }()
	send := func(i int) {
		t.Helper()
		frame := fmt.Sprintf(`{"type":"response.done","response":{"id":"r%d","usage":{"total_tokens":50,"input_tokens":40,"output_tokens":10,"input_token_details":{"text_tokens":40},"output_token_details":{"text_tokens":10}}}}`, i)
		require.NoError(t, target.WriteMessage(websocket.TextMessage, []byte(frame)))
	}
	for i := 1; i <= 1024; i++ {
		send(i)
		_, _, err := client.ReadMessage()
		require.NoError(t, err)
	}
	// A replay of the first ID at capacity must not require a spill file.
	send(1)
	_, _, err := client.ReadMessage()
	require.NoError(t, err)
	send(1025)
	select {
	case u := <-result:
		require.Equal(t, 1025*50, u.TotalTokens)
		require.Equal(t, 1025*40, u.InputTokenDetails.TextTokens)
		require.Equal(t, 1025*10, u.OutputTokenDetails.TextTokens)
	case <-time.After(3 * time.Second):
		t.Fatal("did not close after spill failure")
	}
}

func TestRealtimeSpillFaultAccounting(t *testing.T) {
	for _, mode := range []string{"read-replay", "read-new", "write", "full"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "full" && runtime.GOOS != "linux" {
				t.Skip("requires /dev/full")
			}
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			require.NoError(t, err)
			sql, err := db.DB()
			require.NoError(t, err)
			sql.SetMaxOpenConns(1)
			defer sql.Close()
			old, logDB := model.DB, model.LOG_DB
			model.DB, model.LOG_DB = db, db
			defer func() { model.DB, model.LOG_DB = old, logDB }()
			require.NoError(t, db.AutoMigrate(&model.SystemTask{}, &model.BillingStatementEvent{}))
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
			info := &relaycommon.RelayInfo{RequestId: "spill-test", UserId: 11, TokenId: 12, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 13}}
			var a realtimeAccounting
			defer a.completed.close()
			event := dto.RealtimeEvent{Type: dto.RealtimeEventTypeResponseDone, Response: &dto.RealtimeResponse{Usage: &dto.RealtimeUsage{TotalTokens: 50, InputTokens: 40, OutputTokens: 10}}}
			for i := 1; i <= 1025; i++ {
				event.Response.ID = fmt.Sprintf("r%d", i)
				got, e := a.record(c, info, event, false)
				require.NoError(t, e)
				require.NotNil(t, got)
				if i >= 1023 {
					require.Len(t, a.completed.first, min(i, 1024))
					require.Equal(t, i > 1024, a.completed.spill != nil)
				}
			}
			spill := a.completed.spill
			lookupFailure := mode == "read-replay" || mode == "read-new"
			if lookupFailure {
				// A truncated bucket cannot tell a replay from a new ID.
				require.NoError(t, spill.file.Truncate(3))
				if mode == "read-new" {
					// Both hashes have bucket 7626. Even a genuinely new turn
					// cannot be proven fresh while the prior row is unreadable.
					event.Response.ID = "r28950"
					failOnce := true
					require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:review-retry", func(tx *gorm.DB) {
						if failOnce {
							failOnce = false
							tx.AddError(errors.New("temporary receipt failure"))
						}
					}))
				}
			} else {
				require.NoError(t, spill.file.Close())
				if mode == "full" {
					spill.file, err = os.OpenFile("/dev/full", os.O_WRONLY, 0)
				} else {
					spill.file, err = os.Open(os.DevNull)
				}
				require.NoError(t, err)
				event.Response.ID = "fresh"
			}
			a.local = dto.RealtimeUsage{TotalTokens: 9, InputTokens: 9}
			got, e := a.record(c, info, event, false)
			require.Error(t, e)
			require.Zero(t, a.local.TotalTokens, "disconnect must not add a second estimate")
			again, stopErr := a.record(c, info, event, false)
			require.Error(t, stopErr)
			require.Nil(t, again)
			if !lookupFailure {
				require.Equal(t, event.Response.Usage, got)
				if mode == "full" {
					require.ErrorIs(t, e, syscall.ENOSPC)
				}
				return
			}
			require.Nil(t, got)
			for range 2 {
				require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
			}
			var rows []model.SystemTask
			require.NoError(t, db.Where("status = ?", "realtime_review").Find(&rows).Error)
			require.Len(t, rows, 1)
			issue, err := model.ReadTaskSubmissionRow(db, &rows[0])
			require.NoError(t, err)
			var evidence struct {
				RequestID string            `json:"request_id"`
				Identity  string            `json:"identity_sha256"`
				Source    string            `json:"source"`
				Usage     dto.RealtimeUsage `json:"usage"`
			}
			require.NoError(t, common.UnmarshalJsonStr(issue.ChargeData, &evidence))
			require.Equal(t, info.RequestId, evidence.RequestID)
			require.Equal(t, "upstream", evidence.Source)
			require.Equal(t, info.TokenId, issue.TokenID)
			require.Equal(t, info.UserId, issue.UserID)
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte("response:"+event.Response.ID))), evidence.Identity)
			require.Equal(t, *event.Response.Usage, evidence.Usage)
			require.Error(t, model.RefundTaskSubmission(t.Context(), issue.RequestID))
		})
	}
}

func TestRealtimeSpillLongReplayWindow(t *testing.T) {
	var ids realtimeIDs
	defer ids.close()
	const turns = 65536
	for i := range turns {
		fresh, err := ids.add(sha256.Sum256([]byte(fmt.Sprint(i))))
		if err != nil || !fresh {
			t.Fatalf("turn %d fresh=%v err=%v", i, fresh, err)
		}
	}
	for _, i := range []int{0, 1022, 1023, 1024, 1025, 32768, turns - 1} {
		fresh, err := ids.add(sha256.Sum256([]byte(fmt.Sprint(i))))
		require.NoError(t, err)
		require.False(t, fresh)
	}
	require.Len(t, ids.first, 1024)
	require.EqualValues(t, 40*(turns-1024), ids.spill.size)
}
