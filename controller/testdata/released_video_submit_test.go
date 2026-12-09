// Compile this fixture with v1.0.33-1dfa1ba7f to create tasks and Redis hashes
// with the released handler before a new gateway takes over.
package controller

import (
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestReleasedVideoSubmit(t *testing.T) {
	db, err := gorm.Open(mysql.Open(os.Getenv("SAND_FIXTURE_DSN")), &gorm.Config{})
	require.NoError(t, err)
	model.DB, model.LOG_DB = db, db
	common.UsingMySQL, common.UsingSQLite, common.BatchUpdateEnabled = true, false, false
	model.InitColForTest()
	require.NoError(t, db.AutoMigrate(&model.Task{}))
	require.NoError(t, i18n.Init())
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"default"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"doubao-seedance-test":0.001}`))
	common.CryptoSecret = os.Getenv("TASK_TEST_CRYPTO_SECRET")
	common.MemoryCacheEnabled, common.RedisEnabled, common.LogConsumeEnabled = false, true, true
	common.RDB = redis.NewClient(&redis.Options{Addr: os.Getenv("TASK_TEST_REDIS_ADDR"), DB: 14})
	t.Cleanup(func() { _ = common.RDB.Close() })
	service.InitHttpClient()
	r := gin.New()
	r.Use(middleware.RequestId())
	r.POST("/api/v3/contents/generations/tasks", middleware.ConfigurableNativeProfile("doubao-seedance-2", relayconstant.RelayModeVideoSubmit), middleware.TokenAuth(), middleware.Distribute(), RelayTask)
	common.RetryTimes = 0
	before := gopool.WorkerCount()
	for range 2 {
		res := seedanceCall(r, http.MethodPost, "/api/v3/contents/generations/tasks", `{"model":"doubao-seedance-test","content":[{"type":"text","text":"scene"}],"duration":5}`, 1)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	}
	require.Eventually(t, func() bool { return gopool.WorkerCount() <= before }, 5*time.Second, 10*time.Millisecond)
	user, err := model.GetUserCache(1)
	require.NoError(t, err)
	token, err := model.GetTokenByKey("seedancetest1", false)
	require.NoError(t, err)
	require.Equal(t, 9999000, user.Quota)
	require.Equal(t, user.Quota, token.RemainQuota)
	require.NoError(t, common.RDB.Set(t.Context(), "released-task-sentinel", fmt.Sprint(user.Quota), 0).Err())
}
