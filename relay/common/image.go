package common

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ErrImageStorage marks a delivery failure after validating the upstream image.
var ErrImageStorage = errors.New("failed to store generated image")

// SVG layering can return only the free PNG preview when assembly fails.
func (info *RelayInfo) RecordGeminiImageTask(request *dto.GeminiChatRequest) {
	info.GeminiSVGInputs = nil
	info.GeminiSVGLayering = info.GetUpstreamModelName() == "gemini-nano-banana-3" &&
		strings.EqualFold(gjson.GetBytes(request.GenerationConfig.ImageConfig, "task").String(), "SVG_LAYERING")
	if !info.GeminiSVGLayering {
		return
	}
	inputs := make(map[[32]byte]bool)
	for _, content := range request.Contents {
		for _, part := range content.Parts {
			if part.FileData != nil {
				return // Cannot compare remote source bytes with the returned layers.
			}
			if part.InlineData != nil {
				inputs[SVGImageFingerprint(part.InlineData.Data)] = true
			}
		}
	}
	info.GeminiSVGInputs = inputs
}

func SVGImageFingerprint(data string) [32]byte {
	return sha256.Sum256([]byte(strings.TrimRight(strings.Join(strings.Fields(data), ""), "=")))
}

func (info *RelayInfo) IsSyncImageRequest() bool {
	return info.IsNonStreamingImageRequest() && !info.IsAsyncImageRequest
}

// Local tasks and synchronous callers both consume completed image JSON.
// Only synchronous callers also tie the upstream lifetime to the client.
func (info *RelayInfo) IsNonStreamingImageRequest() bool {
	if info == nil || (info.RelayMode != relayconstant.RelayModeImagesGenerations && info.RelayMode != relayconstant.RelayModeImagesEdits) {
		return false
	}
	// IsStream follows the upstream content type after submission. The client's
	// request still determines cancellation, validation and settlement policy.
	if req, ok := info.Request.(*dto.ImageRequest); ok && req != nil {
		return !req.IsStream(nil)
	}
	return !info.IsStream
}

// Propagate client cancellation to synchronous image work in adapters that
// otherwise use a background context.
func (info *RelayInfo) SyncImageContext(c *gin.Context) context.Context {
	if c == nil || c.Request == nil || !info.IsSyncImageRequest() {
		return context.Background()
	}
	return c.Request.Context()
}

const syncImageClientKey = "sync_image_client_context"

// Only synchronous image requests opt in to the admin-only cancellation marker.
func (info *RelayInfo) TrackSyncImageClient(c *gin.Context) {
	if c != nil && c.Request != nil && info.IsSyncImageRequest() {
		c.Set(syncImageClientKey, c.Request.Context())
	}
}

// The upstream may switch to SSE after the client's mode has been recorded.
func SyncImageClientContext(c *gin.Context) context.Context {
	if c == nil {
		return nil
	}
	value, _ := c.Get(syncImageClientKey)
	client, _ := value.(context.Context)
	return client
}

func SyncImageClientCanceled(c *gin.Context) bool {
	client := SyncImageClientContext(c)
	return client != nil && client.Err() == context.Canceled
}

func (info *RelayInfo) SyncImageCancellation(c *gin.Context) *types.NewAPIError {
	if info.SyncImageContext(c).Err() != nil {
		return types.NewErrorWithStatusCode(errors.New("image request did not complete"), types.ErrorCodeDoRequestFailed, http.StatusRequestTimeout, types.ErrOptionWithSkipRetry())
	}
	return nil
}

// ImageResponseCount counts completed OpenAI image entries in either array or
// object-shaped data. Multiple representations on one entry describe one image;
// separate entries count separately even when their formats differ.
func ImageResponseCount(body []byte) int64 {
	data := gjson.GetBytes(body, "data")
	if !data.IsArray() && !data.IsObject() {
		return 0
	}
	var count int64
	for _, item := range data.Array() {
		for _, field := range []string{"url", "b64_json", "base64", "image_base64", "imageBase64"} {
			value := item.Get(field)
			if value.Type == gjson.String && strings.TrimSpace(value.String()) != "" {
				count++
				break
			}
		}
	}
	return count
}

func (info *RelayInfo) SetImageBillingResponse(body []byte) {
	if info == nil || len(body) == 0 {
		return
	}
	if info.BillingRequestInput == nil {
		info.BillingRequestInput = &billingexpr.RequestInput{}
	}
	// All callers hand off immutable response bytes. Cap the slice so a
	// subsequent append cannot modify another view of the response.
	info.BillingRequestInput.ResponseBody = body[:len(body):len(body)]
}

// Use the confirmed quantity for param("n") on the settlement copy. Editing
// just this path preserves unrelated fields and large integer identifiers.
func (info *RelayInfo) SetImageSettlementCount(count int) {
	input := info.BillingRequestInput
	if count < 0 || input == nil || !gjson.GetBytes(input.Body, "n").Exists() {
		return
	}
	if count == 0 && (info.BillingImageCount == nil || *info.BillingImageCount != 0) {
		return
	}
	if body, err := sjson.SetBytes(input.Body, "n", count); err == nil {
		input.Body = body
	}
}

func (info *RelayInfo) RequestedImageCount() int {
	if info.OutboundImageCount != nil && *info.OutboundImageCount > 0 {
		return int(*info.OutboundImageCount)
	}
	if request, ok := info.Request.(*dto.ImageRequest); ok && request.N != nil && *request.N > 0 {
		return int(*request.N)
	}
	if count := info.PriceData.OtherRatios["n"]; count > 0 {
		return int(count)
	}
	return 1
}

// Use the requested quantity only when a streaming client interrupted delivery.
func (info *RelayInfo) ConfirmImageCount(c *gin.Context, count int64, interrupted bool) {
	if info == nil || count <= 0 {
		return
	}
	// A stream writer can report a disconnect before the request is canceled.
	// JSON adapters have no stream writer and use the original client mode.
	if !interrupted && c != nil && c.Request != nil && !info.IsNonStreamingImageRequest() {
		interrupted = c.Request.Context().Err() == context.Canceled
	}
	if interrupted && !info.IsAsyncImageRequest {
		count = max(count, int64(info.RequestedImageCount()))
	}
	info.UpdateImageCount(count)
}

// Some adapters explicitly price a single image via an n multiplier. Keep it
// in sync after validation, without adding a multiplier to aggregate usage.
func (info *RelayInfo) UpdateImageCount(count int64) {
	if info == nil || count <= 0 {
		return
	}
	quantity := int(count)
	info.BillingImageCount = &quantity
	if info.PriceData.UsePrice || (info.IsSyncImageRequest() && info.PriceData.HasOtherRatio("n")) {
		info.PriceData.AddOtherRatio("n", float64(count))
	}
}
