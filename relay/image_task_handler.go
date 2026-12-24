package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/sjson"
	"gorm.io/gorm"
)

type imageResponseCapture struct {
	gin.ResponseWriter
	status int
	header http.Header
	body   bytes.Buffer
}

func newImageResponseCapture(writer gin.ResponseWriter) *imageResponseCapture {
	return &imageResponseCapture{
		ResponseWriter: writer,
		status:         http.StatusOK,
		header:         make(http.Header),
	}
}

func (w *imageResponseCapture) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *imageResponseCapture) WriteHeader(code int) {
	w.status = code
}

func (w *imageResponseCapture) Write(data []byte) (int, error) {
	return w.body.Write(data)
}

func (w *imageResponseCapture) WriteString(s string) (int, error) {
	return w.body.WriteString(s)
}

func (w *imageResponseCapture) Status() int {
	return w.status
}

func (w *imageResponseCapture) Size() int {
	return w.body.Len()
}

func (w *imageResponseCapture) Written() bool {
	return w.body.Len() > 0
}

func (w *imageResponseCapture) WriteHeaderNow() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
}

func (w *imageResponseCapture) HasBody() bool {
	return w.body.Len() > 0
}

func (w *imageResponseCapture) BodyBytes() []byte {
	return w.body.Bytes()
}

func (w *imageResponseCapture) ReplaceBody(status int, body []byte) {
	w.status = status
	// The caller hands over immutable, request-owned data. Detach the old
	// backing array so a retained pricing snapshot cannot be overwritten.
	w.body = *bytes.NewBuffer(body[:len(body):len(body)])
}

func (w *imageResponseCapture) Flush() {
}

func (w *imageResponseCapture) WriteCaptured() error {
	for k, v := range w.Header() {
		if len(v) == 0 {
			continue
		}
		w.ResponseWriter.Header()[k] = append([]string(nil), v...)
	}
	if w.status != 0 {
		w.ResponseWriter.Header().Set("Content-Length", fmt.Sprintf("%d", w.body.Len()))
		w.ResponseWriter.WriteHeader(w.status)
	}
	if w.body.Len() > 0 {
		if _, err := w.ResponseWriter.Write(w.body.Bytes()); err != nil {
			return err
		}
	}
	return nil
}

type imageAsyncSubmitResponse struct {
	ID string `json:"id"`
}

type imageAsyncTaskResponse struct {
	ID         string                 `json:"id"`
	State      string                 `json:"state"`
	Progress   int                    `json:"progress"`
	CreateTime int64                  `json:"create_time"`
	UpdateTime int64                  `json:"update_time"`
	Action     string                 `json:"action"`
	Data       dto.ImageTaskData      `json:"data"`
	Usage      *dto.Usage             `json:"usage,omitempty"`
	Error      map[string]interface{} `json:"error,omitempty"`
}

const defaultImageAsyncWaitTimeoutSeconds = 600
const localImageAsyncRecorderKey = "local_image_async_recorder"
const localImageAsyncWorkerKey = "local_image_async_worker"
const localImageAsyncTaskKey = "local_image_async_task"

type localImageAsyncResponseRecorder struct {
	header http.Header
	body   bytes.Buffer
	code   int
}

func newLocalImageAsyncResponseRecorder() *localImageAsyncResponseRecorder {
	return &localImageAsyncResponseRecorder{header: make(http.Header), code: http.StatusOK}
}

func (r *localImageAsyncResponseRecorder) Header() http.Header { return r.header }

func (r *localImageAsyncResponseRecorder) Write(data []byte) (int, error) {
	return r.body.Write(data)
}

func (r *localImageAsyncResponseRecorder) WriteHeader(statusCode int) { r.code = statusCode }

func parseImageAsyncSubmitResponse(body []byte) (string, bool) {
	var payload imageAsyncSubmitResponse
	if err := common.Unmarshal(body, &payload); err == nil {
		if taskID := strings.TrimSpace(payload.ID); taskID != "" {
			return taskID, true
		}
	}
	return "", false
}

func isImageAsyncSubmitBody(body []byte) bool {
	_, ok := parseImageAsyncSubmitResponse(body)
	if !ok {
		return false
	}
	return relaycommon.ImageResponseCount(body) == 0
}

func imageAsyncSubmitResponseWithoutUsage(body []byte) ([]byte, error) {
	var payload map[string]json.RawMessage
	if err := common.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	delete(payload, "usage")
	return common.Marshal(payload)
}

func shouldWrapLocalImageAsync(info *relaycommon.RelayInfo) bool {
	if info == nil || !info.IsAsyncImageRequest || info.RelayMode != relayconstant.RelayModeImagesGenerations {
		return false
	}
	// A streaming request must reach the upstream before choosing a response
	// mode. A local task worker expects JSON and cannot relay SSE to the client.
	// Read the request flag because a failed attempt may change info.IsStream.
	if request, ok := info.Request.(*dto.ImageRequest); ok && request.IsStream(nil) {
		return false
	}
	settings := dto.ChannelSettings{}
	if info.ChannelMeta != nil {
		settings = info.ChannelMeta.ChannelSetting
	} else {
		settings = info.ChannelSetting
	}
	if settings.Protocol != nil {
		if profile := configurableImageProfileFromSettings(settings); profile != nil &&
			strings.TrimSpace(profile.Submit.Response.TaskIDPath) != "" &&
			strings.TrimSpace(profile.Fetch.Path) != "" {
			return false
		}
	}
	if info.ChannelMeta != nil && isKnownOpenAICompatibleNativeAsyncImageUpstream(info.ChannelMeta.ChannelBaseUrl) {
		return false
	}
	return true
}

func isKnownOpenAICompatibleNativeAsyncImageUpstream(baseURL string) bool {
	baseURL = strings.ToLower(strings.TrimSpace(baseURL))
	return strings.Contains(baseURL, "duomiapi.com")
}

func newImageSubmitUncertainError(err error, errorCode types.ErrorCode, statusCode int) *types.NewAPIError {
	if errors.Is(err, relaycommon.ErrImageStorage) {
		return types.NewErrorWithStatusCode(err, errorCode, statusCode, types.ErrOptionWithSkipRetry())
	}
	return types.NewOpenAIError(err, errorCode, statusCode, types.ErrOptionWithSkipRetry())
}

func markImageSubmitUncertainError(err *types.NewAPIError) *types.NewAPIError {
	if err == nil {
		return nil
	}
	return newImageSubmitUncertainError(err, err.GetErrorCode(), err.StatusCode)
}

func recordImageAsyncSubmitResponse(info *relaycommon.RelayInfo, responseBody []byte) *types.NewAPIError {
	upstreamTaskID, ok := parseImageAsyncSubmitResponse(responseBody)
	if !ok || !isImageAsyncSubmitBody(responseBody) {
		return nil
	}
	if !info.IsAsyncImageRequest {
		return nil
	}
	return insertImageAsyncTask(info, upstreamTaskID, responseBody)
}

