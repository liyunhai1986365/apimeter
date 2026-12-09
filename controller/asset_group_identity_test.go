package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestAssetDetailAcceptsRegisteredGroupAlias(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"Result":{"Id":"provider-group"}}`)
	}))
	defer upstream.Close()
	router := assetSecurityRouter(t, upstream.URL, "tgxmaas", "")
	ch, err := model.GetChannelById(20, true)
	require.NoError(t, err)
	profile, ok := configurable.AssetProfile(ch.GetSetting().Protocol)
	require.True(t, ok)
	scope, err := assetAccountScope(ch, profile)
	require.NoError(t, err)
	group := model.AssetBinding{ChannelID: 20, UserID: 1, Backend: profile.ID, Scope: scope, Kind: "group", CanonicalID: "gateway-group", Project: "test-project"}
	group.ID = "gateway-group"
	alias := group
	alias.ID = "provider-group"
	require.NoError(t, model.SaveAssetBindings([]model.AssetBinding{group, alias}))
	rr := assetSecurityAction(router, "GetAssetGroup", `{"Id":"gateway-group"}`, 1)

	require.Equal(t, 200, rr.Code)
}

func TestAssetCreationUsesSingleOwnershipRecord(t *testing.T) {
	router := assetSecurityRouter(t, "https://asset.invalid", "youniyouju", "")
	seedAssetOwnershipForTest(t, 20, 1, "group", "owned-group")
	var body string
	useSubmissionTransport(t, func(*http.Request) (*http.Response, error) { return tokenStackTestResponse(body), nil })
	for _, tc := range []struct {
		name, id, reply string
		code            int
	}{
		{"bare asset with unrelated job", "bare", `{"id":"bare","groupId":"owned-group","ProjectName":"test-project","data":{"id":"job","GroupId":"job-group","ProjectName":"job-project"}}`, 200},
		{"enveloped asset with echoed group", "enveloped", `{"GroupId":"echo","ProjectName":"echo-project","data":{"id":"enveloped","group_id":"owned-group","project_name":"test-project"}}`, 200},
		{"enveloped asset with echoed upload task", "with-task", `{"task_id":"echo","data":{"id":"with-task","group_id":"owned-group"}}`, 200},
		{"genuine parent conflict", "wrong", `{"id":"wrong","group_id":"wrong-group","data":{"GroupId":"owned-group"}}`, 502},
		{"genuine project conflict", "wrong-project", `{"id":"wrong-project","groupId":"owned-group","projectName":"wrong-project","data":{"ProjectName":"test-project"}}`, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body = tc.reply
			res := seedanceCall(router, "POST", "/?Action=CreateAsset&Version=2024-01-01", `{"Name":"test","GroupId":"owned-group","AssetType":"Image","URL":"https://example.invalid/a.png"}`, 1)
			require.Equal(t, tc.code, res.Code, res.Body.String())
			rows, err := model.FindAssetBindings(1, "asset", tc.id)
			require.NoError(t, err)
			if tc.code == 200 {
				require.Equal(t, tc.id, gjson.GetBytes(res.Body.Bytes(), "Result.Id").Str)
				require.Len(t, rows, 1)
				require.Equal(t, "owned-group", rows[0].GroupID)
				require.Equal(t, "test-project", rows[0].Project)
			} else {
				require.Empty(t, rows)
			}
		})
	}
	claimed, err := model.HasAssetBinding("task", "echo")
	require.NoError(t, err)
	require.False(t, claimed)
}

func TestAssetBusinessErrorVisibleToAdmin(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ResponseMetadata":{"Error":{"Code":"BackendBusy","Message":"try later"}}}`)
	}))
	defer upstream.Close()
	router := assetSecurityRouter(t, upstream.URL, "tgxmaas", "")
	original := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = true
	t.Cleanup(func() { constant.ErrorLogEnabled = original })
	seedAssetOwnershipForTest(t, 20, 1, "group", "local-group")
	rr := assetSecurityAction(router, "GetAssetGroup", `{"Id":"local-group"}`, 1)
	require.Equal(t, "BackendBusy", gjson.GetBytes(rr.Body.Bytes(), "ResponseMetadata.Error.Code").Str)
	_, total, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 20, "", "", "")
	require.NoError(t, err)

	require.EqualValues(t, 1, total)
}

