package common

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/tidwall/gjson"
)

const TokenStackProfileID = "seedance-tokenstack"

// TokenStackVideoOptions records the parameters that determine the retail
// pricing tier, including values inherited when promoting a successful draft.
type TokenStackVideoOptions struct {
	Duration      int    `json:"duration"`
	Resolution    string `json:"resolution"`
	HasVideoInput bool   `json:"has_video_input"`
}

func TokenStackMaxDuration(model string) int {
	if strings.Contains(model, "2-5") || strings.Contains(model, "2.5") {
		return 30
	}
	return 15
}

// TokenStack estimates output tokens at 24 fps. The terminal total also
// includes any reference video, whose length is unknown at submission.
func (o TokenStackVideoOptions) EstimatedOutputTokens(model string) int {
	seconds := o.Duration
	if seconds == -1 {
		seconds = TokenStackMaxDuration(model)
	}
	pixels := 1280 * 720
	switch o.Resolution {
	case "480p":
		pixels = 864 * 496
		if TokenStackMaxDuration(model) == 30 {
			pixels = 854 * 480
		}
	case "1080p":
		pixels = 1920 * 1080
	case "4k":
		pixels = 3840 * 2160
	}
	return int(int64(pixels) * int64(24*seconds+1) / 1024)
}

// IsSeedanceVideoProfile identifies the built-in Seedance protocol templates.
func IsSeedanceVideoProfile(id string) bool {
	switch id {
	case TokenStackProfileID, "doubao-seedance-2", "doubao-seedance-2-api-assets", "seedance2-modelsell",
		"seedance2-ark-task-assets", "seedance-tgxmaas", "seedance-yh", "seedance2-service-inference", "doubao-seedance-max-service-inference":
		return true
	}
	return false
}

// HasSeedanceInput follows the same full-content-over-shorthand precedence as
// the upstream mappings. A draft task or audio/video input need not have text.
func HasSeedanceInput(req TaskSubmitReq) bool {
	if content, ok := req.Metadata["content"]; ok && content != nil {
		data, err := common.Marshal(content)
		if err != nil {
			return false
		}
		items := gjson.ParseBytes(data)
		if items.IsArray() && len(items.Array()) > 0 {
			for _, item := range items.Array() {
				var path string
				switch item.Get("type").String() {
				case "text":
					path = "text"
				case "image_url", "video_url", "audio_url":
					path = item.Get("type").String() + ".url"
				case "draft_task":
					path = "draft_task.id"
				}
				if path != "" && strings.TrimSpace(item.Get(path).String()) != "" {
					return true
				}
			}
			return false
		}
	}
	return strings.TrimSpace(req.Prompt) != "" || len(req.Images) > 0 || strings.TrimSpace(req.Image) != "" ||
		len(SeedanceReferenceVideoURLs(req.Metadata["video_url"])) > 0 ||
		len(SeedanceReferenceVideoURLs(req.Metadata["audio_url"])) > 0
}

// SeedanceVideoMetadata exposes documented result fields across Ark, Service
// Inference/Max, and saved gateway envelopes. Never copy arbitrary upstream
// metadata: it can contain provider IDs, request inputs, or private fields.
func SeedanceVideoMetadata(data []byte) map[string]any {
	roots := []string{"", "task.", "task.metadata.", "data.", "data.data.", "data.data.task.", "data.data.task.metadata."}
	metadata := map[string]any{}
	first := func(paths ...string) (any, bool) {
		for _, root := range roots {
			for _, path := range paths {
				value := gjson.GetBytes(data, root+path)
				if value.Exists() && value.Type != gjson.Null {
					if value.Type == gjson.String && strings.TrimSpace(value.String()) == "" {
						continue
					}
					return value.Value(), true
				}
			}
		}
		return nil, false
	}
	if value, ok := first("last_frame_url", "content.last_frame_url"); ok {
		metadata["last_frame_url"] = value
	}
	usage := map[string]any{}
	for _, field := range []string{"completion_tokens", "total_tokens", "tool_usage"} {
		if value, ok := first("usage." + field); ok {
			usage[field] = value
		}
	}
	if len(usage) > 0 {
		metadata["usage"] = usage
	}
	for _, field := range []string{"output_format", "resolution", "ratio", "duration", "duration_seconds", "frames", "framespersecond",
		"seed", "watermark", "camera_fixed", "generate_audio", "draft", "draft_task_id", "service_tier", "execution_expires_after",
		"priority", "safety_identifier", "tools", "outputs", "prep", "revised_prompt"} {
		if value, ok := first(field); ok {
			metadata[field] = value
		}
	}
	return metadata
}