func insertImageAsyncTask(info *relaycommon.RelayInfo, upstreamTaskID string, responseBody []byte) *types.NewAPIError {
	taskID := upstreamTaskID
	task := model.InitTask(constant.TaskPlatform(strconv.Itoa(info.ChannelType)), info)
	task.TaskID = taskID
	task.PrivateData.UpstreamTaskID = upstreamTaskID
	task.PrivateData.AsyncImage = true
	task.PrivateData.BillingSource = info.BillingSource
	task.PrivateData.SubscriptionId = info.SubscriptionId
	task.PrivateData.SubscriptionHold = service.ImageSubscriptionHold(info)
	task.PrivateData.TokenId = info.TokenId
	task.TokenId = info.TokenId
	if info.TokenId > 0 {
		if token, err := model.GetTokenById(info.TokenId); err == nil {
			task.TokenName = token.Name
		}
	}
	task.PrivateData.BillingContext = &model.TaskBillingContext{
		ModelPrice:            info.PriceData.ModelPrice,
		FixedQuotaPerUnit:     info.PriceData.FixedQuotaPerUnit,
		GroupRatio:            info.PriceData.GroupRatioInfo.GroupRatio,
		GroupRatioSource:      info.PriceData.GroupRatioInfo.Source,
		UserGroup:             info.UserGroup,
		ModelRatio:            info.PriceData.ModelRatio,
		CompletionRatio:       info.PriceData.CompletionRatio,
		CacheRatio:            info.PriceData.CacheRatio,
		CacheCreationRatio:    info.PriceData.CacheCreationRatio,
		CacheCreation5mRatio:  info.PriceData.CacheCreation5mRatio,
		CacheCreation1hRatio:  info.PriceData.CacheCreation1hRatio,
		ImageRatio:            info.PriceData.ImageRatio,
		AudioRatio:            info.PriceData.AudioRatio,
		AudioCompletionRatio:  info.PriceData.AudioCompletionRatio,
		OtherRatios:           info.PriceData.OtherRatios,
		OriginModelName:       info.OriginModelName,
		PerCallBilling:        info.PriceData.UsePrice,
		TieredBillingSnapshot: info.TieredBillingSnapshot,
		BillingRequestInput:   info.BillingRequestInput,
		AgentBillingSnapshot:  info.AgentBillingSnapshot,
	}
	task.Quota = imageAsyncPreConsumedQuota(info)
	task.Data = responseBody
	task.Action = constant.TaskActionGenerate
	task.Status = model.TaskStatusSubmitted
	task.Progress = "0%"

	if err := service.InsertImageTask(info, task); err != nil {
		return newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	return nil
}

func insertLocalImageAsyncTask(info *relaycommon.RelayInfo, requestBody []byte) (*model.Task, *types.NewAPIError) {
	if info == nil {
		return nil, newImageSubmitUncertainError(fmt.Errorf("missing relay info"), types.ErrorCodeInvalidRequest, http.StatusInternalServerError)
	}
	task := model.InitTask(constant.TaskPlatform(strconv.Itoa(info.ChannelType)), info)
	task.PrivateData.AsyncImage = true
	task.PrivateData.BillingSource = info.BillingSource
	task.PrivateData.SubscriptionId = info.SubscriptionId
	task.PrivateData.SubscriptionHold = service.ImageSubscriptionHold(info)
	task.PrivateData.TokenId = info.TokenId
	task.TokenId = info.TokenId
	if info.TokenId > 0 {
		if token, err := model.GetTokenById(info.TokenId); err == nil {
			task.TokenName = token.Name
		}
	}
	task.PrivateData.BillingContext = &model.TaskBillingContext{
		ModelPrice:            info.PriceData.ModelPrice,
		FixedQuotaPerUnit:     info.PriceData.FixedQuotaPerUnit,
		GroupRatio:            info.PriceData.GroupRatioInfo.GroupRatio,
		GroupRatioSource:      info.PriceData.GroupRatioInfo.Source,
		UserGroup:             info.UserGroup,
		ModelRatio:            info.PriceData.ModelRatio,
		CompletionRatio:       info.PriceData.CompletionRatio,
		CacheRatio:            info.PriceData.CacheRatio,
		CacheCreationRatio:    info.PriceData.CacheCreationRatio,
		CacheCreation5mRatio:  info.PriceData.CacheCreation5mRatio,
		CacheCreation1hRatio:  info.PriceData.CacheCreation1hRatio,
		ImageRatio:            info.PriceData.ImageRatio,
		AudioRatio:            info.PriceData.AudioRatio,
		AudioCompletionRatio:  info.PriceData.AudioCompletionRatio,
		OtherRatios:           info.PriceData.OtherRatios,
		OriginModelName:       info.OriginModelName,
		PerCallBilling:        info.PriceData.UsePrice,
		TieredBillingSnapshot: info.TieredBillingSnapshot,
		BillingRequestInput:   info.BillingRequestInput,
		AgentBillingSnapshot:  info.AgentBillingSnapshot,
	}
	task.Quota = imageAsyncPreConsumedQuota(info)
	task.Data = requestBody
	task.Action = constant.TaskActionGenerate
	task.Status = model.TaskStatusSubmitted
	task.Progress = "0%"
	if err := service.InsertImageTask(info, task); err != nil {
		return nil, newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	return task, nil
}

func imageAsyncPreConsumedQuota(info *relaycommon.RelayInfo) int {
	if info == nil {
		return 0
	}
	if info.Billing != nil {
		return info.Billing.GetPreConsumedQuota()
	}
	if info.FinalPreConsumedQuota != 0 {
		return info.FinalPreConsumedQuota
	}
	return info.PriceData.QuotaToPreConsume
}

// A local task is inserted before the worker applies channel overrides. Save
// any extra reservation before submitting upstream so completion and polling
// refunds use the amount actually deducted, including after a task reload.
func syncLocalImageAsyncReservation(c *gin.Context, info *relaycommon.RelayInfo, tx *gorm.DB, reservedQuota int) (func(), error) {
	value, _ := c.Get(localImageAsyncTaskKey)
	task, ok := value.(*model.Task)
	if !ok || task == nil {
		return nil, fmt.Errorf("missing local image task for reservation")
	}
	// Even a successful CAS can be rolled back by a subsequent account write.
	// Publish the worker snapshot only after the entire transaction commits.
	updated := *task
	updated.Quota = reservedQuota
	updated.PrivateData.BillingSource = info.BillingSource
	updated.PrivateData.SubscriptionId = info.SubscriptionId
	if bc := task.PrivateData.BillingContext; bc != nil {
		billingContext := *bc
		billingContext.OtherRatios = info.PriceData.CloneOtherRatios()
		updated.PrivateData.BillingContext = &billingContext
	}
	won, err := updated.UpdateWithStatusTx(tx, model.TaskStatusInProgress)
	if err == nil && !won {
		err = fmt.Errorf("local image task changed before reservation was saved")
	}
	if err != nil {
		return nil, err
	}
	return func() { *task = updated }, nil
}

func createLocalImageAsyncTask(c *gin.Context, info *relaycommon.RelayInfo, requestBody []byte) (*model.Task, []byte, *types.NewAPIError) {
	task, apiErr := insertLocalImageAsyncTask(info, requestBody)
	if apiErr != nil {
		return nil, nil, apiErr
	}
	body, err := imageTaskStateResponseBytes(task, dto.ImageTaskData{}, nil)
	if err != nil {
		return nil, nil, newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	startLocalImageAsyncTask(c, info, task, requestBody)
	return task, body, nil
}

func startLocalImageAsyncTask(c *gin.Context, info *relaycommon.RelayInfo, task *model.Task, requestBody []byte) {
	if c == nil || info == nil || task == nil {
		return
	}
	asyncInfo := *info
	asyncInfo.IsAsyncImageRequest = true
	asyncInfo.PriceData.OtherRatios = cloneImageAsyncRatios(info.PriceData.OtherRatios)
	asyncInfo.BillingRequestInput = cloneImageAsyncBillingRequestInput(info.BillingRequestInput)
	asyncContext := cloneImageAsyncGinContext(c, requestBody)
	if asyncContext.Request != nil && asyncContext.Request.URL != nil {
		asyncInfo.RequestURLPath = asyncContext.Request.URL.String()
	}
	gopool.Go(func() {
		runLocalImageAsyncTask(asyncContext, &asyncInfo, task)
	})
}

func cloneImageAsyncRatios(source map[string]float64) map[string]float64 {
	if len(source) == 0 {
		return nil
	}
	clone := make(map[string]float64, len(source))
	for key, value := range source {
		clone[key] = value
	}
	return clone
}

func cloneImageAsyncBillingRequestInput(source *billingexpr.RequestInput) *billingexpr.RequestInput {
	if source == nil {
		return nil
	}
	clone := &billingexpr.RequestInput{}
	if len(source.Headers) > 0 {
		clone.Headers = make(map[string]string, len(source.Headers))
		for key, value := range source.Headers {
			clone.Headers[key] = value
		}
	}
	clone.Body = append([]byte(nil), source.Body...)
	clone.ResponseBody = append([]byte(nil), source.ResponseBody...)
	return clone
}

func cloneImageAsyncGinContext(c *gin.Context, requestBody []byte) *gin.Context {
	recorder := newLocalImageAsyncResponseRecorder()
	asyncCtx, _ := gin.CreateTestContext(recorder)
	asyncCtx.Set(localImageAsyncRecorderKey, recorder)
	asyncCtx.Set(localImageAsyncWorkerKey, true)
	method := http.MethodPost
	target := "/v1/images/generations?async=true"
	if c != nil && c.Request != nil {
		method = c.Request.Method
		target = c.Request.URL.String()
	}
	request, err := http.NewRequest(method, target, bytes.NewReader(requestBody))
	if err != nil {
		request, _ = http.NewRequest(http.MethodPost, "/v1/images/generations?async=true", bytes.NewReader(requestBody))
	}
	asyncCtx.Request = request
	query := asyncCtx.Request.URL.Query()
	query.Del("async")
	asyncCtx.Request.URL.RawQuery = query.Encode()
	if c != nil && c.Request != nil {
		asyncCtx.Request.Header = c.Request.Header.Clone()
		asyncCtx.Request.RemoteAddr = c.Request.RemoteAddr
		asyncCtx.Request.Host = c.Request.Host
	}
	if c != nil {
		contextCopy := c.Copy()
		for key, value := range contextCopy.Keys {
			if key != common.KeyBodyStorage {
				asyncCtx.Set(key, value)
			}
		}
	}
	if storage, err := common.CreateBodyStorage(requestBody); err == nil {
		asyncCtx.Set(common.KeyBodyStorage, storage)
	}
	return asyncCtx
}

func runLocalImageAsyncTask(c *gin.Context, info *relaycommon.RelayInfo, task *model.Task) {
	defer common.CleanupBodyStorage(c)
	snapshot := task.Snapshot()
	task.Status = model.TaskStatusInProgress
	task.StartTime = common.GetTimestamp()
	if won, err := task.UpdateWithStatus(snapshot.Status); err != nil || !won {
		return
	}
	c.Set(localImageAsyncTaskKey, task)

	apiErr := ImageHelper(c, info)
	if reloaded, exists, err := model.GetByOnlyTaskId(task.TaskID); err == nil && exists {
		task = reloaded
	}
	recorderValue, _ := c.Get(localImageAsyncRecorderKey)
	recorder, _ := recorderValue.(*localImageAsyncResponseRecorder)
	// A provider may return a task ID instead of an immediate image. Once
	// bound, the poller owns completion and the local recorder can be empty.
	if apiErr == nil && (task.PrivateData.UpstreamTaskID != "" || (recorder != nil && isImageAsyncSubmitBody(recorder.body.Bytes()))) {
		return
	}
	if apiErr != nil {
		finishLocalImageAsyncTask(c, info, task, nil, apiErr)
		return
	}
	if recorder == nil || recorder.body.Len() == 0 {
		finishLocalImageAsyncTask(c, info, task, nil, newImageSubmitUncertainError(fmt.Errorf("image response body is empty"), types.ErrorCodeBadResponseBody, http.StatusBadGateway))
		return
	}
	finishLocalImageAsyncTask(c, info, task, recorder.body.Bytes(), nil)
}

func finishLocalImageAsyncTask(c *gin.Context, info *relaycommon.RelayInfo, task *model.Task, responseBody []byte, apiErr *types.NewAPIError) {
	if task == nil || task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
		return
	}
	snapshot := task.Snapshot()
	now := time.Now()
	task.FinishTime = now.Unix()
	task.UpdatedAt = now.Unix()
	task.Progress = "100%"
	if apiErr != nil {
		task.Status = model.TaskStatusFailure
		task.FailReason = apiErr.Error()
		task.Data, _ = imageTaskStateResponseBytes(task, dto.ImageTaskData{}, map[string]interface{}{
			"message": task.FailReason,
			"code":    string(apiErr.GetErrorCode()),
		})
		var incurred *relaycommon.StreamUsageError
		if errors.As(apiErr, &incurred) {
			incurred.SettleOnce(func(usage *dto.Usage) {
				result := dto.ImageTaskResponse{BillingImageCount: info.BillingImageCount, Usage: usage}
				if info.BillingRequestInput != nil {
					responseBody = info.BillingRequestInput.ResponseBody
				}
				settleLocalImageTask(task, snapshot.Status, result, responseBody)
			})
			return
		}
		if handled, err := service.RefundLocalImageSubscription(info, task, snapshot.Status); handled {
			if err != nil {
				common.SysError(fmt.Sprintf("refund subscription image %s: %v", task.TaskID, err))
			}
			return
		}
		if task.Quota > 0 {
			if _, err := service.FailLocalImageTask(context.Background(), task, snapshot.Status); err != nil {
				common.SysError(fmt.Sprintf("refund local image %s: %v", task.TaskID, err))
			}
		} else if won, err := task.UpdateWithStatus(snapshot.Status); err == nil && won && info != nil && info.Billing != nil {
			// A zero reservation can still have a non-wallet lifecycle hook.
			info.Billing.RefundImageTask(c, 0)
		}
		return
	}

	estimated := c != nil && common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens)
	result, err := localImageTaskResponseFromOpenAIImageBody(task.TaskID, task.Action, now, responseBody, estimated)
	var taskBody []byte
	if err == nil {
		taskBody, err = common.Marshal(result)
	}
	if err != nil {
		finishLocalImageAsyncTask(c, info, task, nil, newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError))
		return
	}
	task.Status = model.TaskStatusSuccess
	task.FailReason = ""
	task.Data = taskBody
	// Keep wire field presence for billing even when the public JSON omits it.
	taskResponse := dto.ImageTaskResponse{Data: result.Data, Usage: result.Usage}
	task.PrivateData.ResultURL = firstRelayImageURL(result.Data.Images)
	if info != nil {
		taskResponse.BillingImageCount = info.BillingImageCount
		if info.BillingRequestInput != nil && len(info.BillingRequestInput.ResponseBody) > 0 {
			responseBody = info.BillingRequestInput.ResponseBody
		}
	}
	settleLocalImageTask(task, snapshot.Status, taskResponse, responseBody)
}