func TestAssetGroupCreateKeepsGroupsIndependent(t *testing.T) {
	const first = "load-u001-group-0001"
	const second = "load-u001-group-0002"
	const child = "load-u001-asset-0001"
	mock := &multiUserAssetMock{groups: map[string]multiUserAsset{}, assets: map[string]multiUserAsset{}, calls: map[string]int{}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		mock.ServeHTTP(rec, r)
		body := rec.Body.Bytes()
		// This supplier includes another group ID even on a clean request.
		if gjson.GetBytes(body, "Result.Id").String() == second {
			var err error
			body, err = sjson.SetBytes(body, "Result.GroupId", first)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	}))
	defer upstream.Close()
	router := assetSecurityRouter(t, upstream.URL, configurable.ArkCompatibleAssetBackend, "")
	action := func(name, body string, want int) {
		t.Helper()
		res := assetSecurityAction(router, name, body, 1)
		require.Equal(t, want, res.Code, res.Body.String())
	}
	action("CreateAssetGroup", `{"Name":"`+first+`","GroupType":"AIGC"}`, 200)
	// The unknown query ID must not trigger a legacy claim or select a channel.
	res := seedanceCall(router, "POST", "/api/asset-groups?group_id=unregistered",
		`{"name":"`+second+`","group_id":"`+first+`","group_type":"AIGC"}`, 1)
	require.Equal(t, 200, res.Code, res.Body.String())
	require.Equal(t, second, gjson.GetBytes(res.Body.Bytes(), "Result.Id").String())
	mock.mu.RLock()
	forwarded, lookups := mock.groups[second].GroupID, mock.calls["GetAssetGroup"]
	mock.mu.RUnlock()
	require.Empty(t, forwarded, "the gateway must strip the extra input before forwarding")
	require.Zero(t, lookups)
	action("GetAssetGroup", `{"Id":"`+second+`"}`, 200)
	for _, id := range []string{first, second} {
		rows, err := model.FindAssetBindings(1, "group", id)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, id, rows[0].CanonicalID)
		require.Empty(t, rows[0].GroupID)
	}
	action("CreateAsset", `{"Name":"`+child+`","GroupId":"`+second+`","AssetType":"Image","URL":"https://example.com/a.png"}`, 200)
	action("DeleteAssetGroup", `{"Id":"`+first+`"}`, 200)
	action("GetAssetGroup", `{"Id":"`+first+`"}`, 404)
	action("GetAssetGroup", `{"Id":"`+second+`"}`, 200)
	action("GetAsset", `{"Id":"`+child+`"}`, 200)
	action("DeleteAssetGroup", `{"Id":"`+second+`"}`, 200)
	action("GetAsset", `{"Id":"`+child+`"}`, 404)
}

func TestAssetGroupResponseHandlesByOperation(t *testing.T) {
	for _, tc := range []struct {
		name, backend, body string
		exchange            bool
		want                []string
	}{
		{"official group", configurable.OfficialAssetBackend, `{"GroupId":"outside","Result":{"Id":"new","GroupId":"old","upstream_group_id":"unrelated"}}`, false, []string{"new"}},
		{"official group missing Id", configurable.OfficialAssetBackend, `{"Result":{"GroupId":"old"}}`, false, nil},
		{"liveness", configurable.OfficialAssetBackend, `{"Result":{"Id":"other","GroupId":"human"}}`, true, []string{"human"}},
		{"REST liveness", "seedance-tgxmaas", `{"Result":{"Id":"human"}}`, true, []string{"human"}},
		{"REST group", "seedance2-service-inference", `{"data":{"group_id":"single"}}`, false, []string{"single"}},
		{"REST nested group alias", "youniyouju", `{"groupId":"echo","data":{"groupId":"created"}}`, false, []string{"created"}},
		{"REST bare group with data extension", "youniyouju", `{"id":"created","data":{"label":"extension"}}`, false, []string{"created"}},
		{"TgxMaas explicit alias", "seedance-tgxmaas", `{"Result":{"Id":"local","GroupId":"old","upstream_group_id":"original"}}`, false, []string{"local", "original"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ids := assetGroupResult([]byte(tc.body), tc.backend, tc.exchange)
			require.Equal(t, tc.want, ids)
		})
	}
}