// RequestedDuration follows the same seconds-over-duration precedence as the
// video request mappings. It preserves Seedance's automatic-duration sentinel.
func (req TaskSubmitReq) RequestedDuration() int {
	if req.Seconds != "" {
		if seconds, err := strconv.Atoi(req.Seconds); err == nil {
			return seconds
		}
	}
	return lo.FromPtr(req.Duration)
}

// NormalizeSeedanceDuration keeps the value used for forwarding and pricing
// consistent on the generic video endpoint. Metadata numbers can exceed the
// precision of the decoded map, so read their JSON spelling when selected.
func NormalizeSeedanceDuration(c *gin.Context, req *TaskSubmitReq) error {
	selected := req.Duration
	if req.Seconds != "" {
		seconds, err := ParseTaskDuration(req.Seconds)
		if err != nil {
			return err
		}
		selected = &seconds
		req.Seconds = strconv.Itoa(seconds)
	} else if selected == nil && req.Metadata["duration"] != nil {
		var body struct {
			Metadata json.RawMessage `json:"metadata"`
		}
		if err := common.UnmarshalBodyReusable(c, &body); err != nil {
			return err
		}
		var fields struct {
			Duration json.RawMessage `json:"duration"`
		}
		if err := common.UnmarshalJsonStr(common.JsonRawMessageToString(body.Metadata), &fields); err != nil {
			return err
		}
		seconds, err := ParseTaskDuration(common.JsonRawMessageToString(fields.Duration))
		if err != nil {
			return err
		}
		selected = &seconds
		req.Duration = selected
	}
	if selected != nil {
		if *selected == 0 {
			return fmt.Errorf("duration must be a non-zero integer")
		}
		if req.Metadata["duration"] != nil {
			req.Metadata["duration"] = *selected
		}
	}
	return nil
}

// ValidateTaskDurationBoundsForRelay also identifies a Seedance channel when
// public aliases or Volcengine endpoint IDs do not contain the model family.
func ValidateTaskDurationBoundsForRelay(req TaskSubmitReq, info *RelayInfo) *dto.TaskError {
	if info == nil {
		return ValidateTaskDurationBounds(req)
	}
	models := []string{info.OriginModelName, info.CurrentModel(), info.GetUpstreamModelName()}
	if info.ChannelMeta != nil {
		if info.ChannelType == constant.ChannelTypeVolcEngine {
			models = append(models, "seedance")
		} else if info.ChannelType == constant.ChannelTypeConfigurable && info.ChannelSetting.Protocol != nil {
			models = append(models, info.ChannelSetting.Protocol.ProfileID)
		}
	}
	return ValidateTaskDurationBounds(req, models...)
}

func validateSeedanceOmniReferenceTask(req TaskSubmitReq) *dto.TaskError {
	if req.OmniReferenceTaskType == nil {
		return nil
	}
	invalid := func(message string) *dto.TaskError {
		return createTaskError(fmt.Errorf("omni_reference_task_type: %s", message), "invalid_request", http.StatusBadRequest, true)
	}
	taskType := *req.OmniReferenceTaskType
	switch taskType {
	case "auto", "reference", "edit", "extend":
	default:
		return invalid("must be auto, reference, edit or extend")
	}
	if req.Seconds != "" {
		seconds, err := strconv.Atoi(req.Seconds)
		if err != nil || (req.Duration != nil && *req.Duration != seconds) {
			return invalid("seconds and duration must specify the same integer duration")
		}
	}
	if taskType != "edit" && taskType != "extend" {
		return nil
	}
	ratio, _ := req.Metadata["ratio"].(string)
	if ratio == "" {
		ratio, _ = req.Metadata["aspect_ratio"].(string)
	}
	if ratio != "adaptive" {
		return invalid(taskType + " requires ratio=adaptive")
	}
	if taskType == "edit" && req.RequestedDuration() != -1 {
		return invalid("edit requires duration=-1")
	}
	// Inspect the exact content used for forwarding. If callers use the generic
	// shorthand, the Seedance mappings construct reference_video entries for it.
	if content, exists := req.Metadata["content"]; exists && content != nil {
		data, err := common.Marshal(content)
		var items []struct {
			Type     string `json:"type"`
			Role     string `json:"role"`
			VideoURL *struct {
				URL string `json:"url"`
			} `json:"video_url"`
		}
		if err != nil || common.Unmarshal(data, &items) != nil {
			return invalid("content must be an array of media items")
		}
		if len(items) > 0 {
			for _, item := range items {
				if item.Type == "video_url" && item.Role == "reference_video" && item.VideoURL != nil && item.VideoURL.URL != "" {
					return nil
				}
			}
			return invalid(taskType + " requires a reference_video in content")
		}
	}
	if len(SeedanceReferenceVideoURLs(req.Metadata["video_url"])) > 0 {
		return nil
	}
	return invalid(taskType + " requires a reference_video in content")
}

