package configurable

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel"
	taskcommon "github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/pkg/errors"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type TaskAdaptor struct {
	taskcommon.BaseBilling
	apiKey             string
	baseURL            string
	profile            *Profile
	protocol           *dto.ChannelProtocolSettings
	sandArk            bool
	sandPublicArk      bool
	selectedSubmitPath string
	selectedFetchResp  *ResponseConfig
	fetchedTaskID      string
}

func ExtractNativeModel(c *gin.Context, profile *Profile) (string, error) {
	if c == nil || profile == nil {
		return "", fmt.Errorf("invalid native profile context")
	}
	var body map[string]any
	if err := common.UnmarshalBodyReusable(c, &body); err != nil {
		return "", err
	}
	mapped, err := buildMappedMap(profile.videoNative().Submit.Request.Fields, body, nil)
	if err != nil {
		return "", err
	}
	modelName, _ := mapped["model"].(string)
	if strings.TrimSpace(modelName) == "" {
		return "", fmt.Errorf("model field is required")
	}
	return modelName, nil
}

func (a *TaskAdaptor) Init(info *relaycommon.RelayInfo) {
	a.apiKey = info.ApiKey
	a.baseURL = info.ChannelBaseUrl
	if info.ChannelMeta != nil {
		a.apiKey = info.ChannelMeta.ApiKey
		a.baseURL = info.ChannelMeta.ChannelBaseUrl
	}
	a.profile = resolveProfile(info)
	if info.ChannelMeta != nil {
		a.protocol = info.ChannelSetting.Protocol
	}
}

func (a *TaskAdaptor) ValidateRequestAndSetAction(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	if a.profile != nil && a.profile.Sand != nil {
		return a.validateSandGeneration(c, info)
	}
	if a.isNativeSubmitRequest(c) {
		req, err := a.parseNativeTaskRequest(c)
		if err != nil {
			return service.TaskErrorWrapperLocal(err, "invalid_request", http.StatusBadRequest)
		}
		if taskErr := relaycommon.ValidateTaskDurationBoundsForRelay(req, info); taskErr != nil {
			return taskErr
		}
		c.Set("task_request", req)
		info.Action = constant.TaskActionGenerate
		if info.OriginModelName == "" {
			info.OriginModelName = req.Model
			info.RequestModelName = req.Model
		}
		if info.ChannelMeta != nil && info.ChannelMeta.UpstreamModelName == "" {
			info.ChannelMeta.UpstreamModelName = req.Model
		}
		a.selectedSubmitPath = a.selectVideoSubmitPath(req, info)
		return nil
	}
	validate := relaycommon.ValidateBasicTaskRequest
	if a.profile != nil && relaycommon.IsSeedanceVideoProfile(a.profile.ID) {
		validate = relaycommon.ValidateSeedanceTaskRequest
	}
	if a.profile != nil && IsYHProfile(a.profile.ID) {
		validate = validateYHVideoTaskRequest
	}
	if a.profile != nil && a.profile.ID == relaycommon.TokenStackProfileID {
		validate = validateTokenStackVideoRequest
	}
	if a.profile != nil && relaycommon.IsMagiVideoProfile(a.profile.ID) {
		validate = validateMagiVideo
	}
	taskErr := validate(c, info, constant.TaskActionGenerate)
	if taskErr != nil {
		return taskErr
	}
	if req, err := relaycommon.GetTaskRequest(c); err == nil {
		a.selectedSubmitPath = a.selectVideoSubmitPath(req, info)
	}
	return nil
}

func (a *TaskAdaptor) BuildRequestURL(info *relaycommon.RelayInfo) (string, error) {
	profile, err := a.requireProfile()
	if err != nil {
		return "", err
	}
	path := profile.videoSubmit().Path
	if strings.TrimSpace(a.selectedSubmitPath) != "" {
		path = a.selectedSubmitPath
	}
	if profile.Sand != nil {
		return SandOperationURL(a.baseURL, path, "")
	}
	if profile.ID == "seedance-yh" {
		return YHURL(a.baseURL, path), nil
	}
	return joinURL(a.baseURL, path), nil
}

func (a *TaskAdaptor) BuildRequestHeader(c *gin.Context, req *http.Request, info *relaycommon.RelayInfo) error {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if strings.TrimSpace(a.apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+a.apiKey)
	}
	if a.profile != nil {
		ApplyConfiguredHeaders(req, a.profile.videoSubmit().Headers, a.apiKey, "")
	}
	return nil
}

func (a *TaskAdaptor) BuildRequestBody(c *gin.Context, info *relaycommon.RelayInfo) (io.Reader, error) {
	profile, err := a.requireProfile()
	if err != nil {
		return nil, err
	}
	if profile.Sand != nil {
		return a.buildSandGenerationBody(c, info)
	}
	if a.isNativeSubmitRequest(c) && profile.videoNative().Submit.Passthrough {
		var body json.RawMessage
		if err := common.UnmarshalBodyReusable(c, &body); err != nil {
			return nil, err
		}
		if info != nil && strings.TrimSpace(info.UpstreamModelName) != "" {
			body, err = sjson.SetBytes(body, "model", info.UpstreamModelName)
			if err != nil {
				return nil, err
			}
		}
		// The access layer also resolves aliases for an independent TgxMaas
		// asset backend paired with a different video profile.
		if profile.ID != "seedance-yh" && (profile.ID == "seedance-tgxmaas" || (info != nil && info.TaskRelayInfo != nil && len(info.AssetAliases) > 0)) {
			body, err = resolveTgxMaasVideoAssets(body, info)
			if err != nil {
				return nil, err
			}
		}
		if profile.ID == "seedance-yh" {
			body, err = buildYHVideoRequest(c, body, info, gjson.GetBytes(body, "prompt").String())
			if err != nil {
				return nil, err
			}
		}
		if profile.ID == relaycommon.TokenStackProfileID {
			return prepareTokenStackVideo(c, info, body)
		}
		return bytes.NewReader(body), nil
	}
	req, err := relaycommon.GetTaskRequest(c)
	if err != nil {
		return nil, err
	}
	body, err := buildMappedBody(profile.videoSubmit().Body.Fields, req, info)
	if err != nil {
		return nil, err
	}
	data, err := common.Marshal(body)
	if err != nil {
		return nil, err
	}
	if profile.ID != "seedance-yh" && (profile.ID == "seedance-tgxmaas" || (info != nil && info.TaskRelayInfo != nil && len(info.AssetAliases) > 0)) {
		data, err = resolveTgxMaasVideoAssets(data, info)
		if err != nil {
			return nil, err
		}
	}
	if profile.ID == "seedance-yh" {
		data, err = mergeYHVideoMetadata(c, req, data)
		if err != nil {
			return nil, err
		}
		data, err = buildYHVideoRequest(c, data, info, req.Prompt)
		if err != nil {
			return nil, err
		}
	}
	if profile.ID == relaycommon.TokenStackProfileID {
		return prepareTokenStackVideo(c, info, data)
	}
	return bytes.NewReader(data), nil
}

func (a *TaskAdaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, requestBody io.Reader) (*http.Response, error) {
	return channel.DoTaskApiRequest(a, c, info, requestBody)
}

func (a *TaskAdaptor) EstimateBilling(c *gin.Context, info *relaycommon.RelayInfo) map[string]float64 {
	if a.profile == nil || len(a.profile.videoBilling().Ratios) == 0 {
		return nil
	}
	req, err := relaycommon.GetTaskRequest(c)
	if err != nil {
		return nil
	}
	reqBytes, err := common.Marshal(req)
	if err != nil {
		return nil
	}
	var source map[string]any
	if err := common.Unmarshal(reqBytes, &source); err != nil {
		return nil
	}
	ratios := make(map[string]float64)
	for _, ratio := range a.profile.videoBilling().Ratios {
		key := strings.TrimSpace(ratio.Key)
		if key == "" {
			continue
		}
		value := ratio.Value
		if ratio.From != "" {
			rawValue := valueFromSource(ratio.From, source, info)
			if isEmptyValue(rawValue) && ratio.FallbackFrom != "" {
				rawValue = valueFromSource(ratio.FallbackFrom, source, info)
			}
			if strings.TrimSpace(ratio.Transform) != "" {
				rawValue, err = applyFieldTransform(ratio.Transform, rawValue, FieldMapping{})
				if err != nil {
					continue
				}
			}
			value = floatValue(rawValue)
		}
		if value == 0 && ratio.Default != 0 {
			value = ratio.Default
		}
		if ratio.OmitZero && value == 0 {
			continue
		}
		ratios[key] = value
	}
	return ratios
}

