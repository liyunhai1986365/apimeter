package controller

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAgentPricingAndPerformanceVisibility(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.AgentUser{}, &model.PerfMetric{}))
	require.NoError(t, db.Create(&[]model.AgentUser{
		{AgentId: 1, UserId: 1, Group: "vip", Status: model.AgentUserStatusEnabled},
		{AgentId: 1, UserId: 2, Group: "vip", Status: model.AgentUserStatusDisabled},
		{AgentId: 2, UserId: 3, Group: "vip", Status: model.AgentUserStatusEnabled},
	}).Error)
	agent := &types.AgentContext{
		AgentID: 1,
		Groups: map[string]types.AgentGroup{
			"public":        {GroupName: "public", SystemGroupName: "default", Visible: true, Available: true},
			"private-route": {GroupName: "private-route", SystemGroupName: "internal", Available: true},
		},
		UserGroups: map[string]types.AgentUserGroup{"vip": {VisibleGroups: []string{"private-route"}}},
	}
	require.NoError(t, db.Create(&[]model.Ability{
		{Model: "public-model", Group: "default", ChannelId: 1, Enabled: true},
		{Model: "private-model", Group: "internal", ChannelId: 1, Enabled: true},
	}).Error)
	model.InvalidatePricingCache()
	t.Cleanup(model.InvalidatePricingCache)
	for id := 1; id <= 4; id++ {
		require.NoError(t, db.Create(&model.Channel{OwnerUserId: id, Group: "owned-group", Scope: model.ChannelScopeUserOwned}).Error)
	}
	for namePrefix, group := range map[string]string{"public": "default", "private-route": "internal", "owned-group": "owned-group"} {
		for _, name := range []string{"shared", namePrefix + "-model"} {
			require.NoError(t, db.Create(&model.PerfMetric{Group: group, ModelName: name, BucketTs: time.Now().Add(-time.Hour).Unix(), RequestCount: 1}).Error)
		}
	}
	endpoints := []struct {
		path                   string
		handler                gin.HandlerFunc
		public, private, owned string
	}{
		{"/api/pricing", GetPricing, "public-model", "private-model", ""},
		{"/api/perf-metrics?model=shared", GetPerfMetrics, "public", "private-route", "owned-group"},
		{"/api/perf-metrics/groups", GetPerfMetricsGroups, "public", "private-route", "owned-group"},
		{"/api/perf-metrics/summary", GetPerfMetricsSummary, "public-model", "private-route-model", "owned-group-model"},
	}
	request := func(path string, handler gin.HandlerFunc, id int) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodGet, path, nil)
		ctx.Set("id", id)
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "vip")
		common.SetContextKey(ctx, constant.ContextKeyAgentContext, agent)
		handler(ctx)
		return rec
	}
	for _, endpoint := range endpoints {
		for _, viewer := range []struct {
			name string
			id   int
		}{
			{"guest", 0}, {"member", 1}, {"disabled", 2}, {"another-agent", 3}, {"missing", 4},
		} {
			t.Run(endpoint.path+"/"+viewer.name, func(t *testing.T) {
				rec := request(endpoint.path, endpoint.handler, viewer.id)
				require.Equal(t, http.StatusOK, rec.Code)
				body := rec.Body.String()
				require.Contains(t, body, `"`+endpoint.public+`"`)
				for _, restricted := range []string{endpoint.private, endpoint.owned} {
					if restricted == "" {
						continue
					}
					if viewer.id == 1 {
						require.Contains(t, body, `"`+restricted+`"`)
					} else {
						require.NotContains(t, body, `"`+restricted+`"`)
					}
				}
			})
		}
	}

	agent.Groups["second"] = types.AgentGroup{GroupName: "second", SystemGroupName: "default", Visible: true, Available: true}
	for _, name := range []string{"public", "second", "default", "private-route", "internal"} {
		rec := request("/api/perf-metrics?model=shared&group="+name, GetPerfMetrics, 0)
		require.Equal(t, http.StatusOK, rec.Code)
		var response struct {
			Data struct{ Groups []struct{ Group string } }
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &response))
		if name == "public" || name == "second" {
			require.Len(t, response.Data.Groups, 1)
			require.Equal(t, name, response.Data.Groups[0].Group)
		} else {
			require.Empty(t, response.Data.Groups)
		}
	}

	require.NoError(t, db.Migrator().DropTable(&model.AgentUser{}))
	for _, endpoint := range endpoints {
		rec := request(endpoint.path, endpoint.handler, 1)
		require.Equal(t, http.StatusInternalServerError, rec.Code, endpoint.path)
		require.NotContains(t, rec.Body.String(), "private")
		require.NotContains(t, rec.Body.String(), "agent_users")
	}
}

