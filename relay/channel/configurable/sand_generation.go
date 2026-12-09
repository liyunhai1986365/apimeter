package configurable

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func isSandSubmitPath(path string) bool {
	return path == relaycommon.SandGenerationsPath || path == relaycommon.SandArkTasksPath
}

func SandErrorGenerationID(body []byte) string {
	if !gjson.ValidBytes(body) {
		return ""
	}
	id := gjson.GetBytes(body, "details.generation_id")
	if id.Type != gjson.String || !validSandGenerationID(id.Str) {
		return ""
	}
	return id.Str
}

func validSandGenerationID(id string) bool {
	value, err := strconv.ParseInt(id, 10, 64)
	return err == nil && value > 0 && strconv.FormatInt(value, 10) == id
}

// A v2 202 also identifies the generation in Location. Only extract an ID
// from the original collection; polling still uses the configured upstream.
func sandLocationGenerationID(resp *http.Response) string {
	locations := resp.Header.Values("Location")
	if len(locations) != 1 {
		return ""
	}
	location, err := url.Parse(locations[0])
	if err != nil || location.User != nil || location.RawQuery != "" || location.ForceQuery || location.Fragment != "" {
		return ""
	}
	collection := relaycommon.SandGenerationsPath
	if resp.Request != nil && resp.Request.URL != nil {
		submit := resp.Request.URL
		if !strings.HasSuffix(submit.EscapedPath(), collection) {
			return ""
		}
		collection = submit.EscapedPath()
		if location.IsAbs() && (!strings.EqualFold(location.Scheme, submit.Scheme) || !strings.EqualFold(location.Host, submit.Host)) {
			return ""
		}
	} else if location.IsAbs() {
		return ""
	}
	if !location.IsAbs() && location.Host != "" {
		return ""
	}
	id, found := strings.CutPrefix(location.EscapedPath(), collection+"/")
	if !found || !validSandGenerationID(id) {
		return ""
	}
	return id
}

func sandAcceptedReceipt(resp *http.Response, body []byte, readErr error, submitPath string) ([]byte, error) {
	v2 := submitPath == relaycommon.SandGenerationsPath
	var locationID string
	if v2 && resp.StatusCode == http.StatusAccepted {
		locationID = sandLocationGenerationID(resp)
	}
	// A short HTTP read can still deliver the entire v2 or Ark JSON receipt.
	if gjson.ValidBytes(body) {
		root := gjson.ParseBytes(body)
		if !root.IsObject() {
			return nil, fmt.Errorf("invalid Sand AI generation ID")
		}
		var bodyID string
		var receiptErr error
		root.ForEach(func(key, value gjson.Result) bool {
			if key.Str == "id" {
				switch {
				case value.Type != gjson.String || strings.TrimSpace(value.Str) == "" || (v2 && !validSandGenerationID(value.Str)):
					receiptErr = fmt.Errorf("invalid Sand AI generation ID")
				case bodyID != "" && bodyID != value.Str, locationID != "" && locationID != value.Str:
					receiptErr = fmt.Errorf("Sand AI returned conflicting generation IDs")
				}
				bodyID = value.Str
			}
			return receiptErr == nil
		})
		if receiptErr != nil {
			return nil, receiptErr
		}
		if bodyID != "" {
			return body, nil
		}
	} else if locationID != "" && !sandReceiptPrefixMatches(body, locationID) {
		return nil, fmt.Errorf("incomplete or conflicting Sand AI generation receipt")
	}
	if locationID != "" {
		return common.Marshal(map[string]string{"id": locationID})
	}
	if readErr != nil {
		return nil, readErr
	}
	return nil, fmt.Errorf("incomplete or conflicting Sand AI generation receipt")
}

// A v2 Location can recover an empty or truncated receipt. The received bytes
// must still be a prefix of the documented {"id":"…"} object for that ID.
func sandReceiptPrefixMatches(body []byte, id string) bool {
	for _, token := range []string{"{", `"id"`, ":", `"` + id + `"`, "}"} {
		body = bytes.TrimLeft(body, " \t\n\r")
		if len(body) < len(token) {
			return strings.HasPrefix(token, string(body))
		}
		if !bytes.HasPrefix(body, []byte(token)) {
			return false
		}
		body = body[len(token):]
	}
	return len(bytes.TrimSpace(body)) == 0
}

