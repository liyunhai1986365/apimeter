package hailuo

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/tidwall/gjson"
)

func isH3(name string) bool { return name == "MiniMax-H3" || name == "MiniMax-H3-Max" }

func h3Request(req *relaycommon.TaskSubmitReq, name string) (map[string]any, error) {
	minimum, alternate := 4, "2K"
	if name == "MiniMax-H3-Max" {
		minimum, alternate = 5, "480P"
	}
	duration, err := taskcommon.VideoDuration(req, 5, minimum, 15)
	if err != nil {
		return nil, err
	}
	res, _ := req.Metadata["resolution"].(string)
	res = strings.ToUpper(taskcommon.DefaultString(res, taskcommon.DefaultString(req.Size, "768P")))
	if res != "768P" && res != alternate {
		return nil, fmt.Errorf("%s resolution must be 768P or %s", name, alternate)
	}
	content := []any{}
	if raw, ok := req.Metadata["content"]; ok {
		items, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("content must be an array")
		}
		content = append(content, items...)
	} else {
		add := func(kind, role, value string) {
			content = append(content, map[string]any{"type": kind, "role": role, kind: map[string]string{"url": value}})
		}
		if len(req.Images) > 2 {
			return nil, fmt.Errorf("at most two frame images are supported")
		}
		first, _ := req.Metadata["first_frame_image"].(string)
		last, _ := req.Metadata["last_frame_image"].(string)
		if first == "" && len(req.Images) > 0 {
			first = req.Images[0]
		}
		if last == "" && len(req.Images) > 1 {
			last = req.Images[1]
		}
		if first != "" {
			add("image_url", "first_frame", first)
		}
		if last != "" {
			add("image_url", "last_frame", last)
		}
		for _, img := range req.ReferenceImages {
			add("image_url", "reference_image", img.URL)
		}
		if req.Video != nil {
			add("video_url", "reference_video", req.Video.URL)
		}
		for _, kind := range []string{"audio", "video"} {
			key := "reference_" + kind
			switch value := req.Metadata[key].(type) {
			case string:
				add(kind+"_url", key, value)
			case []any:
				for _, entry := range value {
					u, ok := entry.(string)
					if !ok || u == "" {
						return nil, fmt.Errorf("invalid %s URL", key)
					}
					add(kind+"_url", key, u)
				}
			}
		}
	}
	hasText, media := false, false
	for _, raw := range content {
		item, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid content item")
		}
		if item["type"] == "text" {
			t, _ := item["text"].(string)
			hasText = hasText || strings.TrimSpace(t) != ""
		} else {
			media = true
		}
	}
	if !hasText {
		if strings.TrimSpace(req.Prompt) == "" {
			return nil, fmt.Errorf("H3 requires text")
		}
		content = append([]any{map[string]any{"type": "text", "text": req.Prompt}}, content...)
	}
	ratio, _ := req.Metadata["ratio"].(string)
	if ratio == "" {
		ratio = "16:9"
		if media {
			ratio = "adaptive"
		}
	}
	out := map[string]any{"content": content, "model": name, "duration": duration, "ratio": ratio, "resolution": res}
	if watermark, ok := req.Metadata["aigc_watermark"]; ok {
		out["aigc_watermark"] = watermark
	}
	return out, nil
}

type h3Envelope struct {
	Error *struct {
		Message  string `json:"message"`
		HTTPCode int    `json:"http_code"`
	} `json:"error"`
	Task *struct {
		Status  string `json:"status"`
		Content struct {
			URL string `json:"url"`
		} `json:"content"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"task"`
}

func parseH3(data []byte) (*relaycommon.TaskInfo, bool, error) {
	var e h3Envelope
	if err := common.Unmarshal(data, &e); err != nil {
		return nil, true, err
	}
	if e.Error != nil && e.Error.Message != "" {
		if e.Error.HTTPCode >= 500 || e.Error.HTTPCode == 429 || e.Error.HTTPCode == 408 {
			return nil, true, fmt.Errorf("hailuo: %s", e.Error.Message)
		}
		return relaycommon.FailTaskInfo(e.Error.Message), true, nil
	}
	if e.Task == nil {
		return nil, false, nil
	}
	r := &relaycommon.TaskInfo{}
	switch e.Task.Status {
	case "queued":
		r.Status = model.TaskStatusQueued
	case "running":
		r.Status = model.TaskStatusInProgress
	case "succeeded":
		r.Status = model.TaskStatusSuccess
		if usage := gjson.GetBytes(data, "task.usage"); usage.IsObject() {
			r.BillingResponse, _ = common.Marshal(map[string]any{"task": map[string]any{"usage": usage.Value(), "resolution": gjson.GetBytes(data, "task.resolution").String()}})
		}
		r.Url = e.Task.Content.URL
		r.Progress = "100%"
	case "cancelled", "failed":
		return relaycommon.FailTaskInfo(taskcommon.DefaultString(e.Task.Error.Message, e.Task.Status)), true, nil
	default:
		return nil, true, fmt.Errorf("unknown H3 status %q", e.Task.Status)
	}
	return r, true, nil
}
