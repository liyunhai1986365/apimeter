package channel

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"syscall"

	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// NewUpstreamTransportError discards raw URLs and proxy messages before they
// reach the process log, the client, or the usage log.
func NewUpstreamTransportError(ctx context.Context, req *http.Request, err error, status int) *types.NewAPIError {
	reason := upstreamTransportReason(err)
	var method, host string
	if req != nil {
		method = req.Method
		if req.URL != nil {
			host = req.URL.Host
		}
	}
	logger.LogError(ctx, fmt.Sprintf("upstream HTTP request failed: method=%s host=%s reason=%s", method, host, reason))
	apiErr := types.NewError(errors.New("upstream error: do request failed"), types.ErrorCodeDoRequestFailed, types.ErrOptionWithStatusCode(status))
	apiErr.AdminTransportReason = reason
	return apiErr
}

func upstreamTransportReason(err error) string {
	var dnsErr *net.DNSError
	var certificateErr *tls.CertificateVerificationError
	var tlsHeaderErr tls.RecordHeaderError
	var tlsAlert tls.AlertError
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "Request canceled (context canceled)"
	case errors.As(err, &dnsErr):
		if dnsErr.Timeout() {
			return "DNS lookup timed out"
		}
		return "DNS lookup failed"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "Upstream request timed out"
	case errors.As(err, &certificateErr):
		return "TLS certificate verification failed"
	case errors.As(err, &tlsHeaderErr), errors.As(err, &tlsAlert):
		return "TLS handshake failed"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "Connection refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "Connection reset by peer"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "Upstream host unreachable"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.EPIPE):
		return "Connection closed before a response"
	default:
		return "Unclassified transport error (see gateway log)"
	}
}