func (a *TaskAdaptor) DoResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (string, []byte, *dto.TaskError) {
	profile, err := a.requireProfile()
	if err != nil {
		return "", nil, service.TaskErrorWrapper(err, "configurable_profile_error", http.StatusBadRequest)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(resp.Body)
	if profile.Sand != nil {
		readTemplate := ""
		if base, parseErr := url.Parse(a.baseURL); parseErr == nil {
			readTemplate = strings.TrimRight(base.EscapedPath(), "/") + c.GetString("sand_query_path")
		}
		responseBody, err = sandAcceptedReceipt(resp, responseBody, err, !a.sandArk && profile.Sand.NativeReceipt == "positive_int64", readTemplate)
	}
	if err != nil {
		return "", nil, service.TaskErrorWrapper(err, "read_response_body_failed", http.StatusInternalServerError)
	}

	responseConfig := profile.videoSubmit().Response
	if profile.ID == "kling-video" {
		for i := range profile.Resources {
			r := &profile.Resources[i]
			if r.AsyncTask.Enabled && r.Upstream.Path == a.selectedSubmitPath {
				responseConfig = r.AsyncTask.Response
				break
			}
		}
	}
	idValue := gjson.GetBytes(responseBody, responseConfig.TaskIDPath)
	officialID := gjson.GetBytes(responseBody, "upstream_task_id")
	taskID := strings.TrimSpace(idValue.Str)
	if profile.Sand != nil {
		taskID = idValue.Str
	}
	if profile.ID == "kling-video" {
		id, definiteRejection, receiptErr := KlingSubmitReceipt(responseBody, responseConfig.TaskIDPath)
		if receiptErr != nil {
			return id, nil, service.TaskErrorWrapper(receiptErr, "invalid_response", http.StatusBadGateway)
		}
		taskID = id
		if !definiteRejection {
			info.InlineVideoResult = ParseConfiguredTaskInfo(responseConfig, responseBody)
		}
		if definiteRejection {
			c.Set(relaycommon.TaskSubmitAcceptedKey, false)
			return "", nil, service.TaskErrorWrapper(errors.New("Kling rejected task submission"), "task_failed", http.StatusBadRequest)
		}
	}
	if !gjson.ValidBytes(responseBody) || taskID == "" ||
		(officialID.Exists() && (officialID.Type != gjson.String || strings.TrimSpace(officialID.String()) == "")) {
		taskErr := service.TaskErrorWrapper(fmt.Errorf("upstream task ID must be a non-empty string in a valid JSON response"), "invalid_response", http.StatusBadGateway)
		if a.isNativeSubmitRequest(c) && profile.videoNative().Submit.Response.Passthrough {
			taskErr.RawBody = responseBody
		}
		return "", nil, taskErr
	}
	if profile.ID == relaycommon.TokenStackProfileID {
		// Only the creation receipt belongs in the public task record.
		responseBody, err = BuildVolcengineVideoTaskCreateResponse(taskID)
		if err != nil {
			return "", nil, service.TaskErrorWrapper(err, "invalid_response", http.StatusBadGateway)
		}
	}

	if profile.Sand != nil && isSandSubmitPath(c.Request.URL.Path) {
		body, err := common.Marshal(map[string]string{"id": publicTaskID(info)})
		if err != nil {
			return "", nil, service.TaskErrorWrapper(err, "build_native_response_failed", http.StatusInternalServerError)
		}
		c.Set(NativeTaskSubmitResponseKey, body)
	} else if c.GetString(relaycommon.MagiNativeModeKey) != "" && relaycommon.IsMagiVideoProfile(profile.ID) {
		body, err := MagiTaskResponse(&model.Task{TaskID: publicTaskID(info), Status: model.TaskStatusQueued})
		if err != nil {
			return "", nil, service.TaskErrorWrapper(err, "build_native_response_failed", http.StatusInternalServerError)
		}
		c.Set(NativeTaskSubmitResponseKey, body)
	} else if a.isNativeSubmitRequest(c) {
		if isVolcengineVideoTaskSubmitEndpoint(profile.videoNative().Submit.Path) ||
			strings.EqualFold(strings.TrimSpace(profile.videoNative().Submit.ResponseFormat), "volcengine_video_task_create") {
			nativeResponse, err := BuildVolcengineVideoTaskCreateResponse(taskID)
			if err != nil {
				return "", nil, service.TaskErrorWrapper(err, "build_native_response_failed", http.StatusInternalServerError)
			}
			if gjson.GetBytes(responseBody, "id").String() == taskID {
				nativeResponse = responseBody
			}
			c.Set(NativeTaskSubmitResponseKey, nativeResponse)
		} else if strings.EqualFold(strings.TrimSpace(profile.videoNative().Submit.ResponseFormat), "openai_video") {
			ovBody, err := a.buildOpenAIVideoSubmitResponse(profile.videoSubmit().OpenAIResponse, responseBody, info)
			if err != nil {
				return "", nil, service.TaskErrorWrapper(err, "build_native_openai_video_response_failed", http.StatusInternalServerError)
			}
			c.Data(http.StatusOK, "application/json", ovBody)
		} else {
			nativeResponse, err := buildConfiguredResponse(profile.videoNative().Submit.Response, responseBody, info)
			if err != nil {
				return "", nil, service.TaskErrorWrapper(err, "build_native_response_failed", http.StatusInternalServerError)
			}
			c.Data(http.StatusOK, "application/json", nativeResponse)
		}
	} else {
		ovBody, err := a.buildOpenAIVideoSubmitResponse(profile.videoSubmit().OpenAIResponse, responseBody, info)
		if err != nil {
			return "", nil, service.TaskErrorWrapper(err, "build_openai_video_response_failed", http.StatusInternalServerError)
		}
		if relaycommon.IsMagiVideoProfile(profile.ID) || profile.ID == relaycommon.TokenStackProfileID {
			c.Set(NativeTaskSubmitResponseKey, ovBody)
		} else {
			c.Data(http.StatusOK, "application/json", ovBody)
		}
	}
	return taskID, responseBody, nil
}

// NativeTaskSubmitResponseKey defers writing until the controller persists the task.
const NativeTaskSubmitResponseKey = "seedance_native_submit_response"

// BuildVolcengineVideoTaskCreateResponse normalizes wrapped provider creation responses.
func BuildVolcengineVideoTaskCreateResponse(upstreamTaskID string) ([]byte, error) {
	return common.Marshal(map[string]any{
		"id": upstreamTaskID,
	})
}

func (a *TaskAdaptor) buildOpenAIVideoSubmitResponse(config ResponseConfig, responseBody []byte, info *relaycommon.RelayInfo) ([]byte, error) {
	profile, err := a.requireProfile()
	if err != nil {
		return nil, err
	}
	ov := dto.NewOpenAIVideo()
	ov.ID = publicTaskID(info)
	ov.TaskID = publicTaskID(info)
	ov.Model = info.OriginModelName
	ov.CreatedAt = time.Now().Unix()
	if status := mapStatus(profile.videoSubmit().Response.StatusMap, gjson.GetBytes(responseBody, profile.videoSubmit().Response.StatusPath).String()); status != "" {
		ov.Status = model.TaskStatus(status).ToVideoStatus()
	}
	ovBody, err := common.Marshal(ov)
	if err != nil {
		return nil, err
	}
	return applyOpenAIVideoResponseFields(config, ovBody, responseBody, info)
}

func (a *TaskAdaptor) FetchTask(baseUrl, key string, body map[string]any, proxy string) (*http.Response, error) {
	return a.fetchTask(context.Background(), baseUrl, key, body, proxy)
}

func (a *TaskAdaptor) fetchTask(ctx context.Context, baseUrl, key string, body map[string]any, proxy string) (*http.Response, error) {
	profile, err := a.requireProfile()
	if err != nil {
		return nil, err
	}
	taskID, _ := body["task_id"].(string)
	if taskID == "" {
		return nil, fmt.Errorf("invalid task_id")
	}
	a.fetchedTaskID = taskID
	fetch := profile.videoFetch()
	path := fetch.Path
	a.selectedFetchResp = nil
	for _, variant := range fetch.PathVariants {
		if pathVariantMatches(variant, body, nil) {
			path = variant.Path
			a.selectedFetchResp = variant.Response
			break
		}
	}
	url := joinURL(baseUrl, strings.ReplaceAll(path, "{task_id}", taskID))
	if profile.Sand != nil {
		a.sandArk, _ = body["sand_ark"].(bool)
		a.sandPublicArk, _ = body["sand_public_ark"].(bool)
		path, _ = body["sand_query_path"].(string)
		if path == "" {
			operation := "native_query"
			if ark, _ := body["sand_ark"].(bool); ark {
				operation = "ark_query"
			}
			path, err = SandOperationPath(a.protocol, operation)
			if err != nil {
				return nil, err
			}
		}
		url, err = SandOperationURL(baseUrl, path, taskID)
		if err != nil {
			return nil, err
		}
	}
	if profile.ID == "seedance-yh" {
		url = YHURL(baseUrl, strings.ReplaceAll(path, "{task_id}", taskID))
	}
	method := strings.ToUpper(strings.TrimSpace(fetch.Method))
	if method == "" {
		method = http.MethodGet
	}
	var requestBody io.Reader
	if method != http.MethodGet {
		payload := map[string]any{"task_id": taskID}
		payloadBytes, err := common.Marshal(payload)
		if err != nil {
			return nil, err
		}
		requestBody = bytes.NewReader(payloadBytes)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, requestBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if requestBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if strings.TrimSpace(key) != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	ApplyConfiguredHeaders(req, profile.videoFetch().Headers, key, taskID)
	client, err := service.GetHttpClientWithProxy(proxy)
	if err != nil {
		return nil, fmt.Errorf("new proxy http client failed: %w", err)
	}
	if client == nil {
		client = http.DefaultClient
	}
	if profile.Sand != nil {
		account, _ := body["sand_account"].(string)
		if account == "" {
			account = model.SandChannelAccount(a.protocol, key)
		}
		operation := service.SandGenerationQuery
		if a.sandArk {
			operation = service.SandArkQuery
		}
		return service.DoSandRead(service.WithoutRedirects(client), req, profile.ID, account, operation)
	}
	return service.WithoutRedirects(client).Do(req)
}

func (a *TaskAdaptor) ParseTaskResult(respBody []byte) (*relaycommon.TaskInfo, error) {
	profile, err := a.requireProfile()
	if err != nil {
		return nil, err
	}
	if IsYHProfile(profile.ID) {
		if err := validateYHVideoTaskResult(respBody); err != nil {
			return nil, err
		}
	}
	resp := a.fetchResponseConfig()
	if profile.ID == "kling-video" && a.fetchedTaskID != "" {
		if err := relaycommon.ValidateKlingQueryReceipt(respBody, a.fetchedTaskID, resp.TaskIDPath == "data.0.id"); err != nil {
			return nil, err
		}
	}
	result := ParseConfiguredTaskInfo(resp, respBody)
	if profile.Sand != nil {
		result.TaskID = gjson.GetBytes(respBody, "id").Str
		field := "output.videoUrl"
		if a.sandArk {
			field = "content.video_url"
		}
		result.Url = gjson.GetBytes(respBody, field).Str
	}
	if profile.ID == "seedance-yh" && result.Status != model.TaskStatusFailure {
		result.Reason = ""
	}
	if relaycommon.IsSeedanceVideoProfile(profile.ID) {
		result.TaskID = firstJSONString(respBody, configuredTaskIDPath(resp, respBody))
		result.Status = mapStatus(resp.StatusMap, firstJSONString(respBody, configuredTaskStatusPath(resp, respBody)))
	}
	if profile.ID == relaycommon.TokenStackProfileID {
		return parseTokenStackResult(respBody, result)
	}
	return result, nil
}

func (a *TaskAdaptor) fetchResponseConfig() ResponseConfig {
	if a.selectedFetchResp != nil {
		return *a.selectedFetchResp
	}
	return a.profile.videoFetch().Response
}

func (a *TaskAdaptor) ValidateTaskStatus(body []byte) error {
	if _, err := a.requireProfile(); err != nil {
		return err
	}
	resp := a.fetchResponseConfig()
	path := configuredTaskStatusPath(resp, body)
	if err := relaycommon.ValidateSeedanceTaskStatus(body, path); err != nil {
		return err
	}
	switch mapStatus(resp.StatusMap, firstJSONString(body, path)) {
	case model.TaskStatusSubmitted, model.TaskStatusQueued, model.TaskStatusInProgress, model.TaskStatusSuccess, model.TaskStatusFailure:
		return nil
	default:
		return fmt.Errorf("invalid configured Seedance task status")
	}
}

func (a *TaskAdaptor) ValidateTaskIdentity(body []byte, info *relaycommon.TaskInfo, upstreamID, officialID string) error {
	if _, err := a.requireProfile(); err != nil {
		return err
	}
	if a.profile.Sand != nil {
		return ValidateSandQueryID(body, upstreamID)
	}
	if a.profile.ID == relaycommon.TokenStackProfileID {
		if info == nil || officialID != "" && info.OfficialTaskID != officialID {
			return fmt.Errorf("upstream returned a different official task ID")
		}
		return relaycommon.ValidateSeedanceTaskIdentity(body, info, upstreamID, "", "platform_task_id")
	}
	return relaycommon.ValidateSeedanceTaskIdentity(body, info, upstreamID, officialID, configuredTaskIDPath(a.fetchResponseConfig(), body))
}

// Fall back when the response uses another envelope, such as flat Ark JSON.
// Once a task envelope exists, missing or malformed fields in it must not be
// hidden by an outer request status or an ID from another layer.
func firstPresentTaskPath(body []byte, paths ...string) string {
	for _, path := range paths {
		if path != "" && gjson.GetBytes(body, path).Exists() {
			return path
		}
		if dot := strings.LastIndex(path, "."); dot > 0 && gjson.GetBytes(body, path[:dot]).Exists() {
			return path
		}
	}
	return paths[len(paths)-1]
}

func configuredTaskStatusPath(resp ResponseConfig, body []byte) string {
	return firstPresentTaskPath(body, resp.StatusPath, "status", "task.status", "data.status")
}

func configuredTaskIDPath(resp ResponseConfig, body []byte) string {
	return firstPresentTaskPath(body, resp.TaskIDPath, "id", "task.id", "data.task_id")
}

func ParseConfiguredTaskInfo(resp ResponseConfig, respBody []byte) *relaycommon.TaskInfo {
	status := mapStatus(resp.StatusMap, firstJSONString(respBody,
		resp.StatusPath,
		"status",
		"task.status",
		"data.status",
	))
	info := &relaycommon.TaskInfo{
		TaskID: firstJSONString(respBody,
			resp.TaskIDPath,
			"id",
			"task.id",
			"data.task_id",
		),
		Status:          status,
		BillingResponse: respBody,
		Reason:          configuredTaskFailureReason(resp, respBody),
		Url:             firstJSONString(respBody, resp.ResultURLPath, "content.video_url", "data.result_url"),
		Progress:        progressString(gjson.GetBytes(respBody, resp.ProgressPath)),
	}
	if totalTokens, found := firstTaskTokenCount(respBody,
		resp.TotalTokensPath,
		"usage.total_tokens",
		"task.usage.total_tokens",
		"task.metadata.usage.total_tokens",
		"data.usage.total_tokens",
		"data.task.metadata.usage.total_tokens",
		"data.data.task.usage.total_tokens",
		"data.data.task.metadata.usage.total_tokens",
	); found {
		info.TokenUsageReported = true
		info.TotalTokens = totalTokens
	}
	if completionTokens, found := firstTaskTokenCount(respBody,
		resp.CompletionTokensPath,
		"usage.completion_tokens",
		"task.usage.completion_tokens",
		"task.metadata.usage.completion_tokens",
		"data.usage.completion_tokens",
		"data.task.metadata.usage.completion_tokens",
		"data.data.task.usage.completion_tokens",
		"data.data.task.metadata.usage.completion_tokens",
	); found {
		info.TokenUsageReported = true
		info.CompletionTokens = completionTokens
		if info.TotalTokens == 0 {
			info.TotalTokens = completionTokens
		}
	}
	if info.Progress == "" {
		switch model.TaskStatus(status) {
		case model.TaskStatusSuccess, model.TaskStatusFailure:
			info.Progress = "100%"
		case model.TaskStatusInProgress:
			info.Progress = "30%"
		case model.TaskStatusQueued, model.TaskStatusSubmitted:
			info.Progress = "10%"
		}
	}
	return info
}

func configuredTaskFailureReason(resp ResponseConfig, respBody []byte) string {
	if reason := firstJSONString(respBody, resp.ReasonPath); reason != "" {
		return reason
	}
	return firstJSONString(respBody, commonVideoFailureReasonPaths...)
}

func (a *TaskAdaptor) ConvertToOpenAIVideo(originTask *model.Task) ([]byte, error) {
	profile := profileForTask(originTask)
	video := dto.NewOpenAIVideo()
	video.ID = originTask.TaskID
	video.Model = originTask.Properties.OriginModelName
	video.Status = configurableVideoStatus(originTask.Status)
	if profile != nil && (relaycommon.IsSeedanceVideoProfile(profile.ID) || profile.Sand != nil) && originTask.Status == model.TaskStatusNotStart {
		video.Status = dto.VideoStatusQueued
	}
	video.SetProgressStr(originTask.Progress)
	video.CreatedAt = originTask.CreatedAt
	if originTask.Status == model.TaskStatusSuccess || originTask.Status == model.TaskStatusFailure {
		video.CompletedAt = originTask.UpdatedAt
	}
	resultURL := firstJSONString(originTask.Data, commonVideoResultURLPaths...)
	if resultURL == "" {
		resultURL = originTask.GetResultURL()
	}
	if resultURL != "" {
		video.SetMetadata("url", resultURL)
	}
	if profile != nil && relaycommon.IsSeedanceVideoProfile(profile.ID) {
		for key, value := range relaycommon.SeedanceVideoMetadata(originTask.Data) {
			video.SetMetadata(key, value)
		}
	}
	if originTask.Status == model.TaskStatusFailure {
		reason := firstJSONString(originTask.Data, commonVideoFailureReasonPaths...)
		if reason == "" {
			reason = originTask.FailReason
		}
		video.Error = &dto.OpenAIVideoError{Message: reason, Code: "failed"}
	}
	body, err := common.Marshal(video)
	if err != nil {
		return nil, err
	}
	if profile == nil {
		return body, nil
	}
	return applyOpenAIVideoResponseFields(profile.videoFetch().OpenAIResponse, body, originTask.Data, &relaycommon.RelayInfo{
		OriginModelName: originTask.Properties.OriginModelName,
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: originTask.Properties.UpstreamModelName,
		},
		TaskRelayInfo: &relaycommon.TaskRelayInfo{
			PublicTaskID: originTask.TaskID,
		},
	})
}

func configurableVideoStatus(status model.TaskStatus) string {
	if status == model.TaskStatusNotStart {
		return string(model.TaskStatusNotStart)
	}
	return status.ToVideoStatus()
}

var commonVideoResultURLPaths = []string{
	"content.video_url",
	"outputs.0",
	"task.content.video_url",
	"task.outputs.0",
	"task.metadata.content.video_url",
	"video.url",
	"video_url",
	"url",
	"output.video_url",
	"output.videoUrl",
	"output.url",
	"output.video.url",
	"output.results.0.url",
	"output.videos.0.url",
	"data.video_url",
	"data.result_url",
	"data.url",
	"data.video.url",
	"data.result.url",
	"data.results.0.url",
	"data.videos.0.url",
	"data.task_result.videos.0.url",
	"data.data.task.outputs.0",
	"data.data.task.metadata.content.video_url",
	"result.video_url",
	"result.url",
	"result.video.url",
	"result.videos.0.url",
}

var commonVideoFailureReasonPaths = []string{
	"task.metadata.error.message",
	"task.error.message",
	"task.error",
	"error.message",
	"error",
	"output.message",
	"output.error.message",
	"data.message",
	"data.fail_reason",
	"data.error.message",
	"data.data.task.metadata.error.message",
	"data.data.task.error.message",
	"data.data.task.error",
	"result.message",
	"message",
}

func firstJSONString(data []byte, paths ...string) string {
	for _, path := range paths {
		result := gjson.GetBytes(data, path)
		if !result.Exists() || result.Type != gjson.String {
			continue
		}
		if value := strings.TrimSpace(result.String()); value != "" {
			return value
		}
	}
	return ""
}

func firstTaskTokenCount(data []byte, paths ...string) (int, bool) {
	hasZero := false
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		v := gjson.GetBytes(data, path)
		if v.Type != gjson.Number && v.Type != gjson.String {
			continue
		}
		if count, err := strconv.Atoi(v.String()); err == nil {
			if count > 0 {
				return count, true
			}
			hasZero = hasZero || count == 0
		}
	}
	return 0, hasZero
}

