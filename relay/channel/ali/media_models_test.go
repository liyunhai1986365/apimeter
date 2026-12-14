package ali

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type failingTaskTransport struct{ calls int }

func (f *failingTaskTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls++
	return nil, io.ErrUnexpectedEOF
}

func TestAliImagePollingLimitsConsecutiveErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &failingTaskTransport{}
		previous := http.DefaultTransport
		http.DefaultTransport = transport
		defer func() { http.DefaultTransport = previous }()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeImagesGenerations,
			ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: "https://example.test"},
		}
		_, _, err := asyncTaskWait(c, info, "pending")
		require.ErrorContains(t, err, "timeout")
		require.Equal(t, 20, transport.calls)
	})
}

func TestSyncImageCancelStopsAliPolling(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil).WithContext(ctx)
	info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeImagesGenerations}
	cancel()
	_, _, err := asyncTaskWait(c, info, "pending")
	require.ErrorIs(t, err, context.Canceled)
}

func TestWanImageEditBuildsDistinctBaseAndMask(t *testing.T) {
	var buffer bytes.Buffer
	form := multipart.NewWriter(&buffer)
	for _, name := range []string{"image", "mask"} {
		file, err := form.CreateFormFile(name, name+".png")
		require.NoError(t, err)
		_, err = file.Write([]byte(name))
		require.NoError(t, err)
	}
	require.NoError(t, form.Close())
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", &buffer)
	c.Request.Header.Set("Content-Type", form.FormDataContentType())
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "wanx2.1-imageedit"}}
	body, err := wanImageEdit(c, dto.ImageRequest{Prompt: "edit"}, info)
	require.NoError(t, err)
	raw, err := common.Marshal(body)
	require.NoError(t, err)
	require.Equal(t, "description_edit_with_mask", gjson.GetBytes(raw, "input.function").String())
	require.Contains(t, gjson.GetBytes(raw, "input.base_image_url").String(), "aW1hZ2U=")
	require.Contains(t, gjson.GetBytes(raw, "input.mask_image_url").String(), "bWFzaw==")
	require.Equal(t, float64(1), info.PriceData.OtherRatios["n"])
}

func TestQwenImage3UpstreamUsage(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "qwen-image-3.0-pro"}}
	result := `{"output":{"choices":[{"message":{"content":[{"image":"https://cdn.invalid/1"}]}}]},"usage":{"output_image_count":1,"input_image_count":0,"output_image_type":"qima_output_2k"}}`
	resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(result))}
	apiErr, _ := aliImageHandler(&Adaptor{IsSyncImageModel: true}, c, resp, info)
	require.Nil(t, apiErr)
	require.Equal(t, "qima_output_2k", gjson.Get(rec.Body.String(), "usage.output_image_type").String())
	require.Equal(t, "0", gjson.Get(rec.Body.String(), "usage.input_image_count").Raw)
	require.Equal(t, 1, *info.BillingImageCount)
}
