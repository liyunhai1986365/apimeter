package controller

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
)

func TestRegisteredAssetUploadReceiptIdentity(t *testing.T) {
	r := assetSecurityRouter(t, "https://provider.invalid", "service-inference", "seedance2-service-inference")
	var reply, group string
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/asset-groups" {
			return tokenStackTestResponse(fmt.Sprintf(`{"id":%q}`, group)), nil
		}
		return tokenStackTestResponse(reply), nil
	})
	for i, task := range []string{"upload-A", "upload-B"} {
		group = "group-" + task
		if i == 0 {
			for _, invalid := range []string{`{"task_id":"upload-A","TaskId":"upload-B"}`, `{"task_id":17,"id":"unrelated-final"}`} {
				reply = invalid
				res := seedanceCall(r, "POST", "/api/assets", `{"url":"https://example.invalid/image.png","asset_type":"Image"}`, 1)
				require.Equal(t, http.StatusBadGateway, res.Code, res.Body.String())
				for _, handle := range []string{"upload-A", "upload-B", "unrelated-final"} {
					exists, err := model.HasAssetBinding("asset", handle)
					require.NoError(t, err)
					require.False(t, exists)
				}
			}
		}
		reply = fmt.Sprintf(`{"task_id":%q,"TaskId":%q}`, task, task)
		res := seedanceCall(r, "POST", "/api/assets", `{"url":"https://example.invalid/image.png","asset_type":"Image"}`, i+1)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	}
	lookup := func(user int, kind, id string) []model.AssetBinding {
		t.Helper()
		items, err := model.FindAssetBindings(user, kind, id)
		require.NoError(t, err)
		return items
	}
	a, b := lookup(1, "task", "upload-A"), lookup(2, "task", "upload-B")
	require.Len(t, a, 1)
	require.Len(t, b, 1)
	type account struct {
		wallet, token int
		charges       int64
	}
	bill := func(id int) account {
		t.Helper()
		var u model.User
		var k model.Token
		var charges int64
		require.NoError(t, model.DB.First(&u, id).Error)
		require.NoError(t, model.DB.First(&k, id).Error)
		require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("user_id = ? AND type = ?", id, model.LogTypeConsume).Count(&charges).Error)
		return account{u.Quota, k.RemainQuota, charges}
	}
	beforeA, beforeB := bill(1), bill(2)
	query := func(user int, id, receipt string, code int) {
		t.Helper()
		reply = receipt
		res := seedanceCall(r, "POST", "/v1/assets/get", fmt.Sprintf(`{"task_id":%q}`, id), user)
		require.Equal(t, code, res.Code, res.Body.String())
		if code == http.StatusBadGateway {
			require.NotContains(t, res.Body.String(), "unrelated-final")
		}
	}
	for _, task := range []string{`"task_id":"unexpected"`, `"task_id":"upload-B"`, `"task_id":"upload-A","TaskId":"upload-B"`, `"task_id":17`} {
		query(1, "upload-A", `{"id":"unrelated-final",`+task+`}`, http.StatusBadGateway)
		require.Equal(t, a, lookup(1, "task", "upload-A"))
		require.Equal(t, b, lookup(2, "task", "upload-B"))
		require.Empty(t, lookup(1, "task", "upload-B"))
		exists, err := model.HasAssetBinding("asset", "unrelated-final")
		require.NoError(t, err)
		require.False(t, exists)
		exists, err = model.HasAssetBinding("task", "unexpected")
		require.NoError(t, err)
		require.False(t, exists)
		require.Equal(t, beforeA, bill(1))
		require.Equal(t, beforeB, bill(2))
	}
	// Polls can echo a previously registered alias or omit the upload
	// handle when returning the final asset.
	require.NoError(t, model.SaveAssetBinding(a[0], "provider-A"))
	query(1, "upload-A", `{"id":"final-A","task_id":"provider-A"}`, http.StatusOK)
	query(2, "upload-B", `{"id":"final-B"}`, http.StatusOK)
	for i, suffix := range []string{"A", "B"} {
		assets := lookup(i+1, "asset", "final-"+suffix)
		require.Len(t, assets, 1)
		require.Equal(t, "upload-"+suffix, assets[0].CanonicalID)
		require.Empty(t, lookup(2-i, "asset", "final-"+suffix))
	}
	require.Equal(t, beforeA, bill(1))
	require.Equal(t, beforeB, bill(2))
}

func TestAssetReceiptRejectsConflictingCanonicalIDs(t *testing.T) {
	router := assetSecurityRouter(t, "https://asset.invalid", "tgxmaas", "")
	seedAssetOwnershipForTest(t, 20, 1, "group", "owned-group")
	var reply string
	useSubmissionTransport(t, func(*http.Request) (*http.Response, error) { return tokenStackTestResponse(reply), nil })
	call := func(action, params string, expected int) {
		t.Helper()
		res := seedanceCall(router, http.MethodPost, "/?Action="+action+"&Version=2024-01-01", params, 1)
		require.Equal(t, expected, res.Code, res.Body.String())
	}
	check := func(handle, canonical string) {
		t.Helper()
		bindings, err := model.FindAssetBindings(1, "asset", handle)
		require.NoError(t, err)
		if canonical == "" {
			require.Empty(t, bindings)
			return
		}
		require.Len(t, bindings, 1)
		require.Equal(t, canonical, bindings[0].CanonicalID)
	}
	const create = `{"GroupId":"owned-group","Name":"A","AssetType":"Image","URL":"https://example.invalid/a.png"}`
	reply = `{"Result":{"Id":"asset-A","id":"asset-A","upstream_asset_id":"upstream-A","GroupId":"owned-group"}}`
	call("CreateAsset", create, http.StatusOK)
	check("asset-A", "asset-A")
	check("upstream-A", "asset-A")
	for _, fields := range []string{
		`"Id":"asset-B","id":"unrelated"`,
		`"Id":"asset-B","AssetId":"unrelated"`,
		`"Id":"asset-B","Id":"unrelated"`,
	} {
		reply = `{"Result":{` + fields + `,"upstream_asset_id":"upstream-B","GroupId":"owned-group"}}`
		call("CreateAsset", create, http.StatusBadGateway)
		check("asset-B", "")
		check("upstream-B", "")
		check("unrelated", "")
	}
	reply = `{"Result":{"Id":"asset-A","asset_id":"unrelated"}}`
	call("GetAsset", `{"Id":"asset-A"}`, http.StatusBadGateway)
	// Historical resources are looked up and claimed on their first read.
	call("GetAsset", `{"Id":"unrelated"}`, http.StatusNotFound)
	check("unrelated", "")
	check("upstream-A", "asset-A")
	reply = `{"Result":{"Id":"asset-A","upstream_asset_id":"upstream-A"}}`
	call("GetAsset", `{"Id":"upstream-A"}`, http.StatusOK)
}