func profileForTask(task *model.Task) *Profile {
	if task == nil || task.ChannelId <= 0 {
		return nil
	}
	if id := task.PrivateData.MagiProfileID; relaycommon.IsSandVideoProfile(id) {
		p, _ := GetProfile(id)
		return p
	}
	channelModel, err := model.RequirePlatformChannel(model.CacheGetChannel(task.ChannelId))
	if err != nil || channelModel == nil || channelModel.Type != constant.ChannelTypeConfigurable {
		return nil
	}
	setting := channelModel.GetSetting()
	if setting.Protocol == nil || strings.TrimSpace(setting.Protocol.ProfileID) == "" {
		return nil
	}
	profile, ok := GetProfile(setting.Protocol.ProfileID)
	if !ok {
		return nil
	}
	return profile
}

func (a *TaskAdaptor) ConvertToNativeFetchResponse(originTask *model.Task, upstream []byte) ([]byte, error) {
	profile, err := a.requireProfile()
	if err != nil {
		return nil, err
	}
	if profile.Sand != nil {
		if ValidateSandQueryID(upstream, originTask.GetUpstreamTaskID()) != nil {
			return nil, fmt.Errorf("invalid Sand AI generation response")
		}
		return sandPublicQueryBody(originTask, upstream, a.sandArk, a.sandPublicArk)
	}
	if profile.ID == "seedance-yh" {
		return BuildYHVideoTaskResponse(originTask, upstream)
	}
	if isVolcengineVideoTaskFetchEndpoint(profile.videoNative().Fetch.Path) {
		return buildVolcengineVideoTaskResponse(originTask, upstream, configuredTaskStatusPath(a.fetchResponseConfig(), upstream))
	}
	responseFormat := strings.ToLower(strings.TrimSpace(profile.videoNative().Fetch.ResponseFormat))
	if responseFormat == "volcengine_video_task" {
		return buildVolcengineVideoTaskResponse(originTask, upstream, configuredTaskStatusPath(a.fetchResponseConfig(), upstream))
	}
	return buildConfiguredResponse(profile.videoNative().Fetch.Response, upstream, &relaycommon.RelayInfo{
		TaskRelayInfo: &relaycommon.TaskRelayInfo{
			PublicTaskID: originTask.TaskID,
		},
	})
}

