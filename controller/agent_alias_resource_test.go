package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAgentKeyRoutesMaterialCreation(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/material/assets", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{"Id":"asset-%d"}}`, calls.Add(1))
	}))
	defer upstream.Close()
	router := seedanceTestRouter(t, upstream.URL, "test", "gpt-4o")
	db := model.DB
	require.NoError(t, db.AutoMigrate(&model.AgentUser{}, &model.RoutingStrategySnapshot{}))
	require.NoError(t, db.Create(&model.AgentUser{AgentId: 9, UserId: 1, Status: model.AgentUserStatusEnabled, Group: "member"}).Error)
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":1}`))
	channel, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	channel.Type, channel.Group = constant.ChannelTypeConfigurable, "vip"
	channel.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "doubao-seedance-2"}})
	require.NoError(t, db.Save(channel).Error)
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", 20).Update("group", "vip").Error)
	agent := &types.AgentContext{AgentID: 9, Groups: map[string]types.AgentGroup{
		"public": {GroupName: "public", SystemGroupName: "default", Visible: true, Available: true},
		"gold":   {GroupName: "gold", SystemGroupName: "vip", Available: true},
		"hidden": {GroupName: "hidden", SystemGroupName: "vip", Available: true},
	}, UserGroups: map[string]types.AgentUserGroup{"member": {VisibleGroups: []string{"gold"}}}}
	router.POST("/material/assets", func(c *gin.Context) { common.SetContextKey(c, constant.ContextKeyAgentContext, agent) },
		middleware.ConfigurableResource("doubao-seedance-2", "material_assets"), middleware.TokenAuth(), RelayConfigurableResource)
	for i, tc := range []struct {
		name, group, snapshot, policy string
		status                        int
	}{
		{"fixed", "gold", "", "", 200},
		{"ordered failover", "hidden", "", `{"type":"ordered","groups":["hidden","gold"]}`, 200},
		{"snapshot", "auto", `["gold"]`, "", 200},
		{"legacy snapshot", "auto", `["vip"]`, "", 200},
		{"hidden alias", "auto", `["hidden"]`, "", 503},
		{"ordered auto honors snapshot", "auto", `["public"]`, `{"type":"ordered","groups":["auto"]}`, 503},
		{"smart honors snapshot", "auto", `["public"]`, `{"type":"routing_strategy","strategy":"price_first"}`, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := i + 3
			require.NoError(t, db.Create(&model.Token{UserId: 1, Key: fmt.Sprintf("seedancetest%d", key), Status: common.TokenStatusEnabled,
				ExpiredTime: -1, UnlimitedQuota: true, Group: tc.group, GroupPolicy: tc.policy, AutoGroups: tc.snapshot}).Error)
			before := calls.Load()
			resp := seedanceCall(router, "POST", "/material/assets", `{"url":"https://cdn.example.com/image.jpg","asset_type":"Image"}`, key)
			require.Equal(t, tc.status, resp.Code, resp.Body.String())
			if tc.status == http.StatusOK {
				require.Equal(t, before+1, calls.Load())
			} else {
				require.Equal(t, before, calls.Load())
			}
		})
	}
}
