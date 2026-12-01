package volcengine

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

func isNewSeedream(model string) bool {
	return strings.HasPrefix(model, "doubao-seedream-5-5") || strings.HasPrefix(model, "doubao-seedream-5-0-flash")
}

func seedreamRequest(req dto.ImageRequest) (any, error) {
	raw, err := common.Marshal(req)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err = common.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for _, key := range []string{"layer_decomposition", "layer_decomposition_options", "optimize_prompt", "seed"} {
		if value, ok := req.Extra[key]; ok {
			fields[key] = value
		}
	}
	image := req.Image
	if len(image) == 0 && len(req.Images) > 0 {
		image = req.Images
		fields["image"] = image
		delete(fields, "images")
	}
	count := 0
	if len(image) > 0 && string(image) != "null" {
		var one string
		if common.Unmarshal(image, &one) == nil {
			if one != "" {
				count = 1
			}
		} else {
			var refs []string
			if err := common.Unmarshal(image, &refs); err != nil {
				return nil, fmt.Errorf("invalid Seedream reference images")
			}
			count = len(refs)
		}
	}
	if count > 10 {
		return nil, fmt.Errorf("Seedream accepts at most 10 reference images")
	}
	var layered bool
	if raw := fields["layer_decomposition"]; len(raw) > 0 {
		if err := common.Unmarshal(raw, &layered); err != nil {
			return nil, err
		}
	}
	if layered && count != 1 {
		return nil, fmt.Errorf("layer decomposition requires one input image")
	}
	if raw := fields["layer_decomposition_options"]; len(raw) > 0 {
		var opts struct {
			Max *int `json:"max_images"`
		}
		if err := common.Unmarshal(raw, &opts); err != nil {
			return nil, err
		}
		if opts.Max != nil && strings.Contains(req.Model, "seedream-5-5") && (*opts.Max < 2 || *opts.Max > 100) {
			return nil, fmt.Errorf("layer max_images must be between 2 and 100")
		}
	}
	return fields, nil
}
