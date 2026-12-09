package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// TaskSubmitAcceptedKey records HTTP acceptance before response parsing or persistence.
const TaskSubmitAcceptedKey = relaycommon.TaskSubmitAcceptedKey

type TaskSubmitResult struct {
	UpstreamTaskID string
	TaskData       []byte
	Platform       constant.TaskPlatform
	Quota          int
	response       *taskSubmitResponse
}

// Task adaptors render a short, non-streaming acknowledgement in DoResponse.
// Keep its headers and bytes private until the controller has stored the task.
type taskSubmitResponse struct {
	gin.ResponseWriter
	header  http.Header
	body    bytes.Buffer
	status  int
	written bool
}

func (w *taskSubmitResponse) Header() http.Header { return w.header }
func (w *taskSubmitResponse) Status() int         { return w.status }
func (w *taskSubmitResponse) Size() int {
	if !w.written {
		return -1
	}
	return w.body.Len()
}
func (w *taskSubmitResponse) Written() bool { return w.written }
func (w *taskSubmitResponse) WriteHeader(code int) {
	if !w.written {
		w.status = code
	}
}
func (w *taskSubmitResponse) WriteHeaderNow() { w.written = true }
func (w *taskSubmitResponse) Flush()          { w.WriteHeaderNow() }
func (w *taskSubmitResponse) Write(p []byte) (int, error) {
	w.WriteHeaderNow()
	return w.body.Write(p)
}
func (w *taskSubmitResponse) WriteString(s string) (int, error) {
	w.WriteHeaderNow()
	return w.body.WriteString(s)
}

func (r *TaskSubmitResult) PublishResponse(c *gin.Context) {
	if w := r.response; w != nil && w.written {
		for key, values := range w.header {
			c.Writer.Header()[key] = values
		}
		c.Data(w.status, w.header.Get("Content-Type"), w.body.Bytes())
	}
}

func nativeAsyncVideo(info *relaycommon.RelayInfo) bool {
	name := info.UpstreamModelName
	switch info.ChannelType {
	case constant.ChannelTypeMiniMax:
		return name == "MiniMax-H3" || name == "MiniMax-H3-Max"
	case constant.ChannelTypeVertexAi:
		return strings.HasPrefix(name, "gemini-omni-")
	case constant.ChannelTypeKling:
		return name == "kling-4.0"
	case constant.ChannelTypeXai:
		return strings.HasPrefix(name, "grok-imagine-video")
	case constant.ChannelTypeVidu:
		return strings.HasPrefix(name, "viduq3") || name == "viduq4-preview"
	}
	return false
}

// ResolveOriginTask 处理基于已有任务的提交（remix / continuation）：
// 查找原始任务、从中提取模型名称、将渠道锁定到原始任务的渠道
// （通过 info.LockedChannel，重试时复用原渠道和账号），
// 以及提取 OtherRatios（时长、分辨率）。
// 该函数在控制器的重试循环之前调用一次，其结果通过 info 字段和上下文持久化。
func ResolveOriginTask(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	// 检测 remix action
	path := c.Request.URL.Path
	if strings.Contains(path, "/v1/videos/") && strings.HasSuffix(path, "/remix") {
		info.Action = constant.TaskActionRemix
	}

	// 提取 remix 任务的 video_id
	if info.Action == constant.TaskActionRemix {
		videoID := c.Param("video_id")
		if strings.TrimSpace(videoID) == "" {
			return service.TaskErrorWrapperLocal(fmt.Errorf("video_id is required"), "invalid_request", http.StatusBadRequest)
		}
		info.OriginTaskID = videoID
	}

	if info.OriginTaskID == "" {
		return nil
	}

	// 查找原始任务
	var originTask *model.Task
	var exist bool
	var err error
	if c.Param("video_id") == info.OriginTaskID {
		originTask, exist, err = service.LookupVideoTask(c)
	} else {
		originTask, exist, err = model.GetByTaskId(info.UserId, info.OriginTaskID)
	}
	if err != nil {
		return service.TaskErrorWrapper(err, "get_origin_task_failed", http.StatusInternalServerError)
	}
	if !exist {
		return service.TaskErrorWrapperLocal(errors.New("task_origin_not_exist"), "task_not_exist", http.StatusBadRequest)
	}

	// 从原始任务推导模型名称
	if info.Action == constant.TaskActionRemix || info.OriginModelName == "" {
		if originTask.Properties.OriginModelName != "" {
			info.OriginModelName = originTask.Properties.OriginModelName
		} else if originTask.Properties.UpstreamModelName != "" {
			info.OriginModelName = originTask.Properties.UpstreamModelName
		} else {
			var taskData map[string]interface{}
			_ = common.Unmarshal(originTask.Data, &taskData)
			if m, ok := taskData["model"].(string); ok && m != "" {
				info.OriginModelName = m
			}
		}
	}

	if accessErr := service.CheckVideoTaskAccess(c, originTask); accessErr != nil {
		return accessErr
	}
	if originTask.AwaitingBilling() {
		return service.VideoSettlementPendingError(c)
	}
	ch, err := model.RequirePlatformChannel(model.GetChannelById(originTask.ChannelId, true))
	if err != nil || ch == nil || ch.Status != common.ChannelStatusEnabled {
		return service.TaskErrorWrapperLocal(errors.New("original task channel unavailable"), "channel_not_found", http.StatusBadRequest)
	}
	if info.Action == constant.TaskActionRemix && ch.Type != constant.ChannelTypeSora && ch.Type != constant.ChannelTypeOpenAI {
		return service.TaskErrorWrapperLocal(errors.New("original task does not support video remix"), "unsupported_task_action", http.StatusBadRequest)
	}
	key, err := originTask.SubmissionKey(ch)
	if err != nil {
		return service.TaskErrorWrapperLocal(err, "channel_no_available_key", http.StatusServiceUnavailable)
	}
	// Remix creates a new paid task. The original credential and model must
	// still be enabled for this caller's route.
	if raw, pinned := common.GetContextKey(c, constant.ContextKeyTokenSpecificChannelId); pinned {
		if fmt.Sprint(raw) != strconv.Itoa(ch.Id) {
			return service.TaskErrorWrapperLocal(errors.New("original channel outside token scope"), "channel_not_allowed", http.StatusForbidden)
		}
	} else {
		group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
		groups := service.ResolveTokenGroupChain(c, group)
		if len(groups) == 0 {
			if group == "auto" {
				groups = service.GetUserAutoGroup(info.UserGroup)
			} else {
				groups = []string{group}
			}
		}
		var selected string
		for _, candidate := range groups {
			if model.IsChannelEnabledForGroupModel(candidate, info.OriginModelName, ch.Id) {
				selected = candidate
				break
			}
		}
		if selected == "" {
			return service.TaskErrorWrapperLocal(errors.New("original model outside token group"), "model_not_allowed", http.StatusForbidden)
		}
		info.UsingGroup = selected
		common.SetContextKey(c, constant.ContextKeyUsingGroup, selected)
		common.SetContextKey(c, constant.ContextKeyAutoGroup, selected)
	}
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		limits, _ := common.GetContextKeyType[map[string]bool](c, constant.ContextKeyTokenModelLimit)
		if _, ok := limits[ratio_setting.FormatMatchingModelName(info.OriginModelName)]; !ok || info.OriginModelName == "" {
			return service.TaskErrorWrapperLocal(errors.New("original model outside token scope"), "model_not_allowed", http.StatusForbidden)
		}
	}
	_, index, keyErr := ch.GetNextEnabledKeyMatching(func(candidate string, _ int) bool { return candidate == key })
	if keyErr != nil {
		return service.TaskErrorWrapperLocal(errors.New("original task credential unavailable"), "channel_no_available_key", http.StatusServiceUnavailable)
	}
	info.OriginTaskKeyIndex = index
	info.LockedChannel = ch
	info.OriginTaskID = originTask.GetUpstreamTaskID()
	info.OriginTaskKey, info.OriginTaskBaseURL = key, originTask.VideoBaseURL(ch.GetBaseURL())

	// 提取 remix 参数（时长、分辨率 → OtherRatios）
	if info.Action == constant.TaskActionRemix {
		if originTask.PrivateData.BillingContext != nil {
			// 新的 remix 逻辑：直接从原始任务的 BillingContext 中提取 OtherRatios（如果存在）
			for s, f := range originTask.PrivateData.BillingContext.OtherRatios {
				info.PriceData.AddOtherRatio(s, f)
			}
		} else {
			// 旧的 remix 逻辑：直接从 task data 解析 seconds 和 size（如果存在）
			var taskData map[string]interface{}
			_ = common.Unmarshal(originTask.Data, &taskData)
			secondsStr, _ := taskData["seconds"].(string)
			seconds, _ := strconv.Atoi(secondsStr)
			if seconds <= 0 {
				seconds = 4
			}
			if seconds > relaycommon.MaxTaskDurationSeconds {
				seconds = relaycommon.MaxTaskDurationSeconds
			}
			sizeStr, _ := taskData["size"].(string)
			info.PriceData.AddOtherRatio("seconds", float64(seconds))
			info.PriceData.AddOtherRatio("size", 1)
			if sizeStr == "1792x1024" || sizeStr == "1024x1792" {
				info.PriceData.AddOtherRatio("size", 1.666667)
			}
		}
	}

	return nil
}

