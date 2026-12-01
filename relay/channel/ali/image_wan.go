package ali

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

func wanImageEdit(c *gin.Context, request dto.ImageRequest, info *relaycommon.RelayInfo) (any, error) {
	var input struct {
		Prompt   string `json:"prompt"`
		Function string `json:"function"`
		Base     string `json:"base_image_url"`
		Mask     string `json:"mask_image_url,omitempty"`
	}
	input.Prompt = request.Prompt
	if raw := request.Extra["input"]; len(raw) > 0 {
		if err := common.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
	}
	if input.Function == "" {
		input.Function = c.PostForm("function")
		if raw := request.Extra["function"]; len(raw) > 0 {
			if err := common.Unmarshal(raw, &input.Function); err != nil {
				return nil, err
			}
		}
	}
	if strings.HasPrefix(c.GetHeader("Content-Type"), "multipart/form-data") {
		images, err := getImageBase64sFromForm(c, "image")
		if err != nil {
			return nil, err
		}
		if len(images) != 1 {
			return nil, fmt.Errorf("wanx2.1-imageedit requires one base image")
		}
		input.Base = images[0]
		if len(c.Request.MultipartForm.File["mask"]) > 0 {
			masks, err := getImageBase64sFromForm(c, "mask")
			if err != nil {
				return nil, err
			}
			if len(masks) != 1 {
				return nil, fmt.Errorf("expected one mask")
			}
			input.Mask = masks[0]
		}
	} else {
		raw := request.Image
		if len(raw) == 0 {
			raw = request.Images
		}
		if input.Base == "" && len(raw) > 0 {
			if common.Unmarshal(raw, &input.Base) != nil {
				var images []string
				if err := common.Unmarshal(raw, &images); err != nil || len(images) != 1 {
					return nil, fmt.Errorf("expected one base image")
				}
				input.Base = images[0]
			}
		}
		if len(request.Mask) > 0 {
			if err := common.Unmarshal(request.Mask, &input.Mask); err != nil {
				return nil, err
			}
		}
	}
	if input.Base == "" {
		return nil, fmt.Errorf("base image is required")
	}
	if input.Function == "" {
		input.Function = "description_edit"
		if input.Mask != "" {
			input.Function = "description_edit_with_mask"
		}
	}
	if (input.Function == "description_edit_with_mask") != (input.Mask != "") {
		return nil, fmt.Errorf("mask_image_url is required only for description_edit_with_mask")
	}
	params := map[string]json.RawMessage{}
	if raw := request.Extra["parameters"]; len(raw) > 0 {
		if err := common.Unmarshal(raw, &params); err != nil {
			return nil, err
		}
	}
	if params == nil {
		params = map[string]json.RawMessage{}
	}
	n := lo.FromPtrOr(request.N, uint(1))
	if raw := params["n"]; len(raw) > 0 {
		if err := common.Unmarshal(raw, &n); err != nil {
			return nil, err
		}
	}
	if n < 1 || n > dto.MaxImageN {
		return nil, fmt.Errorf("invalid image count")
	}
	params["n"], _ = common.Marshal(n)
	info.PriceData.AddOtherRatio("n", float64(n))
	return map[string]any{"model": info.UpstreamModelName, "input": input, "parameters": params}, nil
}

func oaiFormEdit2WanxImageEdit(c *gin.Context, info *relaycommon.RelayInfo, request dto.ImageRequest) (*AliImageRequest, error) {
	var err error
	var imageRequest AliImageRequest
	imageRequest.Model = request.Model
	imageRequest.ResponseFormat = request.ResponseFormat
	wanInput := WanImageInput{
		Prompt: request.Prompt,
	}

	if err := common.UnmarshalBodyReusable(c, &wanInput); err != nil {
		return nil, err
	}
	if wanInput.Images, err = getImageBase64sFromForm(c, "image"); err != nil {
		return nil, fmt.Errorf("get image base64s from form failed: %w", err)
	}
	//wanParams := WanImageParameters{
	//	N: int(request.N),
	//}
	imageRequest.Input = wanInput
	imageRequest.Parameters = AliImageParameters{
		N: int(lo.FromPtrOr(request.N, uint(1))),
	}
	info.PriceData.AddOtherRatio("n", float64(imageRequest.Parameters.N))

	return &imageRequest, nil
}

func isOldWanModel(modelName string) bool {
	return strings.Contains(modelName, "wan") &&
		!lo.SomeBy([]string{"wan2.6", "wan2.7"}, func(v string) bool { return strings.Contains(modelName, v) })
}

func isWanModel(modelName string) bool {
	return strings.Contains(modelName, "wan")
}
