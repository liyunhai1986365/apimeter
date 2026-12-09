package configurable

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var sandNativeRatio = regexp.MustCompile(`^[1-9][0-9]{0,4}:[1-9][0-9]{0,4}$`)
var sandArkRatios = []string{"21:9", "16:9", "4:3", "1:1", "3:4", "9:16"}

// Sand native preserves input order; validation reads the original document and
// the writer changes only model mapping, provider defaults and owned asset IDs.
func sandNativeTaskRequest(body []byte, ark bool, contract *SandContract) (relaycommon.TaskSubmitReq, error) {
	var req relaycommon.TaskSubmitReq
	if !gjson.ValidBytes(body) {
		return req, fmt.Errorf("invalid Sand JSON")
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() || !sandUniqueKeys(root) {
		return req, fmt.Errorf("Sand requires JSON objects with unique fields")
	}
	model := root.Get("model")
	if model.Type != gjson.String || strings.TrimSpace(model.Str) == "" {
		return req, fmt.Errorf("model is required")
	}
	req.Model = model.Str
	field, ratioKey := "parts", "aspectRatio"
	if ark {
		field, ratioKey = "content", "ratio"
	}
	items := root.Get(field)
	if !items.IsArray() || len(items.Array()) < 1 || len(items.Array()) > 21 {
		return req, fmt.Errorf("%s must contain 1 to 21 items", field)
	}
	prompt, err := sandContent(items, ark)
	if err != nil {
		return req, err
	}
	req.Prompt = prompt
	duration := contract.DefaultDuration
	ratio := contract.DefaultRatio
	if ark && contract.DefaultDuration == 0 {
		words := strings.Fields(prompt)
		for len(words) >= 2 {
			flag, value := words[len(words)-2], words[len(words)-1]
			switch flag {
			case "--dur":
				duration, _ = strconv.Atoi(value)
			case "--rt":
				ratio = value
			case "--rs":
			default:
				words = nil
				continue
			}
			words = words[:len(words)-2]
		}
	}
	if v := root.Get("duration"); v.Exists() {
		if v.Type != gjson.Number {
			return req, fmt.Errorf("duration must be an integer")
		}
		duration, err = strconv.Atoi(v.Raw)
	}
	if err != nil || duration <= 0 || (ark || contract.DefaultDuration > 0) && (duration < 4 || duration > 30) {
		return req, fmt.Errorf("invalid or missing Sand duration")
	}
	if v := root.Get(ratioKey); v.Exists() {
		ratio = v.Str
	}
	if !sandNativeRatio.MatchString(ratio) || (ark || contract.DefaultRatio != "") && !slices.Contains(sandArkRatios, ratio) {
		return req, fmt.Errorf("invalid or missing %s", ratioKey)
	}
	if err = validateSandOptions(root, ark, contract); err != nil {
		return req, err
	}
	req.Duration = &duration
	return req, nil
}

func sandUniqueKeys(v gjson.Result) bool {
	if !v.IsObject() && !v.IsArray() {
		return true
	}
	keys := map[string]struct{}{}
	unique := true
	v.ForEach(func(k, child gjson.Result) bool {
		if k.Type == gjson.String {
			if _, ok := keys[k.Str]; ok {
				unique = false
				return false
			}
			keys[k.Str] = struct{}{}
		}
		unique = sandUniqueKeys(child)
		return unique
	})
	return unique
}

func validateSandOptions(root gjson.Result, ark bool, contract *SandContract) error {
	if v := root.Get("resolution"); v.Exists() && v.Type != gjson.Null && (v.Type != gjson.String || (v.Str != "1080p" && (ark || strings.TrimSpace(v.Str) != ""))) {
		return fmt.Errorf("resolution must be 1080p")
	}
	if v := root.Get("seed"); v.Exists() {
		n, err := strconv.ParseInt(v.Raw, 10, 64)
		if err != nil || n < -1 || n > 4294967295 {
			return fmt.Errorf("invalid seed")
		}
	}
	flags := []string{"generateAudio", "enhancePrompt"}
	if ark {
		flags = []string{"generate_audio", "enhance_prompt"}
	}
	if contract.Watermark {
		flags = append(flags, "watermark")
	}
	for _, k := range flags {
		v := root.Get(k)
		if v.Exists() && !(ark && k == "enhance_prompt" && v.Type == gjson.Null) && v.Type != gjson.True && v.Type != gjson.False {
			return fmt.Errorf("%s must be boolean", k)
		}
	}
	for _, k := range []string{"frames", "output_format", "camera_fixed", "return_last_frame", "draft", "service_tier", "callback_url", "execution_expires_after", "priority", "safety_identifier", "tools"} {
		if v := root.Get(k); v.Exists() && v.Type != gjson.Null {
			return fmt.Errorf("unsupported Sand parameter %s", k)
		}
	}
	if v := root.Get("omni_reference_task_type"); v.Exists() && v.Type != gjson.Null && (!ark || v.Str != "auto" || contract.DefaultDuration > 0) {
		return fmt.Errorf("unsupported omni_reference_task_type")
	}
	return nil
}

func sandContent(items gjson.Result, ark bool) (string, error) {
	counts := map[string]int{}
	prompt := ""
	for _, item := range items.Array() {
		kind := item.Get("type").Str
		role := item.Get("role")
		if !ark && role.Exists() {
			return "", fmt.Errorf("native parts do not support role")
		}
		if kind == "text" {
			prompt = item.Get("text").Str
			if role.Exists() && role.Type != gjson.Null || strings.TrimSpace(prompt) == "" || utf8.RuneCountInString(prompt) > 15000 || counts["text"] > 0 {
				return "", fmt.Errorf("expected at most one nonblank text up to 15000 characters")
			}
			counts["text"]++
			continue
		}
		mode := kind
		source := strings.TrimPrefix(kind, "reference_")
		if ark {
			source = kind
			mode = role.Str
			if kind == "image_url" && mode == "" {
				mode = "first_frame"
			}
		}
		medium := strings.TrimSuffix(source, "_url")
		if medium != "image" && medium != "video" && medium != "audio" || (mode != "reference_"+medium && !(ark && medium == "image" && (mode == "first_frame" || mode == "last_frame"))) {
			return "", fmt.Errorf("unsupported Sand media type or role")
		}
		media := item.Get(source)
		raw, asset := media.Get("url"), media.Get("assetId")
		if (raw.Exists() == asset.Exists()) || (asset.Exists() && (ark || asset.Type != gjson.String || !validSandGenerationID(asset.Str))) {
			return "", fmt.Errorf("invalid Sand media source")
		}
		if raw.Exists() && (raw.Type != gjson.String || !sandMediaURL(raw.Str, medium, ark)) {
			return "", fmt.Errorf("invalid %s URL", medium)
		}
		counts[mode]++
	}
	if !ark && counts["text"] != 1 {
		return "", fmt.Errorf("native parts require exactly one text")
	}
	if counts["reference_image"] > 10 || counts["reference_video"] > 5 || counts["reference_audio"] > 5 || counts["first_frame"] > 1 || counts["last_frame"] > counts["first_frame"] {
		return "", fmt.Errorf("invalid Sand media count or missing first frame")
	}
	if counts["first_frame"] > 0 && counts["reference_image"]+counts["reference_video"]+counts["reference_audio"] > 0 {
		return "", fmt.Errorf("frames cannot be combined with general references")
	}
	return prompt, nil
}

func sandMediaURL(raw, medium string, ark bool) bool {
	if id, found := strings.CutPrefix(raw, "asset://"); found {
		return validSandGenerationID(id)
	}
	if ark && (medium == "audio" || medium == "image") && strings.HasPrefix(raw, "data:"+medium+"/") && strings.Contains(raw, ";base64,") {
		return true
	}
	u, err := url.ParseRequestURI(raw)
	return len(raw) <= 8192 && err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && !strings.Contains(raw, "#")
}

// Validate duplicates before removing SDK nulls so a repeated field cannot
// change meaning between validation, pricing, and the upstream request.
func normalizeSandArkInput(raw []byte) ([]byte, error) {
	root := gjson.ParseBytes(raw)
	if !gjson.ValidBytes(raw) || !root.IsObject() || !sandUniqueKeys(root) {
		return nil, fmt.Errorf("invalid Ark JSON")
	}
	var err error
	for _, key := range []string{"safety_identifier", "callback_url", "return_last_frame", "service_tier", "execution_expires_after", "priority", "generate_audio", "draft", "camera_fixed", "watermark", "seed", "resolution", "ratio", "duration", "frames", "tools", "output_format", "omni_reference_task_type", "enhance_prompt"} {
		if val := root.Get(key); val.Exists() && val.Type == gjson.Null {
			raw, err = sjson.DeleteBytes(raw, key)
			if err != nil {
				return nil, err
			}
		}
	}
	return raw, nil
}
