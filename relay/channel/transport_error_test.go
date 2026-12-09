package channel

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"syscall"
	"testing"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestUpstreamTransportReason(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{context.Canceled, "Request canceled (context canceled)"},
		{context.DeadlineExceeded, "Upstream request timed out"},
		{&net.DNSError{Name: "test.invalid", Err: "no such host"}, "DNS lookup failed"},
		{&net.DNSError{IsTimeout: true}, "DNS lookup timed out"},
		{&tls.CertificateVerificationError{Err: errors.New("private certificate details")}, "TLS certificate verification failed"},
		{tls.RecordHeaderError{}, "TLS handshake failed"},
		{&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, "Connection refused"},
		{syscall.ECONNRESET, "Connection reset by peer"},
		{syscall.EHOSTUNREACH, "Upstream host unreachable"},
		{io.ErrUnexpectedEOF, "Connection closed before a response"},
		{errors.New("private proxy response"), "Unclassified transport error (see gateway log)"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			err := &url.Error{Op: "Post", URL: "https://example.invalid/?key=secret", Err: tc.cause}
			require.Equal(t, tc.want, upstreamTransportReason(err))
		})
	}
}

type transportTestAdaptor struct {
	Adaptor
	upstream string
}

func (a *transportTestAdaptor) GetRequestURL(*relaycommon.RelayInfo) (string, error) {
	return a.upstream, nil
}

func (*transportTestAdaptor) SetupRequestHeader(*gin.Context, *http.Header, *relaycommon.RelayInfo) error {
	return nil
}

func TestTransportFailureRedactsProcessOutputInDebugMode(t *testing.T) {
	output, err := os.CreateTemp(t.TempDir(), "gateway-*.log")
	require.NoError(t, err)
	common.LogWriterMu.Lock()
	oldStdout, oldLogWriter := os.Stdout, gin.DefaultErrorWriter
	os.Stdout, gin.DefaultErrorWriter = output, output
	common.LogWriterMu.Unlock()
	oldDebug, oldKitDebug := common.DebugEnabled, kitutil.Debug.Swap(true)
	common.DebugEnabled = true
	t.Cleanup(func() {
		common.DebugEnabled = oldDebug
		kitutil.Debug.Store(oldKitDebug)
		common.LogWriterMu.Lock()
		os.Stdout, gin.DefaultErrorWriter = oldStdout, oldLogWriter
		common.LogWriterMu.Unlock()
		_ = output.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	const upstream = "https://test-user:test-password@example.invalid/test-path-token?key=test-query-key&custom=test-custom-value"
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: upstream}}
	_, err = DoApiRequest(&transportTestAdaptor{upstream: upstream}, c, info, nil)
	require.ErrorContains(t, err, "upstream error: do request failed")
	_, parseErr := DoApiRequest(&transportTestAdaptor{upstream: upstream + "%zz\n"}, c, info, nil)
	require.Error(t, parseErr)
	outputBytes, readErr := os.ReadFile(output.Name())
	require.NoError(t, readErr)
	logText := string(outputBytes)
	require.Contains(t, logText, "host=example.invalid")
	require.Contains(t, logText, "reason=Request canceled")
	require.Contains(t, logText, "[DEBUG]")
	for _, secret := range []string{"test-user", "test-password", "test-path-token", "test-query-key", "test-custom-value"} {
		require.NotContains(t, logText+err.Error()+parseErr.Error()+info.ToString(), secret)
	}
}
