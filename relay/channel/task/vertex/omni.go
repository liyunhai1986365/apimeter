package vertex

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	geminitask "github.com/QuantumNous/new-api/relay/channel/task/gemini"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func interactionsURL(base, project, id string) string {
	base = strings.TrimRight(taskcommon.DefaultString(base, "https://aiplatform.googleapis.com"), "/")
	path := base + "/v1beta1/projects/" + url.PathEscape(project) + "/locations/global/interactions"
	if id != "" {
		path += "/" + url.PathEscape(id)
	}
	return path
}

func omniRequest(c *gin.Context, info *relaycommon.RelayInfo, req *relaycommon.TaskSubmitReq) (any, error) {
	images := make([]*geminitask.VeoImageInput, 0, len(req.Images))
	if c.Request != nil && strings.HasPrefix(c.GetHeader("Content-Type"), "multipart/") {
		if frame := geminitask.ExtractMultipartImage(c, info); frame != nil {
			images = append(images, frame)
		}
	}
	for _, value := range req.Images {
		images = append(images, geminitask.ParseImageInput(value))
	}
	input := []map[string]string{}
	for _, img := range images {
		if img == nil || img.BytesBase64Encoded == "" || (img.MimeType != "image/png" && img.MimeType != "image/jpeg") {
			return nil, fmt.Errorf("Omni requires PNG or JPEG image data")
		}
		input = append(input, map[string]string{"type": "image", "mime_type": img.MimeType, "data": img.BytesBase64Encoded})
	}
	if req.Prompt != "" {
		input = append(input, map[string]string{"type": "text", "text": req.Prompt})
	}
	if len(input) == 0 {
		return nil, fmt.Errorf("missing Omni input")
	}
	maxSeconds := 10
	if info.UpstreamModelName == "gemini-omni-1.2-flash" && len(images) != 2 {
		maxSeconds = 15
	}
	seconds, err := taskcommon.VideoDuration(req, 8, 3, maxSeconds)
	if err != nil {
		return nil, err
	}
	res := geminitask.ResolveVeoResolution(req.Metadata, req.Size)
	if req.Size == "360p" || req.Size == "720p" || req.Size == "1080p" || req.Size == "4k" {
		res = req.Size
	}
	switch res {
	case "360p", "720p", "1080p", "4k":
	default:
		return nil, fmt.Errorf("invalid Omni resolution %q", res)
	}
	body := map[string]any{"model": info.UpstreamModelName, "input": input, "background": true, "store": true, "response_format": []map[string]string{{"type": "video", "duration": fmt.Sprintf("%ds", seconds), "resolution": res, "aspect_ratio": geminitask.SizeToVeoAspectRatio(req.Size)}}}
	if len(images) < 2 {
		task := "text_to_video"
		if len(images) > 0 {
			task = "image_to_video"
		}
		body["generation_config"] = map[string]any{"video_config": map[string]string{"task": task}}
	}
	return body, nil
}

func omniResult(raw gjson.Result) (*relaycommon.TaskInfo, error) {
	ti := &relaycommon.TaskInfo{}
	if msg := raw.Get("error.message").String(); msg != "" {
		return relaycommon.FailTaskInfo(msg), nil
	}
	status := raw.Get("status").String()
	switch status {
	case "queued", "in_progress":
		ti.Status = model.TaskStatusInProgress
		ti.Progress = "50%"
	case "failed", "cancelled", "canceled", "expired", "incomplete":
		return relaycommon.FailTaskInfo(taskcommon.DefaultString(raw.Get("errors.0.message").String(), status)), nil
	case "completed":
		ti.Status = model.TaskStatusSuccess
		ti.Progress = "100%"
		for _, step := range raw.Get("steps").Array() {
			if step.Get("type").String() != "model_output" {
				continue
			}
			for _, part := range step.Get("content").Array() {
				if part.Get("type").String() == "video" {
					ti.Url = part.Get("uri").String()
					if ti.Url == "" && part.Get("data").String() != "" {
						ti.Url = "data:" + taskcommon.DefaultString(part.Get("mime_type").String(), "video/mp4") + ";base64," + part.Get("data").String()
					}
					if ti.Url != "" {
						break
					}
				}
			}
			if ti.Url != "" {
				break
			}
		}
		if ti.Url == "" {
			return relaycommon.FailTaskInfo("interaction completed without a video"), nil
		}
		u := raw.Get("usage")
		if u.IsObject() {
			ti.BillingResponse, _ = common.Marshal(map[string]any{"usage": u.Value()})
		}
		ti.PromptTokens, _ = omniTokenCount(u.Get("total_input_tokens"))
		thought, _ := omniTokenCount(u.Get("total_thought_tokens"))
		output, hasOutput := omniTokenCount(u.Get("total_output_tokens"))
		var modalityTokens int
		var hasModalities bool
		for _, item := range u.Get("output_tokens_by_modality").Array() {
			count, ok := omniTokenCount(item.Get("tokens"))
			if !ok {
				hasModalities = false
				break
			}
			modalityTokens += count
			hasModalities = true
		}
		if hasModalities {
			output = modalityTokens
		}
		ti.CompletionTokens = thought + output
		total, hasTotal := omniTokenCount(u.Get("total_tokens"))
		ti.TotalTokens = max(total, ti.PromptTokens+ti.CompletionTokens)
		ti.TokenUsageReported = hasOutput || hasModalities || hasTotal
	default:
		return nil, fmt.Errorf("unknown interaction status %q", status)
	}
	return ti, nil
}

func omniTokenCount(value gjson.Result) (int, bool) {
	if value.Type != gjson.Number {
		return 0, false
	}
	n, err := strconv.Atoi(value.Raw)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}
