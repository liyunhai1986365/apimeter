package vertex

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	"github.com/QuantumNous/new-api/relay/channel/vertex"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
)

type omniTransport func(*http.Request) (*http.Response, error)

func (f omniTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchOmniInteractionAfterRestart(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	credentials, err := common.Marshal(vertex.Credentials{ProjectID: "p", ClientEmail: "video@test.invalid", PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	require.NoError(t, err)
	client, err := service.GetHttpClientWithProxy("")
	require.NoError(t, err)
	previous := client.Transport
	t.Cleanup(func() { client.Transport = previous })
	calls := 0
	client.Transport = omniTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		var body string
		switch calls {
		case 1:
			require.Equal(t, "www.googleapis.com", r.URL.Host)
			require.Equal(t, "POST", r.Method)
			require.NotEmpty(t, r.FormValue("assertion"))
			body = `{"access_token":"local-test-access-token","expires_in":3600}`
		case 2:
			require.Equal(t, "vertex.invalid", r.URL.Host)
			require.Equal(t, "GET", r.Method)
			require.Equal(t, "/v1beta1/projects/p/locations/global/interactions/id", r.URL.Path)
			require.Equal(t, "Bearer local-test-access-token", r.Header.Get("Authorization"))
			body = `{"object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"type":"video","mime_type":"video/mp4","data":"YWJj"}]}]}`
		default:
			t.Fatal("unexpected outbound call")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	a := &TaskAdaptor{}
	resp, err := a.FetchTask("https://vertex.invalid", string(credentials), map[string]any{"task_id": taskcommon.EncodeLocalTaskID("interaction:id")}, "")
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	result, err := a.ParseTaskResult(raw)
	require.NoError(t, err)
	require.Equal(t, "data:video/mp4;base64,YWJj", result.Url)
	require.Equal(t, 2, calls)
}

func TestOmniCompletedUsagePresence(t *testing.T) {
	for _, tc := range []struct {
		usage             string
		reported          bool
		completion, total int
	}{
		{`{}`, false, 0, 0},
		{`{"total_output_tokens":null}`, false, 0, 0},
		{`{"total_output_tokens":0}`, true, 0, 0},
		{`{"output_tokens_by_modality":[{"tokens":0}]}`, true, 0, 0},
		{`{"total_input_tokens":3,"total_output_tokens":7,"total_thought_tokens":2}`, true, 9, 12},
		{`{"output_tokens_by_modality":[{}],"total_output_tokens":8}`, true, 8, 8},
	} {
		raw := `{"object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"type":"video","uri":"video.mp4"}]}],"usage":` + tc.usage + `}`
		info, err := (&TaskAdaptor{}).ParseTaskResult([]byte(raw))
		require.NoError(t, err)
		require.Equal(t, tc.reported, info.TokenUsageReported, tc.usage)
		require.Equal(t, tc.completion, info.CompletionTokens, tc.usage)
		require.Equal(t, tc.total, info.TotalTokens, tc.usage)
	}
}