// BuildVolcengineVideoTaskResponse normalizes all supported upstream task
// envelopes to the official Ark query response shape.
func BuildVolcengineVideoTaskResponse(task *model.Task, upstream []byte) ([]byte, error) {
	return buildVolcengineVideoTaskResponse(task, upstream)
}

func isVolcengineVideoTaskSubmitEndpoint(path string) bool {
	return strings.TrimSuffix(strings.TrimSpace(path), "/") == "/api/v3/contents/generations/tasks"
}

func isVolcengineVideoTaskFetchEndpoint(path string) bool {
	return strings.TrimSuffix(strings.TrimSpace(path), "/") == "/api/v3/contents/generations/tasks/{task_id}"
}

func buildVolcengineVideoTaskResponse(task *model.Task, upstream []byte, statusPaths ...string) ([]byte, error) {
	if task == nil {
		return nil, fmt.Errorf("task is required")
	}

	statusPath := ""
	if len(statusPaths) > 0 {
		statusPath = statusPaths[0]
	}
	// Official flat Ark responses are already the public protocol. Preserve
	// raw values (including large numbers), unknown fields, and absent usage.
	if (statusPath == "" || statusPath == "status") && gjson.ValidBytes(upstream) && gjson.GetBytes(upstream, "id").Type == gjson.String {
		switch gjson.GetBytes(upstream, "status").String() {
		case "queued", "running", "succeeded", "failed", "cancelled", "expired":
			return sjson.SetBytes(upstream, "id", task.GetNativeTaskID())
		}
	}
	response := map[string]any{
		"id":    task.GetNativeTaskID(),
		"error": nil,
	}

	modelName := strings.TrimSpace(task.Properties.OriginModelName)
	if modelName == "" {
		modelName = firstJSONString(upstream, "model", "task.model", "data.model")
	}
	if modelName == "" {
		modelName = strings.TrimSpace(task.Properties.UpstreamModelName)
	}
	// model is required by the official task schema. Keep the public model
	// name instead of exposing an upstream provider alias.
	response["model"] = modelName

	upstreamStatus := firstJSONString(upstream, "status", "task.status", "data.status")
	if statusPath != "" {
		upstreamStatus = firstJSONString(upstream, statusPath)
	}
	publicStatus := volcengineVideoTaskStatus(upstreamStatus, task.Status)
	response["status"] = publicStatus

	createdAt := task.CreatedAt
	if createdAt == 0 {
		createdAt = task.SubmitTime
	}
	if createdAt == 0 {
		createdAt, _ = firstJSONUnixTime(upstream,
			"created_at",
			"task.created_at",
			"task.metadata.created_at",
			"data.created_at",
			"data.data.task.created_at",
			"data.data.task.metadata.created_at",
		)
	}
	if createdAt > 0 {
		response["created_at"] = createdAt
	}

	updatedAt, _ := firstJSONUnixTime(upstream,
		"updated_at",
		"completed_at",
		"task.updated_at",
		"task.metadata.updated_at",
		"task.completed_at",
		"data.updated_at",
		"data.data.task.updated_at",
		"data.data.task.metadata.updated_at",
		"data.data.task.completed_at",
	)
	if updatedAt == 0 {
		updatedAt = task.UpdatedAt
	}
	if updatedAt == 0 {
		updatedAt = task.FinishTime
	}
	if updatedAt == 0 {
		updatedAt = createdAt
	}
	if updatedAt > 0 {
		response["updated_at"] = updatedAt
	}

	content := map[string]any{}
	videoURL := firstJSONString(upstream, commonVideoResultURLPaths...)
	if videoURL == "" {
		videoURL = task.GetResultURL()
	}
	if videoURL != "" {
		content["video_url"] = videoURL
	}
	if lastFrameURL := firstJSONString(upstream,
		"content.last_frame_url",
		"last_frame_url",
		"task.content.last_frame_url",
		"task.last_frame_url",
		"task.metadata.content.last_frame_url",
		"task.metadata.last_frame_url",
		"data.data.task.last_frame_url",
		"data.data.task.metadata.content.last_frame_url",
		"data.data.task.metadata.last_frame_url",
	); lastFrameURL != "" {
		content["last_frame_url"] = lastFrameURL
	}
	if len(content) > 0 && publicStatus == "succeeded" {
		response["content"] = content
	}

	for _, path := range []string{"usage", "task.usage", "task.metadata.usage", "data.usage", "data.data.task.usage", "data.data.task.metadata.usage"} {
		usage := gjson.GetBytes(upstream, path)
		if !usage.Exists() || usage.Type == gjson.Null {
			continue
		}
		// Preserve all numeric values and unknown nested fields verbatim. Only
		// legacy string-encoded known counts need normalization.
		raw := []byte(usage.Raw)
		if usage.IsObject() {
			for _, name := range []string{"completion_tokens", "total_tokens"} {
				if value := usage.Get(name); value.Type == gjson.String {
					if count, err := strconv.ParseInt(value.String(), 10, 64); err == nil {
						updated, err := sjson.SetBytes(raw, name, count)
						if err != nil {
							return nil, err
						}
						raw = updated
					}
				}
			}
		}
		response["usage"] = json.RawMessage(raw)
		break
	}

	stringFields := []struct {
		name  string
		paths []string
	}{
		{name: "resolution", paths: configurableVideoTaskFieldPaths("resolution")},
		{name: "output_format", paths: configurableVideoTaskFieldPaths("output_format")},
		{name: "ratio", paths: configurableVideoTaskFieldPaths("ratio")},
		{name: "draft_task_id", paths: configurableVideoTaskFieldPaths("draft_task_id")},
		{name: "service_tier", paths: configurableVideoTaskFieldPaths("service_tier")},
		{name: "safety_identifier", paths: configurableVideoTaskFieldPaths("safety_identifier")},
	}
	for _, field := range stringFields {
		if value, ok := firstJSONScalarString(upstream, field.paths...); ok {
			response[field.name] = value
		}
	}

	integerFields := []struct {
		name  string
		paths []string
	}{
		{name: "seed", paths: configurableVideoTaskFieldPaths("seed")},
		{name: "framespersecond", paths: configurableVideoTaskFieldPaths("framespersecond")},
		{name: "execution_expires_after", paths: configurableVideoTaskFieldPaths("execution_expires_after")},
	}
	for _, field := range integerFields {
		if value, ok := firstJSONInt64(upstream, field.paths...); ok {
			response[field.name] = value
		}
	}

	// Volcengine returns exactly one of frames and duration. Frames takes
	// precedence because its presence means the create request used frames.
	if frames, ok := firstJSONInt64(upstream, configurableVideoTaskFieldPaths("frames")...); ok {
		response["frames"] = frames
	} else if duration, ok := firstJSONInt64(upstream, configurableVideoTaskFieldPaths(
		"duration",
		"duration_seconds",
		"task.duration_seconds",
		"data.data.task.duration_seconds",
	)...); ok {
		response["duration"] = duration
	}

	booleanFields := []struct {
		name  string
		paths []string
	}{
		{name: "generate_audio", paths: configurableVideoTaskFieldPaths("generate_audio")},
		{name: "draft", paths: configurableVideoTaskFieldPaths("draft")},
	}
	for _, field := range booleanFields {
		if value, ok := firstJSONBool(upstream, field.paths...); ok {
			response[field.name] = value
		}
	}

	if tools, ok := firstJSONArrayValue(upstream, configurableVideoTaskFieldPaths("tools")...); ok {
		response["tools"] = tools
	}

	if publicStatus == "failed" || publicStatus == "expired" || publicStatus == "cancelled" {
		errorCode := firstJSONString(upstream,
			"error.code",
			"task.error.code",
			"task.metadata.error.code",
			"data.error.code",
			"data.data.task.error.code",
			"data.data.task.metadata.error.code",
		)
		errorMessage := configuredTaskFailureReason(ResponseConfig{}, upstream)
		if errorMessage == "" && publicStatus == "failed" {
			errorMessage = strings.TrimSpace(task.FailReason)
		}
		// Preserve provider errors on expired/cancelled tasks as well. Only
		// synthesize an error for failed tasks when no provider detail exists.
		if publicStatus == "failed" || errorCode != "" || errorMessage != "" {
			if errorCode == "" {
				errorCode = "TaskFailed"
			}
			if errorMessage == "" {
				errorMessage = "Task " + publicStatus
			}
			response["error"] = map[string]any{
				"code":    errorCode,
				"message": errorMessage,
			}
		}
	}

	return common.Marshal(response)
}