func settleLocalImageTask(task *model.Task, from model.TaskStatus, taskResponse dto.ImageTaskResponse, responseBody []byte) {
	for attempt := 0; attempt < 3; attempt++ {
		_, err := service.CompleteImageTask(context.Background(), task, from, taskResponse, responseBody)
		if err == nil {
			return
		}
		common.SysError(fmt.Sprintf("persist image task %s completion: %v", task.TaskID, err))
		if task.PrivateData.PendingImageSettlement != nil {
			return
		} // Durable; the poller retries.
		if attempt < 2 {
			time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
		}
	}
}

func isLocalImageAsyncWorker(c *gin.Context) bool {
	return c != nil && c.GetBool(localImageAsyncWorkerKey)
}

func bindLocalImageAsyncTaskToUpstream(c *gin.Context, info *relaycommon.RelayInfo, responseBody []byte) *types.NewAPIError {
	if !isLocalImageAsyncWorker(c) {
		return nil
	}
	if !isImageAsyncSubmitBody(responseBody) {
		return nil
	}
	value, ok := c.Get(localImageAsyncTaskKey)
	if !ok {
		return nil
	}
	task, ok := value.(*model.Task)
	if !ok || task == nil {
		return nil
	}
	upstreamTaskID, ok := parseImageAsyncSubmitResponse(responseBody)
	if !ok {
		return nil
	}
	snapshot := task.Snapshot()
	task.PrivateData.UpstreamTaskID = upstreamTaskID
	task.Data = responseBody
	task.Status = model.TaskStatusSubmitted
	task.Progress = "0%"
	if info != nil {
		task.Platform = constant.TaskPlatform(strconv.Itoa(info.ChannelType))
		task.ChannelId = info.ChannelId
	}
	if _, err := task.UpdateWithStatus(snapshot.Status); err != nil {
		return newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	return nil
}

func imageTaskStateResponseBytes(task *model.Task, data dto.ImageTaskData, errData map[string]interface{}) ([]byte, error) {
	if task == nil {
		return nil, fmt.Errorf("missing task")
	}
	progress, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(task.Progress), "%"))
	createdAt := task.CreatedAt
	if createdAt == 0 {
		createdAt = task.SubmitTime
	}
	updatedAt := task.UpdatedAt
	if updatedAt == 0 {
		updatedAt = common.GetTimestamp()
	}
	action := task.Action
	if action == "" {
		action = constant.TaskActionGenerate
	}
	return common.Marshal(imageAsyncTaskResponse{
		ID: task.TaskID, State: mapTaskStatusToSimple(task.Status), Progress: progress,
		CreateTime: createdAt, UpdateTime: updatedAt, Action: action, Data: data, Error: errData,
	})
}

