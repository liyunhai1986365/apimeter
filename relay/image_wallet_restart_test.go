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

func TestImageReservationRestart(t *testing.T) {
	if ready := os.Getenv("IMAGE_TEST_READY"); ready != "" {
		db := testdb.OpenChild(t)
		model.DB, model.LOG_DB = db, db
		model.InitColForTest()
		common.BatchUpdateEnabled = os.Getenv("IMAGE_TEST_BATCH") == "true"
		common.RedisEnabled = false
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/images/edits?async=true", nil)
		info := &relaycommon.RelayInfo{UserId: 12, TokenId: 42, TokenKey: "image-key", OriginModelName: "test", IsAsyncImageRequest: true, ForcePreConsume: true, RequestId: common.NewRequestId(), ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 35, ChannelType: 1}}
		info.PriceData.UsePrice = true
		info.PriceData.ModelPrice = 30 / float64(common.QuotaPerUnit)
		info.PriceData.GroupRatioInfo.GroupRatio = 1
		require.Nil(t, service.PreConsumeBilling(c, 30, info))
		require.Nil(t, insertImageAsyncTask(info, "image-after-exit", []byte("{}")))
		require.NoError(t, os.WriteFile(ready, []byte("ready"), 0600))
		time.Sleep(time.Minute)
		return
	}
	for _, batch := range []bool{true, false} {
		for _, success := range []bool{true, false} {
			t.Run(fmt.Sprintf("batch=%t/success=%t", batch, success), func(t *testing.T) {
				prev, prevLog, logType, redis, enabled := model.DB, model.LOG_DB, common.LogSqlType, common.RedisEnabled, common.BatchUpdateEnabled
				t.Cleanup(func() {
					model.DB, model.LOG_DB, common.RedisEnabled, common.BatchUpdateEnabled = prev, prevLog, redis, enabled
					common.SetLogDatabaseType(logType)
					model.InitColForTest()
				})
				db := testdb.AssetOpener(t, filepath.Join(t.TempDir(), "images.db"))()
				model.DB, model.LOG_DB = db, db
				common.SetLogDatabaseType(db.Dialector.Name())
				model.InitColForTest()
				common.RedisEnabled, common.BatchUpdateEnabled = false, batch
				require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.SystemTask{}, &model.Task{}, &model.Log{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
				require.NoError(t, db.Create(&model.User{Id: 12, Username: "test", Quota: 10000}).Error)
				require.NoError(t, db.Create(&model.Token{Id: 42, UserId: 12, Key: "image-key", RemainQuota: 10000}).Error)
				require.NoError(t, db.Create(&model.Channel{Id: 35, Key: "test"}).Error)
				ready := filepath.Join(t.TempDir(), "ready")
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestImageReservationRestart$")
				cmd.Env = append(testdb.ChildEnv(t, db), "IMAGE_TEST_READY="+ready, fmt.Sprintf("IMAGE_TEST_BATCH=%t", batch))
				cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
				require.NoError(t, cmd.Start())
				t.Cleanup(func() {
					if cmd.ProcessState == nil {
						_ = cmd.Process.Kill()
						_ = cmd.Wait()
					}
				})
				require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 12*time.Second, 10*time.Millisecond)
				signal := syscall.SIGKILL
				if !batch {
					signal = syscall.SIGTERM
				}
				require.NoError(t, cmd.Process.Signal(signal))
				require.Error(t, cmd.Wait())
				check := func(want int) {
					var user model.User
					var token model.Token
					require.NoError(t, db.First(&user, 12).Error)
					require.NoError(t, db.First(&token, 42).Error)
					require.Equal(t, want, user.Quota)
					require.Equal(t, want, token.RemainQuota)
				}
				check(9970)
				var original model.Task
				require.NoError(t, db.First(&original).Error)
				for i := range 2 {
					task := original
					var won bool
					var err error
					if success {
						task.Status = model.TaskStatusSuccess
						result := dto.ImageTaskResponse{ID: task.TaskID, State: "succeeded", Data: dto.ImageTaskData{Images: []dto.ImageTaskImage{{URL: "https://fixture.invalid/image"}}}}
						task.Data, err = common.Marshal(result)
						require.NoError(t, err)
						won, err = service.CompleteImageTask(t.Context(), &task, original.Status, result, task.Data)
					} else {
						task.Status = model.TaskStatusFailure
						won, err = service.PersistPolledTask(t.Context(), &task, original.Status)
					}
					require.NoError(t, err)
					require.Equal(t, i == 0, won)
				}
				if success {
					check(9970)
				} else {
					check(10000)
				}
			})
		}
	}
}