func volcengineVideoTaskStatus(upstreamStatus string, taskStatus model.TaskStatus) string {
	switch strings.ToLower(strings.TrimSpace(upstreamStatus)) {
	case "queued", "preparing", "pending", "submitted", "not_start":
		return "queued"
	case "running", "processing", "in_progress":
		return "running"
	case "succeeded", "success", "completed":
		return "succeeded"
	case "failed", "failure", "error":
		return "failed"
	case "cancelled", "canceled":
		return "cancelled"
	case "expired":
		return "expired"
	}

	switch taskStatus {
	case model.TaskStatusQueued, model.TaskStatusSubmitted, model.TaskStatusNotStart:
		return "queued"
	case model.TaskStatusInProgress:
		return "running"
	case model.TaskStatusSuccess:
		return "succeeded"
	case model.TaskStatusFailure:
		return "failed"
	default:
		return "queued"
	}
}

func firstJSONValue(data []byte, paths ...string) (any, bool) {
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		result := gjson.GetBytes(data, path)
		if !result.Exists() || result.Type == gjson.Null {
			continue
		}
		return result.Value(), true
	}
	return nil, false
}

func firstJSONScalarString(data []byte, paths ...string) (string, bool) {
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		result := gjson.GetBytes(data, path)
		if !result.Exists() || result.Type == gjson.Null {
			continue
		}
		if result.Type == gjson.String || result.Type == gjson.Number {
			return result.String(), true
		}
	}
	return "", false
}

