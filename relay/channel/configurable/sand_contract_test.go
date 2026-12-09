package configurable

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSandProfileValidation(t *testing.T) {
	for _, tc := range []struct {
		profile, path, json string
		ok                  bool
	}{
		{relaycommon.OfficialMagiProfileID, relaycommon.SandGenerationsPath, `"parts":[{"type":"text","text":"a"}],"duration":3`, false},
		{relaycommon.OfficialMagiProfileID, relaycommon.SandGenerationsPath, `"parts":[{"type":"text","text":"a"}],"aspectRatio":"87:23"`, false},
		{relaycommon.OfficialMagiProfileID, relaycommon.SandGenerationsPath, `"parts":[{"type":"text","text":"a"}],"aspectRatio":"87:23","duration":3,"watermark":true`, true},
		{relaycommon.OfficialMagiProfileID, relaycommon.SandArkTasksPath, `"content":[{"type":"text","text":"a"}],"ratio":"1:1","duration":5,"draft":false`, false},
		{relaycommon.XinglangMagiProfileID, relaycommon.SandGenerationsPath, `"parts":[{"type":"text","text":"a"}],"watermark":false`, true},
		{relaycommon.XinglangMagiProfileID, relaycommon.SandGenerationsPath, `"parts":[{"type":"text","text":"a"}],"duration":0`, false},
		{relaycommon.XinglangMagiProfileID, relaycommon.SandGenerationsPath, `"parts":[{"type":"text","text":"a"}],"duration":5,"duration":9`, false},
		{relaycommon.XinglangMagiProfileID, relaycommon.SandGenerationsPath, `"parts":[{"type":"text","text":"a"}],"aspectRatio":"87:23"`, false},
		{relaycommon.XinglangMagiProfileID, relaycommon.SandGenerationsPath, `"parts":[{"type":"text","text":"a"},{"type":"reference_image","role":"first_frame","image":{"url":"https://example.test/i"}}]`, false},
		{relaycommon.XinglangMagiProfileID, "/v1/videos", `"image_url":"https://e.test/frame"`, false},
		{relaycommon.XinglangMagiProfileID, "/v1/videos", `"prompt":"scene","image_urls":["https://e.test/ref"]`, true},
		{relaycommon.XinglangMagiProfileID, relaycommon.SandArkTasksPath, `"content":[{"type":"text","text":"a"}]`, false},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", tc.path, strings.NewReader(`{"model":"magi-2",`+tc.json+"}"))
		c.Request.Header.Set("Content-Type", "application/json")
		info := &relaycommon.RelayInfo{TaskRelayInfo: &relaycommon.TaskRelayInfo{}, ChannelMeta: &relaycommon.ChannelMeta{ChannelSetting: dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: tc.profile}}}}
		a := &TaskAdaptor{}
		a.Init(info)
		err := a.ValidateRequestAndSetAction(c, info)
		if tc.ok {
			require.Nil(t, err, tc.json)
		} else {
			require.NotNil(t, err, tc.json)
			require.Equal(t, 400, err.StatusCode)
		}
	}
}

func TestSandOverriddenOperationReceipts(t *testing.T) {
	resp := &http.Response{StatusCode: 202, Header: make(http.Header), Request: httptest.NewRequest("POST", "https://tenant.test/prefix/create", nil)}
	resp.Header.Set("Location", "/prefix/create/123")
	body, err := sandAcceptedReceipt(resp, nil, nil, true, "/prefix/read/{id}/status")
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"123"}`, string(body))
	resp.Header.Set("Location", "/prefix/read/123/status")
	body, err = sandAcceptedReceipt(resp, nil, nil, true, "/prefix/read/{id}/status")
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"123"}`, string(body))

	_, err = sandAcceptedReceipt(resp, []byte(`{"id":"124"}`), nil, true, "/prefix/read/{id}/status")
	require.Error(t, err)
	_, err = sandAcceptedReceipt(resp, []byte(`{"id":"task_AbC123"}`), nil, true, "/prefix/read/{id}/status")
	require.Error(t, err)
	_, err = sandAcceptedReceipt(resp, []byte(`{"id":"AbC/123","id":"another"}`), nil, false, "")
	require.Error(t, err)
	body, err = sandAcceptedReceipt(resp, []byte(`{"id":" AbC/123 "}`), nil, false, "")
	require.NoError(t, err)
	require.NoError(t, ValidateSandQueryID(body, " AbC/123 "))
	require.Error(t, ValidateSandQueryID(body, " abc/123 "))
}

func TestSandPathOverrides(t *testing.T) {
	p := &dto.ChannelProtocolSettings{ProfileID: relaycommon.XinglangMagiProfileID, Sand: &dto.SandSettings{Paths: map[string]string{}}}
	for _, tc := range []struct {
		op, path string
		ok       bool
	}{
		{"native_create", "/send", true}, {"native_query", "/state/{id}", true}, {"asset_query", "/a/{id}/current", true}, {"batch_result", "/data/{id}", true},
		{"ark_query", "//other/{id}", false}, {"batch_query", "/q?{id}", false}, {"unknown", "/a", false},
		{"native_query", "/../k/{id}", false}, {"native_query", "/q", false}, {"native_query", "/q/{id}/{id}", false}, {"asset_upload", "/a/{id}", false},
	} {
		p.Sand.Paths[tc.op] = tc.path
		result, err := SandOperationPath(p, tc.op)
		if tc.ok {
			require.NoError(t, err)
			require.Equal(t, tc.path, result)
		} else {
			require.Error(t, err)
		}
	}
	u, err := SandOperationURL("https://tenant.test/prefix/", "/read/{id}/result", "AbC/9?x#z")
	require.NoError(t, err)
	require.Equal(t, "https://tenant.test/prefix/read/AbC%2F9%3Fx%23z/result", u)
}