func localImageTaskResponseFromOpenAIImageBody(taskID, action string, now time.Time, body []byte, estimated bool) (*imageAsyncTaskResponse, error) {
	var response dto.ImageResponse
	if err := common.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	images := make([]dto.ImageTaskImage, 0, len(response.Data))
	for _, image := range response.Data {
		if strings.TrimSpace(image.Url) == "" && strings.TrimSpace(image.B64Json) == "" {
			continue
		}
		images = append(images, dto.ImageTaskImage{URL: strings.TrimSpace(image.Url), B64Json: strings.TrimSpace(image.B64Json)})
	}
	if len(images) == 0 {
		return nil, fmt.Errorf("image response has no images")
	}
	createdAt := response.Created
	if createdAt == 0 {
		createdAt = now.Unix()
	}
	if action == "" {
		action = constant.TaskActionGenerate
	}
	var usageResponse dto.SimpleResponse
	if err := common.Unmarshal(body, &usageResponse); err != nil {
		return nil, err
	}
	if err := relaycommon.NormalizeImageUsage(&usageResponse.Usage, body); err != nil {
		return nil, err
	}
	var usage *dto.Usage
	if imageUsageHasAnyTokens(&usageResponse.Usage) {
		usageCopy := usageResponse.Usage
		if estimated {
			usageCopy.UsageSource = "estimated"
		}
		usage = &usageCopy
	}
	return &imageAsyncTaskResponse{
		ID: taskID, State: "succeeded", Progress: 100, CreateTime: createdAt,
		UpdateTime: now.Unix(), Action: action, Data: dto.ImageTaskData{Images: images}, Usage: usage,
	}, nil
}