// RelayTaskSubmit 完成 task 提交的全部流程（每次尝试调用一次）：
// 刷新渠道元数据 → 确定 platform/adaptor → 验证请求 →
// 估算计费(EstimateBilling) → 计算价格 → 预扣或补足额度 →
// 构建/发送/解析上游请求 → 提交后计费调整(AdjustBillingOnSubmit)。
// 控制器负责 defer Refund 和成功后 Settle。
func RelayTaskSubmit(c *gin.Context, info *relaycommon.RelayInfo) (result *TaskSubmitResult, submitErr *dto.TaskError) {
	if info.TaskRelayInfo != nil {
		info.InlineVideoResult = nil
	}
	if info.TaskRelayInfo != nil && info.TokenStack != nil {
		// Rebuild price inputs when a retry selects another provider.
		info.TokenStack = nil
		info.BillingRequestInput = nil
	}
	info.InitChannelMeta(c)
	sandChannel := info.ChannelType == constant.ChannelTypeConfigurable && info.ChannelSetting.Protocol != nil &&
		relaycommon.IsSandVideoProfile(info.ChannelSetting.Protocol.ProfileID)
	sandEntry := relaycommon.IsSandVideoProfile(c.GetString("configurable_native_profile_id"))
	if sandEntry && !sandChannel {
		return nil, service.TaskErrorWrapperLocal(errors.New("selected channel does not support the Sand AI API"), "invalid_channel", http.StatusBadRequest)
	}
	if c.GetString(relaycommon.MagiNativeModeKey) != "" && (info.ChannelType != constant.ChannelTypeConfigurable ||
		info.ChannelSetting.Protocol == nil || sandChannel || !relaycommon.IsMagiVideoProfile(info.ChannelSetting.Protocol.ProfileID)) {
		return nil, service.TaskErrorWrapperLocal(errors.New("selected channel does not support the MAGI-2 protocol"), "invalid_channel", http.StatusBadRequest)
	}

	// 1. 确定 platform → 创建适配器 → 验证请求
	platform := constant.TaskPlatform(c.GetString("platform"))
	if platform == "" {
		platform = GetTaskPlatform(c)
	}
	adaptor := GetTaskAdaptor(platform)
	if adaptor == nil {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("invalid api platform: %s", platform), "invalid_api_platform", http.StatusBadRequest)
	}
	adaptor.Init(info)
	// Legacy endpoints can infer a model from the validated request or action.
	// Named models must be mapped before validation selects a provider operation.
	modelKnown := info.OriginModelName != ""
	if !modelKnown {
		if taskErr := adaptor.ValidateRequestAndSetAction(c, info); taskErr != nil {
			return nil, taskErr
		}
	}

	// 2. 确定模型名称
	modelName := info.OriginModelName
	if modelName == "" {
		modelName = service.CoverTaskActionToModelName(platform, info.Action)
	}

	// 2.5 应用渠道的模型映射（与同步任务对齐）
	info.OriginModelName = modelName
	info.UpstreamModelName = modelName
	if err := helper.ModelMappedHelper(c, info, nil); err != nil {
		return nil, service.TaskErrorWrapperLocal(err, "model_mapping_failed", http.StatusBadRequest)
	}
	if modelKnown {
		if taskErr := adaptor.ValidateRequestAndSetAction(c, info); taskErr != nil {
			return nil, taskErr
		}
	}
	// Re-check after mapping so a generic model alias cannot bypass a
	// model-specific duration limit when it resolves to Seedance upstream.
	if taskReq, err := relaycommon.GetTaskRequest(c); err == nil {
		if taskErr := relaycommon.ValidateTaskDurationBoundsForRelay(taskReq, info); taskErr != nil {
			return nil, taskErr
		}
	}
	var requestBody io.Reader
	tokenStack := info.ChannelType == constant.ChannelTypeConfigurable && info.ChannelSetting.Protocol != nil &&
		info.ChannelSetting.Protocol.ProfileID == relaycommon.TokenStackProfileID
	asyncVideo := nativeAsyncVideo(info)
	if tokenStack || asyncVideo {
		var err error
		requestBody, err = adaptor.BuildRequestBody(c, info)
		if err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "invalid_request", http.StatusBadRequest)
		}
	}

	// 3. 预生成公开 task ID（仅首次）
	if info.PublicTaskID == "" {
		if sandEntry && relaycommon.CanonicalTaskProfile(info.ChannelSetting.Protocol.ProfileID) == relaycommon.OfficialMagiProfileID {
			// The Sand API contract uses a positive decimal int64 string.
			id, err := rand.Int(rand.Reader, big.NewInt(1<<63-1))
			if err != nil {
				return nil, service.TaskErrorWrapperLocal(err, "generate_task_id_failed", http.StatusInternalServerError)
			}
			info.PublicTaskID = strconv.FormatInt(id.Int64()+1, 10)
		} else {
			info.PublicTaskID = model.GenerateTaskID()
		}
	}

	// 4. 价格计算：基础模型价格
	info.OriginModelName = modelName
	estimated := helper.TaskEstimatedCompletionTokens
	if tokenStack {
		estimated = info.TokenStack.EstimatedOutputTokens(info.UpstreamModelName)
	}
	priceData, priceDataErr := helper.TaskPrice(c, info, estimated)
	if priceDataErr != nil {
		return nil, service.TaskErrorWrapper(priceDataErr, "model_price_error", http.StatusBadRequest)
	}
	info.PriceData = priceData

	// 5. 计费估算：让适配器根据用户请求提供 OtherRatios（时长、分辨率等）
	//    必须在 ModelPriceHelperPerCall 之后调用（它会重建 PriceData）。
	//    ResolveOriginTask 可能已在 remix 路径中预设了 OtherRatios，此处合并。
	if estimatedRatios := adaptor.EstimateBilling(c, info); len(estimatedRatios) > 0 {
		for k, v := range estimatedRatios {
			info.PriceData.AddOtherRatio(k, v)
		}
	}

	// 6. 将 OtherRatios 应用到基础额度
	applyTaskOtherRatios(info, modelName)

	// Reserve the selected channel's estimate before dispatching a paid task.
	if info.Billing == nil && !info.PriceData.FreeModel {
		info.ForcePreConsume = true
		if apiErr := service.PreConsumeBilling(c, info.PriceData.Quota, info); apiErr != nil {
			return nil, service.TaskErrorFromAPIError(apiErr)
		}
	} else if info.Billing != nil && info.PriceData.Quota > info.Billing.GetPreConsumedQuota() {
		if err := info.Billing.Reserve(info.PriceData.Quota); err != nil {
			return nil, service.TaskErrorFromAPIError(types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry()))
		}
		info.FinalPreConsumedQuota = info.Billing.GetPreConsumedQuota()
	}

	// 8. 构建请求体
	if requestBody == nil {
		var err error
		requestBody, err = adaptor.BuildRequestBody(c, info)
		if err != nil {
			return nil, service.TaskErrorWrapper(err, "build_request_failed", http.StatusInternalServerError)
		}
	}

	// 9. 发送请求
	c.Set(common.UpstreamRequestIdKey, "")
	c.Set(relaycommon.TaskSubmitReceiptKey, "")
	if info.TaskRelayInfo != nil {
		info.SandQueryPath = ""
		if sandChannel {
			info.SandQueryPath = c.GetString("sand_query_path")
			info.SandArk = c.GetBool("sand_ark")
		}
	}
	if err := service.SetTaskDispatch(info, true); err != nil {
		return nil, service.TaskErrorWrapperLocal(err, "task_reservation_failed", http.StatusServiceUnavailable)
	}
	defer func() {
		if submitErr != nil && result == nil && !c.GetBool(TaskSubmitAcceptedKey) {
			if err := service.SetTaskDispatch(info, false); err != nil {
				submitErr = service.TaskErrorWrapperLocal(err, "task_reservation_failed", http.StatusServiceUnavailable)
			}
		}
	}()
	resp, err := adaptor.DoRequest(c, info, requestBody)
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "do_request_failed", http.StatusInternalServerError)
	}
	// Every successful submit can already represent billable upstream work.
	// Adaptors can release the reservation on a positively identified rejection.
	if resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		c.Set(TaskSubmitAcceptedKey, true)
	}
	if resp == nil || resp.Body == nil {
		c.Set(TaskSubmitAcceptedKey, true)
		return nil, service.TaskErrorWrapper(errors.New("empty upstream submission response"), "invalid_response", http.StatusBadGateway)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		responseBody, _ := io.ReadAll(resp.Body)
		taskErr := service.TaskErrorWrapper(fmt.Errorf("%s", string(responseBody)), "fail_to_fetch_task", resp.StatusCode)
		if c.GetString("configurable_native_profile_id") != "" {
			taskErr.RawBody = responseBody
		}
		if sandChannel && relaycommon.CanonicalTaskProfile(info.ChannelSetting.Protocol.ProfileID) == relaycommon.OfficialMagiProfileID {
			// A server error can arrive after Sand AI has dispatched the generation.
			taskErr.SkipRetry = resp.StatusCode >= http.StatusInternalServerError
			if id := configurable.SandErrorGenerationID(responseBody); id != "" {
				// A short read can still deliver the complete JSON error receipt.
				info.PublicTaskID = id
				return &TaskSubmitResult{UpstreamTaskID: id, TaskData: responseBody, Platform: platform, Quota: info.PriceData.Quota}, taskErr
			}
		}
		// A timeout or a conflict from an intermediary can arrive after the
		// provider accepted a non-idempotent video POST.
		sandUnconfirmed := sandChannel && (resp.StatusCode == http.StatusRequestTimeout ||
			resp.StatusCode == http.StatusConflict || resp.StatusCode >= http.StatusInternalServerError)
		if sandUnconfirmed || relaycommon.UnconfirmedTaskHTTPStatus(resp.StatusCode, responseBody) {
			c.Set(TaskSubmitAcceptedKey, true)
			taskErr.SkipRetry = true
		}
		return nil, taskErr
	}

	// 10. 返回 OtherRatios 给下游（header 必须在 DoResponse 写 body 之前设置）
	otherRatios := info.PriceData.CloneOtherRatios()
	if otherRatios == nil {
		otherRatios = map[string]float64{}
	}
	ratiosJSON, _ := common.Marshal(otherRatios)
	c.Header("X-New-Api-Other-Ratios", string(ratiosJSON))

	// 11. 解析响应
	writer := c.Writer
	pending := &taskSubmitResponse{ResponseWriter: writer, header: make(http.Header), status: http.StatusOK}
	c.Writer = pending
	defer func() { c.Writer = writer }()
	upstreamTaskID, taskData, taskErr := adaptor.DoResponse(c, resp, info)
	if taskErr != nil {
		if upstreamTaskID != "" {
			c.Set(relaycommon.TaskSubmitReceiptKey, upstreamTaskID)
		}
		return nil, taskErr
	}

	if strings.TrimSpace(upstreamTaskID) == "" {
		return nil, service.TaskErrorWrapper(errors.New("missing upstream task ID"), "invalid_response", http.StatusBadGateway)
	}

	// 11. 提交后计费调整：让适配器根据上游实际返回调整 OtherRatios
	finalQuota := info.PriceData.Quota
	if adjustedRatios := adaptor.AdjustBillingOnSubmit(info, taskData); len(adjustedRatios) > 0 && shouldApplyTaskOtherRatios(info, modelName) {
		if adjustedQuota, ok := recalcQuotaFromRatios(info, adjustedRatios); ok {
			finalQuota = adjustedQuota
			info.PriceData.ReplaceOtherRatios(adjustedRatios)
			info.PriceData.Quota = finalQuota
		}
	}

	return &TaskSubmitResult{
		UpstreamTaskID: upstreamTaskID,
		TaskData:       taskData,
		Platform:       platform,
		Quota:          finalQuota,
		response:       pending,
	}, nil
}

