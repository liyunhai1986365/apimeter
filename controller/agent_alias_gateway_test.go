package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentAliasGatewayRouting(t *testing.T) {
	db := openConfigurableResourceTestDB(t)
	configureTokenAutoGroupsTest(t, "2", `["default"]`)
	require.NoError(t, i18n.Init())
	previousSelfUse := operation_setting.SelfUseModeEnabled
	operation_setting.SelfUseModeEnabled = true
	t.Cleanup(func() { operation_setting.SelfUseModeEnabled = previousSelfUse })
	require.NoError(t, db.AutoMigrate(&model.AgentUser{}, &model.RoutingStrategySnapshot{}))
	require.NoError(t, db.Create(&model.RoutingStrategySnapshot{Strategy: model.RoutingStrategySmartAuto, UserGroup: "member", Groups: `["default","vip"]`}).Error)
	user := model.User{Username: "agent-alias-user", Group: "default", Status: common.UserStatusEnabled}
	require.NoError(t, db.Create(&user).Error)
	require.NoError(t, db.Create(&model.AgentUser{AgentId: 9, UserId: user.Id, Group: "member", Status: model.AgentUserStatusEnabled}).Error)

	const shared, vipOnly, publicOnly = "gpt-4o", "gpt-4o-mini", "gpt-4-turbo"
	vipChannel := model.Channel{Type: constant.ChannelTypeOpenAI, Key: "fake", Status: common.ChannelStatusEnabled, Name: "VIP channel", Group: "vip", Models: shared + "," + vipOnly}
	publicChannel := model.Channel{Type: constant.ChannelTypeOpenAI, Key: "fake", Status: common.ChannelStatusEnabled, Name: "Public channel", Group: "default", Models: shared + "," + publicOnly}
	for _, ch := range []*model.Channel{&vipChannel, &publicChannel} {
		require.NoError(t, db.Create(ch).Error)
		require.NoError(t, ch.AddAbilities(db))
	}

	agent := &types.AgentContext{AgentID: 9, Groups: map[string]types.AgentGroup{
		"gold":   {GroupName: "gold", SystemGroupName: "vip", Available: true},
		"public": {GroupName: "public", SystemGroupName: "default", Available: true, Visible: true},
		"hidden": {GroupName: "hidden", SystemGroupName: "vip", Available: true},
	}, UserGroups: map[string]types.AgentUserGroup{"member": {VisibleGroups: []string{"gold"}}}}
	router := gin.New()
	router.Use(func(c *gin.Context) { common.SetContextKey(c, constant.ContextKeyAgentContext, agent) }, middleware.TokenAuth())
	router.GET("/v1/models", func(c *gin.Context) { ListModels(c, constant.ChannelTypeOpenAI) })
	router.POST("/v1/chat/completions", middleware.Distribute(), func(c *gin.Context) {
		c.JSON(http.StatusOK, common.GetContextKeyInt(c, constant.ContextKeyChannelId))
	})

	allModels := []string{shared, vipOnly, publicOnly}
	goldModels, publicModels := []string{shared, vipOnly}, []string{shared, publicOnly}
	for i, test := range []struct {
		name      string
		group     string
		ordered   []string
		snapshot  []string
		smart     bool
		models    []string
		channelID int
	}{
		{name: "fixed visible alias", group: "gold", models: goldModels, channelID: vipChannel.Id},
		{name: "fixed hidden alias sharing system group", group: "hidden"},
		{name: "single ordered alias", group: "gold", ordered: []string{"gold"}, models: goldModels, channelID: vipChannel.Id},
		{name: "both visible in policy order", group: "gold", ordered: []string{"gold", "public"}, models: allModels, channelID: vipChannel.Id},
		{name: "reversed policy order", group: "public", ordered: []string{"public", "gold"}, models: allModels, channelID: publicChannel.Id},
		{name: "first alias revoked", group: "hidden", ordered: []string{"hidden", "public"}, models: publicModels, channelID: publicChannel.Id},
		{name: "revoked duplicate after visible alias", group: "gold", ordered: []string{"gold", "hidden"}, models: goldModels, channelID: vipChannel.Id},
		{name: "all groups revoked", group: "hidden", ordered: []string{"hidden", "removed"}},
		{name: "auto public alias snapshot", group: "auto", snapshot: []string{"gold"}, models: goldModels, channelID: vipChannel.Id},
		{name: "auto legacy system name snapshot", group: "auto", snapshot: []string{"vip"}, models: goldModels, channelID: vipChannel.Id},
		{name: "auto hidden alias sharing a visible system", group: "auto", snapshot: []string{"hidden"}, models: []string{}},
		{name: "ordered auto with explicit snapshot", group: "auto", ordered: []string{"auto"}, snapshot: []string{"gold"}, models: goldModels, channelID: vipChannel.Id},
		{name: "smart ranking constrained by snapshot", group: "auto", smart: true, snapshot: []string{"gold"}, models: goldModels, channelID: vipChannel.Id},
	} {
		t.Run(test.name, func(t *testing.T) {
			token := model.Token{UserId: user.Id, Key: fmt.Sprintf("aliasfixture%d", i), Name: "alias key",
				Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true, Group: test.group}
			require.NoError(t, token.SetAutoGroups(test.snapshot))
			if len(test.ordered) > 0 || test.smart {
				policy := service.TokenGroupPolicy{Type: service.TokenGroupPolicyTypeOrdered, Groups: test.ordered}
				if test.smart {
					policy = service.TokenGroupPolicy{Type: service.TokenGroupPolicyTypeRoutingStrategy, Strategy: model.RoutingStrategySmartAuto}
				}
				body, err := common.Marshal(policy)
				require.NoError(t, err)
				token.GroupPolicy = string(body)
			}
			require.NoError(t, db.Create(&token).Error)
			request := func(method, path, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+token.Key)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				return w
			}
			listed := request(http.MethodGet, "/v1/models", "")
			sharedRoute := request(http.MethodPost, "/v1/chat/completions", `{"model":"`+shared+`"}`)
			if test.models == nil {
				assert.Equal(t, http.StatusForbidden, listed.Code, listed.Body.String())
				assert.Equal(t, http.StatusForbidden, sharedRoute.Code, sharedRoute.Body.String())
				return
			}
			if assert.Equal(t, http.StatusOK, listed.Code, listed.Body.String()) {
				var models listModelsResponse
				require.NoError(t, common.Unmarshal(listed.Body.Bytes(), &models))
				var names []string
				for _, m := range models.Data {
					names = append(names, m.Id)
				}
				assert.ElementsMatch(t, test.models, names)
			}
			if test.channelID == 0 {
				assert.Equal(t, http.StatusServiceUnavailable, sharedRoute.Code, sharedRoute.Body.String())
			} else if assert.Equal(t, http.StatusOK, sharedRoute.Code, sharedRoute.Body.String()) {
				assert.Equal(t, fmt.Sprint(test.channelID), sharedRoute.Body.String())
			}
			for _, unique := range []struct {
				model   string
				channel int
			}{{vipOnly, vipChannel.Id}, {publicOnly, publicChannel.Id}} {
				route := request(http.MethodPost, "/v1/chat/completions", `{"model":"`+unique.model+`"}`)
				if len(test.models) == len(allModels) || test.channelID == unique.channel {
					assert.Equal(t, http.StatusOK, route.Code, route.Body.String())
					assert.Equal(t, fmt.Sprint(unique.channel), route.Body.String())
				} else {
					assert.Equal(t, http.StatusServiceUnavailable, route.Code, route.Body.String())
				}
			}
		})
	}
}