func waitImageAsyncSubmitResponse(c *gin.Context, info *relaycommon.RelayInfo, responseBody []byte) ([]byte, *types.NewAPIError) {
	upstreamTaskID, ok := parseImageAsyncSubmitResponse(responseBody)
	if !ok || info.IsAsyncImageRequest || !isImageAsyncSubmitBody(responseBody) {
		return nil, nil
	}
	if info.ChannelMeta == nil {
		return nil, newImageSubmitUncertainError(fmt.Errorf("missing channel metadata"), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	baseURL := info.ChannelBaseUrl
	if strings.TrimSpace(baseURL) == "" {
		baseURL = info.ChannelMeta.ChannelBaseUrl
	}
	if baseURL == "" && info.ChannelType >= 0 && info.ChannelType < len(constant.ChannelBaseURLs) {
		baseURL = constant.GetChannelBaseURL(info.ChannelType)
	}
	key := info.ApiKey
	if strings.TrimSpace(key) == "" {
		key = info.ChannelMeta.ApiKey
	}
	body, err := waitImageTaskSucceeded(c, baseURL, key, upstreamTaskID, info.ChannelSetting)
	if err != nil {
		return nil, newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	output, err := imageTaskCompletionJSON(info, body)
	if err != nil {
		return nil, newImageSubmitUncertainError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	return output, nil
}

func waitImageTaskSucceeded(c *gin.Context, baseURL, key, upstreamTaskID string, settings dto.ChannelSettings) ([]byte, error) {
	waitSeconds := 2 * time.Second
	maxStep := imageAsyncWaitMaxStep(c)
	if maxStep <= 0 {
		return nil, fmt.Errorf("image async task wait disabled")
	}
	requestContext := context.Background()
	if c != nil && c.Request != nil {
		requestContext = c.Request.Context()
	}
	ctx, cancel := context.WithTimeout(requestContext, time.Duration(imageAsyncWaitTimeoutSeconds(c))*time.Second)
	defer cancel()
	waitError := func(err error) error {
		if requestContext.Err() != nil {
			return requestContext.Err()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("image async task wait timeout: %w", ctx.Err())
		}
		return err
	}
	for step := 0; step < maxStep; step++ {
		if err := ctx.Err(); err != nil {
			return nil, waitError(err)
		}
		body, statusCode, err := fetchImageTaskResultOnce(ctx, baseURL, key, upstreamTaskID, settings)
		if err != nil {
			return nil, waitError(err)
		}
		if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
			return nil, fmt.Errorf("fetch image task status code: %d, body: %s", statusCode, body[:min(len(body), 2048)])
		}

		upstream, normalizedBody, err := normalizeImageTaskResponseForRelay(upstreamTaskID, body, configurableImageProfileFromSettings(settings))
		if err != nil {
			return nil, err
		}
		status, _, failReason, _ := normalizeImageTaskResultForRelay(upstream)
		switch status {
		case model.TaskStatusSuccess:
			return normalizedBody, nil
		case model.TaskStatusFailure:
			if failReason == "" {
				failReason = "image task failed"
			}
			return nil, errors.New(failReason)
		}

		if step < maxStep-1 {
			if err := sleepImageAsyncWait(ctx, waitSeconds); err != nil {
				return nil, waitError(err)
			}
		}
	}
	return nil, fmt.Errorf("image async task wait timeout")
}

func imageAsyncWaitMaxStep(c *gin.Context) int {
	return imageAsyncWaitSteps(imageAsyncWaitTimeoutSeconds(c))
}

func imageAsyncWaitTimeoutSeconds(c *gin.Context) int {
	if c != nil {
		if settings, ok := c.Get(string(constant.ContextKeyChannelSetting)); ok {
			if channelSettings, ok := settings.(dto.ChannelSettings); ok &&
				channelSettings.Protocol != nil &&
				channelSettings.Protocol.ImageAsyncWaitTimeoutSeconds != nil {
				return *channelSettings.Protocol.ImageAsyncWaitTimeoutSeconds
			}
		}
	}
	return common.GetEnvOrDefault("IMAGE_ASYNC_WAIT_TIMEOUT_SECONDS", defaultImageAsyncWaitTimeoutSeconds)
}

func imageAsyncWaitSteps(timeoutSeconds int) int {
	if timeoutSeconds <= 0 {
		return 0
	}
	return (timeoutSeconds + 1) / 2
}

func sleepImageAsyncWait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func normalizeImageTaskResponseForRelay(upstreamTaskID string, body []byte, profile *configurable.Profile) (dto.ImageTaskResponse, []byte, error) {
	if profile != nil {
		if upstream, ok, err := configurable.ImageTaskResponseFromProfile(upstreamTaskID, profile, body); ok || err != nil {
			if err != nil {
				return dto.ImageTaskResponse{}, nil, err
			}
			normalized, err := common.Marshal(upstream)
			return upstream, normalized, err
		}
	}

	var upstream dto.ImageTaskResponse
	if err := common.Unmarshal(body, &upstream); err != nil {
		return dto.ImageTaskResponse{}, nil, err
	}
	return upstream, body, nil
}

// Map the task envelope only. As with an immediate response, read the final
// usage before storage and apply the client's delivery policy exactly once.
func imageTaskCompletionJSON(info *relaycommon.RelayInfo, body []byte) ([]byte, error) {
	// A typed Usage round trip would manufacture zero-valued native counters
	// for providers that only sent Chat aliases.
	var taskResp struct {
		dto.ImageTaskResponse
		RawUsage json.RawMessage `json:"usage"`
	}
	if err := common.Unmarshal(body, &taskResp); err != nil {
		return nil, err
	}
	imageResp := dto.ImageResponse{
		Created: common.GetTimestamp(),
	}
	if taskResp.CreateTime != 0 {
		imageResp.Created = taskResp.CreateTime
	} else if info != nil && !info.StartTime.IsZero() {
		imageResp.Created = info.StartTime.Unix()
	}
	for _, image := range taskResp.Data.Images {
		if strings.TrimSpace(image.URL) != "" || strings.TrimSpace(image.B64Json) != "" {
			imageResp.Data = append(imageResp.Data, dto.ImageData{Url: image.URL, B64Json: image.B64Json})
		}
	}
	if len(imageResp.Data) == 0 {
		return nil, fmt.Errorf("image task succeeded without images")
	}
	return common.Marshal(struct {
		dto.ImageResponse
		Usage json.RawMessage `json:"usage,omitempty"`
	}{ImageResponse: imageResp, Usage: taskResp.RawUsage})
}

type imageResponsePolicy struct {
	baseURL  string
	format   string
	store    string
	validate bool
}

func buildImageResponsePolicy(c *gin.Context, info *relaycommon.RelayInfo) imageResponsePolicy {
	policy := imageResponsePolicy{
		format: "b64_json",
		store:  dto.TokenImageStoreDefault,
		// The client mode changes delivery, never the validity of a completed image.
		validate: info != nil && (info.RelayMode == relayconstant.RelayModeImagesGenerations || info.RelayMode == relayconstant.RelayModeImagesEdits),
	}
	if info != nil {
		if info.ChannelMeta != nil {
			policy.baseURL = info.ChannelBaseUrl
		}
		settings := info.TokenImageSettings.Normalized()
		policy.store = settings.Store
		if info.IsNonStreamingImageRequest() && needsInlineGeminiImages(c, info) {
			return policy
		}
		if settings.Format == dto.TokenImageFormatURL || settings.Format == dto.TokenImageFormatB64JSON {
			policy.format = settings.Format
			return policy
		}
		if request, ok := info.Request.(*dto.ImageRequest); ok {
			switch strings.ToLower(strings.TrimSpace(request.ResponseFormat)) {
			case "url":
				policy.format = "url"
				return policy
			case "b64_json", "base64":
				policy.format = "b64_json"
				return policy
			}
		}
		if info.ChannelMeta != nil {
			if responseFormat := info.ChannelSetting.OpenAIImageResponseFormatOverride(); responseFormat != "" {
				policy.format = responseFormat
				return policy
			}
		}
	}
	return policy
}

var errInvalidGeneratedImage = errors.New("invalid generated image")

func normalizeValidatedImage(c *gin.Context, imageURL, encoded string, policy imageResponsePolicy) (dto.ImageData, error) {
	forceStore := policy.store == dto.TokenImageStoreForceStoreURLAndBase64
	if policy.baseURL != "" && !isHTTPImageReference(imageURL) {
		if resolved, ok := service.ResolveImageResultPath(policy.baseURL, imageURL); ok {
			imageURL = resolved
		}
	}
	remote := isHTTPImageReference(imageURL) && service.IsGeneratedImageURL(imageURL)
	if remote && (policy.format == "url" && !forceStore || relaycommon.SyncImageClientCanceled(c)) {
		return dto.ImageData{Url: imageURL}, nil
	}
	ctx := imageResponseContext(c)
	mime, clean, err := service.DecodeGeneratedImageBase64Context(ctx, encoded)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return dto.ImageData{}, err
	}
	if err != nil && imageURL != "" {
		// Providers can supply two representations of one result. Validate
		// the alternate before dropping the whole image or storing it.
		if remote {
			_, downloaded, err := service.GetImageFromUrlContext(ctx, imageURL)
			if err != nil {
				if errors.Is(err, context.Canceled) && relaycommon.SyncImageClientCanceled(c) {
					// The upstream result is confirmed. Only delivery was interrupted.
					return dto.ImageData{Url: imageURL}, nil
				}
				return dto.ImageData{}, err
			}
			imageURL = downloaded
		}
		mime, clean, err = service.DecodeGeneratedImageBase64Context(ctx, imageURL)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return dto.ImageData{}, err
		}
	}
	if err != nil {
		return dto.ImageData{}, fmt.Errorf("%w: %v", errInvalidGeneratedImage, err)
	}
	if !relaycommon.SyncImageClientCanceled(c) && (forceStore || policy.format == "url") {
		stored, err := service.SaveTemporaryImageCleanBase64(c, clean, mime)
		if err != nil {
			return dto.ImageData{}, imageStorageFailure(err)
		}
		if policy.format == "url" {
			return dto.ImageData{Url: stored}, nil
		}
	}
	return dto.ImageData{B64Json: clean}, nil
}

func imageTaskImageToOpenAIData(c *gin.Context, image dto.ImageTaskImage, policy imageResponsePolicy) (dto.ImageData, error) {
	imageURL := strings.TrimSpace(image.URL)
	imageBase64 := strings.TrimSpace(image.B64Json)
	if policy.validate || imageURL != "" && imageBase64 != "" {
		return normalizeValidatedImage(c, imageURL, imageBase64, policy)
	}
	switch policy.store {
	case dto.TokenImageStoreForceStoreURLAndBase64:
		data, err := imageTaskImageToStoredURLAndBase64(c, imageURL, imageBase64)
		if err != nil {
			return dto.ImageData{}, err
		}
		if policy.format == "b64_json" {
			return dto.ImageData{B64Json: data.B64Json}, nil
		}
		return dto.ImageData{Url: data.Url}, nil
	}
	if policy.format == "b64_json" {
		if imageBase64 != "" {
			_, cleanBase64, err := service.DecodeBase64FileData(imageBase64)
			if err != nil {
				return dto.ImageData{}, err
			}
			return dto.ImageData{B64Json: cleanBase64}, nil
		}
		if imageURL == "" {
			return dto.ImageData{}, nil
		}
		if !isHTTPImageReference(imageURL) {
			_, cleanBase64, err := service.DecodeBase64FileData(imageURL)
			if err != nil {
				return dto.ImageData{}, err
			}
			return dto.ImageData{B64Json: cleanBase64}, nil
		}
		_, base64Data, err := service.GetImageFromUrlContext(imageResponseContext(c), imageURL)
		if err != nil {
			return dto.ImageData{}, err
		}
		return dto.ImageData{B64Json: base64Data}, nil
	}
	if imageURL != "" {
		if !isHTTPImageReference(imageURL) {
			url, err := service.SaveTemporaryImageBase64(c, imageURL)
			if err != nil {
				return dto.ImageData{}, err
			}
			return dto.ImageData{Url: url}, nil
		}
		return dto.ImageData{Url: imageURL}, nil
	}
	if imageBase64 == "" {
		return dto.ImageData{}, nil
	}
	url, err := service.SaveTemporaryImageBase64(c, imageBase64)
	if err != nil {
		return dto.ImageData{}, err
	}
	return dto.ImageData{Url: url}, nil
}

func imageTaskImageToStoredURLAndBase64(c *gin.Context, imageURL, imageBase64 string) (dto.ImageData, error) {
	if imageBase64 != "" {
		_, cleanBase64, err := service.DecodeBase64FileData(imageBase64)
		if err != nil {
			return dto.ImageData{}, err
		}
		url, err := service.SaveTemporaryImageBase64(c, imageBase64)
		if err != nil {
			return dto.ImageData{}, err
		}
		return dto.ImageData{Url: url, B64Json: cleanBase64}, nil
	}
	if imageURL == "" {
		return dto.ImageData{}, nil
	}
	if !isHTTPImageReference(imageURL) {
		_, cleanBase64, err := service.DecodeBase64FileData(imageURL)
		if err != nil {
			return dto.ImageData{}, err
		}
		url, err := service.SaveTemporaryImageBase64(c, imageURL)
		if err != nil {
			return dto.ImageData{}, err
		}
		return dto.ImageData{Url: url, B64Json: cleanBase64}, nil
	}
	_, base64Data, err := service.GetImageFromUrlContext(imageResponseContext(c), imageURL)
	if err != nil {
		return dto.ImageData{}, err
	}
	url, err := service.SaveTemporaryImageBase64(c, base64Data)
	if err != nil {
		return dto.ImageData{}, err
	}
	return dto.ImageData{Url: url, B64Json: base64Data}, nil
}

func isHTTPImageReference(ref string) bool {
	ref = strings.ToLower(strings.TrimSpace(ref))
	return strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://")
}

func imageResponseContext(c *gin.Context) context.Context {
	if c != nil && c.Request != nil {
		return c.Request.Context()
	}
	return context.Background()
}

func imageResponseItems(data any) []any {
	switch items := data.(type) {
	case []any:
		return items
	case map[string]any:
		return []any{items}
	default:
		return nil
	}
}

func normalizeOpenAIImageResponseByFormat(c *gin.Context, info *relaycommon.RelayInfo, body []byte) ([]byte, bool, error) {
	policy := buildImageResponsePolicy(c, info)
	storageCtx := imageStorageContext(c, info)
	var payload map[string]any
	if err := common.Unmarshal(body, &payload); err != nil {
		return nil, false, err
	}
	dataValue := imageResponseItems(payload["data"])
	if dataValue == nil {
		return body, false, nil
	}
	_, changed := payload["data"].(map[string]any)
	retained := dataValue[:0]
	var confirmedItems []any
	keepPricingData := info != nil && info.TieredBillingSnapshot != nil
	var invalid error
	var storageFailure error
	storageFailures := 0
	for _, item := range dataValue {
		image, ok := item.(map[string]any)
		if !ok {
			if !policy.validate {
				retained = append(retained, item)
			}
			continue
		}
		normalized, err := imageTaskImageToOpenAIData(storageCtx, dto.ImageTaskImage{
			URL:     stringFromImageMap(image, "url"),
			B64Json: stringFromImageMap(image, "b64_json", "base64", "image_base64", "imageBase64"),
		}, policy)
		if err != nil && policy.validate {
			if errors.Is(err, relaycommon.ErrImageStorage) {
				storageFailures++
				storageFailure = err
				if keepPricingData {
					confirmedItems = append(confirmedItems, image)
				}
			} else {
				invalid = err
			}
			continue
		}
		if err != nil {
			return nil, false, err
		}
		retained = append(retained, image)
		if keepPricingData {
			confirmedItems = append(confirmedItems, image)
		}
		if relaycommon.SyncImageClientCanceled(c) {
			continue
		}
		if policy.store == dto.TokenImageStoreForceStoreURLAndBase64 {
			if normalized.Url == "" && normalized.B64Json == "" {
				continue
			}
			if policy.format == "b64_json" {
				if stringFromImageMap(image, "b64_json") != normalized.B64Json {
					image["b64_json"] = normalized.B64Json
					changed = true
				}
				if stringFromImageMap(image, "url") != "" {
					image["url"] = ""
					changed = true
				}
			} else {
				if stringFromImageMap(image, "url") != normalized.Url {
					image["url"] = normalized.Url
					changed = true
				}
				if stringFromImageMap(image, "b64_json") != "" {
					image["b64_json"] = ""
					changed = true
				}
			}
			if _, ok := image["b64_json"]; !ok && policy.format != "b64_json" {
				image["b64_json"] = ""
				changed = true
			}
			if _, ok := image["base64"]; ok {
				image["base64"] = ""
				changed = true
			}
			if _, ok := image["image_base64"]; ok {
				image["image_base64"] = ""
				changed = true
			}
			if _, ok := image["imageBase64"]; ok {
				image["imageBase64"] = ""
				changed = true
			}
			continue
		}
		if policy.format == "b64_json" {
			if normalized.B64Json == "" {
				continue
			}
			if stringFromImageMap(image, "b64_json") != normalized.B64Json {
				image["b64_json"] = normalized.B64Json
				changed = true
			}
			if stringFromImageMap(image, "url") != "" {
				image["url"] = ""
				changed = true
			}
			if stringFromImageMap(image, "base64") != "" {
				image["base64"] = ""
				changed = true
			}
			if stringFromImageMap(image, "image_base64") != "" {
				image["image_base64"] = ""
				changed = true
			}
			if stringFromImageMap(image, "imageBase64") != "" {
				image["imageBase64"] = ""
				changed = true
			}
			continue
		}
		if normalized.Url == "" {
			continue
		}
		if stringFromImageMap(image, "url") != normalized.Url {
			image["url"] = normalized.Url
			changed = true
		}
		if stringFromImageMap(image, "b64_json") != "" {
			image["b64_json"] = ""
			changed = true
		}
		if _, ok := image["b64_json"]; !ok {
			image["b64_json"] = ""
			changed = true
		}
		if _, ok := image["base64"]; ok {
			image["base64"] = ""
			changed = true
		}
		if _, ok := image["image_base64"]; ok {
			image["image_base64"] = ""
			changed = true
		}
		if _, ok := image["imageBase64"]; ok {
			image["imageBase64"] = ""
			changed = true
		}
	}
	// Invalid results do not count. Valid images which failed local storage do.
	confirmed := len(retained) + storageFailures
	if storageFailure != nil && keepPricingData {
		pricing, err := sjson.SetBytes(body, "data", confirmedItems)
		if err != nil {
			return nil, false, err
		}
		info.SetImageBillingResponse(pricing)
	}
	if confirmed < len(dataValue) && info.BillingImageCount != nil && *info.BillingImageCount > confirmed && confirmed > 0 {
		info.UpdateImageCount(int64(confirmed))
	}
	if policy.validate && len(retained) == 0 {
		if storageFailure != nil {
			return nil, false, storageFailure
		}
		if invalid == nil {
			invalid = errors.New("image response contains no completed images")
		}
		return nil, false, invalid
	}
	if len(retained) != len(dataValue) {
		changed = true
	}
	if !changed {
		return body, false, nil
	}
	// Only rewrite the image list. Leave raw usage and provider fields intact.
	normalized, err := sjson.SetBytes(body, "data", retained)
	return normalized, true, err
}

func imageStorageContext(c *gin.Context, info *relaycommon.RelayInfo) *gin.Context {
	if c == nil || info == nil || !info.UserSetting.ImageStorage.IsReady() {
		return c
	}
	if _, ok := common.GetContextKeyType[dto.UserSetting](c, constant.ContextKeyUserSetting); ok {
		return c
	}
	common.SetContextKey(c, constant.ContextKeyUserSetting, info.UserSetting)
	return c
}

func stringFromImageMap(image map[string]any, keys ...string) string {
	for _, key := range keys {
		value, _ := image[key].(string)
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func fetchImageTaskResultOnce(ctx context.Context, baseURL, key, upstreamTaskID string, settings dto.ChannelSettings) ([]byte, int, error) {
	profile := configurableImageProfileFromSettings(settings)
	var req *http.Request
	var err error
	if profile != nil {
		req, err = buildConfigurableImageTaskFetchRequest(baseURL, key, upstreamTaskID, profile)
	} else {
		req, err = buildImageTaskFetchRequest(baseURL, key, upstreamTaskID)
	}
	if err != nil {
		return nil, 0, err
	}
	client, err := service.GetHttpClientWithProxySettings(settings.Proxy, settings)
	if err != nil {
		return nil, 0, err
	}
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return nil, 0, err
	}
	body, err := common.ReadImageResponse(resp)
	if err != nil {
		return nil, 0, err
	}
	return body, resp.StatusCode, nil
}

func normalizeImageTaskResultForRelay(resp dto.ImageTaskResponse) (model.TaskStatus, string, string, string) {
	state := strings.ToLower(strings.TrimSpace(resp.State))
	switch state {
	case "running", "processing":
		return model.TaskStatusInProgress, imageTaskProgress(resp.Progress, "0%"), "", firstRelayImageURL(resp.Data.Images)
	case "queued", "submitted", "pending":
		return model.TaskStatusQueued, imageTaskProgress(resp.Progress, "0%"), "", firstRelayImageURL(resp.Data.Images)
	case "succeeded", "success", "done":
		return model.TaskStatusSuccess, imageTaskProgress(resp.Progress, "100%"), "", firstRelayImageURL(resp.Data.Images)
	case "failed", "failure", "error", "cancelled", "canceled":
		return model.TaskStatusFailure, imageTaskProgress(resp.Progress, "100%"), imageTaskFailReasonForRelay(resp.Error), firstRelayImageURL(resp.Data.Images)
	default:
		if len(resp.Data.Images) > 0 {
			return model.TaskStatusSuccess, imageTaskProgress(resp.Progress, "100%"), "", firstRelayImageURL(resp.Data.Images)
		}
		return model.TaskStatusInProgress, imageTaskProgress(resp.Progress, "0%"), "", ""
	}
}

func imageTaskProgress(progress int, fallback string) string {
	if progress <= 0 {
		return fallback
	}
	return fmt.Sprintf("%d%%", progress)
}

func firstRelayImageURL(images []dto.ImageTaskImage) string {
	if len(images) == 0 {
		return ""
	}
	return strings.TrimSpace(images[0].URL)
}

func imageTaskFailReasonForRelay(errData map[string]any) string {
	if len(errData) == 0 {
		return ""
	}
	if msg, ok := errData["message"].(string); ok && strings.TrimSpace(msg) != "" {
		return msg
	}
	if msg, ok := errData["msg"].(string); ok && strings.TrimSpace(msg) != "" {
		return msg
	}
	return ""
}

func ImageTaskFetch(c *gin.Context) *dto.TaskError {
	taskID := c.Param("id")
	if taskID == "" {
		taskID = c.Param("task_id")
	}
	if taskID == "" {
		return service.TaskErrorWrapperLocal(errors.New("task id is required"), "invalid_request", http.StatusBadRequest)
	}

	userID := c.GetInt("id")
	task, exist, err := model.GetByTaskId(userID, taskID)
	if err != nil {
		return service.TaskErrorWrapper(err, "get_task_failed", http.StatusInternalServerError)
	}
	if !exist || !service.IsImageAsyncTask(task) {
		return service.TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
	}
	c.Header("Cache-Control", "no-store")
	if task.PrivateData.PendingImageSettlement != nil {
		_, err = service.RetryImageSettlement(c.Request.Context(), task)
		return writeRefreshedImageTask(c, task, err)
	}
	billed := task.PrivateData.BillingContext != nil
	if task.Status == model.TaskStatusFailure || billed && task.Status == model.TaskStatusSuccess ||
		task.PrivateData.AsyncImage && strings.TrimSpace(task.PrivateData.UpstreamTaskID) == "" {
		return writeStoredImageTask(c, task)
	}
	task, err = task.ImageRetentionView(common.GetTimestamp())
	if err != nil {
		return service.TaskErrorWrapperLocal(errors.New("invalid saved image result"), "invalid_task_result", http.StatusInternalServerError)
	}
	if task.ImageContentExpired(common.GetTimestamp()) {
		output, err := imageTaskResponseWithRetention(task, task.Data)
		if err != nil {
			return service.TaskErrorWrapperLocal(errors.New("invalid saved image result"), "invalid_task_result", http.StatusInternalServerError)
		}
		c.Data(http.StatusOK, "application/json", output)
		return nil
	}

	body, statusCode, err := fetchImageTaskFromUpstream(c.Request.Context(), task)
	if err != nil {
		return service.TaskErrorWrapper(err, "fetch_task_failed", http.StatusInternalServerError)
	}
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		return service.TaskErrorWrapper(fmt.Errorf("%s", body[:min(len(body), 2048)]), "fetch_task_failed", statusCode)
	}

	// Upstream latency can cross the deadline. Check again before URL uploads.
	if task.ImageContentExpired(common.GetTimestamp()) {
		output, err := imageTaskResponseWithRetention(task, task.Data)
		if err != nil {
			return service.TaskErrorWrapperLocal(errors.New("invalid saved image result"), "invalid_task_result", http.StatusInternalServerError)
		}
		c.Data(http.StatusOK, "application/json", output)
		return nil
	}
	if billed {
		if profile := configurableImageProfileForTask(task); profile != nil {
			if normalized, ok, err := configurable.ImageTaskResponseBytesFromProfile(imagePollFallbackID(task, task.GetUpstreamTaskID()), profile, body); err != nil {
				return service.TaskErrorWrapper(err, "convert_task_failed", http.StatusInternalServerError)
			} else if ok {
				body = normalized
			}
		}
		err := service.ApplyFetchedImageTask(c.Request.Context(), task, body)
		return writeRefreshedImageTask(c, task, err)
	}
	output, err := convertImageTaskResponse(task, body)
	if err == nil {
		output, err = imageTaskResponseWithRetention(task, output)
	}
	if err != nil {
		return service.TaskErrorWrapper(err, "convert_task_failed", http.StatusInternalServerError)
	}

	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(http.StatusOK)
	_, _ = c.Writer.Write(output)
	return nil
}

func writeRefreshedImageTask(c *gin.Context, task *model.Task, updateErr error) *dto.TaskError {
	fresh, exists, err := model.GetByTaskId(task.UserId, task.TaskID)
	if err != nil {
		return service.TaskErrorWrapper(err, "get_task_failed", http.StatusInternalServerError)
	}
	if !exists {
		return service.TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
	}
	if updateErr != nil && fresh.PrivateData.PendingImageSettlement == nil && fresh.Status != model.TaskStatusSuccess {
		return service.TaskErrorWrapper(updateErr, "update_task_failed", http.StatusInternalServerError)
	}
	return writeStoredImageTask(c, fresh)
}

func writeStoredImageTask(c *gin.Context, task *model.Task) *dto.TaskError {
	output, err := storedImageTaskResponseBytes(task)
	if err != nil {
		return service.TaskErrorWrapper(err, "convert_task_failed", http.StatusInternalServerError)
	}
	c.Data(http.StatusOK, "application/json", output)
	return nil
}

func storedImageTaskResponseBytes(task *model.Task) ([]byte, error) {
	if task.Status == model.TaskStatusFailure {
		// A timeout can finalize the row while Data still contains a running snapshot.
		var saved struct {
			State string         `json:"state"`
			Error map[string]any `json:"error"`
		}
		_ = common.Unmarshal(task.Data, &saved)
		status, _, _, _ := normalizeImageTaskResultForRelay(dto.ImageTaskResponse{State: saved.State})
		if status != model.TaskStatusFailure {
			saved.Error = nil
		}
		if task.FailReason != "" {
			if saved.Error == nil {
				saved.Error = make(map[string]any, 1)
			}
			saved.Error["message"] = task.FailReason
		}
		return imageTaskStateResponseBytes(task, dto.ImageTaskData{}, saved.Error)
	}
	view, err := task.ImageRetentionView(common.GetTimestamp())
	if err != nil {
		return nil, err
	}
	if view.PrivateData.PendingImageSettlement != nil {
		view.Progress = "99%"
		return imageTaskStateResponseBytes(view, dto.ImageTaskData{}, nil)
	}
	if view.ImageContentExpired(common.GetTimestamp()) {
		return imageTaskResponseWithRetention(view, view.Data)
	}
	body, err := convertLocalImageTaskResponse(view)
	if err != nil {
		return nil, err
	}
	return imageTaskResponseWithRetention(view, body)
}

func convertLocalImageTaskResponse(task *model.Task) ([]byte, error) {
	if task == nil {
		return nil, fmt.Errorf("missing task")
	}
	if len(task.Data) > 0 {
		var response dto.ImageTaskResponse
		if err := common.Unmarshal(task.Data, &response); err == nil {
			if task.PrivateData.UpstreamTaskID != "" {
				response.ID = task.TaskID
				response.Usage = nil
				response.State = common.GetStringIfEmpty(response.State, mapTaskStatusToSimple(task.Status))
				response.CreateTime = firstNonZeroInt64(response.CreateTime, task.CreatedAt)
				response.UpdateTime = firstNonZeroInt64(response.UpdateTime, task.UpdatedAt)
				response.Action = common.GetStringIfEmpty(response.Action, task.Action)
				body, err := common.Marshal(response)
				if err != nil {
					return nil, err
				}
				return imageTaskResponseWithURLImages(nil, body)
			}
			if response.ID == task.TaskID && strings.TrimSpace(response.State) != "" {
				return imageTaskResponseWithURLImages(nil, task.Data)
			}
		}
	}
	return imageTaskStateResponseBytes(task, dto.ImageTaskData{}, nil)
}

func fetchImageTaskFromUpstream(ctx context.Context, task *model.Task) ([]byte, int, error) {
	channelModel, err := model.RequirePlatformChannel(model.GetChannelById(task.ChannelId, true))
	if err != nil {
		return nil, 0, err
	}
	baseURL := channelModel.GetBaseURL()
	if baseURL == "" && channelModel.Type >= 0 && channelModel.Type < len(constant.ChannelBaseURLs) {
		baseURL = constant.GetChannelBaseURL(channelModel.Type)
	}
	baseURL = task.VideoBaseURL(baseURL)
	if strings.TrimSpace(baseURL) == "" {
		return nil, 0, fmt.Errorf("channel base url is empty")
	}

	key, err := task.SubmissionKey(channelModel)
	if err != nil {
		return nil, 0, err
	}
	profile := configurableImageProfileFromChannel(channelModel)
	var req *http.Request
	if profile != nil {
		req, err = buildConfigurableImageTaskFetchRequest(baseURL, key, task.GetUpstreamTaskID(), profile)
	} else {
		req, err = buildImageTaskFetchRequest(baseURL, key, task.GetUpstreamTaskID())
	}
	if err != nil {
		return nil, 0, err
	}

	client, err := service.GetHttpClientWithProxy(channelModel.GetSetting().Proxy)
	if err != nil {
		return nil, 0, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := service.WithoutRedirects(client).Do(req.WithContext(ctx))
	if err != nil {
		return nil, 0, err
	}
	body, err := common.ReadImageResponse(resp)
	if err != nil {
		return nil, 0, err
	}
	return body, resp.StatusCode, nil
}

// The response can cross the age boundary between conversion and application.
// Only the service decides whether it is overdue. Keep the provider ID intact
// on billable polls. convertLocalImageTaskResponse supplies the public ID.
func imagePollFallbackID(task *model.Task, id string) string {
	if task != nil && task.PrivateData.AsyncImage && task.PrivateData.BillingContext != nil {
		return ""
	}
	return id
}

func FetchConfigurableImageTaskForPolling(ctx context.Context, ch *model.Channel, task *model.Task, upstreamTaskID, key, proxy string) ([]byte, int, bool, error) {
	if ch == nil || ch.Type != constant.ChannelTypeConfigurable {
		return nil, 0, false, nil
	}
	profile := configurableImageProfileFromChannel(ch)
	if profile == nil {
		return nil, 0, false, nil
	}
	baseURL := ch.GetBaseURL()
	if strings.TrimSpace(baseURL) == "" && ch.Type >= 0 && ch.Type < len(constant.ChannelBaseURLs) {
		baseURL = constant.GetChannelBaseURL(ch.Type)
	}
	if task != nil {
		baseURL = task.VideoBaseURL(baseURL)
	}
	if strings.TrimSpace(baseURL) == "" {
		return nil, 0, true, fmt.Errorf("channel base url is empty")
	}
	if strings.TrimSpace(upstreamTaskID) == "" && task != nil {
		upstreamTaskID = task.GetUpstreamTaskID()
	}
	req, err := buildConfigurableImageTaskFetchRequest(baseURL, key, upstreamTaskID, profile)
	if err != nil {
		return nil, 0, true, err
	}
	client, err := service.GetHttpClientWithProxy(proxy)
	if err != nil {
		return nil, 0, true, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := service.WithoutRedirects(client).Do(req.WithContext(ctx))
	if err != nil {
		return nil, 0, true, err
	}
	body, err := common.ReadImageResponse(resp)
	if err != nil {
		return nil, 0, true, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return body, resp.StatusCode, true, nil
	}
	normalized, ok, err := configurable.ImageTaskResponseBytesFromProfile(imagePollFallbackID(task, upstreamTaskID), profile, body)
	if err != nil {
		return nil, resp.StatusCode, true, err
	}
	if ok {
		normalized, err = imageTaskResponseWithURLImages(nil, normalized)
		if err != nil {
			return nil, resp.StatusCode, true, err
		}
		return normalized, resp.StatusCode, true, nil
	}
	return body, resp.StatusCode, true, nil
}

func buildImageTaskFetchRequest(baseURL, key, upstreamTaskID string) (*http.Request, error) {
	taskPath := "/v1/tasks/" + upstreamTaskID
	requestURL := relaycommon.GetFullRequestURL(baseURL, taskPath, constant.ChannelTypeOpenAI)
	req, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if strings.TrimSpace(key) != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return req, nil
}

func buildConfigurableImageTaskFetchRequest(baseURL, key, upstreamTaskID string, profile *configurable.Profile) (*http.Request, error) {
	if profile == nil || !strings.EqualFold(strings.TrimSpace(profile.MediaType), "image") {
		return nil, fmt.Errorf("configurable image profile not found")
	}
	requestURL := strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(strings.ReplaceAll(profile.Fetch.Path, "{task_id}", upstreamTaskID), "/")
	method := strings.ToUpper(strings.TrimSpace(profile.Fetch.Method))
	if method == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequest(method, requestURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if strings.TrimSpace(key) != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	configurable.ApplyConfiguredHeaders(req, profile.Fetch.Headers, key, upstreamTaskID)
	return req, nil
}

func configurableImageProfileFromSettings(settings dto.ChannelSettings) *configurable.Profile {
	if settings.Protocol == nil || strings.TrimSpace(settings.Protocol.ProfileID) == "" {
		return nil
	}
	profile, ok := configurable.GetProfile(settings.Protocol.ProfileID)
	if !ok || !strings.EqualFold(strings.TrimSpace(profile.MediaType), "image") {
		return nil
	}
	return profile
}

func configurableImageProfileFromChannel(channelModel *model.Channel) *configurable.Profile {
	if channelModel == nil || channelModel.Type != constant.ChannelTypeConfigurable {
		return nil
	}
	return configurableImageProfileFromSettings(channelModel.GetSetting())
}

func convertImageTaskResponse(task *model.Task, body []byte) ([]byte, error) {
	if profile := configurableImageProfileForTask(task); profile != nil {
		if normalized, ok, err := configurable.ImageTaskResponseBytesFromProfile(task.GetUpstreamTaskID(), profile, body); ok || err != nil {
			if err != nil {
				return normalized, err
			}
			return imageTaskResponseWithURLImages(nil, normalized)
		}
	}

	var upstream imageAsyncTaskResponse
	if err := common.Unmarshal(body, &upstream); err != nil {
		return nil, err
	}

	response := dto.ImageTaskResponse{
		ID:         task.TaskID,
		State:      upstream.State,
		Progress:   upstream.Progress,
		CreateTime: firstNonZeroInt64(upstream.CreateTime, task.CreatedAt),
		UpdateTime: firstNonZeroInt64(upstream.UpdateTime, task.UpdatedAt),
		Action:     common.GetStringIfEmpty(upstream.Action, task.Action),
		Data:       upstream.Data,
	}
	if response.State == "" {
		response.State = mapTaskStatusToSimple(task.Status)
	}
	normalized, err := common.Marshal(response)
	if err != nil {
		return nil, err
	}
	return imageTaskResponseWithURLImages(nil, normalized)
}

func imageTaskResponseWithURLImages(c *gin.Context, body []byte) ([]byte, error) {
	var response dto.ImageTaskResponse
	if err := common.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	changed := false
	for i, image := range response.Data.Images {
		if strings.TrimSpace(image.URL) != "" || strings.TrimSpace(image.B64Json) == "" {
			continue
		}
		imageURL, err := service.SaveTemporaryImageBase64(c, image.B64Json)
		if err != nil {
			return nil, err
		}
		response.Data.Images[i].URL = imageURL
		response.Data.Images[i].B64Json = ""
		changed = true
	}
	if !changed {
		return body, nil
	}
	return common.Marshal(response)
}

func configurableImageProfileForTask(task *model.Task) *configurable.Profile {
	if task == nil || task.ChannelId <= 0 {
		return nil
	}
	channelModel, err := model.RequirePlatformChannel(model.GetChannelById(task.ChannelId, true))
	if err != nil {
		return nil
	}
	return configurableImageProfileFromChannel(channelModel)
}

func firstNonZeroInt64(value int64, fallback int64) int64 {
	if value != 0 {
		return value
	}
	return fallback
}