func applyTaskOtherRatios(info *relaycommon.RelayInfo, modelName string) {
	if info != nil && info.PriceData.PreConsumePerSecond {
		if seconds := info.PriceData.OtherRatios["seconds"]; seconds > 0 {
			quota, clamp := common.QuotaFromFloatChecked(float64(info.PriceData.QuotaToPreConsume) * seconds)
			info.PriceData.Quota = quota
			noteTaskQuotaClamp(info, clamp)
		}
		return
	}
	if !shouldApplyTaskOtherRatios(info, modelName) {
		return
	}
	quotaWithRatios := float64(info.PriceData.Quota)
	for _, ra := range info.PriceData.OtherRatios {
		if ra != 1.0 {
			quotaWithRatios *= ra
		}
	}
	quota, clamp := common.QuotaFromFloatChecked(quotaWithRatios)
	info.PriceData.Quota = quota
	noteTaskQuotaClamp(info, clamp)
}

func shouldApplyTaskOtherRatios(info *relaycommon.RelayInfo, modelName string) bool {
	// A fixed price or an expression already prices the whole request.
	if info == nil || info.PriceData.UsePrice || info.TieredBillingSnapshot != nil {
		return false
	}
	return !common.StringsContains(constant.TaskPricePatches, modelName)
}

// recalcQuotaFromRatios 根据 adjustedRatios 重新计算 quota。
// 公式: baseQuota × ∏(ratio) — 其中 baseQuota 是不含 OtherRatios 的基础额度。
func recalcQuotaFromRatios(info *relaycommon.RelayInfo, ratios map[string]float64) (int, bool) {
	// 从 PriceData 获取不含 OtherRatios 的基础价格
	baseQuota := info.PriceData.RemoveOtherRatiosFromFloat(float64(info.PriceData.Quota))
	priceData := info.PriceData
	if !priceData.ReplaceOtherRatios(ratios) {
		return 0, false
	}
	result := priceData.ApplyOtherRatiosToFloat(baseQuota)
	quota, clamp := common.QuotaFromFloatChecked(result)
	noteTaskQuotaClamp(info, clamp)
	return quota, true
}

