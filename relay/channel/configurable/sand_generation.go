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
	return path == relaycommon.SandGenerationsPath || sandArkEntry(path)
}

func sandArkEntry(path string) bool {
	return path == relaycommon.SandArkTasksPath || path == "/api/v3/contents/generations/tasks"
}

// ValidateSandQueryID compares the exact string receipt before reading any result.
func ValidateSandQueryID(body []byte, id string) error {
	if !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() {
		return fmt.Errorf("invalid Sand generation response")
	}
	count := 0
	matched := false
	gjson.ParseBytes(body).ForEach(func(k, v gjson.Result) bool {
		if k.Str == "id" {
			count++
			matched = v.Type == gjson.String && v.Str == id
		}
		return true
	})
	if id == "" || count != 1 || !matched {
		return fmt.Errorf("Sand generation query ID does not match the receipt")
	}
	return nil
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
func sandLocationGenerationID(resp *http.Response, readTemplate string) string {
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
	path := location.EscapedPath()
	if id, found := strings.CutPrefix(path, collection+"/"); found && validSandGenerationID(id) {
		return id
	}
	prefix, suffix, found := strings.Cut(readTemplate, "{id}")
	if found && strings.HasPrefix(path, prefix) {
		if id, ok := strings.CutSuffix(strings.TrimPrefix(path, prefix), suffix); ok && validSandGenerationID(id) {
			return id
		}
	}
	return ""
}

func sandAcceptedReceipt(resp *http.Response, body []byte, readErr error, numericReceipt bool, readTemplate string) ([]byte, error) {
	var locationID string
	if numericReceipt && resp.StatusCode == http.StatusAccepted {
		locationID = sandLocationGenerationID(resp, readTemplate)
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
				case value.Type != gjson.String || strings.TrimSpace(value.Str) == "" || (numericReceipt && !validSandGenerationID(value.Str)):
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
	if id := task.PrivateData.MagiProfileID; relaycommon.IsSandVideoProfile(id) {
		settings.Protocol = &dto.ChannelProtocolSettings{ProfileID: id}
	}
	if ch.Type != constant.ChannelTypeConfigurable || settings.Protocol == nil || !relaycommon.IsSandVideoProfile(settings.Protocol.ProfileID) {
		return "", fmt.Errorf("original Sand AI channel unavailable")
	}
	if task.PrivateData.Key == "" {
		return "", fmt.Errorf("original Sand AI task key unavailable")
	}
	baseURL := task.VideoBaseURL(ch.GetBaseURL())
	a := &TaskAdaptor{}
	a.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: ch.Type, ChannelSetting: settings, ChannelBaseUrl: baseURL}})
	id := task.GetUpstreamTaskID()
	resp, err := a.fetchTask(ctx, baseURL, task.PrivateData.Key, map[string]any{"task_id": id, "sand_ark": task.PrivateData.SandArk, "sand_query_path": task.PrivateData.SandQueryPath, "sand_account": task.PrivateData.SandAccount}, settings.Proxy)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return "", &service.SandReadRateLimitError{RetryAfter: resp.Header.Get("Retry-After")}
	}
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
	expiryField := "output.urlExpiresAt"
	if task.PrivateData.SandArk {
		expiryField = "content.urlExpiresAt"
	}
	if expires := gjson.GetBytes(body, expiryField); expires.Type == gjson.String {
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
		a.sandArk = sandArkEntry(path)
		if a.sandArk {
			// The Python Ark client serializes its optional arguments as null.
			// Normalize only top-level omissions before validation and forwarding.
			raw, err = normalizeSandArkInput(raw)
			if err != nil {
				return invalid(err)
			}
			c.Set("sand_ark_input", raw)
		}
		req, err = sandNativeTaskRequest(raw, a.sandArk, a.profile.Sand)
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
		a.sandArk = false
		// Native parts require text and cannot designate start or end frames.
		if req.Mode == "image-to-video" || strings.TrimSpace(req.Prompt) == "" {
			a.sandArk = true
		}
	}
	operation := "native"
	if a.sandArk {
		enabled := a.profile.Sand.ArkDefault
		if cfg := a.protocol.Sand; cfg != nil && cfg.ArkEnabled != nil {
			enabled = *cfg.ArkEnabled
		}
		if !enabled {
			return invalid(fmt.Errorf("the selected channel supports Sand native only; frames and requests without a prompt require Ark"))
		}
		operation = "ark"
	}
	a.selectedSubmitPath, err = SandOperationPath(a.protocol, operation+"_create")
	if err != nil {
		return invalid(err)
	}
	queryPath, err := SandOperationPath(a.protocol, operation+"_query")
	if err != nil {
		return invalid(err)
	}
	c.Set("sand_query_path", queryPath)
	c.Set("sand_ark", a.sandArk)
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