func TestAssetGroupActionReturnsRegisteredID(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"groupId":"echoed-group","data":{"id":"created-group","name":"new group"}}`))
	}))
	defer upstream.Close()
	router := assetSecurityRouter(t, upstream.URL, "youniyouju", "")

	res := seedanceCall(router, http.MethodPost, "/?Action=CreateAssetGroup&Version=2024-01-01", `{"Name":"new group","GroupType":"AIGC"}`, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	result := gjson.GetBytes(res.Body.Bytes(), "Result")
	require.Equal(t, "created-group", result.Get("Id").String())
	require.Equal(t, "new group", result.Get("Name").String())
	owned, err := model.FindAssetBindings(1, "group", result.Get("Id").String())
	require.NoError(t, err)
	require.Len(t, owned, 1)
	require.Equal(t, "created-group", owned[0].CanonicalID)
	registered, err := model.HasAssetBinding("group", "echoed-group")
	require.NoError(t, err)
	require.False(t, registered)
}

func TestAssetGroupBareCreateAndCamelCaseList(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.URL.Query().Get("Action") == "ListAssetGroups" || r.URL.Path == "/v1/private-avatar/groups/list" {
			_, _ = w.Write([]byte(`{"Result":{"Items":[{"groupId":"my-group"},{"id":"another-group"},{"data":{"id":"my-group"}}],"TotalCount":3}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"my-group","name":"My group","data":{"id":"job-012","name":"Job"}}`))
	}))
	defer upstream.Close()
	router := assetSecurityRouter(t, upstream.URL, "youniyouju", "")
	call := func(action, body string) gjson.Result {
		t.Helper()
		res := seedanceCall(router, http.MethodPost, "/?Action="+action+"&Version=2024-01-01", body, 1)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		return gjson.GetBytes(res.Body.Bytes(), "Result")
	}
	result := call("CreateAssetGroup", `{"Name":"My group","GroupType":"AIGC"}`)
	require.Equal(t, "my-group", result.Get("Id").String())
	require.Equal(t, "My group", result.Get("Name").String())
	owned, err := model.FindAssetBindings(1, "group", "my-group")
	require.NoError(t, err)
	require.Len(t, owned, 1)
	registered, err := model.HasAssetBinding("group", "job-012")
	require.NoError(t, err)
	require.False(t, registered)

	list := call("ListAssetGroups", `{}`)
	require.Len(t, list.Get("Items").Array(), 1)
	require.Equal(t, "my-group", list.Get("Items.0.Id").String())
	require.EqualValues(t, 1, list.Get("TotalCount").Int())
}

func TestAssetUpstreamHTTPFailureLoggedOnce(t *testing.T) {
	for _, id := range []string{"registered", "historical"} {
		t.Run(id, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.Header().Set(common.RequestIdKey, "supplier-503")
				w.Header().Set("Retry-After", "10")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":"busy","message":"temporarily unavailable"},"asset_secret":"private-test-value"}`))
			}))
			defer upstream.Close()
			router := assetSecurityRouter(t, upstream.URL, "youniyouju", "")
			prev := constant.ErrorLogEnabled
			constant.ErrorLogEnabled = true
			t.Cleanup(func() { constant.ErrorLogEnabled = prev })
			if id == "registered" {
				seedAssetOwnershipForTest(t, 20, 1, "group", id)
			}
			res := seedanceCall(router, http.MethodPost, "/?Action=GetAssetGroup&Version=2024-01-01", `{"Id":"`+id+`"}`, 1)
			require.Equal(t, http.StatusServiceUnavailable, res.Code)
			require.Equal(t, "10", res.Header().Get("Retry-After"))
			require.Equal(t, "busy", gjson.GetBytes(res.Body.Bytes(), "ResponseMetadata.Error.Code").String())
			require.EqualValues(t, 1, calls.Load())
			rows, total, err := model.GetAllLogs(model.LogTypeError, 0, 0, "", "", "", 0, 10, 0, "", "", "supplier-503")
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			require.Len(t, rows, 1)
			require.Equal(t, 20, rows[0].ChannelId)
			require.NotEmpty(t, rows[0].RequestId)
			require.EqualValues(t, 503, gjson.Get(rows[0].Other, "status_code").Int())
			require.NotContains(t, rows[0].Content+rows[0].Other, "private-test-value")
		})
	}
}