func noteTaskQuotaClamp(info *relaycommon.RelayInfo, clamp *common.QuotaClamp) {
	if clamp == nil || info == nil {
		return
	}
	if info.QuotaClamp == nil {
		info.QuotaClamp = clamp
	}
}

var fetchRespBuilders = map[int]func(c *gin.Context) (respBody []byte, taskResp *dto.TaskError){
	relayconstant.RelayModeSunoFetchByID:  sunoFetchByIDRespBodyBuilder,
	relayconstant.RelayModeSunoFetch:      sunoFetchRespBodyBuilder,
	relayconstant.RelayModeVideoFetchByID: videoFetchByIDRespBodyBuilder,
}

func RelayTaskFetch(c *gin.Context, relayMode int) (taskResp *dto.TaskError) {
	c.Header("Cache-Control", "no-store")
	respBuilder, ok := fetchRespBuilders[relayMode]
	if !ok {
		taskResp = service.TaskErrorWrapperLocal(errors.New("invalid_relay_mode"), "invalid_relay_mode", http.StatusBadRequest)
	}

	respBody, taskErr := respBuilder(c)
	if taskErr != nil {
		return taskErr
	}
	if len(respBody) == 0 {
		respBody = []byte("{\"code\":\"success\",\"data\":null}")
	}

	c.Writer.Header().Set("Content-Type", "application/json")
	_, err := io.Copy(c.Writer, bytes.NewBuffer(respBody))
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "copy_response_body_failed", http.StatusInternalServerError)
		return
	}
	return
}

func sunoFetchRespBodyBuilder(c *gin.Context) (respBody []byte, taskResp *dto.TaskError) {
	userId := c.GetInt("id")
	var condition = struct {
		IDs    []any  `json:"ids"`
		Action string `json:"action"`
	}{}
	err := c.BindJSON(&condition)
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "invalid_request", http.StatusBadRequest)
		return
	}
	var tasks []any
	if len(condition.IDs) > 0 {
		taskModels, err := model.GetByTaskIds(userId, condition.IDs)
		if err != nil {
			taskResp = service.TaskErrorWrapper(err, "get_tasks_failed", http.StatusInternalServerError)
			return
		}
		for _, task := range taskModels {
			if task.AllowsVideoToken(c.GetInt("token_id")) {
				tasks = append(tasks, TaskModel2Dto(task))
			}
		}
	} else {
		tasks = make([]any, 0)
	}
	respBody, err = common.Marshal(dto.TaskResponse[[]any]{
		Code: "success",
		Data: tasks,
	})
	return
}

func sunoFetchByIDRespBodyBuilder(c *gin.Context) (respBody []byte, taskResp *dto.TaskError) {
	taskId := c.Param("id")
	userId := c.GetInt("id")

	originTask, exist, err := model.GetByTaskId(userId, taskId)
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "get_task_failed", http.StatusInternalServerError)
		return
	}
	if !exist {
		taskResp = service.TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
		return
	}
	if denied := service.CheckVideoTaskAccess(c, originTask); denied != nil {
		return nil, denied
	}

	respBody, err = common.Marshal(dto.TaskResponse[any]{
		Code: "success",
		Data: TaskModel2Dto(originTask),
	})
	return
}