func (a *TaskAdaptor) buildSandGenerationBody(c *gin.Context, info *relaycommon.RelayInfo) (io.Reader, error) {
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
		if a.sandArk {
			if raw, ok := c.Get("sand_ark_input"); ok {
				body = raw.([]byte)
			}
		}
		body, err = sjson.SetBytes(body, "model", model)
		if err == nil && !gjson.GetBytes(body, "duration").Exists() {
			body, err = sjson.SetBytes(body, "duration", req.Duration)
		}
		ratio := "aspectRatio"
		if a.sandArk {
			ratio = "ratio"
		}
		if err == nil && a.profile.Sand.DefaultRatio != "" && !gjson.GetBytes(body, ratio).Exists() {
			body, err = sjson.SetBytes(body, ratio, a.profile.Sand.DefaultRatio)
		}
		if err == nil && !a.profile.Sand.Watermark {
			body, err = sjson.DeleteBytes(body, "watermark")
		}
		return sandRequestReader(body, info, err)
	}
	var opts magiOptions
	if err := req.UnmarshalMetadata(&opts); err != nil {
		return nil, err
	}
	if opts.AspectRatio == "" {
		opts.AspectRatio = "16:9"
	}
	ark := a.sandArk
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
	if a.profile.Sand.Watermark && opts.Watermark != nil {
		body["watermark"] = *opts.Watermark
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
	return sandRequestReader(data, info, err)
}
func sandRequestReader(body []byte, info *relaycommon.RelayInfo, err error) (io.Reader, error) {
	if err != nil {
		return nil, err
	}
	var aliases map[string]string
	if info.TaskRelayInfo != nil {
		aliases = info.AssetAliases
	}
	body, err = RewriteSandAssetReferences(body, aliases)
	return bytes.NewReader(body), err
}

// Tasks keep polling their original operation. Clients querying through the
// other protocol still receive its status names, timestamp and media envelope.
func sandPublicQueryBody(task *model.Task, body []byte, sourceArk, publicArk bool) ([]byte, error) {
	if sourceArk == publicArk {
		return sjson.SetBytes(body, "id", task.TaskID)
	}
	root := gjson.ParseBytes(body)
	status := root.Get("status").Str
	result := map[string]any{"id": task.TaskID, "status": status}
	if v := root.Get("error"); v.Exists() {
		result["error"] = v.Value()
	}
	if v := root.Get("usage"); v.Exists() {
		result["usage"] = v.Value()
	}
	if publicArk {
		if status == "processing" {
			result["status"] = "running"
		}
		if status == "canceled" {
			result["status"] = "cancelled"
		}
		result["model"] = task.Properties.OriginModelName
		if created, err := time.Parse(time.RFC3339, root.Get("createdAt").Str); err == nil {
			result["created_at"] = created.Unix()
		} else {
			result["created_at"] = task.CreatedAt
		}
		result["updated_at"] = task.UpdatedAt
		if output := root.Get("output"); output.IsObject() {
			content := map[string]any{"video_url": output.Get("videoUrl").Value()}
			if exp := output.Get("urlExpiresAt"); exp.Exists() {
				content["urlExpiresAt"] = exp.Value()
			}
			result["content"] = content
		}
	} else {
		if status == "running" {
			result["status"] = "processing"
		}
		if status == "cancelled" {
			result["status"] = "canceled"
		}
		if status == "expired" {
			result["status"] = "failed"
		}
		created := task.CreatedAt
		if value := root.Get("created_at"); value.Type == gjson.Number {
			created = value.Int()
		}
		result["createdAt"] = time.Unix(created, 0).UTC().Format(time.RFC3339)
		result["output"] = nil
		if content := root.Get("content"); content.IsObject() {
			result["output"] = map[string]any{"videoUrl": content.Get("video_url").Value(), "urlExpiresAt": content.Get("urlExpiresAt").Value()}
		}
	}
	return common.Marshal(result)
}
