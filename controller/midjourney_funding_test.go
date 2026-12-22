package controller

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestMidjourneyPollFunding(t *testing.T) {
	for _, mode := range []string{"failed", "late-success", "repeat-failure", "wallet-write-error", "channel-read-error", "precharge-crash", "multi-worker", "conflicting-status", "token-write-error"} {
		t.Run(mode, func(t *testing.T) {
			orig, lg, cache, batch, redis, lt := model.DB, model.LOG_DB, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.RedisEnabled, common.LogSqlType
			t.Cleanup(func() {
				model.DB, model.LOG_DB, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.RedisEnabled = orig, lg, cache, batch, redis
				common.SetLogDatabaseType(lt)
				model.InitColForTest()
			})
			db := testdb.AssetOpener(t, filepath.Join(t.TempDir(), "mj.db"))()
			model.DB, model.LOG_DB = db, db
			common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.RedisEnabled = false, true, false
			common.SetLogDatabaseType(db.Dialector.Name())
			model.InitColForTest()
			require.NoError(t, db.AutoMigrate(&model.SystemTask{}, &model.Midjourney{}, &model.Channel{}, &model.User{}, &model.Token{}, &model.Log{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
			now := time.Now().UnixMilli()
			status := "FAILURE"
			if mode == "late-success" {
				now -= 3700000
				status = "SUCCESS"
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				row := fmt.Sprintf(`{"id":"a","status":"%s","progress":"100%%","submitTime":%d,"imageUrl":"https://example.org/ok"}`, status, now)
				if mode == "conflicting-status" {
					row += `,{"id":"a","status":"SUCCESS","progress":"100%"}`
				}
				if mode == "repeat-failure" {
					row += `,{"id":"a","status":"FAILURE","progress":"100%","failReason":"final"}`
				}
				fmt.Fprintf(w, "[%s]", row)
			}))
			defer srv.Close()
			quota, token := 9900, 42
			if mode == "precharge-crash" {
				quota, token = 10000, 0
			}
			require.NoError(t, db.Create(&model.Channel{Id: 35, Name: "a", BaseURL: &srv.URL, Key: "mock", Status: 1, UsedQuota: int64(10000 - quota)}).Error)
			require.NoError(t, db.Create(&model.User{Id: 12, Username: "mj", Quota: quota, UsedQuota: 10000 - quota}).Error)
			require.NoError(t, db.Create(&model.Token{Id: 42, UserId: 12, Key: "mock", RemainQuota: quota, UsedQuota: 10000 - quota}).Error)
			require.NoError(t, db.Create(&model.Midjourney{UserId: 12, ChannelId: 35, MjId: "a", Status: "IN_PROGRESS", Progress: "50%", SubmitTime: now, TokenId: token, Quota: 100}).Error)
			var fired bool
			if mode == "wallet-write-error" || mode == "token-write-error" {
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:write", func(q *gorm.DB) {
					if (q.Statement.Table == "users" && mode == "wallet-write-error" || q.Statement.Table == "tokens" && mode == "token-write-error") && !fired {
						fired = true
						q.AddError(errors.New("transient write error"))
					}
				}))
			}
			if mode == "channel-read-error" {
				require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:read", func(q *gorm.DB) {
					if q.Statement.Table == "channels" && !fired {
						fired = true
						q.AddError(errors.New("transient read error"))
					}
				}))
			}
			if mode == "multi-worker" {
				var workers sync.WaitGroup
				for range 2 {
					workers.Add(1)
					go func() { defer workers.Done(); runMidjourneyTaskUpdateOnce(t.Context(), func(int, int) {}) }()
				}
				workers.Wait()
			}
			for range 2 {
				runMidjourneyTaskUpdateOnce(t.Context(), func(int, int) {})
			}
			var got model.Midjourney
			var user model.User
			var key model.Token
			var n int64
			require.NoError(t, db.First(&got).Error)
			require.NoError(t, db.First(&user).Error)
			require.NoError(t, db.First(&key).Error)
			require.NoError(t, db.Model(&model.Log{}).Where("type=?", model.LogTypeRefund).Count(&n).Error)
			t.Logf("mj=%s db=%s upstream=%s fired=%t progress=%s status=%s quotaMarker=%d wallet=%d token=%d used=%d refundLogs=%d", mode, db.Dialector.Name(), status, fired, got.Progress, got.Status, got.Quota, user.Quota, key.RemainQuota, user.UsedQuota, n)
			want := 10000
			if mode == "late-success" || mode == "conflicting-status" {
				want = 9900
			}
			require.Equal(t, want, user.Quota)
			require.Equal(t, want, key.RemainQuota)
			require.Equal(t, 10000-want, user.UsedQuota)
			require.Equal(t, 10000-want, key.UsedQuota)
			switch mode {
			case "precharge-crash", "conflicting-status":
				require.Zero(t, n)
				require.Equal(t, "IN_PROGRESS", got.Status)
			case "late-success":
				require.Zero(t, n)
				require.Equal(t, "SUCCESS", got.Status)
			default:
				require.EqualValues(t, 1, n)
				require.Zero(t, got.Quota)
				require.Equal(t, "FAILURE", got.Status)
			}
			if mode == "wallet-write-error" || mode == "channel-read-error" {
				require.True(t, fired)
			}
		})
	}
}