func firstJSONInt64(data []byte, paths ...string) (int64, bool) {
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		result := gjson.GetBytes(data, path)
		if !result.Exists() || result.Type == gjson.Null {
			continue
		}
		if result.Type == gjson.Number {
			return result.Int(), true
		}
		if result.Type == gjson.String {
			if value, err := strconv.ParseInt(strings.TrimSpace(result.String()), 10, 64); err == nil {
				return value, true
			}
		}
	}
	return 0, false
}

func firstJSONBool(data []byte, paths ...string) (bool, bool) {
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		result := gjson.GetBytes(data, path)
		if !result.Exists() || result.Type == gjson.Null {
			continue
		}
		if result.Type == gjson.True || result.Type == gjson.False {
			return result.Bool(), true
		}
		if result.Type == gjson.String {
			if value, err := strconv.ParseBool(strings.TrimSpace(result.String())); err == nil {
				return value, true
			}
		}
	}
	return false, false
}

func firstJSONArrayValue(data []byte, paths ...string) ([]any, bool) {
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		result := gjson.GetBytes(data, path)
		if !result.Exists() || result.Type == gjson.Null {
			continue
		}
		if result.IsArray() {
			values, ok := result.Value().([]any)
			return values, ok
		}
		if result.IsObject() {
			return []any{result.Value()}, true
		}
	}
	return nil, false
}

func configurableVideoTaskFieldPaths(field string, extraPaths ...string) []string {
	paths := []string{
		field,
		"task." + field,
		"task.metadata." + field,
		"data." + field,
		"data.data.task." + field,
		"data.data.task.metadata." + field,
	}
	return append(paths, extraPaths...)
}

func firstJSONUnixTime(data []byte, paths ...string) (int64, bool) {
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		result := gjson.GetBytes(data, path)
		if !result.Exists() || result.Type == gjson.Null {
			continue
		}
		if result.Type == gjson.Number {
			return result.Int(), true
		}
		value := strings.TrimSpace(result.String())
		if value == "" {
			continue
		}
		if unixTime, err := strconv.ParseInt(value, 10, 64); err == nil {
			return unixTime, true
		}
		if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
			return parsed.Unix(), true
		}
	}
	return 0, false
}

func (a *TaskAdaptor) GetModelList() []string {
	return nil
}

func (a *TaskAdaptor) GetChannelName() string {
	if a.profile != nil && a.profile.Name != "" {
		return a.profile.Name
	}
	return "Configurable"
}

func (a *TaskAdaptor) requireProfile() (*Profile, error) {
	if a.profile == nil {
		return nil, fmt.Errorf("configurable protocol profile not found")
	}
	return a.profile, nil
}

func (a *TaskAdaptor) selectVideoSubmitPath(req relaycommon.TaskSubmitReq, info *relaycommon.RelayInfo) string {
	if a.profile == nil {
		return ""
	}
	source, err := taskRequestSource(req)
	if err != nil {
		return ""
	}
	path := selectEndpointPath(a.profile.videoSubmit(), source, info)
	if a.profile.ID == "kling-video" {
		for i := range a.profile.Resources {
			r := &a.profile.Resources[i]
			if r.AsyncTask.Enabled && r.Upstream.Path == path {
				info.Action = r.AsyncTask.Action
				break
			}
		}
	}
	return path
}

func taskRequestSource(req relaycommon.TaskSubmitReq) (map[string]any, error) {
	data, err := common.Marshal(req)
	if err != nil {
		return nil, err
	}
	var source map[string]any
	if err := common.Unmarshal(data, &source); err != nil {
		return nil, err
	}
	return source, nil
}

func resolveProfile(info *relaycommon.RelayInfo) *Profile {
	profileID := "generic-video-json"
	if info != nil && info.ChannelMeta != nil && info.ChannelMeta.ChannelSetting.Protocol != nil {
		if configured := strings.TrimSpace(info.ChannelMeta.ChannelSetting.Protocol.ProfileID); configured != "" {
			profileID = configured
		}
	}
	profile, ok := GetProfile(profileID)
	if !ok {
		return nil
	}
	return profile
}

func (a *TaskAdaptor) isNativeSubmitRequest(c *gin.Context) bool {
	return a.profile != nil &&
		c != nil &&
		c.Request != nil &&
		nativeEndpointMatches(a.profile.videoNative().Submit, c.Request.Method, c.Request.URL.Path)
}

func nativeEndpointMatches(endpoint NativeEndpointConfig, method, path string) bool {
	return strings.EqualFold(strings.TrimSpace(endpoint.Method), strings.TrimSpace(method)) &&
		nativePathMatches(endpoint.Path, path)
}

func (a *TaskAdaptor) parseNativeTaskRequest(c *gin.Context) (relaycommon.TaskSubmitReq, error) {
	if a.profile == nil {
		return relaycommon.TaskSubmitReq{}, fmt.Errorf("configurable protocol profile not found")
	}
	var body map[string]any
	if err := common.UnmarshalBodyReusable(c, &body); err != nil {
		return relaycommon.TaskSubmitReq{}, err
	}
	mapped, err := buildMappedMap(a.profile.videoNative().Submit.Request.Fields, body, nil)
	if err != nil {
		return relaycommon.TaskSubmitReq{}, err
	}
	data, err := common.Marshal(mapped)
	if err != nil {
		return relaycommon.TaskSubmitReq{}, err
	}
	var req relaycommon.TaskSubmitReq
	if err := common.Unmarshal(data, &req); err != nil {
		return relaycommon.TaskSubmitReq{}, err
	}
	if relaycommon.IsSeedanceVideoProfile(a.profile.ID) {
		if !relaycommon.HasSeedanceInput(req) {
			return relaycommon.TaskSubmitReq{}, fmt.Errorf("prompt or media is required")
		}
	} else if strings.TrimSpace(req.Prompt) == "" && !req.HasImage() && strings.TrimSpace(req.Image) == "" && strings.TrimSpace(req.InputReference) == "" {
		return relaycommon.TaskSubmitReq{}, fmt.Errorf("prompt or media is required")
	}
	if req.Metadata == nil {
		req.Metadata = map[string]interface{}{}
	}
	return req, nil
}

func buildMappedBody(fields []FieldMapping, req relaycommon.TaskSubmitReq, info *relaycommon.RelayInfo) (map[string]any, error) {
	var source map[string]any
	reqBytes, err := common.Marshal(req)
	if err != nil {
		return nil, err
	}
	if err := common.Unmarshal(reqBytes, &source); err != nil {
		return nil, err
	}
	return buildMappedMap(fields, source, info)
}

