package model

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	commonRelay "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"gorm.io/gorm"
)

type TaskStatus string

// A historical NULL status and an empty status both scan into an empty TaskStatus.
func taskStatusIs(q *gorm.DB, status TaskStatus) *gorm.DB {
	if status == "" {
		return q.Where("status = '' OR status IS NULL")
	}
	return q.Where("status = ?", status)
}

func (t TaskStatus) ToVideoStatus() string {
	var status string
	switch t {
	case TaskStatusQueued, TaskStatusSubmitted:
		status = dto.VideoStatusQueued
	case TaskStatusInProgress:
		status = dto.VideoStatusInProgress
	case TaskStatusSuccess:
		status = dto.VideoStatusCompleted
	case TaskStatusFailure:
		status = dto.VideoStatusFailed
	default:
		status = dto.VideoStatusUnknown // Default fallback
	}
	return status
}

const (
	TaskStatusNotStart   TaskStatus = "NOT_START"
	TaskStatusSubmitted             = "SUBMITTED"
	TaskStatusQueued                = "QUEUED"
	TaskStatusInProgress            = "IN_PROGRESS"
	TaskStatusFailure               = "FAILURE"
	TaskStatusSuccess               = "SUCCESS"
	TaskStatusUnknown               = "UNKNOWN"
)

const VideoSettlementRetrySeconds = 60

func (t *Task) AwaitingBilling() bool {
	return t.PrivateData.SubmissionPending || t.PrivateData.PendingVideoSettlement != nil
}

func filterTaskStatus(query *gorm.DB, status string) *gorm.DB {
	if status == "" {
		return query
	}
	return taskStatusIs(query, TaskStatus(status))
}

// TaskRefundLegacyCutoff separates tasks created before timeout refunds were
// introduced. Those legacy tasks are failed without an automatic refund.
const TaskRefundLegacyCutoff int64 = 1771718400 // 2026-02-22 00:00:00 UTC

type Task struct {
	ID         int64                 `json:"id" gorm:"primary_key;AUTO_INCREMENT;index:idx_task_image_expiry,priority:3"`
	CreatedAt  int64                 `json:"created_at" gorm:"index"`
	UpdatedAt  int64                 `json:"updated_at"`
	TaskID     string                `json:"task_id" gorm:"type:varchar(191);index"` // 第三方id，不一定有/ song id\ Task id
	Platform   constant.TaskPlatform `json:"platform" gorm:"type:varchar(30);index"` // 平台
	UserId     int                   `json:"user_id" gorm:"index"`
	Group      string                `json:"group" gorm:"type:varchar(50)"` // 修正计费用
	ChannelId  int                   `json:"channel_id" gorm:"index"`
	TokenId    int                   `json:"token_id" gorm:"index;default:0"`
	TokenName  string                `json:"token_name" gorm:"index;default:''"`
	Quota      int                   `json:"quota"`
	Action     string                `json:"action" gorm:"type:varchar(40);index"` // 任务类型, song, lyrics, description-mode
	Status     TaskStatus            `json:"status" gorm:"type:varchar(20);index"`
	FailReason string                `json:"fail_reason"`
	SubmitTime int64                 `json:"submit_time" gorm:"index"`
	StartTime  int64                 `json:"start_time" gorm:"index"`
	FinishTime int64                 `json:"finish_time" gorm:"index"`
	Progress   string                `json:"progress" gorm:"type:varchar(20);index"`
	Properties Properties            `json:"properties" gorm:"type:json"`
	Username   string                `json:"username,omitempty" gorm:"-"`
	// 禁止返回给用户，内部可能包含key等隐私信息
	PrivateData          TaskPrivateData `json:"-" gorm:"column:private_data;type:json"`
	Data                 json.RawMessage `json:"data" gorm:"type:json"`
	ImageBase64State     int             `json:"-" gorm:"not null;default:0;index:idx_task_image_expiry,priority:1"`
	ImageExpiresAt       int64           `json:"-" gorm:"not null;default:0;index:idx_task_image_expiry,priority:2"`
	ImageBase64ClearedAt int64           `json:"-" gorm:"not null;default:0"`
	ImageBase64Version   int64           `json:"-" gorm:"not null;default:0"`
	ImageHasURL          bool            `json:"-" gorm:"not null;default:false"`
}

func (t *Task) SetData(data any) {
	b, _ := common.Marshal(data)
	t.Data = json.RawMessage(b)
}

func (t *Task) GetData(v any) error {
	return common.Unmarshal(t.Data, &v)
}

type Properties struct {
	Input             string `json:"input"`
	UpstreamModelName string `json:"upstream_model_name,omitempty"`
	OriginModelName   string `json:"origin_model_name,omitempty"`
}

func (m *Properties) Scan(val interface{}) error {
	bytesValue, _ := val.([]byte)
	if len(bytesValue) == 0 {
		*m = Properties{}
		return nil
	}
	return common.Unmarshal(bytesValue, m)
}

func (m Properties) Value() (driver.Value, error) {
	if m == (Properties{}) {
		return nil, nil
	}
	return common.Marshal(m)
}

type TaskPrivateData struct {
	SandBatch          *SandBatchRead                      `json:"sand_batch,omitempty"`
	SubmissionPending  bool                                `json:"submission_pending,omitempty"`
	KlingCreatedMillis int64                               `json:"kling_created_ms,omitempty"`
	KlingExternalID    string                              `json:"kling_external_id,omitempty"`
	SubmissionBaseURL  string                              `json:"submission_base_url,omitempty"`
	TokenStack         *commonRelay.TokenStackVideoOptions `json:"tokenstack,omitempty"`
	TokenStackBaseURL  string                              `json:"tokenstack_base_url,omitempty"`
	MagiProfileID      string                              `json:"magi_profile_id,omitempty"`
	SandBaseURL        string                              `json:"sand_base_url,omitempty"`
	SandAccount        string                              `json:"sand_account,omitempty"`
	SandQueryPath      string                              `json:"sand_query_path,omitempty"`
	SandArk            bool                                `json:"sand_ark,omitempty"`
	SeedanceDraft      bool                                `json:"seedance_draft,omitempty"`
	YHServiceTier      string                              `json:"yh_service_tier,omitempty"`
	OfficialTaskID     string                              `json:"official_task_id,omitempty"` // 火山原始 ID；中转供应商查询仍使用 UpstreamTaskID

	Key                    string           `json:"key,omitempty"`
	UpstreamTaskID         string           `json:"upstream_task_id,omitempty"` // 上游真实 task ID
	ResultURL              string           `json:"result_url,omitempty"`       // 任务成功后的结果 URL（视频地址等）
	AsyncImage             bool             `json:"async_image,omitempty"`      // 是否为异步图片任务
	ImageQuotaReceipts     *[]string        `json:"image_quota_receipts,omitempty"`
	PendingImageSettlement *ImageSettlement `json:"pending_image_settlement,omitempty"`
	PendingVideoSettlement *VideoSettlement `json:"pending_video_settlement,omitempty"`
	// 计费上下文：用于异步退款/差额结算（轮询阶段读取）
	BillingSource    string              `json:"billing_source,omitempty"` // "wallet" 或 "subscription"
	SubscriptionHold *SubscriptionHold   `json:"subscription_hold,omitempty"`
	SubscriptionId   int                 `json:"subscription_id,omitempty"` // 订阅 ID，用于订阅退款
	TokenId          int                 `json:"token_id,omitempty"`        // 令牌 ID，用于令牌额度退款
	NodeName         string              `json:"node_name,omitempty"`       // 发起任务的节点名，轮询结算阶段据此归属日志而非最后查询节点
	BillingContext   *TaskBillingContext `json:"billing_context,omitempty"` // 计费参数快照（用于轮询阶段重新计算）
}