func videoFetchByIDRespBodyBuilder(c *gin.Context) (respBody []byte, taskResp *dto.TaskError) {
	originTask, _, err := service.LookupVideoTask(c)
	if err != nil {
		taskResp = service.VideoTaskLookupError(err)
		return
	}
	if denied := service.CheckVideoTaskAccess(c, originTask); denied != nil {
		return nil, denied
	}

	if originTask.VideoBillingFailed() {
		return failedVideoBillingResponse(c, originTask)
	}
	if originTask.PrivateData.SubmissionPending {
		return nil, service.VideoSettlementPendingError(c)
	}
	isOpenAIVideoAPI := strings.HasPrefix(c.Request.RequestURI, "/v1/videos/")
	// A foreground poll can discover the delivery or race its background
	// settlement. Keep the provider's paid result private until the debit commits.
	defer func() {
		if originTask.VideoBillingFailed() {
			respBody, taskResp = failedVideoBillingResponse(c, originTask)
		} else if originTask.PrivateData.PendingVideoSettlement != nil {
			respBody = nil
			taskResp = service.VideoSettlementPendingError(c)
		}
	}()
	if originTask.PrivateData.PendingVideoSettlement != nil {
		if won, _ := service.RetryPendingVideoSettlement(c.Request.Context(), originTask); !won {
			return nil, nil
		}
	}
	sandEntry := relaycommon.IsSandVideoProfile(c.GetString("configurable_native_profile_id"))
	if c.GetString(relaycommon.MagiNativeModeKey) == "status" {
		return magiNativeTaskStatus(c, originTask)
	}

	// Native Ark task queries must use the official response shape regardless of
	// whether the selected channel is configurable or direct Doubao/VolcEngine.
	returnNativeBody := c.GetString("configurable_native_profile_id") != "" ||
		service.IsVolcengineVideoTaskQueryRequest(c)
	if realtimeResp := tryConfigurableFetch(c, originTask, returnNativeBody); len(realtimeResp) > 0 {
		if id := c.Param("task_id"); sandEntry && id != originTask.TaskID && id == originTask.GetUpstreamTaskID() {
			realtimeResp, err = sjson.SetBytes(realtimeResp, "id", id)
			if err != nil {
				return nil, service.TaskErrorWrapper(err, "marshal_response_failed", http.StatusInternalServerError)
			}
		}
		respBody = realtimeResp
		return
	}
	if fetchErr, ok := c.Get("seedance_native_fetch_error"); ok {
		return nil, fetchErr.(*dto.TaskError)
	}
	if sandEntry || service.IsVolcengineVideoTaskQueryRequest(c) {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("native task response unavailable"), "get_task_failed", http.StatusBadGateway)
	}
	if realtimeResp := tryRealtimeFetch(c.Request.Context(), originTask, isOpenAIVideoAPI); len(realtimeResp) > 0 {
		respBody = realtimeResp
		return
	}

	// OpenAI Video API 格式: 走各 adaptor 的 ConvertToOpenAIVideo
	if isOpenAIVideoAPI {
		adaptor := GetTaskAdaptor(originTask.Platform)
		if adaptor == nil {
			taskResp = service.TaskErrorWrapperLocal(errors.New("task service is unavailable"), "invalid_channel_id", http.StatusBadRequest)
			return
		}
		if converter, ok := adaptor.(channel.OpenAIVideoConverter); ok {
			openAIVideoData, err := converter.ConvertToOpenAIVideo(originTask)
			if err != nil {
				taskResp = service.TaskErrorWrapper(err, "convert_to_openai_video_failed", http.StatusInternalServerError)
				return
			}
			respBody = openAIVideoData
			return
		}
		taskResp = service.TaskErrorWrapperLocal(fmt.Errorf("not_implemented:%s", originTask.Platform), "not_implemented", http.StatusNotImplemented)
		return
	}

	// 通用 TaskDto 格式
	respBody, err = common.Marshal(dto.TaskResponse[any]{
		Code: "success",
		Data: TaskModel2Dto(originTask),
	})
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "marshal_response_failed", http.StatusInternalServerError)
	}
	return
}

// Render a locally cancelled delivery using the client's protocol. The upstream
// can still report success after the original billing account has disappeared.
func failedVideoBillingResponse(c *gin.Context, task *model.Task) ([]byte, *dto.TaskError) {
	var body []byte
	var err error
	switch {
	case c.GetString(relaycommon.MagiNativeModeKey) == "status":
		return magiNativeTaskStatus(c, task)
	case relaycommon.IsSandVideoProfile(c.GetString("configurable_native_profile_id")):
		body, err = common.Marshal(gin.H{"id": c.Param("task_id"), "status": "failed", "error": gin.H{"code": "task_failed", "message": task.FailReason}})
	case service.IsVolcengineVideoTaskQueryRequest(c):
		body, err = configurable.BuildVolcengineVideoTaskResponse(task, nil)
	case strings.HasPrefix(c.Request.URL.Path, "/v1/videos/"):
		body, err = common.Marshal(task.ToOpenAIVideo())
	default:
		body, err = common.Marshal(dto.TaskResponse[any]{Code: "success", Data: TaskModel2Dto(task)})
	}
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "marshal_response_failed", http.StatusInternalServerError)
	}
	return body, nil
}

func magiNativeTaskStatus(c *gin.Context, task *model.Task) ([]byte, *dto.TaskError) {
	if c.GetInt("token_id") <= 0 || task.TokenId != c.GetInt("token_id") {
		return nil, service.TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
	}
	ch, err := model.RequirePlatformChannel(model.GetChannelById(task.ChannelId, true))
	if err != nil || ch.Type != constant.ChannelTypeConfigurable {
		return nil, service.TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
	}
	protocol := ch.GetSetting().Protocol
	if protocol == nil || !relaycommon.IsMagiVideoProfile(protocol.ProfileID) ||
		(task.PrivateData.MagiProfileID != "" && task.PrivateData.MagiProfileID != protocol.ProfileID) ||
		(task.PrivateData.MagiProfileID == "" && gjson.GetBytes(task.Data, "request_id").String() != task.GetUpstreamTaskID()) {
		return nil, service.TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
	}
	if task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure {
		tryConfigurableFetch(c, task, false)
		if !c.GetBool("magi_status_polled") {
			return nil, service.TaskErrorWrapperLocal(errors.New("upstream task status unavailable"), "upstream_query_failed", http.StatusBadGateway)
		}
		// A concurrent poll can win the status update. Report the committed state.
		saved, ok, err := task.ReloadByID()
		if err != nil || !ok {
			return nil, service.TaskErrorWrapperLocal(errors.New("cannot read task status"), "get_task_failed", http.StatusInternalServerError)
		}
		task = saved
	}
	body, err := configurable.MagiTaskResponse(task)
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "marshal_response_failed", http.StatusInternalServerError)
	}
	return body, nil
}

