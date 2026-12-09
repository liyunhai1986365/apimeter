package kling

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/tidwall/gjson"
)

func kling4Submission(req *relaycommon.TaskSubmitReq) (string, map[string]any, error) {
	settings := map[string]any{}
	if req.Size != "" {
		w, h, ok := strings.Cut(strings.ToLower(req.Size), "x")
		width, e1 := strconv.Atoi(w)
		height, e2 := strconv.Atoi(h)
		if !ok || e1 != nil || e2 != nil || width <= 0 || height <= 0 {
			return "", nil, fmt.Errorf("invalid video dimensions")
		}
		settings["resolution"] = "1080p"
		if min(width, height) < 900 {
			settings["resolution"] = "720p"
		}
		ratio := float64(width) / float64(height)
		closest, dist := "", math.Inf(1)
		for _, item := range []struct {
			name  string
			value float64
		}{{"1:1", 1}, {"16:9", 16.0 / 9}, {"9:16", 9.0 / 16}, {"4:3", 4.0 / 3}, {"3:4", 3.0 / 4}} {
			if d := math.Abs(math.Log(ratio / item.value)); d < dist {
				closest, dist = item.name, d
			}
		}
		settings["aspect_ratio"] = closest
	}
	if req.Duration != nil || req.Seconds != "" {
		d, err := taskcommon.VideoDuration(req, 5, 3, 30)
		if err != nil {
			return "", nil, err
		}
		settings["duration"] = d
	}
	if d, ok := req.Metadata["duration"]; ok {
		settings["duration"] = d
	}
	if supplied, ok := req.Metadata["settings"].(map[string]any); ok {
		for k, v := range supplied {
			settings[k] = v
		}
	}
	if val, ok := settings["duration"]; ok {
		d, err := strconv.Atoi(fmt.Sprint(val))
		if err != nil || d < 3 || d > 30 {
			return "", nil, fmt.Errorf("Kling 4 duration must be 3 to 30 seconds")
		}
		settings["duration"] = d
	}
	body := map[string]any{"settings": settings}
	endpoint := "text-to-video"
	if content, ok := req.Metadata["contents"].([]any); ok && len(content) > 0 {
		endpoint = "omni-video"
		body["contents"] = content
	} else if len(req.Images) > 0 {
		if len(req.Images) > 2 {
			return "", nil, fmt.Errorf("expected at most two frames")
		}
		endpoint = "image-to-video"
		delete(settings, "aspect_ratio")
		contents := []map[string]string{{"type": "prompt", "text": req.Prompt}, {"type": "first_frame", "url": req.Images[0]}}
		last, _ := req.Metadata["image_tail"].(string)
		if len(req.Images) == 2 {
			last = req.Images[1]
		}
		if last != "" {
			contents = append(contents, map[string]string{"type": "last_frame", "url": last})
		}
		body["contents"] = contents
	} else {
		body["prompt"] = req.Prompt
	}
	return endpoint, body, nil
}

func parseKling4(data gjson.Result) (*relaycommon.TaskInfo, error) {
	entries := data.Array()
	if len(entries) != 1 {
		return nil, fmt.Errorf("expected one Kling 4 task, got %d", len(entries))
	}
	e := entries[0]
	ti := &relaycommon.TaskInfo{TaskID: e.Get("id").String(), Reason: e.Get("message").String()}
	switch status := e.Get("status").String(); status {
	case "submitted":
		ti.Status = model.TaskStatusSubmitted
	case "processing":
		ti.Status = model.TaskStatusInProgress
	case "failed":
		ti.Status = model.TaskStatusFailure
	case "succeeded":
		ti.Status = model.TaskStatusSuccess
		for _, out := range e.Get("outputs").Array() {
			if out.Get("type").String() == "video" {
				ti.Url = out.Get("url").String()
				break
			}
		}
		var units float64
		for _, item := range e.Get("billing").Array() {
			var val gjson.Result
			switch item.Get("charge_type").String() {
			case "cash":
				val = item.Get("list_price")
			case "unit":
				val = item.Get("amount")
			default:
				return ti, nil
			}
			n, err := strconv.ParseFloat(val.String(), 64)
			if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
				return ti, nil
			}
			units += n
		}
		ti.CompletionTokens = common.QuotaFromFloat(math.Ceil(units))
		ti.TotalTokens = ti.CompletionTokens
		if bills := e.Get("billing"); bills.IsArray() {
			ti.BillingResponse, _ = common.Marshal(map[string]any{"units": units, "billing": bills.Value(), "usage": e.Get("usage").Value()})
		}
	default:
		return nil, fmt.Errorf("unknown Kling 4 status %q", status)
	}
	return ti, nil
}
