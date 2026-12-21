package service

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"

	"github.com/gin-gonic/gin"
)

func CloseResponseBodyGracefully(httpResponse *http.Response) {
	if httpResponse == nil || httpResponse.Body == nil {
		return
	}
	err := httpResponse.Body.Close()
	if err != nil {
		common.SysError("failed to close response body: " + err.Error())
	}
}

// CaptureUpstreamRequestID replaces the previous response ID, including when the
// current provider supplies no ID. Accept native provider and gateway headers.
func CaptureUpstreamRequestID(c *gin.Context, header http.Header) {
	id := header.Get(common.RequestIdKey)
	if id == "" {
		id = header.Get("X-Request-Id")
	}
	c.Set(common.UpstreamRequestIdKey, id)
}

// ShouldCopyUpstreamHeader checks whether a given upstream response header
// should be copied to the client response. It returns false for Content-Length
// (managed separately) and X-Oneapi-Request-Id (to preserve the local instance
// ID). When the upstream header is X-Oneapi-Request-Id, the value is captured
// into the Gin context for later logging.
func ShouldCopyUpstreamHeader(c *gin.Context, k string, v []string) bool {
	if strings.EqualFold(k, "Content-Length") {
		return false
	}
	if strings.EqualFold(k, common.RequestIdKey) {
		if c != nil && len(v) > 0 {
			c.Set(common.UpstreamRequestIdKey, v[0])
		}
		return false
	}
	return true
}

func IOCopyBytesGracefully(c *gin.Context, src *http.Response, data []byte) {
	copyResponseBytes(c, src, data, false)
}

// WriteImageResponse transfers ownership of an immutable, completed image
// response to the capture writer. Ordinary io.Writer calls still copy.
func WriteImageResponse(c *gin.Context, src *http.Response, data []byte) {
	copyResponseBytes(c, src, data, true)
}

func copyResponseBytes(c *gin.Context, src *http.Response, data []byte, image bool) {
	if c.Writer == nil {
		return
	}
	// A streaming client can receive a buffered JSON fallback. Join request
	// pings before changing headers, just as the stream scanner does.
	if writer, ok := c.Writer.(interface{ StopStreamKeepAlive() }); ok {
		writer.StopStreamKeepAlive()
	}

	// We shouldn't set the header before we parse the response body, because the parse part may fail.
	// And then we will have to send an error response, but in this case, the header has already been set.
	// So the httpClient will be confused by the response.
	// For example, Postman will report error, and we cannot check the response at all.
	if src != nil {
		for k, v := range src.Header {
			if !ShouldCopyUpstreamHeader(c, k, v) {
				continue
			}
			c.Writer.Header().Set(k, v[0])
		}
	}

	// set Content-Length header manually BEFORE calling WriteHeader
	c.Writer.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))

	// Write header with status code (this sends the headers)
	if src != nil {
		c.Writer.WriteHeader(src.StatusCode)
	} else {
		c.Writer.WriteHeader(http.StatusOK)
	}

	if image {
		if capture, ok := c.Writer.(interface{ ReplaceBody(int, []byte) }); ok && c.Writer.Size() == 0 {
			capture.ReplaceBody(c.Writer.Status(), data)
			return
		}
	}
	_, err := io.Copy(c.Writer, bytes.NewReader(data))
	if err != nil {
		logger.LogError(c, fmt.Sprintf("failed to copy response body: %s", err.Error()))
	}
	c.Writer.Flush()
}