func (t *Task) SubscriptionReservation() *SubscriptionHold {
	return t.subscriptionReservation(t.Quota)
}

func (t *Task) subscriptionReservation(previous int) *SubscriptionHold {
	if hold := t.PrivateData.SubscriptionHold; hold != nil {
		return hold
	}
	at := t.SubmitTime
	if at == 0 {
		at = t.CreatedAt
	}
	// Older tasks predate the period snapshot. Attribute their original
	// reservation to submission, before delayed settlement or polling.
	return &SubscriptionHold{Period: at, Quota: previous}
}

// ImageSettlement holds a completed upstream result privately until its
// account adjustments can commit. No upstream request is repeated on retry.
type ImageSettlement struct {
	DeliveryFailure string                    `json:"delivery_failure,omitempty"`
	Quota           int                       `json:"quota"`
	Usage           *dto.Usage                `json:"usage,omitempty"`
	Tiered          *billingexpr.TieredResult `json:"tiered,omitempty"`
	Data            json.RawMessage           `json:"data,omitempty"`
	ResultURL       string                    `json:"result_url,omitempty"`
}

// VideoSettlement freezes a delivered result and its price while the original
// subscription has insufficient capacity for the final debit.
type VideoSettlement struct {
	Failed    bool            `json:"failed,omitempty"`
	Quota     int             `json:"quota"`
	Reason    string          `json:"reason"`
	Other     map[string]any  `json:"other,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	ResultURL string          `json:"result_url,omitempty"`
}

const videoFundingFailure = "original billing account no longer exists"

func (t *Task) VideoBillingFailed() bool {
	return t.Status == TaskStatusFailure && t.FailReason == videoFundingFailure
}

// FailVideoBilling discards the undeliverable result when the original account is gone.
func (t *Task) FailVideoBilling() {
	t.PrivateData.SubmissionPending = false
	t.Status, t.Progress, t.FailReason = TaskStatusFailure, "100%", videoFundingFailure
	t.Data, t.PrivateData.ResultURL, t.PrivateData.PendingVideoSettlement = nil, "", nil
	if t.FinishTime == 0 {
		t.FinishTime = common.GetTimestamp()
	}
}

// TaskBillingContext 记录任务提交时的计费参数，以便轮询阶段可以重新计算额度。
type TaskBillingContext struct {
	DeferredCost          bool                         `json:"deferred_cost,omitempty"`           // 预扣阶段不确认渠道成本和收益
	CostSettled           bool                         `json:"cost_settled,omitempty"`            // 已记录最终成本和收益，避免零差额重复入账
	ModelPrice            float64                      `json:"model_price,omitempty"`             // 模型单价
	FixedQuotaPerUnit     *float64                     `json:"fixed_quota_per_unit,omitempty"`    // 提交时固定单价对应的额度换算率
	GroupRatio            float64                      `json:"group_ratio,omitempty"`             // 分组倍率
	GroupRatioSource      types.GroupRatioSource       `json:"group_ratio_source,omitempty"`      // 分组倍率解析来源
	UserGroup             string                       `json:"user_group,omitempty"`              // 提交任务时的用户分组
	ModelRatio            float64                      `json:"model_ratio,omitempty"`             // 模型倍率
	CompletionRatio       float64                      `json:"completion_ratio,omitempty"`        // 输出倍率
	CacheRatio            float64                      `json:"cache_ratio,omitempty"`             // 缓存读取倍率
	CacheCreationRatio    float64                      `json:"cache_creation_ratio,omitempty"`    // 缓存创建倍率
	CacheCreation5mRatio  float64                      `json:"cache_creation_5m_ratio,omitempty"` // 5 分钟缓存创建倍率
	CacheCreation1hRatio  float64                      `json:"cache_creation_1h_ratio,omitempty"` // 1 小时缓存创建倍率
	ImageRatio            float64                      `json:"image_ratio,omitempty"`             // 图片输入倍率
	AudioRatio            float64                      `json:"audio_ratio,omitempty"`             // 音频输入倍率
	AudioCompletionRatio  float64                      `json:"audio_completion_ratio,omitempty"`  // 音频输出倍率
	OtherRatios           map[string]float64           `json:"other_ratios,omitempty"`            // 附加倍率（时长、分辨率等）
	OriginModelName       string                       `json:"origin_model_name,omitempty"`       // 模型名称，必须为OriginModelName
	PerCallBilling        bool                         `json:"per_call_billing,omitempty"`        // 按次计费：跳过轮询阶段的差额结算
	TieredBillingSnapshot *billingexpr.BillingSnapshot `json:"tiered_billing_snapshot,omitempty"` // 表达式计费快照
	BillingRequestInput   *billingexpr.RequestInput    `json:"billing_request_input,omitempty"`   // 表达式计费请求上下文
	AgentBillingSnapshot  *types.AgentBillingSnapshot  `json:"agent_billing_snapshot,omitempty"`  // 代理计费快照
}

// GetUpstreamTaskID 获取上游真实 task ID（用于与 provider 通信）
// 旧数据没有 UpstreamTaskID 时，TaskID 本身就是上游 ID
func (t *Task) GetUpstreamTaskID() string {
	if t.PrivateData.UpstreamTaskID != "" {
		return t.PrivateData.UpstreamTaskID
	}
	return t.TaskID
}

func (t *Task) VideoBaseURL(fallback string) string {
	if commonRelay.IsSandVideoProfile(t.PrivateData.MagiProfileID) && t.PrivateData.SandBaseURL != "" {
		return t.PrivateData.SandBaseURL
	}
	if t.PrivateData.SubmissionBaseURL != "" {
		return t.PrivateData.SubmissionBaseURL
	}
	return fallback
}

func (t *Task) ReloadByID() (*Task, bool, error) {
	var saved Task
	err := DB.Where("id = ? AND user_id = ?", t.ID, t.UserId).Take(&saved).Error
	exists, err := RecordExist(err)
	return &saved, exists, err
}

func (t *Task) AllowsVideoToken(tokenID int) bool {
	if !commonRelay.IsSandVideoProfile(t.PrivateData.MagiProfileID) {
		return true
	}
	owner := t.TokenId
	if owner == 0 {
		owner = t.PrivateData.TokenId
	}
	return tokenID > 0 && owner == tokenID
}

// GetNativeTaskID is the public Ark ID; the provider lookup ID remains separate.
func (t *Task) GetNativeTaskID() string {
	if t.PrivateData.OfficialTaskID != "" {
		return t.PrivateData.OfficialTaskID
	}
	return t.GetUpstreamTaskID()
}

// GetOfficialTaskID also recognizes direct Ark IDs in older tasks. Supplier
// lookup IDs must not be presented as official IDs.
func (t *Task) GetOfficialTaskID() string {
	if t.PrivateData.OfficialTaskID != "" {
		return t.PrivateData.OfficialTaskID
	}
	if id := t.GetUpstreamTaskID(); strings.HasPrefix(id, "cgt-") {
		return id
	}
	return ""
}

func (t *Task) IsNativeXAIVideo() bool {
	return string(t.Platform) == strconv.Itoa(constant.ChannelTypeXai) && strings.HasPrefix(t.PrivateData.UpstreamTaskID, "xai:")
}

const XAIVideoModerationNotice = "The generated video was blocked by content moderation."

// The saved poll response also identifies moderated results written by older
// versions that put a proxy URL in private_data even though there was no video.
func (t *Task) XAIVideoModerated() bool {
	return t.Status == TaskStatusSuccess && t.IsNativeXAIVideo() &&
		gjson.GetBytes(t.Data, "status").Str == "done" && gjson.GetBytes(t.Data, "video.respect_moderation").Type == gjson.False
}

// Hide a blocked artifact in provider data as well as the normalized URL,
// including old tasks read through the dashboard.
func (t *Task) HideModeratedVideo() {
	if t.XAIVideoModerated() {
		t.PrivateData.ResultURL, t.FailReason = "", XAIVideoModerationNotice
		t.Data, _ = sjson.DeleteBytes(t.Data, "video.url")
	}
}

// GetResultURL 获取任务结果 URL（视频地址等）
// 新数据存在 PrivateData.ResultURL 中；旧数据回退到 FailReason（历史兼容）
func (t *Task) GetResultURL() string {
	if t.VideoBillingFailed() || t.XAIVideoModerated() || (t.Status == TaskStatusFailure && t.IsNativeXAIVideo()) {
		return ""
	}
	if t.PrivateData.ResultURL != "" {
		return t.PrivateData.ResultURL
	}
	return t.FailReason
}

// GenerateTaskID 生成对外暴露的 task_xxxx 格式 ID
func GenerateTaskID() string {
	key, _ := common.GenerateRandomCharsKey(32)
	return "task_" + key
}

// v1.0.36 treats every pending_image_settlement as a successful delivery.
// The submission_pending guard also keeps its poller and timeout sweep away
// from a failed delivery until a capable worker settles it.
type imageSettlementStorage struct {
	TaskPrivateData
	Failure *ImageSettlement `json:"pending_image_failure,omitempty"`
}

func (p *TaskPrivateData) Scan(val interface{}) error {
	var bytesValue []byte
	switch value := val.(type) {
	case []byte:
		bytesValue = value
	case string:
		bytesValue = []byte(value)
	}
	if len(bytesValue) == 0 {
		*p = TaskPrivateData{}
		return nil
	}
	var stored imageSettlementStorage
	if err := common.Unmarshal(bytesValue, &stored); err != nil {
		return err
	}
	*p = stored.TaskPrivateData
	if stored.Failure != nil {
		p.SubmissionPending = false
		p.PendingImageSettlement = stored.Failure
	}
	return nil
}

func (p TaskPrivateData) Value() (driver.Value, error) {
	if (p == TaskPrivateData{}) {
		return nil, nil
	}
	if bc := p.BillingContext; bc != nil && bc.BillingRequestInput != nil {
		billing := *bc
		if billing.TieredBillingSnapshot == nil && commonRelay.IsSandVideoProfile(p.MagiProfileID) {
			billing.BillingRequestInput = nil
		} else {
			expr := ""
			if billing.TieredBillingSnapshot != nil {
				expr = billing.TieredBillingSnapshot.ExprString
			}
			billing.BillingRequestInput = billing.BillingRequestInput.ForTask(expr)
		}
		p.BillingContext = &billing
	}
	if plan := p.PendingImageSettlement; plan != nil && plan.DeliveryFailure != "" {
		p.SubmissionPending = true
		p.PendingImageSettlement = nil
		return common.Marshal(imageSettlementStorage{TaskPrivateData: p, Failure: plan})
	}
	return common.Marshal(p)
}

// SyncTaskQueryParams 用于包含所有搜索条件的结构体，可以根据需求添加更多字段
type SyncTaskQueryParams struct {
	Platform       constant.TaskPlatform
	ChannelID      string
	TaskID         string
	TokenName      string
	WorkspaceName  string
	UserID         string
	Action         string
	Status         string
	StartTimestamp int64
	EndTimestamp   int64
	UserIDs        []int
	// AllowedWorkspaceIds is the caller's authorization restriction:
	// nil = unrestricted, non-nil empty = nothing is visible.
	AllowedWorkspaceIds []int
}

func applyTaskTokenFilters(query *gorm.DB, userId int, queryParams SyncTaskQueryParams) *gorm.DB {
	if queryParams.TokenName != "" {
		query = query.Where("token_name = ?", queryParams.TokenName)
	}
	tokenIDs, tokenIDsResolved, err := resolveTokenIDsForFilters(userId, queryParams.TokenName, queryParams.WorkspaceName, queryParams.AllowedWorkspaceIds)
	if err != nil {
		return query.Where("1 = 0")
	}
	return applyTokenIDFilter(query, "", tokenIDs, tokenIDsResolved)
}

func hydrateTaskTokenFields(task *Task) {
	if task == nil {
		return
	}
	if task.TokenId == 0 && task.PrivateData.TokenId > 0 {
		task.TokenId = task.PrivateData.TokenId
	}
	if task.TokenName == "" && task.TokenId > 0 && DB != nil {
		if token, err := GetTokenById(task.TokenId); err == nil {
			task.TokenName = token.Name
		}
	}
}

func BackfillTaskTokenFields() error {
	if DB == nil || !DB.Migrator().HasTable(&Task{}) || !DB.Migrator().HasColumn(&Task{}, "TokenId") {
		return nil
	}
	var tasks []Task
	return DB.Where("token_id = ?", 0).FindInBatches(&tasks, 200, func(tx *gorm.DB, _ int) error {
		tokenIDs := make([]int, 0, len(tasks))
		for _, task := range tasks {
			if task.PrivateData.TokenId > 0 {
				tokenIDs = append(tokenIDs, task.PrivateData.TokenId)
			}
		}
		tokenNames := make(map[int]string, len(tokenIDs))
		if len(tokenIDs) > 0 {
			var tokens []Token
			if err := DB.Select("id", "name").Where("id IN ?", tokenIDs).Find(&tokens).Error; err != nil {
				return err
			}
			for _, token := range tokens {
				tokenNames[token.Id] = token.Name
			}
		}
		for _, task := range tasks {
			tokenId := task.PrivateData.TokenId
			if tokenId <= 0 {
				continue
			}
			if err := DB.Model(&Task{}).Where("id = ?", task.ID).Updates(map[string]interface{}{
				"token_id":   tokenId,
				"token_name": tokenNames[tokenId],
			}).Error; err != nil {
				return err
			}
		}
		return nil
	}).Error
}

// SubmissionKey resolves the account that owns the upstream task. Legacy
// multi-account rows without an account snapshot cannot be attributed safely.
func (t *Task) SubmissionKey(ch *Channel) (string, error) {
	if t != nil && t.PrivateData.Key != "" {
		return t.PrivateData.Key, nil
	}
	if ch == nil {
		return "", errors.New("original task channel unavailable")
	}
	if !ch.ChannelInfo.IsMultiKey {
		return ch.Key, nil
	}
	keys := ch.GetKeys()
	if len(keys) == 1 {
		return keys[0], nil
	}
	return "", errors.New("original credential unknown for legacy multi-key task")
}

func InitTask(platform constant.TaskPlatform, relayInfo *commonRelay.RelayInfo) *Task {
	properties := Properties{}
	privateData := TaskPrivateData{}
	if relayInfo != nil && relayInfo.ChannelMeta != nil {
		privateData.Key = relayInfo.ChannelMeta.ApiKey
		privateData.SubmissionBaseURL = strings.TrimRight(relayInfo.ChannelBaseUrl, "/")
		if relayInfo.UpstreamModelName != "" {
			properties.UpstreamModelName = relayInfo.UpstreamModelName
		}
		if relayInfo.TaskRelayInfo != nil && relayInfo.TokenStack != nil {
			privateData.TokenStack = relayInfo.TokenStack
			privateData.TokenStackBaseURL = strings.TrimRight(relayInfo.ChannelBaseUrl, "/")
		}
		if relayInfo.ChannelType == constant.ChannelTypeConfigurable && relayInfo.ChannelSetting.Protocol != nil &&
			commonRelay.IsMagiVideoProfile(relayInfo.ChannelSetting.Protocol.ProfileID) {
			privateData.MagiProfileID = commonRelay.CanonicalTaskProfile(relayInfo.ChannelSetting.Protocol.ProfileID)
			if commonRelay.IsSandVideoProfile(privateData.MagiProfileID) {
				privateData.SandAccount = SandChannelAccount(relayInfo.ChannelSetting.Protocol, privateData.Key)
				privateData.SandBaseURL = sandReceiptBaseURL(relayInfo.ChannelBaseUrl)
			}
		}
		if relayInfo.OriginModelName != "" {
			properties.OriginModelName = relayInfo.OriginModelName
		}
	}

	// 使用预生成的公开 ID（如果有），否则新生成
	taskID := ""
	if relayInfo.TaskRelayInfo != nil && relayInfo.TaskRelayInfo.PublicTaskID != "" {
		taskID = relayInfo.TaskRelayInfo.PublicTaskID
	} else {
		taskID = GenerateTaskID()
	}

	t := &Task{
		TaskID:      taskID,
		UserId:      relayInfo.UserId,
		Group:       relayInfo.UsingGroup,
		SubmitTime:  time.Now().Unix(),
		Status:      TaskStatusNotStart,
		Progress:    "0%",
		ChannelId:   relayInfo.ChannelId,
		TokenId:     relayInfo.TokenId,
		Platform:    platform,
		Properties:  properties,
		PrivateData: privateData,
	}
	return t
}

func TaskGetAllUserTask(userId int, startIdx int, num int, queryParams SyncTaskQueryParams) []*Task {
	var tasks []*Task
	var err error

	// 初始化查询构建器
	query := DB.Where("user_id = ?", userId)
	query = applyTaskTokenFilters(query, userId, queryParams)

	if queryParams.TaskID != "" {
		query = query.Where("task_id = ?", queryParams.TaskID)
	}
	if queryParams.Action != "" {
		query = query.Where("action = ?", queryParams.Action)
	}
	query = filterTaskStatus(query, queryParams.Status)
	if queryParams.Platform != "" {
		query = query.Where("platform = ?", queryParams.Platform)
	}
	if queryParams.StartTimestamp != 0 {
		// 假设您已将前端传来的时间戳转换为数据库所需的时间格式，并处理了时间戳的验证和解析
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != 0 {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}

	// 获取数据
	// Lists must not load generated media or private billing/request snapshots.
	err = query.Omit("channel_id", "data", "private_data").Order("id desc").Limit(num).Offset(startIdx).Find(&tasks).Error
	if err != nil {
		return nil
	}
	if err := loadTaskLogIDs(tasks); err != nil {
		return nil
	}

	return tasks
}

func TaskGetAllTasks(startIdx int, num int, queryParams SyncTaskQueryParams) []*Task {
	var tasks []*Task
	var err error

	// 初始化查询构建器
	query := DB
	query = applyTaskTokenFilters(query, 0, queryParams)

	// 添加过滤条件
	if queryParams.ChannelID != "" {
		query = query.Where("channel_id = ?", queryParams.ChannelID)
	}
	if queryParams.Platform != "" {
		query = query.Where("platform = ?", queryParams.Platform)
	}
	if queryParams.UserID != "" {
		query = query.Where("user_id = ?", queryParams.UserID)
	}
	if len(queryParams.UserIDs) != 0 {
		query = query.Where("user_id in (?)", queryParams.UserIDs)
	}
	if queryParams.TaskID != "" {
		query = query.Where("task_id = ?", queryParams.TaskID)
	}
	if queryParams.Action != "" {
		query = query.Where("action = ?", queryParams.Action)
	}
	query = filterTaskStatus(query, queryParams.Status)
	if queryParams.StartTimestamp != 0 {
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != 0 {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}

	// 获取数据
	err = query.Omit("data", "private_data").Order("id desc").Limit(num).Offset(startIdx).Find(&tasks).Error
	if err != nil {
		return nil
	}
	if err := loadTaskLogIDs(tasks); err != nil {
		return nil
	}

	return tasks
}

// Marker values are generated by this gateway. Historical tasks without
// private data and explicit false/null both have no work pending.
func pendingTaskField(db *gorm.DB, field string) string {
	isFlag := field == "submission_pending"
	switch db.Dialector.Name() {
	case "postgres":
		if isFlag {
			return "COALESCE(private_data ->> 'submission_pending', 'false') = 'true'"
		}
		return "COALESCE(json_typeof(private_data -> '" + field + "'), 'null') = 'object'"
	case "sqlite":
		kind := "object"
		if isFlag {
			kind = "true"
		}
		return "COALESCE(CASE WHEN json_valid(private_data) THEN json_type(private_data, '$." + field + "') END, 'null') = '" + kind + "'"
	default:
		if isFlag {
			return "COALESCE(JSON_UNQUOTE(JSON_EXTRACT(private_data, '$.submission_pending')), 'false') = 'true'"
		}
		return "COALESCE(JSON_TYPE(JSON_EXTRACT(private_data, '$." + field + "')), 'NULL') = 'OBJECT'"
	}
}

// Clear just the members owned by this charge. A conditional UPDATE preserves
// provider fields and releases the task in the same transaction as its quota.
func completeSubmissionTaskTx(tx *gorm.DB, charge *TaskSubmissionCharge) error {
	var patch string
	var args []any
	if tx.Dialector.Name() == "postgres" {
		patch = "(private_data::jsonb - 'submission_pending')"
	} else {
		patch = "JSON_REMOVE(private_data, '$.submission_pending')"
	}
	if charge.SubscriptionHold != nil {
		hold, err := common.Marshal(charge.SubscriptionHold)
		if err != nil {
			return err
		}
		args = []any{string(hold)}
		switch tx.Dialector.Name() {
		case "postgres":
			patch = "jsonb_set(" + patch + ", '{subscription_hold}', CAST(? AS jsonb))"
		case "mysql":
			patch = "JSON_SET(" + patch + ", '$.subscription_hold', JSON_EXTRACT(?, '$'))"
		default:
			patch = "json_set(" + patch + ", '$.subscription_hold', json(?))"
		}
	}
	if tx.Dialector.Name() == "postgres" {
		patch = "(" + patch + ")::json"
	}
	result := tx.Model(&Task{}).Where("id = ?", charge.TaskRowID).Where(pendingTaskField(tx, "submission_pending")).UpdateColumns(map[string]any{
		"status": charge.Status, "private_data": gorm.Expr(patch, args...), "image_base64_version": gorm.Expr("image_base64_version + 1"),
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("pending task charge lost its task")
	}
	return nil
}

// Columns and paths are internal constants, never client input.
func taskJSONText(db *gorm.DB, column string, path ...string) string {
	key := strings.Join(path, ".")
	switch db.Dialector.Name() {
	case "mysql":
		return fmt.Sprintf("NULLIF(JSON_UNQUOTE(JSON_EXTRACT(%s,'$.%s')), 'null')", column, key)
	case "postgres":
		return fmt.Sprintf("(%s::json #>> '{%s}')", column, strings.Join(path, ","))
	default:
		return fmt.Sprintf("CASE WHEN json_valid(%s) THEN json_extract(%s,'$.%s') END", column, column, key)
	}
}

func timedOutTasks(db *gorm.DB, cutoffUnix int64) *gorm.DB {
	query := db.Model(&Task{}).Where("status NOT IN ? AND submit_time < ? AND (platform IS NULL OR platform <> ?)", []string{TaskStatusFailure, TaskStatusSuccess}, cutoffUnix, SandBatchPlatform)
	// A submitted Sand generation can outlive its original endpoint. Its saved
	// query path identifies receipts that must await the provider's outcome,
	// including after an explicit address migration. Filter before LIMIT so
	// unreachable receipts cannot starve the existing timeout sweep.
	query = query.Where("COALESCE(" + taskJSONText(db, "private_data", "sand_query_path") + ", '') = ''")
	for _, field := range []string{"submission_pending", "pending_video_settlement", "pending_image_settlement", "pending_image_failure"} {
		query = query.Where("NOT (" + pendingTaskField(db, field) + ")")
	}
	return query
}

func GetTimedOutUnfinishedTasks(cutoffUnix int64, limit int) []*Task {
	var tasks []*Task
	if err := timedOutTasks(DB, cutoffUnix).Order("submit_time").Limit(limit).Find(&tasks).Error; err != nil {
		return nil
	}
	return tasks
}

func unfinishedSyncTasks(db *gorm.DB) *gorm.DB {
	return db.Model(&Task{}).Where("status IS NULL OR status NOT IN ?", []string{TaskStatusFailure, TaskStatusSuccess}).
		Where("NOT ("+pendingTaskField(db, "submission_pending")+") OR ("+pendingTaskField(db, "pending_image_failure")+")").
		Where("NOT ("+pendingTaskField(db, "pending_video_settlement")+") OR updated_at IS NULL OR updated_at <= ?", common.GetTimestamp()-VideoSettlementRetrySeconds)
}

func GetAllUnFinishSyncTasks(limit int) []*Task {
	// Sort candidate IDs and timestamps first; fetch complete rows by primary
	// key for the selected page. Both stages share one database snapshot.
	page := unfinishedSyncTasks(DB).Select("id, updated_at").Order("updated_at, id").Limit(limit)
	var tasks []*Task
	if err := DB.Model(&Task{}).Select("tasks.*").Joins("JOIN (?) AS page ON page.id = tasks.id", page).
		Order("page.updated_at, page.id").Find(&tasks).Error; err != nil {
		return nil
	}
	return tasks
}

// TaskPollCursor visits a fixed range of primary keys before wrapping. A
// stuck row and a stream of new inserts cannot starve the rest of the queue.
type TaskPollCursor struct {
	mu         sync.Mutex
	db         *gorm.DB
	after, end int64
	retrying   bool
	generation uint64
}

// VisitPage checkpoints only after the full-row reads. Do not hold the cursor
// mutex across HTTP or settlement. Two overlapping visitors may see the same
// rows, but a late visitor cannot rewind a newer committed checkpoint.
func (cursor *TaskPollCursor) VisitPage(ctx context.Context, limit int, visit func(TaskPollPage) error) error {
	cursor.mu.Lock()
	generation := cursor.generation
	next := &TaskPollCursor{db: cursor.db, after: cursor.after, end: cursor.end}
	cursor.mu.Unlock()

	page, err := next.NextPage(ctx, limit)
	if err != nil {
		return err
	}
	err = visit(page)
	cursor.mu.Lock()
	defer cursor.mu.Unlock()
	if cursor.generation != generation || ctx.Err() != nil {
		return err
	}
	cursor.generation++
	// Retry the range on the next pass. A persistently broken batch must
	// not starve later pages. It remains eligible on every bounded wrap.
	if err != nil && !cursor.retrying {
		cursor.retrying = true
		return err
	}
	cursor.db, cursor.after, cursor.end = next.db, next.after, next.end
	cursor.retrying = false
	return err
}

func (cursor *TaskPollCursor) NextPage(ctx context.Context, limit int) (TaskPollPage, error) {
	var page TaskPollPage
	err := cursor.next(ctx, limit, func(db, ids *gorm.DB) (int, int64, error) {
		var err error
		page, err = taskPollPage(db, ids, "tasks.id", true)
		if err != nil || len(page) == 0 {
			return 0, 0, err
		}
		return len(page), page[len(page)-1].ID, nil
	})
	return page, err
}

func (cursor *TaskPollCursor) Next(ctx context.Context, limit int) ([]*Task, error) {
	var tasks []*Task
	err := cursor.next(ctx, limit, func(db, ids *gorm.DB) (int, int64, error) {
		err := db.Model(&Task{}).Select("tasks.*").Joins("JOIN (?) AS page ON page.id = tasks.id", ids).Order("tasks.id").Find(&tasks).Error
		if err != nil || len(tasks) == 0 {
			return 0, 0, err
		}
		return len(tasks), tasks[len(tasks)-1].ID, nil
	})
	return tasks, err
}

func (cursor *TaskPollCursor) next(ctx context.Context, limit int, read func(*gorm.DB, *gorm.DB) (int, int64, error)) error {
	cursor.mu.Lock()
	defer cursor.mu.Unlock()
	if limit <= 0 {
		return nil
	}
	db := DB.WithContext(ctx)
	if cursor.db != DB || cursor.after == cursor.end {
		if err := db.Model(&Task{}).Select("COALESCE(MAX(id), 0)").Scan(&cursor.end).Error; err != nil {
			return err
		}
		cursor.db, cursor.after = DB, 0
	}
	page := unfinishedSyncTasks(db).Select("id").Where("id > ? AND id <= ?", cursor.after, cursor.end).Order("id").Limit(limit)
	count, last, err := read(db, page)
	if err == nil {
		if count < limit {
			cursor.after = cursor.end
		} else {
			cursor.after = last
		}
	}
	return err
}

// ClaimVideoSettlementRetry also spaces failed attempts across workers and
// client polls. A process restart leaves the stored delivery ready for retry.
func (t *Task) ClaimVideoSettlementRetry(ctx context.Context) (bool, error) {
	now := common.GetTimestamp()
	cutoff := now - VideoSettlementRetrySeconds
	if t.UpdatedAt > cutoff {
		return false, nil
	}
	res := DB.WithContext(ctx).Model(&Task{}).Where("status = ?", TaskStatusInProgress).
		Where("NOT ("+pendingTaskField(DB, "submission_pending")+") AND ("+pendingTaskField(DB, "pending_video_settlement")+")").
		Where("id = ? AND image_base64_version = ? AND (updated_at IS NULL OR updated_at <= ?)", t.ID, t.ImageBase64Version, cutoff).
		UpdateColumn("updated_at", now)
	if res.RowsAffected > 0 {
		t.UpdatedAt = now
	}
	return res.RowsAffected > 0, res.Error
}

func GetByOnlyTaskId(taskId string) (*Task, bool, error) {
	if taskId == "" {
		return nil, false, nil
	}
	var task *Task
	var err error
	err = DB.Where("task_id = ?", taskId).First(&task).Error
	exist, err := RecordExist(err)
	if err != nil {
		return nil, false, err
	}
	return task, exist, err
}

func GetByTaskId(userId int, taskId string) (*Task, bool, error) {
	if taskId == "" {
		return nil, false, nil
	}
	var task *Task
	var err error
	err = DB.Where("user_id = ? and task_id = ?", userId, taskId).
		First(&task).Error
	exist, err := RecordExist(err)
	if err != nil {
		return nil, false, err
	}
	return task, exist, err
}

// GetByTaskIDOrUpstreamID resolves native video IDs within the authenticated
// user's tasks. A collision is an error rather than an arbitrary channel choice.
// Reuses private_data; no schema migration is required.
func GetByTaskIDOrUpstreamID(userID int, taskID string) (*Task, bool, error) {
	if taskID == "" || userID <= 0 {
		return nil, false, nil
	}
	expression, officialExpression, err := taskPrivateIDExpressions()
	if err != nil {
		return nil, false, err
	}
	var tasks []Task
	profile := strings.ReplaceAll(expression, "upstream_task_id", "magi_profile_id")
	err = DB.Where("user_id = ?", userID).
		Where("task_id = ? OR (COALESCE(("+profile+"), '') <> ? AND (("+expression+") = ? OR ("+officialExpression+") = ?))", taskID, commonRelay.XinglangMagiProfileID, taskID, taskID).Limit(2).Find(&tasks).Error
	if err != nil {
		return nil, false, err
	}
	if len(tasks) > 1 {
		return nil, false, fmt.Errorf("ambiguous native task ID")
	}
	if len(tasks) == 0 {
		return nil, false, nil
	}
	return &tasks[0], true, nil
}

func GetByTaskIds(userId int, taskIds []any) ([]*Task, error) {
	if len(taskIds) == 0 {
		return nil, nil
	}
	var task []*Task
	var err error
	err = DB.Where("user_id = ? and task_id in (?)", userId, taskIds).
		Find(&task).Error
	if err != nil {
		return nil, err
	}
	return task, nil
}

func (Task *Task) Insert() error {
	hydrateTaskTokenFields(Task)
	if err := Task.prepareImageRetention(common.GetTimestamp(), false); err != nil {
		return err
	}
	var err error
	err = DB.Create(Task).Error
	return err
}

type taskSnapshot struct {
	OfficialTaskID string
	Status         TaskStatus
	Progress       string
	StartTime      int64
	FinishTime     int64
	FailReason     string
	ResultURL      string
	Data           json.RawMessage
}

// ApplyVideoIdentity runs only after the adaptor has verified this response
// against the saved provider task ID. Return the payload safe for task logs.
func (t *Task) ApplyVideoIdentity(info *commonRelay.TaskInfo, raw []byte) []byte {
	if info.OfficialTaskID != "" {
		t.PrivateData.OfficialTaskID = info.OfficialTaskID
	}
	if info.PublicData != nil {
		return info.PublicData
	}
	return raw
}

func (t *Task) ValidateVideoIdentity(adaptor any, raw []byte, info *commonRelay.TaskInfo) error {
	if err := commonRelay.ValidateSeedanceTaskIdentityForAdaptor(adaptor, raw, info, t.GetUpstreamTaskID(), t.PrivateData.OfficialTaskID); err != nil {
		return err
	}
	if t.PrivateData.TokenStack != nil && info != nil && info.Status == TaskStatusSuccess {
		if info.Url == "" {
			return errors.New("completed TokenStack task is missing its video URL")
		}
		if !strings.HasPrefix(t.Properties.UpstreamModelName, "tx-seedance-") &&
			(info.TotalTokens <= 0 || info.CompletionTokens > info.TotalTokens) {
			return errors.New("completed TokenStack task has incomplete or inconsistent token usage")
		}
	}
	return nil
}

func (t *Task) MatchesTokenStackChannel(ch *Channel) bool {
	if t.PrivateData.TokenStack == nil {
		return true
	}
	if ch == nil || ch.Id != t.ChannelId || ch.Type != constant.ChannelTypeConfigurable {
		return false
	}
	protocol := ch.GetSetting().Protocol
	return protocol != nil && protocol.ProfileID == commonRelay.TokenStackProfileID &&
		(t.PrivateData.TokenStackBaseURL == "" || t.PrivateData.TokenStackBaseURL == strings.TrimRight(ch.GetBaseURL(), "/"))
}

func (s taskSnapshot) Equal(other taskSnapshot) bool {
	return s.OfficialTaskID == other.OfficialTaskID && s.Status == other.Status &&
		s.Progress == other.Progress &&
		s.StartTime == other.StartTime &&
		s.FinishTime == other.FinishTime &&
		s.FailReason == other.FailReason &&
		s.ResultURL == other.ResultURL &&
		bytes.Equal(s.Data, other.Data)
}

func (t *Task) Snapshot() taskSnapshot {
	return taskSnapshot{
		OfficialTaskID: t.PrivateData.OfficialTaskID,
		Status:         t.Status,
		Progress:       t.Progress,
		StartTime:      t.StartTime,
		FinishTime:     t.FinishTime,
		FailReason:     t.FailReason,
		ResultURL:      t.PrivateData.ResultURL,
		Data:           t.Data,
	}
}

func (Task *Task) Update() error {
	if Task.ID == 0 {
		return Task.Insert()
	}
	won, err := Task.updateWithImageVersion(DB.Where("id = ?", Task.ID))
	if err == nil && !won {
		return ErrTaskImageVersionConflict
	}
	return err
}

func (t *Task) UpdateQuota() error {
	return DB.Model(t).Update("quota", t.Quota).Error
}

// MarkCostSettled merges the log acknowledgement into the current row. Polls
// that still hold the preceding revision must reload before publishing a result.
func (t *Task) MarkCostSettled() error {
	t.PrivateData.BillingContext.CostSettled = true
	if t.ID == 0 {
		return nil
	}
	var patch string
	switch DB.Dialector.Name() {
	case "sqlite":
		patch = "json_set(CAST(private_data AS TEXT), '$.billing_context.cost_settled', json('true'))"
	case "mysql":
		patch = "JSON_SET(private_data, '$.billing_context.cost_settled', JSON_EXTRACT('true', '$'))"
	case "postgres":
		patch = "jsonb_set(private_data::jsonb, '{billing_context,cost_settled}', 'true'::jsonb)::json"
	default:
		return fmt.Errorf("unsupported task database %q", DB.Dialector.Name())
	}
	result := DB.Model(&Task{}).Where("id = ?", t.ID).UpdateColumns(map[string]any{
		"private_data": gorm.Expr(patch), "image_base64_version": gorm.Expr("image_base64_version + 1"),
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	t.ImageBase64Version++
	return nil
}

// RefreshTokenStackResult publishes a verified terminal receipt without another
// billing transition. observedURL is the URL saved before the HTTP query began.
func (t *Task) RefreshTokenStackResult(ctx context.Context, info *commonRelay.TaskInfo, observedURL string) error {
	db := DB.WithContext(ctx)
	// The HTTP call can outlive a concurrent refresh. Even when its receipt
	// proposes no change, return the media and ID of the committed revision.
	var changed Task
	if err := db.Where("id = ? AND image_base64_version <> ?", t.ID, t.ImageBase64Version).Limit(1).Find(&changed).Error; err != nil {
		return err
	}
	if changed.ID != 0 {
		*t = changed
	}
	for t.imageTerminal() && string(t.Status) == info.Status && !t.ImageContentExpired(common.GetTimestamp()) {
		knownID := t.PrivateData.OfficialTaskID
		if knownID != "" && info.OfficialTaskID != knownID {
			if info.OfficialTaskID == "" {
				return nil // A concurrent query already learned the ID.
			}
			return errors.New("upstream returned a different official task ID")
		}
		newID := knownID == "" && info.OfficialTaskID != ""
		currentURL := t.PrivateData.ResultURL
		replaceURL := t.Status == TaskStatusSuccess && currentURL != info.Url && !strings.HasPrefix(info.Url, "data:")
		newerURL := replaceURL && currentURL != observedURL
		if !newID && (!replaceURL || newerURL) {
			if !newerURL {
				t.Data = info.PublicData
			}
			return nil
		}

		next := *t
		next.Data = next.ApplyVideoIdentity(info, info.PublicData)
		if newerURL {
			// Keep the winning poll's media and metadata while adding this ID.
			body, err := sjson.SetBytes(t.Data, "id", info.OfficialTaskID)
			if err != nil {
				return err
			}
			next.Data, err = sjson.SetBytes(body, "volc_task_id", info.OfficialTaskID)
			if err != nil {
				return err
			}
		} else if replaceURL {
			next.PrivateData.ResultURL = info.Url
		}
		row := taskStatusIs(db.Where("id = ?", t.ID), t.Status).Omit("updated_at").
			Select("data", "private_data", "image_base64_version", "image_base64_state", "image_expires_at", "image_base64_cleared_at", "image_has_url")
		won, err := next.updateWithImageVersion(row)
		if err != nil {
			return err
		}
		if won {
			*t = next
			return nil
		}
		var latest Task
		if err := db.First(&latest, t.ID).Error; err != nil {
			return err
		}
		*t = latest
	}
	return nil
}

// UpdateWithStatus performs a conditional UPDATE guarded by fromStatus (CAS).
// Returns (true, nil) if this caller won the update, (false, nil) if
// another process already moved the task out of fromStatus or changed its image
// version. Unrelated tasks retain the database's same-value update semantics.
//
// Uses Model().Select("*").Updates() instead of Save() because GORM's Save
// falls back to INSERT ON CONFLICT when the WHERE-guarded UPDATE matches
// zero rows, which silently bypasses the CAS guard.
func (t *Task) UpdateWithStatus(fromStatus TaskStatus) (bool, error) {
	if t.ID == 0 {
		return false, gorm.ErrMissingWhereClause
	}
	return t.updateWithImageVersion(taskStatusIs(DB.Where("id = ?", t.ID), fromStatus))
}

// TaskBulkUpdate performs an unconditional bulk UPDATE by upstream task_id strings.
// Billing-sensitive state transitions must use Task.UpdateWithStatus instead.
func TaskBulkUpdate(taskIds []string, params map[string]any) error {
	if len(taskIds) == 0 {
		return nil
	}
	params, err := taskBulkVersionParams(params)
	if err != nil {
		return err
	}
	return DB.Model(&Task{}).
		Where("task_id in (?)", taskIds).
		Updates(params).Error
}

// TaskBulkUpdateByID performs an unconditional bulk UPDATE by primary key IDs.
// WARNING: This function has NO CAS (Compare-And-Swap) guard — it will overwrite
// any concurrent status changes. DO NOT use in billing/quota lifecycle flows
// (e.g., timeout, success, failure transitions that trigger refunds or settlements).
// For status transitions that involve billing, use Task.UpdateWithStatus() instead.
func TaskBulkUpdateByID(ids []int64, params map[string]any) error {
	if len(ids) == 0 {
		return nil
	}
	params, err := taskBulkVersionParams(params)
	if err != nil {
		return err
	}
	return DB.Model(&Task{}).
		Where("id in (?)", ids).
		Updates(params).Error
}

type TaskQuotaUsage struct {
	Mode  string  `json:"mode"`
	Count float64 `json:"count"`
}

// TaskCountAllTasks returns total tasks that match the given query params (admin usage)
func TaskCountAllTasks(queryParams SyncTaskQueryParams) int64 {
	var total int64
	query := DB.Model(&Task{})
	query = applyTaskTokenFilters(query, 0, queryParams)
	if queryParams.ChannelID != "" {
		query = query.Where("channel_id = ?", queryParams.ChannelID)
	}
	if queryParams.Platform != "" {
		query = query.Where("platform = ?", queryParams.Platform)
	}
	if queryParams.UserID != "" {
		query = query.Where("user_id = ?", queryParams.UserID)
	}
	if len(queryParams.UserIDs) != 0 {
		query = query.Where("user_id in (?)", queryParams.UserIDs)
	}
	if queryParams.TaskID != "" {
		query = query.Where("task_id = ?", queryParams.TaskID)
	}
	if queryParams.Action != "" {
		query = query.Where("action = ?", queryParams.Action)
	}
	query = filterTaskStatus(query, queryParams.Status)
	if queryParams.StartTimestamp != 0 {
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != 0 {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}
	_ = query.Count(&total).Error
	return total
}

// TaskCountAllUserTask returns total tasks for given user
func TaskCountAllUserTask(userId int, queryParams SyncTaskQueryParams) int64 {
	var total int64
	query := DB.Model(&Task{}).Where("user_id = ?", userId)
	query = applyTaskTokenFilters(query, userId, queryParams)
	if queryParams.TaskID != "" {
		query = query.Where("task_id = ?", queryParams.TaskID)
	}
	if queryParams.Action != "" {
		query = query.Where("action = ?", queryParams.Action)
	}
	query = filterTaskStatus(query, queryParams.Status)
	if queryParams.Platform != "" {
		query = query.Where("platform = ?", queryParams.Platform)
	}
	if queryParams.StartTimestamp != 0 {
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != 0 {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}
	_ = query.Count(&total).Error
	return total
}
func (t *Task) ToOpenAIVideo() *dto.OpenAIVideo {
	openAIVideo := dto.NewOpenAIVideo()
	openAIVideo.ID = t.TaskID
	openAIVideo.Status = t.Status.ToVideoStatus()
	openAIVideo.Model = t.Properties.OriginModelName
	openAIVideo.SetProgressStr(t.Progress)
	openAIVideo.CreatedAt = t.CreatedAt
	openAIVideo.CompletedAt = t.UpdatedAt
	if t.Status == TaskStatusFailure {
		openAIVideo.Error = &dto.OpenAIVideoError{Code: "task_failed", Message: t.FailReason}
	} else if t.XAIVideoModerated() {
		openAIVideo.Error = &dto.OpenAIVideoError{Code: "moderation_blocked", Message: XAIVideoModerationNotice}
	} else if t.Status == TaskStatusSuccess {
		if url := t.GetResultURL(); url != "" {
			openAIVideo.SetMetadata("url", url)
		}
	}
	return openAIVideo
}

// HasUnfinishedSyncTasks checks if there are any unfinished async tasks
func HasUnfinishedSyncTasks() bool {
	var task Task
	return unfinishedSyncTasks(DB).Select("id").Limit(1).Find(&task).RowsAffected > 0
}