// tryRealtimeFetch 尝试从上游实时拉取 Gemini/Vertex 任务状态。
// 仅当渠道类型为 Gemini 或 Vertex 时触发；其他渠道或出错时返回 nil。
// 当非 OpenAI Video API 时，还会构建自定义格式的响应体。
func tryRealtimeFetch(ctx context.Context, task *model.Task, isOpenAIVideoAPI bool) []byte {
	if view, err := task.ImageRetentionView(common.GetTimestamp()); err != nil || view.ImageContentExpired(common.GetTimestamp()) {
		return nil
	}
	channelModel, err := model.RequirePlatformChannel(model.GetChannelById(task.ChannelId, true))
	if err != nil {
		return nil
	}
	if channelModel.Type != constant.ChannelTypeVertexAi && channelModel.Type != constant.ChannelTypeGemini {
		return nil
	}

	baseURL := constant.GetChannelBaseURL(channelModel.Type)
	if channelModel.GetBaseURL() != "" {
		baseURL = channelModel.GetBaseURL()
	}
	proxy := channelModel.GetSetting().Proxy
	adaptor := GetTaskAdaptor(constant.TaskPlatform(strconv.Itoa(channelModel.Type)))
	if adaptor == nil {
		return nil
	}

	key, err := task.SubmissionKey(channelModel)
	if err != nil {
		return nil
	}
	resp, err := adaptor.FetchTask(task.VideoBaseURL(baseURL), key, map[string]any{
		"task_id": task.GetUpstreamTaskID(),
		"action":  task.Action,
	}, proxy)
	if err != nil || resp == nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	body, err := service.ReadVideoTaskResponse(resp.Body, channelModel.Type, task.GetUpstreamTaskID())
	if err != nil {
		return nil
	}

	ti, err := adaptor.ParseTaskResult(body)
	if err != nil || ti == nil {
		return nil
	}

	before := *task
	snap := task.Snapshot()
	wasTerminal := snap.Status == model.TaskStatusSuccess || snap.Status == model.TaskStatusFailure
	if wasTerminal && ti.Status != string(snap.Status) {
		return nil
	}

	// 将上游最新状态更新到 task
	if ti.Status != "" {
		task.Status = model.TaskStatus(ti.Status)
	}
	if task.Status == model.TaskStatusFailure {
		if reason := strings.TrimSpace(ti.Reason); reason != "" {
			task.FailReason = reason
		}
	}
	if ti.Progress != "" {
		task.Progress = ti.Progress
	}
	if ti.Url != "" && !strings.HasPrefix(ti.Url, "data:") {
		task.PrivateData.ResultURL = ti.Url
	} else if task.Status == model.TaskStatusSuccess {
		// Inline and separately downloaded content use the public media route.
		task.PrivateData.ResultURL = taskcommon.BuildProxyURL(task.TaskID)
	}

	if !wasTerminal && (task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure) {
		task.Progress = taskcommon.ProgressComplete
		task.FinishTime = common.GetTimestamp()
	}
	if !wasTerminal && !snap.Equal(task.Snapshot()) {
		if won, err := service.PersistVideoTaskResult(ctx, adaptor, task, snap.Status, ti); err != nil || !won {
			if task.PrivateData.PendingVideoSettlement != nil {
				return nil
			}
			*task = before
			if err == nil {
				if saved, exists, err := task.ReloadByID(); err == nil && exists {
					*task = *saved
				}
			}
			return nil
		}
	}

	// OpenAI Video API 由调用者的 ConvertToOpenAIVideo 分支处理
	if isOpenAIVideoAPI {
		return nil
	}

	// 非 OpenAI Video API: 构建自定义格式响应
	format := detectVideoFormat(body)
	out := map[string]any{
		"error":    nil,
		"format":   format,
		"metadata": nil,
		"status":   mapTaskStatusToSimple(task.Status),
		"task_id":  task.TaskID,
		"url":      task.GetResultURL(),
	}
	respBody, _ := common.Marshal(dto.TaskResponse[any]{
		Code: "success",
		Data: out,
	})
	return respBody
}

func tryConfigurableNativeFetch(c *gin.Context, task *model.Task) []byte {
	return tryConfigurableFetch(c, task, true)
}