// SeedanceReferenceVideoURLs reads the generic video_url shorthand used when
// callers do not supply a content array.
func SeedanceReferenceVideoURLs(value any) []string {
	var urls []string
	switch videos := value.(type) {
	case string:
		if videos != "" {
			urls = append(urls, videos)
		}
	case []string:
		for _, video := range videos {
			if video != "" {
				urls = append(urls, video)
			}
		}
	case []any:
		for _, video := range videos {
			if url, ok := video.(string); ok && url != "" {
				urls = append(urls, url)
			}
		}
	}
	return urls
}

// ValidateSeedanceTaskIdentity checks both the configured parser's ID and the
// native envelope IDs before a response can update or settle a task.
func ValidateSeedanceTaskIdentity(body []byte, info *TaskInfo, upstreamID, officialID string, paths ...string) error {
	if info != nil && info.TaskID != "" && info.TaskID != upstreamID {
		return fmt.Errorf("upstream returned a different task ID")
	}
	found := false
	if len(paths) == 0 {
		paths = []string{"id", "task.id", "data.task_id", "data.data.task.id"}
	}
	for _, path := range paths {
		id := gjson.GetBytes(body, path)
		if !id.Exists() {
			continue
		}
		if id.Type != gjson.String || strings.TrimSpace(id.String()) == "" {
			return fmt.Errorf("upstream returned an invalid task ID")
		}
		if id.String() != upstreamID {
			return fmt.Errorf("upstream returned a different task ID")
		}
		found = true
	}
	if !found {
		return fmt.Errorf("upstream response is missing a task ID")
	}
	if id := gjson.GetBytes(body, "upstream_task_id"); officialID != "" && id.Exists() && id.String() != officialID {
		return fmt.Errorf("upstream returned a different official task ID")
	}
	return nil
}

// Configurable providers may wrap a provider task inside their own task. Let
// their parser identify the authoritative ID instead of comparing both layers.
func ValidateSeedanceTaskIdentityForAdaptor(adaptor any, body []byte, info *TaskInfo, upstreamID, officialID string) error {
	if validator, ok := adaptor.(interface {
		ValidateTaskIdentity([]byte, *TaskInfo, string, string) error
	}); ok {
		return validator.ValidateTaskIdentity(body, info, upstreamID, officialID)
	}
	return ValidateSeedanceTaskIdentity(body, info, upstreamID, officialID)
}

// ValidateSeedanceTaskStatus validates the raw value before adaptors can map an
// unknown or null status to an invented processing state.
func ValidateSeedanceTaskStatus(body []byte, paths ...string) error {
	if len(paths) == 0 {
		paths = []string{"status", "task.status", "data.status", "data.data.task.status"}
	}
	for _, path := range paths {
		status := gjson.GetBytes(body, path)
		if !status.Exists() {
			continue
		}
		if status.Type == gjson.String {
			switch strings.ToLower(strings.TrimSpace(status.String())) {
			case "queued", "preparing", "pending", "submitted", "not_start", "running", "processing", "in_progress", "succeeded", "success", "completed", "failed", "failure", "error", "cancelled", "canceled", "expired":
				return nil
			}
		}
		return fmt.Errorf("invalid Seedance task status")
	}
	return fmt.Errorf("Seedance task status is not available yet")
}

// Configurable adaptors must validate the same path used by their parser,
// including the selected fetch variant. Other adaptors use the Ark schema.
func ValidateSeedanceTaskStatusForAdaptor(adaptor any, body []byte) error {
	if validator, ok := adaptor.(interface{ ValidateTaskStatus([]byte) error }); ok {
		return validator.ValidateTaskStatus(body)
	}
	return ValidateSeedanceTaskStatus(body)
}