// Sand AI can rotate or withdraw a completed generation's signed download URL.
func FetchSandVideoURL(ctx context.Context, ch *model.Channel, task *model.Task) (string, error) {
	settings := ch.GetSetting()
	if ch.Type != constant.ChannelTypeConfigurable || settings.Protocol == nil || relaycommon.CanonicalTaskProfile(settings.Protocol.ProfileID) != relaycommon.OfficialMagiProfileID {
		return "", fmt.Errorf("original Sand AI channel unavailable")
	}
	if task.PrivateData.Key == "" {
		return "", fmt.Errorf("original Sand AI task key unavailable")
	}
	baseURL := task.VideoBaseURL(ch.GetBaseURL())
	a := &TaskAdaptor{}
	a.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: ch.Type, ChannelSetting: settings, ChannelBaseUrl: baseURL}})
	id := task.GetUpstreamTaskID()
	resp, err := a.fetchTask(ctx, baseURL, task.PrivateData.Key, map[string]any{"task_id": id, "sand_ark": task.PrivateData.SandArk}, settings.Proxy)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Sand AI generation query returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if !gjson.ValidBytes(body) {
		return "", fmt.Errorf("invalid Sand AI generation response")
	}
	result, err := a.ParseTaskResult(body)
	if err != nil || a.ValidateTaskIdentity(body, result, id, "") != nil || a.ValidateTaskStatus(body) != nil || result.Status != string(model.TaskStatusSuccess) {
		return "", fmt.Errorf("invalid Sand AI generation result")
	}
	urlField := "output.videoUrl"
	if task.PrivateData.SandArk {
		urlField = "content.video_url"
	}
	link := gjson.GetBytes(body, urlField)
	if link.Type != gjson.String || !(strings.HasPrefix(link.Str, "https://") || strings.HasPrefix(link.Str, "http://")) {
		return "", fmt.Errorf("Sand AI video URL unavailable")
	}
	if expires := gjson.GetBytes(body, "output.urlExpiresAt"); expires.Type == gjson.String {
		deadline, err := time.Parse(time.RFC3339, expires.Str)
		if err != nil || !deadline.After(time.Now()) {
			return "", fmt.Errorf("Sand AI video URL expired or invalid")
		}
	}
	return link.Str, nil
}

func (a *TaskAdaptor) validateSandGeneration(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	invalid := func(err error) *dto.TaskError {
		return service.TaskErrorWrapperLocal(err, "invalid_request", http.StatusBadRequest)
	}
	if c.ContentType() != "application/json" {
		return invalid(fmt.Errorf("Sand AI expects a JSON request"))
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return invalid(err)
	}
	raw, err := storage.Bytes()
	if err != nil {
		return invalid(err)
	}
	var req relaycommon.TaskSubmitReq
	path := c.Request.URL.Path
	if isSandSubmitPath(path) {
		req, err = sandNativeTaskRequest(raw, path == relaycommon.SandArkTasksPath)
		if err != nil {
			return invalid(err)
		}
		c.Set("task_request", req)
	} else {
		if taskErr := validateMagiVideo(c, info, constant.TaskActionGenerate); taskErr != nil {
			return taskErr
		}
		req, err = relaycommon.GetTaskRequest(c)
		if err != nil {
			return invalid(err)
		}
		path = relaycommon.SandGenerationsPath
		// Native parts require text and cannot designate start or end frames.
		if req.Mode == "image-to-video" || strings.TrimSpace(req.Prompt) == "" {
			path = relaycommon.SandArkTasksPath
		}
	}
	a.selectedSubmitPath = path
	c.Set("sand_ark", path == relaycommon.SandArkTasksPath)
	info.Action = constant.TaskActionGenerate
	if info.OriginModelName == "" {
		info.OriginModelName, info.RequestModelName = req.Model, req.Model
	}
	if billing_setting.GetBillingMode(info.OriginModelName) != billing_setting.BillingModeTieredExpr {
		return nil
	}
	// Snapshot the duration actually sent upstream, including generic defaults
	// and the Ark prompt suffix, for expressions using param("duration").
	billingBody, err := sjson.SetBytes(raw, "duration", req.Duration)
	if err != nil {
		return invalid(err)
	}
	info.BillingRequestInput = &billingexpr.RequestInput{Body: billingBody}
	return nil
}