func TestPricingPerformanceGroupAliases(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.PerfMetric{}))
	const system = "priced-route"
	require.NoError(t, db.Create(&model.PerfMetric{Group: system, ModelName: "model", BucketTs: time.Now().Add(-time.Hour).Unix(), RequestCount: 7, SuccessCount: 7}).Error)
	for _, tc := range []struct {
		name    string
		aliases []string
	}{
		{"same_name", []string{system}},
		{"two_aliases", []string{"storefront", "partner"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := &types.AgentContext{Groups: map[string]types.AgentGroup{
				"hidden": {GroupName: "hidden", SystemGroupName: system, Available: true},
			}}
			for _, name := range tc.aliases {
				agent.Groups[name] = types.AgentGroup{GroupName: name, SystemGroupName: system, Visible: true, Available: true}
			}
			request := func(path string, handler gin.HandlerFunc, body any) {
				t.Helper()
				rec := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(rec)
				ctx.Request = httptest.NewRequest(http.MethodGet, path, nil)
				common.SetContextKey(ctx, constant.ContextKeyAgentContext, agent)
				handler(ctx)
				require.Equal(t, http.StatusOK, rec.Code)
				require.NoError(t, common.Unmarshal(rec.Body.Bytes(), body))
			}
			var pricing struct {
				Groups map[string]perfmetrics.GroupSummary `json:"group_perf"`
			}
			var metrics struct {
				Data perfmetrics.GroupSummaryResult
			}
			request("/api/pricing", GetPricing, &pricing)
			request("/api/perf-metrics/groups", GetPerfMetricsGroups, &metrics)
			require.Len(t, pricing.Groups, len(tc.aliases))
			require.Len(t, metrics.Data.Groups, len(tc.aliases))
			for _, row := range metrics.Data.Groups {
				require.Contains(t, tc.aliases, row.Group)
				require.EqualValues(t, 7, row.RequestCount)
				require.Equal(t, row, pricing.Groups[row.Group])
			}
		})
	}
}

func TestListUserOwnedProviderGroupsProjection(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&[]model.Channel{
		{Id: 1, OwnerUserId: 7, Scope: model.ChannelScopeUserOwned, Group: "one"},
		{Id: 2, OwnerUserId: 7, Scope: model.ChannelScopeUserOwned, Group: "one"},
		{Id: 3, OwnerUserId: 7, Scope: model.ChannelScopeUserOwned, Group: "two"},
		{Id: 4, OwnerUserId: 7, Scope: model.ChannelScopeUserOwned},
		{Id: 5, OwnerUserId: 8, Scope: model.ChannelScopeUserOwned, Group: "other-user"},
		{Id: 6, OwnerUserId: 7, Group: "platform"},
	}).Error)
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 4).Update("group", "").Error)
	var queries []string
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:group_projection", func(tx *gorm.DB) {
		queries = append(queries, tx.Statement.SQL.String())
	}))
	groups, err := model.ListUserOwnedProviderGroups(7)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"one", "two"}, groups)
	require.Len(t, queries, 1)
	require.Contains(t, queries[0], "SELECT DISTINCT `group` FROM `channels`")
	require.NotContains(t, queries[0], "ORDER BY")
}
