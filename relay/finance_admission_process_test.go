package relay

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
)

// Two gateway processes see the same hot balances before racing admission.
// They cannot share any Go lock, session, batch map, or database transaction.
func TestFundingMasterSlaveAdmission(t *testing.T) {
	if role := os.Getenv("ADMISSION_TEST_ROLE"); role != "" {
		db := testdb.OpenChild(t)
		model.DB, model.LOG_DB = db, db
		model.InitColForTest()
		common.IsMasterNode, common.BatchUpdateEnabled, common.LogConsumeEnabled = role == "master", os.Getenv("ADMISSION_TEST_BATCH") == "true", true
		common.CryptoSecret = "shared-disposable-test-only"
		common.RedisEnabled = true
		idx := map[string]int{"mysql": 3, "postgres": 4, "sqlite": 5}[db.Dialector.Name()]
		common.RDB = redis.NewClient(&redis.Options{Addr: os.Getenv("ADMISSION_TEST_ADDR"), DB: idx, Password: os.Getenv("FINANCE_TEST_REDIS_PASSWORD")})
		defer common.RDB.Close()
		require.NoError(t, common.RDB.Ping(t.Context()).Err())
		dir := os.Getenv("ADMISSION_TEST_DIR")
		uid, err := strconv.Atoi(os.Getenv("ADMISSION_TEST_ID"))
		require.NoError(t, err)
		key := fmt.Sprintf("finance-test-%d", uid)
		u, err := model.GetUserCache(uid)
		require.NoError(t, err)
		require.Equal(t, 100, u.Quota)
		k, err := model.GetTokenByKey(key, false)
		require.NoError(t, err)
		require.Equal(t, 100, k.RemainQuota)
		require.NoError(t, os.WriteFile(filepath.Join(dir, role), []byte("ready"), 0600))
		require.Eventually(t, func() bool { _, e := os.Stat(filepath.Join(dir, "start")); return e == nil }, 15*time.Second, time.Millisecond)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/v1/realtime", nil)
		info := &relaycommon.RelayInfo{UserId: uid, TokenId: uid, TokenKey: key, RequestId: role + "-request", OriginModelName: "ws-fixed", StartTime: time.Now(), ForcePreConsume: true, WalletUsageRequest: true, TrackSyncDispatch: true, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 35}}
		c.Set(common.RequestIdKey, info.RequestId)
		info.PriceData.UsePrice = true
		info.PriceData.ModelPrice = 60 / float64(common.QuotaPerUnit)
		info.PriceData.GroupRatioInfo.GroupRatio = 1
		if apiErr := service.PreConsumeBilling(c, 60, info); apiErr != nil {
			require.Equal(t, 403, apiErr.StatusCode)
			return
		}
		require.NoError(t, service.BeginSyncDispatch(info, 35))
		service.PostWssConsumeQuota(c, info, "ws-fixed", &dto.RealtimeUsage{TotalTokens: 1, InputTokens: 1}, "")
		require.NoError(t, os.WriteFile(filepath.Join(dir, role+"-accepted"), []byte("ok"), 0600))
		return
	}
	for _, batch := range []bool{true, false} {
		t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
			dir := t.TempDir()
			addr := os.Getenv("FINANCE_TEST_REDIS_ADDR")
			if addr == "" {
				addr = miniredis.RunT(t).Addr()
			}
			db := testdb.AssetOpener(t, filepath.Join(dir, "admission.db")+"?_pragma=busy_timeout(10000)")()
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.SystemTask{}, &model.Log{}, &model.BillingUsageItem{}, &model.BillingStatementEvent{}, &model.AccountLedgerEntry{}))
			id := 1000000 + common.GetRandomInt(900000000)
			require.NoError(t, db.Create(&model.User{Id: id, Quota: 100, Username: "test", Status: common.UserStatusEnabled, AuthVersion: 1}).Error)
			require.NoError(t, db.Create(&model.Token{Id: id, UserId: id, RemainQuota: 100, Key: fmt.Sprintf("finance-test-%d", id), BillingSource: "wallet", Status: common.TokenStatusEnabled}).Error)
			require.NoError(t, db.Create(&model.Channel{Id: 35, Key: "test"}).Error)
			var workers []*exec.Cmd
			for _, role := range []string{"master", "slave"} {
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFundingMasterSlaveAdmission$")
				cmd.Env = append(testdb.ChildEnv(t, db), "ADMISSION_TEST_ROLE="+role, "ADMISSION_TEST_DIR="+dir, "ADMISSION_TEST_ADDR="+addr, fmt.Sprintf("ADMISSION_TEST_ID=%d", id), fmt.Sprintf("ADMISSION_TEST_BATCH=%t", batch))
				cmd.Stderr, cmd.Stdout = os.Stderr, os.Stdout
				require.NoError(t, cmd.Start())
				workers = append(workers, cmd)
				t.Cleanup(func() {
					if cmd.ProcessState == nil {
						_ = cmd.Process.Kill()
						_ = cmd.Wait()
					}
				})
			}
			require.Eventually(t, func() bool {
				_, a := os.Stat(filepath.Join(dir, "master"))
				_, b := os.Stat(filepath.Join(dir, "slave"))
				return a == nil && b == nil
			}, 12*time.Second, 10*time.Millisecond)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "start"), nil, 0600))
			for _, cmd := range workers {
				require.NoError(t, cmd.Wait())
			}
			accepted, err := filepath.Glob(filepath.Join(dir, "*-accepted"))
			require.NoError(t, err)
			require.Len(t, accepted, 1)
			var user model.User
			var token model.Token
			var logs []model.Log
			var items []model.BillingUsageItem
			require.NoError(t, db.First(&user, id).Error)
			require.NoError(t, db.First(&token, id).Error)
			require.Equal(t, 40, user.Quota)
			require.Equal(t, 40, token.RemainQuota)
			require.Equal(t, 60, token.UsedQuota)
			require.Equal(t, 1, user.RequestCount)
			require.Equal(t, 60, user.UsedQuota)
			require.NoError(t, db.Find(&logs).Error)
			require.Len(t, logs, 1)
			require.Equal(t, 60, logs[0].Quota)
			require.NoError(t, db.Find(&items).Error)
			require.Len(t, items, 1)
			require.EqualValues(t, 60, items[0].SettlementAmount)
		})
	}
}