func tryConfigurableFetch(c *gin.Context, task *model.Task, returnNativeBody bool) []byte {
	if c == nil || task == nil {
		return nil
	}
	view, viewErr := task.ImageRetentionView(common.GetTimestamp())
	if viewErr != nil {
		return nil
	}
	if view.ImageAvailability(common.GetTimestamp()).ImageStatus != "" {
		c.Header("Cache-Control", "no-store")
	}
	if view.ImageContentExpired(common.GetTimestamp()) {
		if returnNativeBody {
			body, _ := imageTaskResponseWithRetention(view, view.Data)
			return body
		}
		return nil
	}
	channelModel, err := model.RequirePlatformChannel(model.GetChannelById(task.ChannelId, true))
	if !task.MatchesTokenStackChannel(channelModel) {
		c.Set("seedance_native_fetch_error", service.TaskErrorWrapperLocal(errors.New("original TokenStack channel unavailable"), "upstream_query_failed", http.StatusBadGateway))
		return nil
	}
	sand := relaycommon.IsSandVideoProfile(task.PrivateData.MagiProfileID)
	if sand {
		if err != nil || channelModel.Type != constant.ChannelTypeConfigurable || task.SandReadSettings(channelModel).Protocol == nil ||
			relaycommon.CanonicalTaskProfile(task.SandReadSettings(channelModel).Protocol.ProfileID) != task.PrivateData.MagiProfileID {
			c.Set("seedance_native_fetch_error", service.TaskErrorWrapperLocal(errors.New("original Sand AI channel unavailable"), "upstream_query_failed", http.StatusBadGateway))
			return nil
		}
	}
	if err != nil {
		return nil
	}
	isConfigurable := channelModel.Type == constant.ChannelTypeConfigurable
	isDirectVolcEngine := channelModel.Type == constant.ChannelTypeDoubaoVideo ||
		channelModel.Type == constant.ChannelTypeVolcEngine
	isAliWan3Native := returnNativeBody && channelModel.Type == constant.ChannelTypeAli &&
		(task.Properties.OriginModelName == "wan3.0-video" || task.Properties.OriginModelName == "wan3.0-video-prime")
	if isDirectVolcEngine && !service.IsVolcengineVideoTaskQueryRequest(c) {
		return nil
	}
	if !isConfigurable && !isDirectVolcEngine && !isAliWan3Native {
		return nil
	}
	// Task integrity follows the provider protocol, not the client's URL or
	// response format. Generic queries mutate the same task as native queries.
	settings := task.SandReadSettings(channelModel)
	protectSeedance := sand || service.IsVolcengineVideoTaskQueryRequest(c) || isDirectVolcEngine ||
		(isConfigurable && settings.Protocol != nil && relaycommon.IsSeedanceVideoProfile(settings.Protocol.ProfileID))
	baseURL := task.VideoBaseURL(channelModel.GetBaseURL())
	proxy := channelModel.GetSetting().Proxy
	adaptor := GetTaskAdaptor(constant.TaskPlatform(strconv.Itoa(channelModel.Type)))
	if adaptor == nil {
		return nil
	}
	key, err := task.SubmissionKey(channelModel)
	if err != nil {
		c.Set("seedance_native_fetch_error", service.TaskErrorWrapperLocal(err, "upstream_query_failed", http.StatusBadGateway))
		return nil
	}
	adaptor.Init(&relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:       channelModel.Type,
			ChannelBaseUrl:    baseURL,
			ApiKey:            key,
			ChannelSetting:    settings,
			UpstreamModelName: task.Properties.UpstreamModelName,
		},
	})
	sandArk := task.PrivateData.SandArk
	publicArk := strings.HasPrefix(c.Request.URL.Path, relaycommon.SandArkTasksPath+"/") || service.IsVolcengineVideoTaskQueryRequest(c)
	if sand && returnNativeBody && task.PrivateData.SandQueryPath == "" {
		sandArk = publicArk
	}
	resp, err := adaptor.FetchTask(baseURL, key, map[string]any{
		"task_id":         task.GetUpstreamTaskID(),
		"action":          task.Action,
		"sand_ark":        sandArk,
		"sand_public_ark": publicArk,
		"sand_query_path": task.PrivateData.SandQueryPath,
		"sand_account":    task.PrivateData.SandAccount,
	}, proxy)
	if err != nil || resp == nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if sand || protectSeedance && task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure {
			c.Set("seedance_native_fetch_error", service.TaskErrorWrapperLocal(fmt.Errorf("upstream query unavailable"), "upstream_query_failed", http.StatusBadGateway))
			return nil
		}
		return configurableStoredNativeFetchResponse(adaptor, task, returnNativeBody)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		if protectSeedance {
			if !sand && resp.StatusCode >= 500 && (task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure) {
				c.Header("X-Oneapi-Task-Cache", "terminal")
				return configurableStoredNativeFetchResponse(adaptor, task, returnNativeBody)
			}
			body, readErr := io.ReadAll(resp.Body)
			fetchErr := service.TaskErrorWrapperLocal(fmt.Errorf("upstream query failed"), "upstream_query_failed", resp.StatusCode)
			if readErr == nil && gjson.ValidBytes(body) {
				fetchErr.RawBody = body
			}
			if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "" {
				c.Header("Retry-After", retryAfter)
			}
			c.Set("seedance_native_fetch_error", fetchErr)
			return nil
		}
		return configurableStoredNativeFetchResponse(adaptor, task, returnNativeBody)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if sand || protectSeedance && task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure {
			c.Set("seedance_native_fetch_error", service.TaskErrorWrapperLocal(fmt.Errorf("incomplete upstream query response"), "upstream_query_failed", http.StatusBadGateway))
			return nil
		}
		return configurableStoredNativeFetchResponse(adaptor, task, returnNativeBody)
	}
	// A fetch that started before expiry may finish after it.
	if expired, err := task.ImageRetentionView(common.GetTimestamp()); err == nil && expired.ImageContentExpired(common.GetTimestamp()) {
		if returnNativeBody {
			result, _ := imageTaskResponseWithRetention(expired, expired.Data)
			return result
		}
		return nil
	}

	ti, err := adaptor.ParseTaskResult(body)
	magiNative := c.GetString(relaycommon.MagiNativeModeKey) == "status"
	if magiNative && (err != nil || ti == nil || ti.TaskID != task.GetUpstreamTaskID() || !gjson.ValidBytes(body) ||
		ti.Status == "" || ti.Status == string(model.TaskStatusUnknown) || (ti.Status == string(model.TaskStatusSuccess) && ti.Url == "")) {
		return nil
	}
	if protectSeedance {
		if identityErr := task.ValidateVideoIdentity(adaptor, body, ti); identityErr != nil {
			c.Set("seedance_native_fetch_error", service.TaskErrorWrapperLocal(identityErr, "upstream_query_failed", http.StatusBadGateway))
			return nil
		}
		if task.PrivateData.OfficialTaskID != "" {
			// Some intermediary providers briefly return only the two IDs after
			// acceptance. Return the persisted status without settling this body.
			if gjson.ValidBytes(body) && gjson.GetBytes(body, "id").String() == task.GetUpstreamTaskID() &&
				gjson.GetBytes(body, "upstream_task_id").String() == task.PrivateData.OfficialTaskID &&
				len(gjson.ParseBytes(body).Map()) == 2 {
				// Background polling may have advanced the task during this fetch.
				persisted, exists, reloadErr := task.ReloadByID()
				if reloadErr != nil || !exists {
					c.Set("seedance_native_fetch_error", service.TaskErrorWrapperLocal(fmt.Errorf("failed to reload concurrent task result"), "get_task_failed", http.StatusInternalServerError))
					return nil
				}
				*task = *persisted
				c.Header("Cache-Control", "no-store")
				if task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
					c.Header("X-Oneapi-Task-Cache", "terminal")
				} else {
					c.Header("X-Oneapi-Task-Cache", "local")
					c.Header("Retry-After", "2")
				}
				return configurableStoredNativeFetchResponse(adaptor, task, returnNativeBody)
			}
		}
	}
	if protectSeedance && (err != nil || ti == nil || !gjson.ValidBytes(body) ||
		relaycommon.ValidateSeedanceTaskStatusForAdaptor(adaptor, body) != nil) {
		c.Set("seedance_native_fetch_error", service.TaskErrorWrapperLocal(fmt.Errorf("invalid upstream query response"), "upstream_query_failed", http.StatusBadGateway))
		return nil
	}
	if protectSeedance && (task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure) && ti != nil && ti.Status != string(task.Status) {
		c.Header("X-Oneapi-Task-Cache", "terminal")
		return configurableStoredNativeFetchResponse(adaptor, task, returnNativeBody)
	}
	observedURL := task.PrivateData.ResultURL
	if err == nil && ti != nil && (!protectSeedance || (task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure)) {
		snap := task.Snapshot()
		body = task.ApplyVideoIdentity(ti, body)
		now := time.Now().Unix()
		if ti.Status != "" {
			task.Status = model.TaskStatus(ti.Status)
		}
		if task.Status == model.TaskStatusFailure {
			if reason := strings.TrimSpace(ti.Reason); reason != "" {
				task.FailReason = reason
			}
		}
		if ti.Progress != "" {
			task.Progress = ti.Progress
		}
		if ti.Url != "" && !strings.HasPrefix(ti.Url, "data:") {
			task.PrivateData.ResultURL = ti.Url
		}
		if task.Status == model.TaskStatusSuccess {
			task.Progress = taskcommon.ProgressComplete
			if task.FinishTime == 0 {
				task.FinishTime = now
			}
		} else if task.Status == model.TaskStatusFailure {
			task.Progress = taskcommon.ProgressComplete
			if task.FinishTime == 0 {
				task.FinishTime = now
			}
		}
		if task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
			task.Data = body
		}
		changed := !snap.Equal(task.Snapshot())
		reloadConcurrent := false
		if changed {
			won, updateErr := service.PersistVideoTaskResult(c.Request.Context(), adaptor, task, snap.Status, ti)
			if magiNative && updateErr != nil {
				return nil
			}
			newTerminal := snap.Status != model.TaskStatusSuccess && snap.Status != model.TaskStatusFailure &&
				(task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure || task.PrivateData.PendingVideoSettlement != nil)
			if (protectSeedance || newTerminal) && updateErr != nil {
				c.Set("seedance_native_fetch_error", service.TaskErrorWrapperLocal(fmt.Errorf("failed to persist task query result"), "task_persistence_failed", http.StatusInternalServerError))
				return nil
			}
			reloadConcurrent = (protectSeedance || newTerminal) && !won
		}
		// Even an unchanged upstream response can race a background transition.
		// Recheck the persisted state before returning the pre-fetch snapshot.
		if reloadConcurrent || (protectSeedance && !changed) {
			persisted, exists, reloadErr := task.ReloadByID()
			if reloadErr != nil || !exists {
				c.Set("seedance_native_fetch_error", service.TaskErrorWrapperLocal(fmt.Errorf("failed to reload concurrent task result"), "get_task_failed", http.StatusInternalServerError))
				return nil
			}
			if reloadConcurrent || persisted.Status != task.Status || persisted.PrivateData.OfficialTaskID != task.PrivateData.OfficialTaskID {
				*task = *persisted
				// A losing terminal poll may still be the first with the official ID.
				if task.PrivateData.TokenStack == nil || (task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure) || string(task.Status) != ti.Status {
					return configurableStoredNativeFetchResponse(adaptor, task, returnNativeBody)
				}
			}
		}
		if magiNative {
			c.Set("magi_status_polled", true)
		}
	}
	if task.PrivateData.TokenStack != nil && (task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure) && ti != nil {
		if err := task.RefreshTokenStackResult(c.Request.Context(), ti, observedURL); err != nil {
			c.Set("seedance_native_fetch_error", service.TaskErrorWrapperLocal(errors.New("failed to persist terminal task result"), "task_persistence_failed", http.StatusBadGateway))
			return nil
		}
		body = task.Data
	}
	if !returnNativeBody {
		if sand && task.Status == model.TaskStatusSuccess && ti != nil && ti.Status == string(task.Status) {
			// Sand can withdraw a signed URL even after success.
			task.Data = body
			task.PrivateData.ResultURL = ti.Url
		}
		return nil
	}
	if converter, ok := adaptor.(interface {
		ConvertToNativeFetchResponse(*model.Task, []byte) ([]byte, error)
	}); ok {
		if nativeBody, err := converter.ConvertToNativeFetchResponse(task, body); err == nil {
			if task.ImageAvailability(common.GetTimestamp()).ImageStatus != "" {
				result, _ := imageTaskResponseWithRetention(task, nativeBody)
				return result
			}
			return nativeBody
		} else if protectSeedance {
			c.Set("seedance_native_fetch_error", service.TaskErrorWrapperLocal(fmt.Errorf("invalid upstream query response"), "upstream_query_failed", http.StatusBadGateway))
			return nil
		}
	}
	if task.ImageAvailability(common.GetTimestamp()).ImageStatus != "" {
		result, _ := imageTaskResponseWithRetention(task, body)
		return result
	}
	return body
}

