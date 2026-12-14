package common

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func (info *RelayInfo) IsSyncImageRequest() bool {
	if info == nil || info.IsStream || info.IsAsyncImageRequest ||
		(info.RelayMode != relayconstant.RelayModeImagesGenerations && info.RelayMode != relayconstant.RelayModeImagesEdits) {
		return false
	}
	// A JSON upstream response can clear IsStream on a streaming request.
	req, _ := info.Request.(*dto.ImageRequest)
	return req == nil || !req.IsStream(nil)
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
	if ctx := info.SyncImageContext(c); ctx.Done() != nil {
		c.Set(syncImageClientKey, ctx)
	}
}

func SyncImageClientCanceled(c *gin.Context) bool {
	if c == nil {
		return false
	}
	value, _ := c.Get(syncImageClientKey)
	client, _ := value.(context.Context)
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
	info.BillingRequestInput.ResponseBody = append(info.BillingRequestInput.ResponseBody[:0], body...)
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

// UpdateImageCount adapts upstream image quantities to local fixed-price
// billing. Token usage is already aggregated, so it must not be multiplied.
func (info *RelayInfo) UpdateImageCount(count int64) {
	if info == nil || count <= 0 {
		return
	}
	quantity := int(count)
	info.BillingImageCount = &quantity
	if info.PriceData.UsePrice {
		info.PriceData.AddOtherRatio("n", float64(count))
	}
}
