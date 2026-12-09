package configurable

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Only the controller that authorized and pinned the draft's channel sets this.
const TokenStackDraftKey = "tokenstack_authorized_draft"

func validateTokenStackVideoRequest(c *gin.Context, info *relaycommon.RelayInfo, action string) *dto.TaskError {
	return relaycommon.ValidateSeedanceTaskRequestWithNormalizer(c, info, action, func(req *relaycommon.TaskSubmitReq) error {
		if err := relaycommon.NormalizeSeedanceDuration(c, req); err != nil {
			return err
		}
		// The documented singular image shorthand is a first frame. Explicit
		// content and the gateway's multi-reference shorthand keep their roles.
		if req.Image != "" && len(req.Images) == 0 && req.Metadata["content"] == nil &&
			len(relaycommon.SeedanceReferenceVideoURLs(req.Metadata["video_url"])) == 0 &&
			len(relaycommon.SeedanceReferenceVideoURLs(req.Metadata["audio_url"])) == 0 {
			if req.Metadata == nil {
				req.Metadata = make(map[string]any)
			}
			content := seedanceTextContent(req.Prompt)
			req.Metadata["content"] = append(content, seedanceMediaContent(req.Image, "image_url", "first_frame", FieldMapping{})...)
		}
		return nil
	})
}

// Read the final mapped payload once, before pricing. Both API formats and
// model aliases therefore use the parameters actually sent to TokenStack.
func prepareTokenStackVideo(c *gin.Context, info *relaycommon.RelayInfo, body []byte) (io.Reader, error) {
	root := gjson.ParseBytes(body)
	options := relaycommon.TokenStackVideoOptions{Resolution: "720p", Duration: 5}
	if resolution := root.Get("resolution"); resolution.Exists() {
		options.Resolution = strings.ToLower(resolution.String())
		switch options.Resolution {
		case "480p", "720p", "1080p", "4k":
		default:
			return nil, fmt.Errorf("unsupported Seedance resolution")
		}
	}
	modelName := root.Get("model").String()
	maxDuration := relaycommon.TokenStackMaxDuration(modelName)
	if raw := root.Get("duration"); raw.Type != gjson.Null {
		seconds, err := relaycommon.ParseTaskDuration(raw.Raw)
		if raw.Type != gjson.Number || err != nil || (seconds != -1 && (seconds < 4 || seconds > maxDuration)) {
			return nil, fmt.Errorf("duration must be -1 or between 4 and %d seconds", maxDuration)
		}
		if seconds == -1 && strings.HasPrefix(modelName, "tx-seedance-") {
			return nil, fmt.Errorf("TX Seedance requires a fixed duration between 4 and %d seconds", maxDuration)
		}
		options.Duration = seconds
		if raw.Raw != strconv.Itoa(seconds) {
			body, err = sjson.SetBytes(body, "duration", seconds)
			if err != nil {
				return nil, err
			}
		}
	} else if raw.Exists() {
		var err error
		body, err = sjson.DeleteBytes(body, "duration")
		if err != nil {
			return nil, err
		}
	}
	draft := root.Get("draft").Type == gjson.True
	if draft {
		if maxDuration != 30 || strings.HasPrefix(modelName, "tx-seedance-") || strings.Contains(modelName, "flash") {
			return nil, fmt.Errorf("this Seedance model does not support drafts")
		}
		options.Resolution = "480p"
	}
	content := root.Get("content").Array()
	for _, item := range content {
		switch item.Get("type").String() {
		case "video_url":
			options.HasVideoInput = true
		case "draft_task":
			raw, _ := c.Get(TokenStackDraftKey)
			source, _ := raw.(*model.Task)
			id := item.Get("draft_task.id").String()
			if draft || len(content) != 1 || source == nil || source.PrivateData.TokenStack == nil || !source.PrivateData.SeedanceDraft ||
				source.Status != model.TaskStatusSuccess || source.UserId != info.UserId || source.ChannelId != info.ChannelId ||
				source.PrivateData.Key == "" || source.PrivateData.Key != info.ApiKey || source.Properties.UpstreamModelName != modelName ||
				(id != source.TaskID && id != source.GetNativeTaskID() && id != source.GetUpstreamTaskID()) {
				return nil, fmt.Errorf("draft is unavailable for this model and upstream account")
			}
			options = *source.PrivateData.TokenStack
			options.Resolution = "1080p"
			if actual := gjson.GetBytes(source.Data, "duration").Int(); actual > 0 {
				options.Duration = int(actual)
			}
			var err error
			body, err = sjson.SetBytes(body, "content.0.draft_task.id", source.GetUpstreamTaskID())
			if err != nil {
				return nil, err
			}
		}
	}
	info.TokenStack = &options
	c.Set("tokenstack_video_draft", draft)
	return bytes.NewReader(body), nil
}

func parseTokenStackResult(body []byte, info *relaycommon.TaskInfo) (*relaycommon.TaskInfo, error) {
	var fields map[string]json.RawMessage
	if err := common.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	platformID := gjson.ParseBytes(fields["platform_task_id"])
	displayID := gjson.ParseBytes(fields["id"])
	official := gjson.ParseBytes(fields["volc_task_id"])
	if platformID.Type != gjson.String || strings.TrimSpace(platformID.String()) == "" || displayID.Type != gjson.String {
		return nil, fmt.Errorf("missing TokenStack task identity")
	}
	expected := platformID.String()
	if official.Type != gjson.Null {
		if official.Type != gjson.String || !strings.HasPrefix(official.String(), "cgt-") {
			return nil, fmt.Errorf("invalid TokenStack official task ID")
		}
		expected = official.String()
		info.OfficialTaskID = expected
	}
	if displayID.String() != expected {
		return nil, fmt.Errorf("upstream returned a different task ID")
	}
	info.TaskID = platformID.String()
	// Regular and Max account for output and reference video in total_tokens.
	// A completion-only count must never settle a partially reported total.
	info.TotalTokens = 0
	info.TokenUsageReported = false
	if total, err := strconv.Atoi(gjson.GetBytes(fields["usage"], "total_tokens").Raw); err == nil && total >= 0 {
		info.TokenUsageReported = true
		info.TotalTokens = total
	}

	// The gateway task log and native video response can both expose saved
	// Data. Keep the supplier's purchase price and console receipt private.
	delete(fields, "billing")
	delete(fields, "task_id")
	var err error
	info.PublicData, err = common.Marshal(fields)
	if err != nil {
		return nil, err
	}
	settlement := make(map[string]json.RawMessage)
	for _, key := range []string{"duration", "resolution", "usage"} {
		if value := fields[key]; value != nil {
			settlement[key] = value
		}
	}
	info.BillingResponse, err = common.Marshal(settlement)
	return info, err
}