func configurableStoredNativeFetchResponse(adaptor channel.TaskAdaptor, task *model.Task, returnNativeBody bool) []byte {
	if !returnNativeBody || adaptor == nil || task == nil {
		return nil
	}
	converter, ok := adaptor.(interface {
		ConvertToNativeFetchResponse(*model.Task, []byte) ([]byte, error)
	})
	if !ok {
		return nil
	}
	stored := task.Data
	if task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure {
		// Submission data can contain a stale queued status. For a non-terminal
		// task, prefer the latest status persisted on the task row.
		stored = nil
	} else {
		// Local timeout/refund can make the task terminal while its last upstream
		// body is still queued/running. Only reuse a matching terminal response.
		result, err := adaptor.ParseTaskResult(stored)
		if err != nil || result == nil || result.Status != string(task.Status) {
			stored = nil
		}
	}
	response, err := converter.ConvertToNativeFetchResponse(task, stored)
	if err != nil {
		return nil
	}
	return response
}

// detectVideoFormat 从 Gemini/Vertex 原始响应中探测视频格式
func detectVideoFormat(rawBody []byte) string {
	var raw map[string]any
	if err := common.Unmarshal(rawBody, &raw); err != nil {
		return "mp4"
	}
	respObj, ok := raw["response"].(map[string]any)
	if !ok {
		return "mp4"
	}
	vids, ok := respObj["videos"].([]any)
	if !ok || len(vids) == 0 {
		return "mp4"
	}
	v0, ok := vids[0].(map[string]any)
	if !ok {
		return "mp4"
	}
	mt, ok := v0["mimeType"].(string)
	if !ok || mt == "" || strings.Contains(mt, "mp4") {
		return "mp4"
	}
	return mt
}

// mapTaskStatusToSimple 将内部 TaskStatus 映射为简化状态字符串
func mapTaskStatusToSimple(status model.TaskStatus) string {
	switch status {
	case model.TaskStatusSuccess:
		return "succeeded"
	case model.TaskStatusFailure:
		return "failed"
	case model.TaskStatusQueued, model.TaskStatusSubmitted:
		return "queued"
	default:
		return "processing"
	}
}

// TaskModel2Dto is also used directly by token-authenticated task endpoints.
// Administrator controllers explicitly add channel metadata to their responses.
func TaskModel2Dto(task *model.Task) *dto.TaskDto {
	if task.AwaitingBilling() || service.StoredVideoReceiptMismatch(task) {
		copy := *task
		copy.Data, copy.PrivateData.ResultURL, copy.FailReason = nil, "", ""
		task = &copy
	}
	now := common.GetTimestamp()
	view, err := task.ImageRetentionView(now)
	if err != nil {
		// A malformed historical result must not leak an expired payload. The
		// saved bytes are kept for maintenance; other task metadata stays visible.
		copy := *task
		copy.Data = nil
		copy.PrivateData.ResultURL = ""
		view = &copy
	}
	if view.XAIVideoModerated() {
		copy := *view
		copy.HideModeratedVideo()
		view = &copy
	}
	task = view
	return &dto.TaskDto{
		TaskImageAvailability: task.ImageAvailability(now),
		ID:                    task.ID,
		CreatedAt:             task.CreatedAt,
		UpdatedAt:             task.UpdatedAt,
		TaskID:                task.TaskID,
		OfficialTaskID:        task.GetOfficialTaskID(),
		Platform:              string(task.Platform),
		UserId:                task.UserId,
		Group:                 task.Group,
		Quota:                 task.Quota,
		Action:                task.Action,
		Status:                string(task.Status),
		FailReason:            task.FailReason,
		ResultURL:             task.GetResultURL(),
		SubmitTime:            task.SubmitTime,
		StartTime:             task.StartTime,
		FinishTime:            task.FinishTime,
		Progress:              task.Progress,
		Properties:            task.Properties,
		Username:              task.Username,
		Data:                  task.Data,
	}
}