func sandNativeTaskRequest(body []byte, ark bool) (relaycommon.TaskSubmitReq, error) {
	req := relaycommon.TaskSubmitReq{Model: gjson.GetBytes(body, "model").String()}
	field := "parts"
	if ark {
		field = "content"
	}
	items := gjson.GetBytes(body, field)
	if !items.IsArray() || len(items.Array()) == 0 || len(items.Array()) > 21 {
		return req, fmt.Errorf("%s must contain 1 to 21 items", field)
	}
	var frame, reference bool
	for _, item := range items.Array() {
		if item.Get("type").String() == "text" {
			req.Prompt = item.Get("text").String()
			continue
		}
		switch item.Get("role").String() {
		case "first_frame", "last_frame":
			frame = true
		default:
			reference = true
		}
	}
	if frame && reference {
		return req, fmt.Errorf("frame inputs cannot be combined with general references")
	}
	if !ark && strings.TrimSpace(req.Prompt) == "" {
		return req, fmt.Errorf("parts requires a nonblank text item")
	}
	d := gjson.GetBytes(body, "duration")
	var duration int
	var err error
	switch {
	case d.Type == gjson.Number:
		duration, err = strconv.Atoi(d.Raw)
	case ark && !d.Exists():
		// Only options at the end of the text are interpreted by the Ark API.
		raw := strings.Fields(req.Prompt)
		for len(raw) >= 2 {
			flag, value := raw[len(raw)-2], raw[len(raw)-1]
			if flag != "--dur" && flag != "--rs" && flag != "--rt" {
				break
			}
			if flag == "--dur" {
				duration, err = strconv.Atoi(value)
				break
			}
			raw = raw[:len(raw)-2]
		}
	}
	if err != nil || duration < 1 || (ark && (duration < 4 || duration > 30)) {
		return req, fmt.Errorf("invalid Sand AI generation duration")
	}
	req.Duration = &duration
	return req, nil
}

func buildSandGenerationBody(c *gin.Context, info *relaycommon.RelayInfo, path string) (io.Reader, error) {
	req, err := relaycommon.GetTaskRequest(c)
	if err != nil {
		return nil, err
	}
	model := info.GetUpstreamModelName()
	if model == "" {
		model = req.Model
	}
	if isSandSubmitPath(c.Request.URL.Path) {
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return nil, err
		}
		body, err := storage.Bytes()
		if err != nil {
			return nil, err
		}
		body, err = sjson.SetBytes(body, "model", model)
		if err == nil && !gjson.GetBytes(body, "duration").Exists() {
			body, err = sjson.SetBytes(body, "duration", req.Duration)
		}
		return bytes.NewReader(body), err
	}
	var opts magiOptions
	if err := req.UnmarshalMetadata(&opts); err != nil {
		return nil, err
	}
	if opts.AspectRatio == "" {
		opts.AspectRatio = "16:9"
	}
	ark := path == relaycommon.SandArkTasksPath
	body := map[string]any{"model": model, "duration": req.Duration}
	items := make([]map[string]any, 0)
	if req.Prompt != "" {
		items = append(items, map[string]any{"type": "text", "text": req.Prompt})
	}
	add := func(kind, role, url string) {
		if url == "" {
			return
		}
		source := map[string]string{"url": url}
		if ark {
			items = append(items, map[string]any{"type": kind + "_url", "role": role, kind + "_url": source})
		} else {
			items = append(items, map[string]any{"type": role, kind: source})
		}
	}
	add("image", "first_frame", opts.ImageURL)
	add("image", "last_frame", opts.EndImageURL)
	for _, url := range opts.ImageURLs {
		add("image", "reference_image", url)
	}
	for _, url := range opts.VideoURLs {
		add("video", "reference_video", url)
	}
	for _, url := range opts.AudioURLs {
		add("audio", "reference_audio", url)
	}
	audio, enhance := "generateAudio", "enhancePrompt"
	if ark {
		body["content"], body["ratio"] = items, opts.AspectRatio
		audio, enhance = "generate_audio", "enhance_prompt"
	} else {
		body["parts"], body["aspectRatio"] = items, opts.AspectRatio
	}
	if opts.GenerateAudio != nil {
		body[audio] = *opts.GenerateAudio
	}
	if opts.EnhancePrompt != nil {
		body[enhance] = *opts.EnhancePrompt
	}
	if opts.Seed != nil {
		body["seed"] = *opts.Seed
	}
	if opts.Resolution != "" {
		body["resolution"] = opts.Resolution
	}
	data, err := common.Marshal(body)
	return bytes.NewReader(data), err
}