func buildMappedMap(fields []FieldMapping, source map[string]any, info *relaycommon.RelayInfo) (map[string]any, error) {
	result := "{}"
	for _, field := range fields {
		if !fieldMatches(field, source, info) {
			continue
		}
		value := field.Value
		if field.From != "" {
			value = valueFromSource(field.From, source, info)
		}
		value = firstFallbackValue(value, field, func(path string) any {
			return valueFromSource(path, source, info)
		})
		var err error
		value, err = applyFieldTransform(field.Transform, value, field)
		if err != nil {
			return nil, errors.Wrapf(err, "transform field %s", field.To)
		}
		value = applyFieldValueMap(value, field)
		if field.OmitNull && value == nil {
			continue
		}
		if field.OmitEmpty && isEmptyValue(value) {
			continue
		}
		if field.Append {
			result, err = appendJSONValue(result, field.To, value)
		} else {
			result, err = sjson.Set(result, field.To, value)
		}
		if err != nil {
			return nil, errors.Wrapf(err, "set field %s", field.To)
		}
	}
	var body map[string]any
	if err := common.Unmarshal([]byte(result), &body); err != nil {
		return nil, err
	}
	return body, nil
}

func BuildMappedMap(fields []FieldMapping, source map[string]any, info *relaycommon.RelayInfo) (map[string]any, error) {
	return buildMappedMap(fields, source, info)
}

func appendJSONValue(jsonText string, path string, value any) (string, error) {
	if isEmptyValue(value) {
		return jsonText, nil
	}
	existing := gjson.Get(jsonText, path)
	var values []any
	if existing.Exists() {
		if existing.IsArray() {
			values = existing.Value().([]any)
		} else {
			values = append(values, existing.Value())
		}
	}
	switch v := value.(type) {
	case []map[string]string:
		for _, item := range v {
			values = append(values, item)
		}
	case []map[string]any:
		for _, item := range v {
			values = append(values, item)
		}
	case []any:
		values = append(values, v...)
	default:
		values = append(values, value)
	}
	return sjson.Set(jsonText, path, values)
}

func valueFromSource(path string, request map[string]any, info *relaycommon.RelayInfo) any {
	switch path {
	case "upstream_model":
		if info != nil && info.ChannelMeta != nil && info.ChannelMeta.UpstreamModelName != "" {
			return info.ChannelMeta.UpstreamModelName
		}
		if info != nil {
			return info.OriginModelName
		}
		return ""
	case "origin_model":
		if info != nil {
			return info.OriginModelName
		}
		return ""
	}
	if strings.HasPrefix(path, "request.") {
		path = strings.TrimPrefix(path, "request.")
	}
	if strings.HasPrefix(path, "body.") {
		path = strings.TrimPrefix(path, "body.")
	}
	data, _ := common.Marshal(request)
	value := gjson.GetBytes(data, path)
	if !value.Exists() {
		return nil
	}
	return value.Value()
}

func fieldMatches(field FieldMapping, source map[string]any, info *relaycommon.RelayInfo) bool {
	for _, condition := range field.Conditions {
		if !pathConditionMatches(condition, source, info) {
			return false
		}
	}
	if strings.TrimSpace(field.WhenModelContains) == "" {
		return true
	}
	modelName := strings.ToLower(resolveSourceModel(source, info))
	return strings.Contains(modelName, strings.ToLower(strings.TrimSpace(field.WhenModelContains)))
}

func resolveSourceModel(source map[string]any, info *relaycommon.RelayInfo) string {
	if info != nil && info.ChannelMeta != nil && info.ChannelMeta.UpstreamModelName != "" {
		return info.ChannelMeta.UpstreamModelName
	}
	if info != nil && info.OriginModelName != "" {
		return info.OriginModelName
	}
	if source != nil {
		if modelName, ok := source["model"].(string); ok {
			return modelName
		}
	}
	return ""
}

func applyFieldTransform(transform string, value any, field FieldMapping) (any, error) {
	switch strings.TrimSpace(transform) {
	case "":
		return value, nil
	case "to_int":
		return toIntValue(value)
	case "seedance_billing_duration":
		duration, err := toIntValue(value)
		if err != nil || duration == nil {
			return duration, err
		}
		if floatValue(duration) == -1 {
			// The input video's duration is only known upstream. Reserve the
			// supported maximum; tiered billing settles reported actual usage.
			return relaycommon.MaxSeedanceTaskDurationSeconds, nil
		}
		return duration, nil
	case "wan3_billing_duration":
		duration, err := toIntValue(value)
		if err != nil || duration == nil {
			return 5, nil
		}
		seconds := int(floatValue(duration))
		if seconds == -1 {
			return 30, nil
		}
		return seconds, nil
	case "wan3_resolution_ratio":
		switch strings.ToUpper(strings.TrimSpace(fmt.Sprint(value))) {
		case "480P":
			return 1, nil
		case "720P":
			return 2, nil
		case "1080P", "", "<NIL>":
			return 4, nil
		default:
			return nil, fmt.Errorf("invalid Wan3 resolution %q", value)
		}
	case "media_objects":
		return mediaObjects(value, field), nil
	case "seedance_text_content":
		return seedanceTextContent(value), nil
	case "seedance_image_content":
		return seedanceMediaContent(value, "image_url", "reference_image", field), nil
	case "seedance_video_content":
		return seedanceMediaContent(value, "video_url", "reference_video", field), nil
	case "seedance_audio_content":
		return seedanceMediaContent(value, "audio_url", "reference_audio", field), nil
	case "image_mode":
		return imageMode(value), nil
	case "image_aspect_ratio":
		return imageAspectRatio(value), nil
	case "image_resolution":
		return imageResolution(value), nil
	case "wavespeed_image_aspect_ratio":
		return wavespeedImageAspectRatio(value), nil
	case "wavespeed_image_resolution":
		return wavespeedImageResolution(value), nil
	case "image_resolution_upper":
		return imageResolutionUpper(value), nil
	case "moxing_aspect_ratio":
		return moxingAspectRatio(value), nil
	case "image_quality":
		return imageQuality(value), nil
	default:
		return nil, fmt.Errorf("unsupported transform %q", transform)
	}
}

func applyFieldValueMap(value any, field FieldMapping) any {
	if len(field.ValueMap) == 0 || isEmptyValue(value) {
		return value
	}
	if mapped, ok := field.ValueMap[fmt.Sprint(value)]; ok {
		return mapped
	}
	if text, ok := value.(string); ok {
		if mapped, ok := field.ValueMap[strings.ToLower(strings.TrimSpace(text))]; ok {
			return mapped
		}
	}
	return value
}

func seedanceTextContent(value any) []map[string]any {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return nil
	}
	return []map[string]any{{
		"type": "text",
		"text": text,
	}}
}

func seedanceMediaContent(value any, contentType, role string, field FieldMapping) []map[string]any {
	urls := stringValues(value)
	if field.FirstOnly && len(urls) > 1 {
		urls = urls[:1]
	}
	content := make([]map[string]any, 0, len(urls))
	for _, url := range urls {
		if strings.TrimSpace(url) == "" {
			continue
		}
		content = append(content, map[string]any{
			"type": contentType,
			contentType: map[string]string{
				"url": url,
			},
			"role": role,
		})
	}
	return content
}

func toIntValue(value any) (any, error) {
	if value == nil {
		return nil, nil
	}
	switch v := value.(type) {
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case float64:
		return int(v), nil
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, nil
		}
		intVal, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return nil, err
		}
		return intVal, nil
	default:
		return value, nil
	}
}

func floatValue(value any) float64 {
	switch v := value.(type) {
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case float64:
		return v
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f
	default:
		return 0
	}
}

func mediaObjects(value any, field FieldMapping) []map[string]string {
	mediaType := strings.TrimSpace(field.MediaType)
	if mediaType == "" {
		return nil
	}
	urls := stringValues(value)
	if field.FirstOnly && len(urls) > 1 {
		urls = urls[:1]
	}
	media := make([]map[string]string, 0, len(urls))
	for _, url := range urls {
		if strings.TrimSpace(url) != "" {
			media = append(media, map[string]string{"type": mediaType, "url": url})
		}
	}
	return media
}

