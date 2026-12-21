package relay

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

const imageWorkKey = "image_inflight_work"

func currentImageWork(c *gin.Context) *common.ImageWork {
	v, _ := c.Get(imageWorkKey)
	work, _ := v.(*common.ImageWork)
	return work
}

// BeginImageWork runs before quota reservation. A retry or local worker reuses
// the existing lease and must never wait on its own capacity.
func BeginImageWork(c *gin.Context) (func(), *types.NewAPIError) {
	if currentImageWork(c) != nil {
		return func() {}, nil
	}
	size := c.Request.ContentLength
	if cached, ok := c.Get(common.KeyBodyStorage); ok {
		if body, ok := cached.(common.BodyStorage); ok {
			size = body.Size()
		}
	}
	work, err := common.TryImageWork(size)
	if err != nil {
		return nil, imageBusyError(err)
	}
	c.Set(imageWorkKey, work)
	return func() { c.Set(imageWorkKey, nil); work.Release() }, nil
}

func imageBusyError(err error) *types.NewAPIError {
	return types.NewErrorWithStatusCode(err, types.ErrorCodeDoRequestFailed, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry())
}
