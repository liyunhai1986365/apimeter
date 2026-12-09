// Compile this fixture against f4653e863 to exercise the deployed handler, model and router.
package controller

import (
	"os"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestSandLegacyNode(t *testing.T) {
	db, err := gorm.Open(mysql.Open(os.Getenv("SAND_FIXTURE_DSN")), &gorm.Config{})
	require.NoError(t, err)
	model.DB, model.LOG_DB = db, db
	common.UsingMySQL, common.UsingSQLite, common.BatchUpdateEnabled = true, false, false
	common.MemoryCacheEnabled, common.RedisEnabled, common.LogConsumeEnabled = false, false, true
	model.InitColForTest()
	require.NoError(t, i18n.Init())
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"default"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"magi-2":0.001}`))
	service.InitHttpClient()
	r := gin.New()
	r.Use(middleware.RequestId())
	r.POST(relaycommon.SandGenerationsPath, middleware.ConfigurableNativeProfile(relaycommon.OfficialMagiProfileID, relayconstant.RelayModeVideoSubmit), middleware.TokenAuth(), middleware.Distribute(), RelayTask)
	r.POST("/v1/videos", middleware.TokenAuth(), middleware.Distribute(), RelayTask)
	common.RetryTimes = 0
	before := gopool.WorkerCount()
	res := seedanceCall(r, "POST", relaycommon.SandGenerationsPath, sandTestRequest, 1)
	if os.Getenv("SAND_FIXTURE_ACCEPT") == "1" {
		require.Equal(t, 503, res.Code)
	} else {
		require.GreaterOrEqual(t, res.Code, 400)
		generic := seedanceCall(r, "POST", "/v1/videos", `{"model":"magi-2","prompt":"scene","seconds":"5"}`, 1)
		require.GreaterOrEqual(t, generic.Code, 400)
	}
	require.Eventually(t, func() bool { return gopool.WorkerCount() <= before }, 5*time.Second, 10*time.Millisecond)
}