func TestAssetAssignedCamelCaseGroupRevokesChildOnDelete(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"asset-1","groupId":"default-group"}`))
	}))
	defer upstream.Close()
	router := assetSecurityRouter(t, upstream.URL, "youniyouju", "")
	seedAssetOwnershipForTest(t, 20, 1, "group", "default-group")

	res := seedanceCall(router, http.MethodPost, "/?Action=CreateAsset&Version=2024-01-01", `{"Name":"demo","AssetType":"Image","URL":"https://example.invalid/a.png"}`, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	parent := gjson.GetBytes(res.Body.Bytes(), "Result.GroupId").String()
	require.Equal(t, "default-group", parent)
	owned, err := model.FindAssetBindings(1, "asset", "asset-1")
	require.NoError(t, err)
	require.Len(t, owned, 1)
	require.Equal(t, parent, owned[0].GroupID)

	res = seedanceCall(router, http.MethodPost, "/?Action=DeleteAssetGroup&Version=2024-01-01", `{"Id":"default-group"}`, 1)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	owned, err = model.FindAssetBindings(1, "asset", "asset-1")
	require.NoError(t, err)
	require.Empty(t, owned)
}

func TestAssetLegacyGroupIgnoresEchoedGroupID(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Result":{"Id":"old-group","GroupId":"other-group","upstream_group_id":"original-group"}}`))
	}))
	defer upstream.Close()
	for _, tc := range []struct{ backend, query string }{
		{configurable.ArkCompatibleAssetBackend, "old-group"},
		{"tgxmaas", "original-group"},
	} {
		t.Run(tc.backend, func(t *testing.T) {
			router := assetSecurityRouter(t, upstream.URL, tc.backend, "")
			res := assetSecurityAction(router, "GetAssetGroup", `{"Id":"`+tc.query+`"}`, 1)
			require.Equal(t, 200, res.Code, res.Body.String())
			owned, err := model.FindAssetBindings(1, "group", tc.query)
			require.NoError(t, err)
			require.Len(t, owned, 1)
			require.Equal(t, "old-group", owned[0].CanonicalID)
			hasOther, err := model.HasAssetBinding("group", "other-group")
			require.NoError(t, err)
			require.False(t, hasOther)
			res = assetSecurityAction(router, "GetAssetGroup", `{"Id":"other-group"}`, 1)
			require.Equal(t, 404, res.Code, res.Body.String())
			hasOther, err = model.HasAssetBinding("group", "other-group")
			require.NoError(t, err)
			require.False(t, hasOther)
			// The same mismatched response must not attach an already owned
			// group to the supplier's unrelated group during an ordinary GET.
			seedAssetOwnershipForTest(t, 20, 1, "group", "other-group")
			res = assetSecurityAction(router, "GetAssetGroup", `{"Id":"other-group"}`, 1)
			require.Equal(t, http.StatusBadGateway, res.Code, res.Body.String())
			owned, err = model.FindAssetBindings(1, "group", "other-group")
			require.NoError(t, err)
			require.Len(t, owned, 1)
			require.Equal(t, "other-group", owned[0].CanonicalID)
		})
	}
}
