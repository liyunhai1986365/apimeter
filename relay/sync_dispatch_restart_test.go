//go:build !windows

package relay

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSyncFundingRestart(t *testing.T) {
	const id = "sync-restart"
	if phase := os.Getenv("SYNC_FINANCE_PHASE"); phase != "" {
		db := testdb.OpenChild(t)
		model.DB, model.LOG_DB = db, db
		model.InitColForTest()
		common.BatchUpdateEnabled = os.Getenv("SYNC_FINANCE_BATCH") == "true"
		common.RedisEnabled, common.LogConsumeEnabled = false, true
		if phase == "recover" {
			require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
			return
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
		c.Set(common.RequestIdKey, id)
		info := &relaycommon.RelayInfo{UserId: 12, TokenId: 42, TokenKey: "sync-key", RequestId: id, OriginModelName: "ws-fixed", StartTime: time.Now(), WalletUsageRequest: true, TrackSyncDispatch: true, ForcePreConsume: true, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 35, UpstreamModelName: "ws-fixed"}}
		if os.Getenv("SYNC_FINANCE_SUB") == "true" {
			info.TokenUserSubscriptionId = 725
			info.BillingSource = service.BillingSourceSubscription
		}
		info.PriceData.UsePrice = true
		info.PriceData.ModelPrice = 60 / float64(common.QuotaPerUnit)
		info.PriceData.GroupRatioInfo.GroupRatio = 1
		require.Nil(t, service.PreConsumeBilling(c, 40, info))
		if phase != "ready" {
			require.NoError(t, service.BeginSyncDispatch(info, 35))
		}
		if phase == "realtime" {
			require.NoError(t, service.PreWssConsumeQuota(c, info, &dto.RealtimeUsage{TotalTokens: 7, InputTokens: 7}))
		}
		if phase == "journal" {
			// Exit exactly after the delivery journal commits, before the
			// primary row can change from in-flight to pending.
			info.DeliverWalletResponse = func() { os.Exit(77) }
			service.PostWssConsumeQuota(c, info, "ws-fixed", &dto.RealtimeUsage{TotalTokens: 7, InputTokens: 7}, "")
			t.Fatal("missing delivery callback")
		}
		require.NoError(t, os.WriteFile(os.Getenv("SYNC_FINANCE_READY"), []byte("ready"), 0600))
		time.Sleep(time.Minute)
		return
	}
	for _, sub := range []bool{false, true} {
		for _, phase := range []string{"ready", "dispatched", "realtime", "journal"} {
			if sub && phase == "journal" {
				continue
			}
			t.Run(fmt.Sprintf("subscription=%v/%s", sub, phase), func(t *testing.T) {
				db := testdb.AssetOpener(t, filepath.Join(t.TempDir(), "sync.db"))()
				prev, lg, redis, lt := model.DB, model.LOG_DB, common.RedisEnabled, common.LogSqlType
				t.Cleanup(func() {
					model.DB, model.LOG_DB, common.RedisEnabled = prev, lg, redis
					common.SetLogDatabaseType(lt)
					model.InitColForTest()
				})
				model.DB, model.LOG_DB, common.RedisEnabled = db, db, false
				common.SetLogDatabaseType(db.Dialector.Name())
				model.InitColForTest()
				require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.SystemTask{}, &model.Log{}, &model.BillingUsageItem{}, &model.BillingStatementEvent{}, &model.AccountLedgerEntry{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
				require.NoError(t, db.Create(&model.User{Id: 12, Username: "test", Quota: 10000}).Error)
				require.NoError(t, db.Create(&model.Token{Id: 42, UserId: 12, Key: "sync-key", RemainQuota: 10000}).Error)
				require.NoError(t, db.Create(&model.Channel{Id: 35, Key: "test"}).Error)
				if sub {
					require.NoError(t, db.Create(&model.SubscriptionPlan{Id: 724, Title: "plan", TotalAmount: 10000, Enabled: true}).Error)
					require.NoError(t, db.Create(&model.UserSubscription{Id: 725, UserId: 12, PlanId: 724, Status: "active", AmountTotal: 10000, StartTime: time.Now().Unix() - 3, EndTime: time.Now().Unix() + 3600}).Error)
				}
				ready := filepath.Join(t.TempDir(), "ready")
				child := func(stage string) *exec.Cmd {
					cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSyncFundingRestart$")
					cmd.Env = append(testdb.ChildEnv(t, db), "SYNC_FINANCE_PHASE="+stage, "SYNC_FINANCE_READY="+ready, fmt.Sprintf("SYNC_FINANCE_SUB=%t", sub), fmt.Sprintf("SYNC_FINANCE_BATCH=%t", !sub))
					cmd.Stderr, cmd.Stdout = os.Stderr, os.Stdout
					return cmd
				}
				cmd := child(phase)
				require.NoError(t, cmd.Start())
				t.Cleanup(func() {
					if cmd.ProcessState == nil {
						_ = cmd.Process.Kill()
						_ = cmd.Wait()
					}
				})
				if phase == "journal" {
					require.Error(t, cmd.Wait())
					require.Equal(t, 77, cmd.ProcessState.ExitCode())
				} else {
					require.Eventually(t, func() bool { _, e := os.Stat(ready); return e == nil }, 12*time.Second, 10*time.Millisecond)
					signal := syscall.SIGKILL
					if sub {
						signal = syscall.SIGTERM
					}
					require.NoError(t, cmd.Process.Signal(signal))
					require.Error(t, cmd.Wait())
				}
				check := func(quota int) {
					var user model.User
					var token model.Token
					require.NoError(t, db.First(&user, 12).Error)
					require.NoError(t, db.First(&token, 42).Error)
					require.Equal(t, 10000-quota, token.RemainQuota)
					require.Equal(t, quota, token.UsedQuota)
					if sub {
						var subscription model.UserSubscription
						require.NoError(t, db.First(&subscription, 725).Error)
						require.EqualValues(t, quota, subscription.AmountUsed)
						require.Equal(t, 10000, user.Quota)
					} else {
						require.Equal(t, 10000-quota, user.Quota)
					}
				}
				check(40)
				// Expire a modern deadline. Zero denotes a legacy wallet hold.
				require.NoError(t, db.Model(&model.SystemTask{}).Where("locked_by = ?", id).UpdateColumns(map[string]any{"updated_at": 1, "created_at": 1}).Error)
				if phase == "realtime" && db.Dialector.Name() != "sqlite" {
					a, b := child("recover"), child("recover")
					require.NoError(t, a.Start())
					require.NoError(t, b.Start())
					errA, errB := a.Wait(), b.Wait()
					require.NoError(t, errA)
					require.NoError(t, errB)
				}
				for range 2 {
					require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 10))
				}
				var logs []model.Log
				require.NoError(t, db.Find(&logs).Error)
				switch phase {
				case "ready":
					check(0)
					require.Empty(t, logs)
					require.Error(t, model.BeginSyncDispatch(id, 12, 42, 35, "test"))
				case "dispatched":
					check(40)
					require.Empty(t, logs)
					receipt, err := model.GetTaskSubmission(db, id)
					require.NoError(t, err)
					require.Equal(t, model.SyncReview, receipt.Status)
					require.Error(t, model.RefundTaskSubmission(t.Context(), id))
				default:
					check(60)
					require.Len(t, logs, 1)
					require.Equal(t, 60, logs[0].Quota)
					var items []model.BillingUsageItem
					require.NoError(t, db.Find(&items).Error)
					require.Len(t, items, 1)
					require.EqualValues(t, 60, items[0].SettlementAmount)
				}
			})
		}
	}
}
