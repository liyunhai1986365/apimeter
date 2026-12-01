package sora

import (
	"bytes"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

func nativeXAI(info *relaycommon.RelayInfo) bool {
	if info == nil || info.ChannelType != constant.ChannelTypeXai {
		return false
	}
	u, err := url.Parse(info.ChannelBaseUrl)
	return err == nil && (info.ChannelBaseUrl == "" || strings.EqualFold(u.Hostname(), "api.x.ai"))
}

func xaiVideoBody(c *gin.Context, info *relaycommon.RelayInfo) (io.Reader, error) {
	req, err := relaycommon.GetTaskRequest(c)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"model": info.UpstreamModelName, "prompt": req.Prompt}
	var original map[string]any
	if err := common.UnmarshalBodyReusable(c, &original); err != nil {
		return nil, err
	}
	for _, key := range []string{"image", "reference_images", "last_frame", "keyframes", "reference_audios", "aspect_ratio", "resolution", "generate_audio", "video", "user", "custom_domain"} {
		if v, ok := original[key]; ok {
			body[key] = v
		} else if v, ok := req.Metadata[key]; ok {
			body[key] = v
		}
	}
	// Only URL references belong to a relay request. Provider account file IDs
	// must not be passed through with the channel's credentials.
	for _, key := range []string{"image", "video", "last_frame"} {
		if v := body[key]; v != nil {
			ref, err := xaiMedia(v)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			body[key] = ref
		}
	}
	for _, key := range []string{"reference_images", "reference_audios", "keyframes"} {
		if v := body[key]; v != nil {
			items, ok := v.([]any)
			if !ok {
				return nil, fmt.Errorf("%s must be an array", key)
			}
			refs := make([]map[string]any, 0, len(items))
			for _, item := range items {
				ref, err := xaiMedia(item)
				if err != nil {
					return nil, err
				}
				if key == "keyframes" {
					if m, ok := item.(map[string]any); ok {
						if t, exists := m["time"]; exists {
							ref["time"] = t
						}
					}
				}
				refs = append(refs, ref)
			}
			body[key] = refs
		}
	}
	if info.Action == "video_edit" || info.Action == "video_extension" {
		if info.UpstreamModelName != "grok-imagine-video" || body["video"] == nil {
			return nil, fmt.Errorf("editing and extension require grok-imagine-video and a video URL")
		}
		body = map[string]any{"model": info.UpstreamModelName, "video": body["video"], "prompt": req.Prompt}
		if info.Action == "video_extension" {
			d, err := taskcommon.VideoDuration(&req, 6, 2, 10)
			if err != nil {
				return nil, err
			}
			body["duration"] = d
		}
	} else {
		d, err := taskcommon.VideoDuration(&req, 8, 1, 15)
		if err != nil {
			return nil, err
		}
		body["duration"] = d
		if body["image"] == nil && len(req.Images) == 1 {
			body["image"] = map[string]string{"url": req.Images[0]}
		}
		if body["reference_images"] == nil && len(req.Images) > 1 {
			refs := []any{}
			for _, img := range req.Images {
				refs = append(refs, map[string]string{"url": img})
			}
			body["reference_images"] = refs
		}
		if req.Size != "" {
			switch strings.ToLower(req.Size) {
			case "480p", "720p", "1080p":
				if body["resolution"] == nil {
					body["resolution"] = strings.ToLower(req.Size)
				}
			default:
				res, ratio, err := taskcommon.VideoDimensions(req.Size, []string{"1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3"})
				if err != nil {
					return nil, err
				}
				if body["aspect_ratio"] == nil {
					body["aspect_ratio"] = ratio
				}
				if body["resolution"] == nil {
					switch {
					case res >= 1080:
						body["resolution"] = "1080p"
					case res >= 720:
						body["resolution"] = "720p"
					default:
						body["resolution"] = "480p"
					}
				}
			}
		}
		if body["resolution"] == nil {
			body["resolution"] = "480p"
		}
		if res := body["resolution"]; res != "480p" && res != "720p" && (res != "1080p" || info.UpstreamModelName == "grok-imagine-video") {
			return nil, fmt.Errorf("invalid xAI video resolution")
		}
	}
	raw, err := common.Marshal(body)
	return bytes.NewReader(raw), err
}

func xaiMedia(v any) (map[string]any, error) {
	if obj, ok := v.(map[string]any); ok {
		if _, exists := obj["file_id"]; exists {
			return nil, fmt.Errorf("file_id is not supported")
		}
		v = obj["url"]
		if v == nil {
			v = obj["image_url"]
		}
	}
	u, ok := v.(string)
	if !ok || strings.TrimSpace(u) == "" {
		return nil, fmt.Errorf("a media URL is required")
	}
	return map[string]any{"url": strings.TrimSpace(u)}, nil
}