func stringValues(value any) []string {
	switch v := value.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return []string{v}
	case []string:
		return v
	case []any:
		values := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				values = append(values, s)
			}
		}
		return values
	default:
		return nil
	}
}

func isEmptyValue(value any) bool {
	if value == nil {
		return true
	}
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v) == ""
	case []any:
		return len(v) == 0
	case []string:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Chan, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil() || rv.Len() == 0
	}
	return false
}

func mapStatus(statusMap map[string]string, upstream string) string {
	if upstream == "" {
		return ""
	}
	if mapped, ok := statusMap[strings.ToLower(upstream)]; ok {
		return mapped
	}
	switch strings.ToUpper(upstream) {
	case string(model.TaskStatusSuccess), string(model.TaskStatusFailure), string(model.TaskStatusInProgress), string(model.TaskStatusQueued), string(model.TaskStatusSubmitted):
		return strings.ToUpper(upstream)
	}
	return string(model.TaskStatusUnknown)
}

func buildConfiguredResponse(config ResponseConfig, upstream []byte, info *relaycommon.RelayInfo) ([]byte, error) {
	if rootPath := strings.TrimSpace(config.RootPath); rootPath != "" {
		root := gjson.GetBytes(upstream, rootPath)
		if !root.IsObject() {
			return nil, fmt.Errorf("response root path %q must select a JSON object", rootPath)
		}
		upstream = []byte(root.Raw)
	}
	var source map[string]any
	if len(upstream) > 0 {
		if err := common.Unmarshal(upstream, &source); err != nil {
			return nil, err
		}
	}
	if config.Passthrough {
		for _, field := range config.Fields {
			value := field.Value
			if field.From != "" {
				value = responseValueFromSource(field.From, source, info)
			}
			value = firstFallbackValue(value, field, func(path string) any {
				return responseValueFromSource(path, source, info)
			})
			var err error
			value, err = applyFieldTransform(field.Transform, value, field)
			if err != nil {
				return nil, err
			}
			value = applyFieldValueMap(value, field)
			if field.OmitNull && value == nil {
				continue
			}
			if field.OmitEmpty && isEmptyValue(value) {
				continue
			}
			upstream, err = sjson.SetBytes(upstream, field.To, value)
			if err != nil {
				return nil, err
			}
		}
		return upstream, nil
	}
	body, err := buildMappedMap(config.Fields, source, info)
	if err != nil {
		return nil, err
	}
	return common.Marshal(body)
}

func BuildConfiguredResponse(config ResponseConfig, upstream []byte, info *relaycommon.RelayInfo) ([]byte, error) {
	return buildConfiguredResponse(config, upstream, info)
}

func firstFallbackValue(value any, field FieldMapping, sourceValue func(string) any) any {
	if !isEmptyValue(value) {
		return value
	}
	fallbacks := make([]string, 0, 1+len(field.FallbackFroms))
	if strings.TrimSpace(field.FallbackFrom) != "" {
		fallbacks = append(fallbacks, field.FallbackFrom)
	}
	fallbacks = append(fallbacks, field.FallbackFroms...)
	for _, fallback := range fallbacks {
		fallback = strings.TrimSpace(fallback)
		if fallback == "" {
			continue
		}
		value = sourceValue(fallback)
		if !isEmptyValue(value) {
			return value
		}
	}
	return value
}

func applyOpenAIVideoResponseFields(config ResponseConfig, body []byte, upstream []byte, info *relaycommon.RelayInfo) ([]byte, error) {
	if len(config.Fields) == 0 {
		return body, nil
	}
	var source map[string]any
	if len(upstream) > 0 {
		if err := common.Unmarshal(upstream, &source); err != nil {
			return nil, err
		}
	}
	for _, field := range config.Fields {
		value := field.Value
		if field.From != "" {
			value = responseValueFromSource(field.From, source, info)
		}
		value = firstFallbackValue(value, field, func(path string) any {
			return responseValueFromSource(path, source, info)
		})
		var err error
		value, err = applyFieldTransform(field.Transform, value, field)
		if err != nil {
			return nil, err
		}
		value = applyFieldValueMap(value, field)
		if field.OmitEmpty && isEmptyValue(value) {
			continue
		}
		body, err = sjson.SetBytes(body, field.To, value)
		if err != nil {
			return nil, err
		}
	}
	return body, nil
}

func responseValueFromSource(path string, source map[string]any, info *relaycommon.RelayInfo) any {
	switch strings.TrimSpace(path) {
	case "public_task_id":
		return publicTaskID(info)
	case "upstream_model":
		return resolveSourceModel(source, info)
	}
	if strings.HasPrefix(path, "upstream.") {
		path = strings.TrimPrefix(path, "upstream.")
	}
	return valueFromSource(path, source, info)
}

func progressString(result gjson.Result) string {
	if !result.Exists() {
		return ""
	}
	if result.Type == gjson.Number {
		return fmt.Sprintf("%d%%", int(result.Float()))
	}
	progress := strings.TrimSpace(result.String())
	if progress == "" {
		return ""
	}
	if strings.HasSuffix(progress, "%") {
		return progress
	}
	return progress + "%"
}

func publicTaskID(info *relaycommon.RelayInfo) string {
	if info != nil && info.TaskRelayInfo != nil && info.TaskRelayInfo.PublicTaskID != "" {
		return info.TaskRelayInfo.PublicTaskID
	}
	return ""
}

func joinURL(baseURL, path string) string {
	return strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(path, "/")
}

func ApplyConfiguredHeaders(req *http.Request, headers []HeaderConfig, apiKey string, taskID string) {
	for _, header := range headers {
		name := strings.TrimSpace(header.Name)
		if name == "" {
			continue
		}
		value := strings.ReplaceAll(header.Value, "{api_key}", apiKey)
		value = strings.ReplaceAll(value, "{task_id}", taskID)
		value = applyHeaderTransform(header.Transform, value, apiKey)
		req.Header.Set(name, value)
	}
}

func applyHeaderTransform(transform string, value string, apiKey string) string {
	switch strings.ToLower(strings.TrimSpace(transform)) {
	case "":
		return value
	case "kling_jwt":
		token, err := buildKlingJWT(apiKey)
		if err != nil {
			return strings.ReplaceAll(value, "{kling_jwt}", apiKey)
		}
		return strings.ReplaceAll(value, "{kling_jwt}", token)
	default:
		return value
	}
}

func buildKlingJWT(apiKey string) (string, error) {
	parts := strings.Split(apiKey, "|")
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid kling api_key, required format access_key|secret_key")
	}
	accessKey := strings.TrimSpace(parts[0])
	secretKey := strings.TrimSpace(parts[1])
	if accessKey == "" || secretKey == "" {
		return "", fmt.Errorf("invalid kling api_key, required format access_key|secret_key")
	}
	now := time.Now().Unix()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": accessKey,
		"exp": now + 1800,
		"nbf": now - 5,
	})
	token.Header["typ"] = "JWT"
	return token.SignedString([]byte(secretKey))
}

// Kling returns both string handles and exact integer IDs. A business rejection
// accompanied by an ID cannot establish whether the task was accepted.
func KlingSubmitReceipt(body []byte, path string) (string, bool, error) {
	value := gjson.GetBytes(body, path)
	id := klingTaskID(value)
	code := gjson.GetBytes(body, "code")
	if gjson.ValidBytes(body) && code.Type == gjson.Number {
		if code.Num == 0 && id != "" {
			return id, false, nil
		}
		if code.Num != 0 && (value.Type == gjson.Null || value.Type == gjson.String && strings.TrimSpace(value.Str) == "") {
			return "", true, nil
		}
	}
	return id, false, errors.New("unconfirmed Kling task receipt")
}
func klingTaskID(value gjson.Result) string {
	switch value.Type {
	case gjson.String:
		return strings.TrimSpace(value.Str)
	case gjson.Number:
		if value.Raw != "0" && strings.Trim(value.Raw, "0123456789") == "" {
			return value.Raw
		}
	}
	return ""
}
