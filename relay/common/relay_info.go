package common

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	hostdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/conversion"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"
	hosttypes "github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/shopspring/decimal"
	"github.com/tidwall/gjson"
)

type ThinkingContentInfo struct {
	IsFirstThinkingContent  bool
	SendLastThinkingContent bool
	HasSentThinkingContent  bool
}

const (
	LastMessageTypeNone     = convmeta.LastMessageTypeNone
	LastMessageTypeText     = convmeta.LastMessageTypeText
	LastMessageTypeTools    = convmeta.LastMessageTypeTools
	LastMessageTypeThinking = convmeta.LastMessageTypeThinking
)

// ClaudeConvertInfo now lives with the converters (convmeta); the alias keeps
// host code and adaptors compiling unchanged.
type ClaudeConvertInfo = convmeta.ClaudeConvertInfo

type RerankerInfo struct {
	Documents       []any
	ReturnDocuments bool
}

type BuildInToolInfo struct {
	ToolName          string
	CallCount         int
	SearchContextSize string
}

type ResponsesUsageInfo struct {
	BuiltInTools map[string]*BuildInToolInfo
}

type ChannelMeta struct {
	ChannelType               int
	ChannelId                 int
	ChannelIsMultiKey         bool
	ChannelMultiKeyIndex      int
	ChannelBaseUrl            string
	ChannelRatio              float64
	ApiType                   int
	ApiVersion                string
	ApiKey                    string
	Organization              string
	ChannelCreateTime         int64
	ParamOverride             map[string]interface{}
	HeadersOverride           map[string]interface{}
	ChannelSetting            dto.ChannelSettings
	ChannelOtherSettings      dto.ChannelOtherSettings
	UpstreamModelName         string
	IsModelMapped             bool
	SupportStreamOptions      bool // 是否支持流式选项
	EstimatedImageInputTokens int  // Images endpoint references added during conversion, outside the original estimate.
	ImageResponseNormalized   bool // The adapter already applied validation and storage before estimating usage.
}

type TokenCountMeta struct {
	estimatePromptTokens       int
	EstimatedPromptImageTokens int      // Already included in estimatePromptTokens.
	PromptImageDetails         []string // Preserve per-image resolution until the channel model is known.
}

type RelayInfo struct {
	TokenId               int
	TokenKey              string
	TokenGroup            string
	UserId                int
	UsingGroup            string // 使用的分组，当auto跨分组重试时，会变动
	UserGroup             string // 用户所在分组
	TokenUnlimited        bool
	AttemptStartTime      time.Time
	AttemptSampleRecorded bool
	StartTime             time.Time
	FirstResponseTime     time.Time
	isFirstResponse       bool
	//SendLastReasoningResponse bool
	IsStream               bool
	IsGeminiBatchEmbedding bool
	GeminiSVGLayering      bool              // PNG parts are free previews even if SVG assembly fails.
	GeminiSVGInputs        map[[32]byte]bool `json:"-"` // Fingerprints of inline input layers. Nil if the inputs are unknown.
	GeminiOverrideImages   []string          `json:"-"` // Per-image resolutions from the final channel override, if any.
	IsPlayground           bool
	UsePrice               bool
	RelayMode              int
	OriginModelName        string
	RequestModelName       string
	CurrentModelName       string
	FallbackModelName      string
	ModelFallbackMode      string
	ModelFallbackAttempted bool
	RequestURLPath         string
	RequestHeaders         map[string]string
	ShouldIncludeUsage     bool
	DisablePing            bool // 是否禁止向下游发送自定义 Ping
	IsAsyncImageRequest    bool
	ClientWs               *websocket.Conn
	TargetWs               *websocket.Conn
	InputAudioFormat       string
	OutputAudioFormat      string
	RealtimeTools          []dto.RealTimeTool
	IsFirstRequest         bool
	AudioUsage             bool
	ReasoningEffort        string
	UserSetting            dto.UserSetting
	UserEmail              string
	UserQuota              int
	RelayFormat            types.RelayFormat
	SendResponseCount      int
	ReceivedResponseCount  int
	FinalPreConsumedQuota  int // 最终预消耗的配额
	// ForcePreConsume 为 true 时禁用 BillingSession 的信任额度旁路，
	// 强制预扣全额。用于异步任务（视频/音乐生成等），因为请求返回后任务仍在运行，
	// 必须在提交前锁定全额。
	ForcePreConsume bool
	// WalletUsageRequest uses a request receipt through synchronous relay settlement.
	WalletUsageRequest bool
	TrackSyncDispatch  bool // Controller must claim the receipt before invoking an adaptor.
	// DeliverWalletResponse releases the current attempt after its exact charge is durable.
	DeliverWalletResponse func() `json:"-"`
	// Billing 是计费会话，封装了预扣费/结算/退款的统一生命周期。
	// 初始免费组可为 nil；若 auto 重试切换到付费组，会在发送前创建。
	Billing BillingSettler
	// BillingSource indicates whether this request is billed from wallet quota or subscription.
	// "" or "wallet" => wallet; "subscription" => subscription
	BillingSource           string
	TokenSubscriptionPlanId int
	TokenUserSubscriptionId int
	TokenImageSettings      hostdto.TokenImageSettings
	// SubscriptionId is the user_subscriptions.id used when BillingSource == "subscription"
	SubscriptionId int
	// SubscriptionPreConsumed is the amount pre-consumed on subscription item (quota units or 1)
	SubscriptionPreConsumed int64
	// SubscriptionPostDelta is the post-consume delta applied to amount_used (quota units; can be negative).
	SubscriptionPostDelta  int64
	SubscriptionSettlement *hosttypes.SubscriptionSettlement
	// SubscriptionPlanId / SubscriptionPlanTitle are used for logging/UI display.
	SubscriptionPlanId    int
	SubscriptionPlanTitle string
	// RequestId is used for idempotent pre-consume/refund
	RequestId string
	// SubscriptionAmountTotal / SubscriptionAmountUsedAfterPreConsume are used to compute remaining in logs.
	SubscriptionAmountTotal               int64
	SubscriptionAmountUsedAfterPreConsume int64
	IsClaudeBetaQuery                     bool // /v1/messages?beta=true
	IsChannelTest                         bool // channel test request
	RetryIndex                            int
	LastError                             *types.NewAPIError
	RuntimeHeadersOverride                map[string]interface{}
	UseRuntimeHeadersOverride             bool
	ParamOverrideAudit                    []string

	// UpstreamRequestBodySize is the byte size of the marshaled upstream
	// request body. It lets DoApiRequest populate ContentLength for BodyStorage.
	UpstreamRequestBodySize int64

	PriceData hosttypes.PriceData
	// BillingImageCount is the observed image quantity for image settlement.
	BillingImageCount *int
	// OutboundImageCount is the quantity sent on the current image attempt.
	OutboundImageCount *uint
	// ImageDataNormalizer applies the relay's format/storage policy to completed
	// images. Context and relay state are explicit so cloned attempts do
	// not retain the original request's context or billing state.
	ImageDataNormalizer func(*gin.Context, *RelayInfo, dto.ImageData) (dto.ImageData, error) `json:"-"`
	// ImageTaskWaiter resolves task JSON before a streaming image response.
	// A nonempty result has already passed the relay's format/storage policy.
	ImageTaskWaiter func(*gin.Context, *RelayInfo, []byte) ([]byte, *types.NewAPIError) `json:"-"`

	// QuotaClamp is set (non-nil) when a quota conversion saturated at the
	// int32 bound (or NaN fallback) while computing this request's charge.
	// It is surfaced onto the consume/task log's admin_info for auditing.
	QuotaClamp *common.QuotaClamp

	// TieredBillingSnapshot is a frozen snapshot of tiered billing rules
	// captured at pre-consume time. Non-nil only when billing mode is "tiered_expr".
	TieredBillingSnapshot *billingexpr.BillingSnapshot
	BillingRequestInput   *billingexpr.RequestInput

	AgentContext         *hosttypes.AgentContext
	AgentBillingSnapshot *hosttypes.AgentBillingSnapshot

	Request dto.Request

	// RequestConversionChain records request format conversions in order, e.g.
	// ["openai", "openai_responses"] or ["openai", "claude"].
	RequestConversionChain []types.RelayFormat
	// 最终请求到上游的格式。可由 adaptor 显式设置；
	// 若为空，调用 GetFinalRequestRelayFormat 会回退到 RequestConversionChain 的最后一项或 RelayFormat。
	FinalRequestRelayFormat types.RelayFormat
	SourceRequestMode       string
	TargetRequestMode       string
	ConversionID            string
	PreserveResponseMode    bool

	StreamStatus *StreamStatus

	// convOptions caches the converter settings snapshot (see ConvOptions).
	convOptions    *convmeta.Options
	responsesTools *convmeta.ResponsesToolState

	ThinkingContentInfo
	TokenCountMeta
	*ClaudeConvertInfo
	*RerankerInfo
	*ResponsesUsageInfo
	*ChannelMeta
	*TaskRelayInfo
}

// SubscriptionUsage also supports older billing paths that only expose a pre-consume snapshot.
func (info *RelayInfo) SubscriptionUsage() hosttypes.SubscriptionSettlement {
	if info.SubscriptionSettlement != nil {
		return *info.SubscriptionSettlement
	}
	return hosttypes.SubscriptionSettlement{
		Consumed: max(info.SubscriptionPreConsumed+info.SubscriptionPostDelta, 0),
		Used:     max(info.SubscriptionAmountUsedAfterPreConsume+info.SubscriptionPostDelta, 0),
		Total:    info.SubscriptionAmountTotal,
		Applied:  info.SubscriptionPostDelta,
	}
}

func (info *RelayInfo) InitChannelMeta(c *gin.Context) {
	channelType := common.GetContextKeyInt(c, constant.ContextKeyChannelType)
	paramOverride := common.GetContextKeyStringMap(c, constant.ContextKeyChannelParamOverride)
	headerOverride := common.GetContextKeyStringMap(c, constant.ContextKeyChannelHeaderOverride)
	apiType, _ := common.ChannelType2APIType(channelType)
	channelMeta := &ChannelMeta{
		ChannelType:          channelType,
		ChannelId:            common.GetContextKeyInt(c, constant.ContextKeyChannelId),
		ChannelIsMultiKey:    common.GetContextKeyBool(c, constant.ContextKeyChannelIsMultiKey),
		ChannelMultiKeyIndex: common.GetContextKeyInt(c, constant.ContextKeyChannelMultiKeyIndex),
		ChannelBaseUrl:       common.GetContextKeyString(c, constant.ContextKeyChannelBaseUrl),
		ApiType:              apiType,
		ApiVersion:           c.GetString("api_version"),
		ApiKey:               common.GetContextKeyString(c, constant.ContextKeyChannelKey),
		Organization:         c.GetString("channel_organization"),
		ChannelCreateTime:    c.GetInt64("channel_create_time"),
		ParamOverride:        paramOverride,
		HeadersOverride:      headerOverride,
		UpstreamModelName:    info.CurrentModel(),
		IsModelMapped:        false,
		SupportStreamOptions: false,
	}
	if ratio, ok := common.GetContextKeyType[float64](c, constant.ContextKeyChannelRatio); ok {
		channelMeta.ChannelRatio = ratio
	}
	if channelMeta.ChannelRatio == 0 {
		channelMeta.ChannelRatio = 1
	}

	if channelType == constant.ChannelTypeAzure {
		channelMeta.ApiVersion = GetAPIVersion(c)
	}
	if channelType == constant.ChannelTypeVertexAi {
		channelMeta.ApiVersion = c.GetString("region")
	}

	channelSetting, ok := common.GetContextKeyType[dto.ChannelSettings](c, constant.ContextKeyChannelSetting)
	if ok {
		channelMeta.ChannelSetting = channelSetting
	}

	channelOtherSettings, ok := common.GetContextKeyType[dto.ChannelOtherSettings](c, constant.ContextKeyChannelOtherSetting)
	if ok {
		channelMeta.ChannelOtherSettings = channelOtherSettings
	}

	if streamSupportedChannels[channelMeta.ChannelType] {
		channelMeta.SupportStreamOptions = true
	}

	info.ChannelMeta = channelMeta
	c.Set("upstream_model_name", channelMeta.UpstreamModelName)

	// Channel identity feeds the converter options snapshot (e.g.
	// OpenRouterDialect); drop the cache so a cross-channel retry rebuilds it.
	info.convOptions = nil
	info.responsesTools = nil
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled || channelMeta.ChannelSetting.PassThroughBodyEnabled {
		info.ReasoningEffort = ""
	} else {
		info.ReasoningEffort = ReasoningEffortFromRequest(info.Request)
	}

	// reset some fields based on channel meta
	// 重置某些字段，例如模型名称等
	if info.Request != nil {
		info.Request.SetModelName(info.CurrentModel())
	}
}

func (info *RelayInfo) CurrentModel() string {
	if info == nil {
		return ""
	}
	if info.CurrentModelName != "" {
		return info.CurrentModelName
	}
	return info.OriginModelName
}

func (info *RelayInfo) ResponseModel(upstreamModel string) string {
	if info == nil {
		return upstreamModel
	}
	if info.ModelFallbackAttempted && info.OriginModelName != "" {
		return info.OriginModelName
	}
	if upstreamModel != "" {
		return upstreamModel
	}
	if info.UpstreamModelName != "" {
		return info.UpstreamModelName
	}
	return info.CurrentModel()
}

func (info *RelayInfo) ToString() string {
	if info == nil {
		return "RelayInfo<nil>"
	}

	// Basic info
	b := &strings.Builder{}
	fmt.Fprintf(b, "RelayInfo{ ")
	fmt.Fprintf(b, "RelayFormat: %s, ", info.RelayFormat)
	fmt.Fprintf(b, "RelayMode: %d, ", info.RelayMode)
	fmt.Fprintf(b, "IsStream: %t, ", info.IsStream)
	fmt.Fprintf(b, "IsPlayground: %t, ", info.IsPlayground)
	requestPath, _, _ := strings.Cut(info.RequestURLPath, "?")
	fmt.Fprintf(b, "RequestURLPath: %q, ", requestPath)
	fmt.Fprintf(b, "OriginModelName: %q, ", info.OriginModelName)
	fmt.Fprintf(b, "CurrentModelName: %q, ", info.CurrentModel())
	fmt.Fprintf(b, "EstimatePromptTokens: %d, ", info.estimatePromptTokens)
	fmt.Fprintf(b, "ShouldIncludeUsage: %t, ", info.ShouldIncludeUsage)
	fmt.Fprintf(b, "DisablePing: %t, ", info.DisablePing)
	fmt.Fprintf(b, "SendResponseCount: %d, ", info.SendResponseCount)
	fmt.Fprintf(b, "FinalPreConsumedQuota: %d, ", info.FinalPreConsumedQuota)

	// User & token info (mask secrets)
	fmt.Fprintf(b, "User{ Id: %d, Email: %q, Group: %q, UsingGroup: %q, Quota: %d }, ",
		info.UserId, common.MaskEmail(info.UserEmail), info.UserGroup, info.UsingGroup, info.UserQuota)
	fmt.Fprintf(b, "Token{ Id: %d, Unlimited: %t, Key: ***masked*** }, ", info.TokenId, info.TokenUnlimited)

	// Time info
	latencyMs := info.FirstResponseTime.Sub(info.StartTime).Milliseconds()
	fmt.Fprintf(b, "Timing{ Start: %s, FirstResponse: %s, LatencyMs: %d }, ",
		info.StartTime.Format(time.RFC3339Nano), info.FirstResponseTime.Format(time.RFC3339Nano), latencyMs)

	// Audio / realtime
	if info.InputAudioFormat != "" || info.OutputAudioFormat != "" || len(info.RealtimeTools) > 0 || info.AudioUsage {
		fmt.Fprintf(b, "Realtime{ AudioUsage: %t, InFmt: %q, OutFmt: %q, Tools: %d }, ",
			info.AudioUsage, info.InputAudioFormat, info.OutputAudioFormat, len(info.RealtimeTools))
	}

	// Reasoning
	if info.ReasoningEffort != "" {
		fmt.Fprintf(b, "ReasoningEffort: %q, ", info.ReasoningEffort)
	}

	// Price data (non-sensitive)
	if info.PriceData.UsePrice {
		fmt.Fprintf(b, "PriceData{ %s }, ", info.PriceData.ToSetting())
	}

	// Channel metadata (mask ApiKey)
	if info.ChannelMeta != nil {
		cm := info.ChannelMeta
		fmt.Fprintf(b, "ChannelMeta{ Type: %d, Id: %d, IsMultiKey: %t, MultiKeyIndex: %d, Host: %q, ApiType: %d, ApiVersion: %q, Organization: %q, CreateTime: %d, UpstreamModelName: %q, IsModelMapped: %t, SupportStreamOptions: %t, ApiKey: ***masked*** }, ",
			cm.ChannelType, cm.ChannelId, cm.ChannelIsMultiKey, cm.ChannelMultiKeyIndex, SanitizeURLForLog(cm.ChannelBaseUrl), cm.ApiType, cm.ApiVersion, cm.Organization, cm.ChannelCreateTime, cm.UpstreamModelName, cm.IsModelMapped, cm.SupportStreamOptions)
	}

	// Responses usage info (non-sensitive)
	if info.ResponsesUsageInfo != nil && len(info.ResponsesUsageInfo.BuiltInTools) > 0 {
		fmt.Fprintf(b, "ResponsesTools{ ")
		first := true
		for name, tool := range info.ResponsesUsageInfo.BuiltInTools {
			if !first {
				fmt.Fprintf(b, ", ")
			}
			first = false
			if tool != nil {
				fmt.Fprintf(b, "%s: calls=%d", name, tool.CallCount)
			} else {
				fmt.Fprintf(b, "%s: calls=0", name)
			}
		}
		fmt.Fprintf(b, " }, ")
	}

	fmt.Fprintf(b, "}")
	return b.String()
}

// 定义支持流式选项的通道类型
var streamSupportedChannels = map[int]bool{
	constant.ChannelTypeOpenAI:      true,
	constant.ChannelTypeAnthropic:   true,
	constant.ChannelTypeAws:         true,
	constant.ChannelTypeGemini:      true,
	constant.ChannelCloudflare:      true,
	constant.ChannelTypeAzure:       true,
	constant.ChannelTypeVolcEngine:  true,
	constant.ChannelTypeOllama:      true,
	constant.ChannelTypeXai:         true,
	constant.ChannelTypeDeepSeek:    true,
	constant.ChannelTypeBaiduV2:     true,
	constant.ChannelTypeZhipu_v4:    true,
	constant.ChannelTypeAli:         true,
	constant.ChannelTypeSubmodel:    true,
	constant.ChannelTypeCodex:       true,
	constant.ChannelTypeMoonshot:    true,
	constant.ChannelTypeMiniMax:     true,
	constant.ChannelTypeSiliconFlow: true,
}

func GenRelayInfoWs(c *gin.Context, ws *websocket.Conn) *RelayInfo {
	info := genBaseRelayInfo(c, nil)
	info.RelayFormat = types.RelayFormatOpenAIRealtime
	info.ClientWs = ws
	info.InputAudioFormat = "pcm16"
	info.OutputAudioFormat = "pcm16"
	info.IsFirstRequest = true
	return info
}

func GenRelayInfoClaude(c *gin.Context, request dto.Request) *RelayInfo {
	info := genBaseRelayInfo(c, request)
	info.RelayFormat = types.RelayFormatClaude
	info.ShouldIncludeUsage = false
	info.ClaudeConvertInfo = &ClaudeConvertInfo{
		LastMessagesType: LastMessageTypeNone,
	}
	info.IsClaudeBetaQuery = c.Query("beta") == "true"
	return info
}

func GenRelayInfoRerank(c *gin.Context, request *dto.RerankRequest) *RelayInfo {
	info := genBaseRelayInfo(c, request)
	info.RelayMode = relayconstant.RelayModeRerank
	info.RelayFormat = types.RelayFormatRerank
	info.RerankerInfo = &RerankerInfo{
		Documents:       request.Documents,
		ReturnDocuments: request.GetReturnDocuments(),
	}
	return info
}

func GenRelayInfoOpenAIAudio(c *gin.Context, request dto.Request) *RelayInfo {
	info := genBaseRelayInfo(c, request)
	info.RelayFormat = types.RelayFormatOpenAIAudio
	return info
}

func GenRelayInfoEmbedding(c *gin.Context, request dto.Request) *RelayInfo {
	info := genBaseRelayInfo(c, request)
	info.RelayFormat = types.RelayFormatEmbedding
	if c.FullPath() == "/v1/engines/:model/embeddings" {
		// The legacy URL supplies a model to the request parser; upstream
		// adaptors take the (possibly mapped) model from the request body.
		upstream := *c.Request.URL
		upstream.Path, upstream.RawPath = "/v1/embeddings", ""
		info.RequestURLPath = upstream.RequestURI()
	}
	return info
}

func GenRelayInfoResponses(c *gin.Context, request *dto.OpenAIResponsesRequest) *RelayInfo {
	info := genBaseRelayInfo(c, request)
	info.RelayMode = relayconstant.RelayModeResponses
	info.RelayFormat = types.RelayFormatOpenAIResponses

	info.ResponsesUsageInfo = &ResponsesUsageInfo{
		BuiltInTools: make(map[string]*BuildInToolInfo),
	}
	if len(request.Tools) > 0 {
		for _, tool := range request.GetToolsMap() {
			toolType := common.Interface2String(tool["type"])
			info.ResponsesUsageInfo.BuiltInTools[toolType] = &BuildInToolInfo{
				ToolName:  toolType,
				CallCount: 0,
			}
			switch toolType {
			case dto.BuildInToolWebSearchPreview:
				searchContextSize := common.Interface2String(tool["search_context_size"])
				if searchContextSize == "" {
					searchContextSize = "medium"
				}
				info.ResponsesUsageInfo.BuiltInTools[toolType].SearchContextSize = searchContextSize
			}
		}
	}
	return info
}

func GenRelayInfoGemini(c *gin.Context, request dto.Request) *RelayInfo {
	info := genBaseRelayInfo(c, request)
	info.RelayFormat = types.RelayFormatGemini
	info.ShouldIncludeUsage = false

	return info
}

func GenRelayInfoImage(c *gin.Context, request dto.Request) *RelayInfo {
	info := genBaseRelayInfo(c, request)
	info.RelayFormat = types.RelayFormatOpenAIImage
	return info
}

func GenRelayInfoOpenAI(c *gin.Context, request dto.Request) *RelayInfo {
	info := genBaseRelayInfo(c, request)
	info.RelayFormat = types.RelayFormatOpenAI
	return info
}

// ReasoningEffortFromRequest reads effort from the request's protocol fields.
func ReasoningEffortFromRequest(request dto.Request) string {
	var effort string
	switch req := request.(type) {
	case *dto.GeneralOpenAIRequest:
		if req == nil {
			return ""
		}
		effort = req.ReasoningEffort
		if strings.TrimSpace(effort) == "" && len(req.Reasoning) > 0 {
			value := gjson.GetBytes(req.Reasoning, "effort")
			if value.Type == gjson.String {
				effort = value.String()
			}
		}
	case *dto.OpenAIResponsesRequest:
		if req != nil && req.Reasoning != nil {
			effort = req.Reasoning.Effort
		}
	case *dto.ClaudeRequest:
		if req != nil {
			effort = req.GetEfforts()
		}
	case *dto.GeminiChatRequest:
		if req != nil && req.GenerationConfig.ThinkingConfig != nil {
			effort = req.GenerationConfig.ThinkingConfig.ThinkingLevel
		}
	}
	return strings.TrimSpace(effort)
}

func genBaseRelayInfo(c *gin.Context, request dto.Request) *RelayInfo {

	//channelType := common.GetContextKeyInt(c, constant.ContextKeyChannelType)
	//channelId := common.GetContextKeyInt(c, constant.ContextKeyChannelId)
	//paramOverride := common.GetContextKeyStringMap(c, constant.ContextKeyChannelParamOverride)

	tokenGroup := common.GetContextKeyString(c, constant.ContextKeyTokenGroup)
	// 当令牌分组为空时，表示使用用户分组
	if tokenGroup == "" {
		tokenGroup = common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	}

	startTime := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
	if startTime.IsZero() {
		startTime = time.Now()
	}

	isStream := false

	if request != nil {
		isStream = request.IsStream(c.Request)
	}
	c.Set(string(constant.ContextKeyIsStream), isStream)

	// firstResponseTime = time.Now() - 1 second

	reqId := common.GetContextKeyString(c, common.RequestIdKey)
	if reqId == "" {
		reqId = common.NewRequestId()
		c.Set(common.RequestIdKey, reqId)
	}
	reasoningEffort := ReasoningEffortFromRequest(request)
	info := &RelayInfo{
		Request:         request,
		ReasoningEffort: reasoningEffort,

		RequestId:  reqId,
		UserId:     common.GetContextKeyInt(c, constant.ContextKeyUserId),
		UsingGroup: common.GetContextKeyString(c, constant.ContextKeyUsingGroup),
		UserGroup:  common.GetContextKeyString(c, constant.ContextKeyUserGroup),
		UserQuota:  common.GetContextKeyInt(c, constant.ContextKeyUserQuota),
		UserEmail:  common.GetContextKeyString(c, constant.ContextKeyUserEmail),

		OriginModelName:  common.GetContextKeyString(c, constant.ContextKeyOriginalModel),
		RequestModelName: common.GetContextKeyString(c, constant.ContextKeyOriginalModel),

		TokenId:                 common.GetContextKeyInt(c, constant.ContextKeyTokenId),
		TokenKey:                common.GetContextKeyString(c, constant.ContextKeyTokenKey),
		TokenUnlimited:          common.GetContextKeyBool(c, constant.ContextKeyTokenUnlimited),
		TokenGroup:              tokenGroup,
		BillingSource:           common.GetContextKeyString(c, constant.ContextKeyTokenBillingSource),
		TokenSubscriptionPlanId: common.GetContextKeyInt(c, constant.ContextKeyTokenSubscriptionPlanId),
		TokenUserSubscriptionId: common.GetContextKeyInt(c, constant.ContextKeyTokenUserSubscriptionId),
		TokenImageSettings:      tokenImageSettingsFromContext(c),

		isFirstResponse:     true,
		RelayMode:           relayconstant.Path2RelayMode(c.Request.URL.Path),
		RequestURLPath:      c.Request.URL.String(),
		RequestHeaders:      cloneRequestHeaders(c),
		IsAsyncImageRequest: strings.EqualFold(strings.TrimSpace(c.Query("async")), "true"),
		IsStream:            isStream,

		StartTime:         startTime,
		FirstResponseTime: startTime.Add(-time.Second),
		ThinkingContentInfo: ThinkingContentInfo{
			IsFirstThinkingContent:  true,
			SendLastThinkingContent: false,
		},
		TokenCountMeta: TokenCountMeta{
			//promptTokens: common.GetContextKeyInt(c, constant.ContextKeyPromptTokens),
			estimatePromptTokens: common.GetContextKeyInt(c, constant.ContextKeyEstimatedTokens),
		},
	}

	if agentCtx, ok := common.GetContextKeyType[*hosttypes.AgentContext](c, constant.ContextKeyAgentContext); ok {
		info.AgentContext = agentCtx
	}

	if info.RelayMode == relayconstant.RelayModeUnknown {
		info.RelayMode = c.GetInt("relay_mode")
	}
	if strings.HasPrefix(c.Request.URL.Path, "/pg") {
		info.IsPlayground = true
		info.RequestURLPath = strings.TrimPrefix(info.RequestURLPath, "/pg")
		info.RequestURLPath = "/v1" + info.RequestURLPath
	}

	userSetting, ok := common.GetContextKeyType[dto.UserSetting](c, constant.ContextKeyUserSetting)
	if ok {
		info.UserSetting = userSetting
	}

	return info
}

func tokenImageSettingsFromContext(c *gin.Context) hostdto.TokenImageSettings {
	settings, ok := common.GetContextKeyType[hostdto.TokenImageSettings](c, constant.ContextKeyTokenImageSettings)
	if !ok {
		return hostdto.TokenImageSettings{}.Normalized()
	}
	return settings.Normalized()
}

func cloneRequestHeaders(c *gin.Context) map[string]string {
	if c == nil || c.Request == nil {
		return nil
	}
	if len(c.Request.Header) == 0 {
		return nil
	}
	headers := make(map[string]string, len(c.Request.Header))
	for key := range c.Request.Header {
		value := strings.TrimSpace(c.Request.Header.Get(key))
		if value == "" {
			continue
		}
		headers[key] = value
	}
	if len(headers) == 0 {
		return nil
	}
	return headers
}

func GenRelayInfo(c *gin.Context, relayFormat types.RelayFormat, request dto.Request, ws *websocket.Conn) (*RelayInfo, error) {
	var info *RelayInfo
	var err error
	switch relayFormat {
	case types.RelayFormatOpenAI:
		info = GenRelayInfoOpenAI(c, request)
	case types.RelayFormatOpenAIAudio:
		info = GenRelayInfoOpenAIAudio(c, request)
	case types.RelayFormatOpenAIImage:
		info = GenRelayInfoImage(c, request)
	case types.RelayFormatOpenAIRealtime:
		info = GenRelayInfoWs(c, ws)
	case types.RelayFormatClaude:
		info = GenRelayInfoClaude(c, request)
	case types.RelayFormatRerank:
		if request, ok := request.(*dto.RerankRequest); ok {
			info = GenRelayInfoRerank(c, request)
			break
		}
		err = errors.New("request is not a RerankRequest")
	case types.RelayFormatGemini:
		info = GenRelayInfoGemini(c, request)
	case types.RelayFormatEmbedding:
		info = GenRelayInfoEmbedding(c, request)
	case types.RelayFormatOpenAIResponses:
		if request, ok := request.(*dto.OpenAIResponsesRequest); ok {
			info = GenRelayInfoResponses(c, request)
			break
		}
		err = errors.New("request is not a OpenAIResponsesRequest")
	case types.RelayFormatOpenAIResponsesCompaction:
		if request, ok := request.(*dto.OpenAIResponsesCompactionRequest); ok {
			return GenRelayInfoResponsesCompaction(c, request), nil
		}
		return nil, errors.New("request is not a OpenAIResponsesCompactionRequest")
	case types.RelayFormatOpenAIAlphaSearch:
		if request, ok := request.(*dto.AlphaSearchRequest); ok {
			return GenRelayInfoAlphaSearch(c, request), nil
		}
		return nil, errors.New("request is not a AlphaSearchRequest")
	case types.RelayFormatTask:
		info = genBaseRelayInfo(c, nil)
		info.TaskRelayInfo = &TaskRelayInfo{DurableSubmission: true}
	case types.RelayFormatMjProxy:
		info = genBaseRelayInfo(c, nil)
		info.TaskRelayInfo = &TaskRelayInfo{}
	default:
		err = errors.New("invalid relay format")
	}

	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, errors.New("failed to build relay info")
	}
	info.ApplyProtocolConversionContext(c)

	info.InitRequestConversionChain()
	return info, nil
}

func (info *RelayInfo) ApplyProtocolConversionContext(c *gin.Context) {
	if info == nil || c == nil {
		return
	}
	info.ConversionID = c.GetString(conversion.ContextKeyConversionID)
	info.SourceRequestMode = c.GetString(conversion.ContextKeySourceRequestMode)
	info.TargetRequestMode = c.GetString(conversion.ContextKeyTargetRequestMode)
	info.PreserveResponseMode = c.GetBool(conversion.ContextKeyPreserveResponse)
	if targetMode := c.GetInt(conversion.ContextKeyTargetRelayMode); targetMode != 0 {
		info.RelayMode = targetMode
	}
	if targetPath := c.GetString(conversion.ContextKeyTargetRequestURLPath); targetPath != "" {
		info.RequestURLPath = targetPath
	}
	if targetFormat := types.RelayFormat(c.GetString(conversion.ContextKeyTargetRelayFormat)); targetFormat != "" {
		info.RelayFormat = targetFormat
		info.FinalRequestRelayFormat = targetFormat
		info.RequestConversionChain = []types.RelayFormat{targetFormat}
	}
}

func (info *RelayInfo) InitRequestConversionChain() {
	if info == nil {
		return
	}
	if len(info.RequestConversionChain) > 0 {
		return
	}
	if info.RelayFormat == "" {
		return
	}
	info.RequestConversionChain = []types.RelayFormat{info.RelayFormat}
}

func (info *RelayInfo) AppendRequestConversion(format types.RelayFormat) {
	if info == nil {
		return
	}
	if format == "" {
		return
	}
	if len(info.RequestConversionChain) == 0 {
		info.RequestConversionChain = []types.RelayFormat{format}
		return
	}
	last := info.RequestConversionChain[len(info.RequestConversionChain)-1]
	if last == format {
		return
	}
	info.RequestConversionChain = append(info.RequestConversionChain, format)
}

func (info *RelayInfo) GetFinalRequestRelayFormat() types.RelayFormat {
	if info == nil {
		return ""
	}
	if info.FinalRequestRelayFormat != "" {
		return info.FinalRequestRelayFormat
	}
	if n := len(info.RequestConversionChain); n > 0 {
		return info.RequestConversionChain[n-1]
	}
	return info.RelayFormat
}

func GenRelayInfoResponsesCompaction(c *gin.Context, request *dto.OpenAIResponsesCompactionRequest) *RelayInfo {
	info := genBaseRelayInfo(c, request)
	if info.RelayMode == relayconstant.RelayModeUnknown {
		info.RelayMode = relayconstant.RelayModeResponsesCompact
	}
	info.RelayFormat = types.RelayFormatOpenAIResponsesCompaction
	return info
}

func GenRelayInfoAlphaSearch(c *gin.Context, request *dto.AlphaSearchRequest) *RelayInfo {
	info := genBaseRelayInfo(c, request)
	if info.RelayMode == relayconstant.RelayModeUnknown {
		info.RelayMode = relayconstant.RelayModeAlphaSearch
	}
	info.RelayFormat = types.RelayFormatOpenAIAlphaSearch
	info.ResponsesUsageInfo = &ResponsesUsageInfo{
		BuiltInTools: map[string]*BuildInToolInfo{
			dto.BuildInToolWebSearchPreview: {
				ToolName:  dto.BuildInToolWebSearchPreview,
				CallCount: 0,
			},
		},
	}
	return info
}

//func (info *RelayInfo) SetPromptTokens(promptTokens int) {
//	info.promptTokens = promptTokens
//}

func (info *RelayInfo) SetEstimatePromptTokens(promptTokens int) {
	if info == nil {
		return
	}
	info.estimatePromptTokens = promptTokens
}

func (info *RelayInfo) GetEstimatePromptTokens() int {
	if info == nil {
		return 0
	}
	return info.estimatePromptTokens
}

// ---------------------------------------------------------------------------
// convmeta.Meta implementation — the view format converters see. Keep these
// thin: they only expose protocol state, never billing/user fields.
// ---------------------------------------------------------------------------

var _ convmeta.Meta = (*RelayInfo)(nil)

func (info *RelayInfo) GetOriginModelName() string {
	if info == nil {
		return ""
	}
	return info.OriginModelName
}

func (info *RelayInfo) GetUpstreamModelName() string {
	if info == nil || info.ChannelMeta == nil {
		return ""
	}
	return info.UpstreamModelName
}

func (info *RelayInfo) HasChannelMeta() bool { return info != nil && info.ChannelMeta != nil }

func (info *RelayInfo) GetChannelID() int {
	if info == nil || info.ChannelMeta == nil {
		return 0
	}
	return info.ChannelId
}

func (info *RelayInfo) GetChannelType() int {
	if info == nil || info.ChannelMeta == nil {
		return 0
	}
	return info.ChannelType
}

func (info *RelayInfo) GetIsStream() bool {
	return info != nil && info.IsStream
}

func (info *RelayInfo) GetReasoningEffort() string {
	if info == nil {
		return ""
	}
	return info.ReasoningEffort
}

func (info *RelayInfo) SetReasoningEffort(effort string) {
	if info == nil {
		return
	}
	info.ReasoningEffort = strings.TrimSpace(effort)
}

func (info *RelayInfo) EnsureClaudeConvertInfo() *convmeta.ClaudeConvertInfo {
	if info == nil {
		return &convmeta.ClaudeConvertInfo{
			LastMessagesType: convmeta.LastMessageTypeNone,
		}
	}
	if info.ClaudeConvertInfo == nil {
		info.ClaudeConvertInfo = &convmeta.ClaudeConvertInfo{
			LastMessagesType: convmeta.LastMessageTypeNone,
		}
	}
	return info.ClaudeConvertInfo
}

func (info *RelayInfo) GetSendResponseCount() int {
	if info == nil {
		return 0
	}
	return info.SendResponseCount
}

func (info *RelayInfo) IncrSendResponseCount() {
	if info == nil {
		return
	}
	info.SendResponseCount++
}

// ConvOptions snapshots host settings for the converters. Rebuilt on each
// call site's first use; cached so one relay session sees one snapshot.
func (info *RelayInfo) ConvOptions() *convmeta.Options {
	if info != nil && info.convOptions != nil {
		return info.convOptions
	}

	claudeSettings := model_setting.GetClaudeSettings()
	geminiSettings := model_setting.GetGeminiSettings()
	options := &convmeta.Options{
		Claude: convmeta.ClaudeOptions{
			ThinkingAdapterEnabled:                claudeSettings.ThinkingAdapterEnabled,
			ThinkingAdapterBudgetTokensPercentage: claudeSettings.ThinkingAdapterBudgetTokensPercentage,
			DefaultMaxTokens:                      claudeSettings.GetDefaultMaxTokens,
		},
		Gemini: convmeta.GeminiOptions{
			VertexAI: info != nil && info.ChannelMeta != nil && (info.GetChannelType() == constant.ChannelTypeVertexAi || info.ApiType == constant.APITypeVertexAi),
			SupportsJSONSchema: func(modelName string) bool {
				origin := ""
				if info != nil {
					origin = info.OriginModelName
				}
				requestModel := model_setting.GeminiRequestModelName(origin, modelName)
				return (info != nil && info.GetChannelType() == constant.ChannelTypeVertexAi) || model_setting.GetGeminiVersionSetting(requestModel) != "v1"
			},
			ThinkingAdapterEnabled:                geminiSettings.ThinkingAdapterEnabled,
			ThinkingAdapterBudgetTokensPercentage: geminiSettings.ThinkingAdapterBudgetTokensPercentage,
			FunctionCallThoughtSignatureEnabled:   geminiSettings.FunctionCallThoughtSignatureEnabled,
			SupportsImagine:                       model_setting.IsGeminiModelSupportImagine,
			SafetySetting:                         model_setting.GetGeminiSafetySetting,
		},
		OpenRouterDialect:      info != nil && info.GetChannelType() == constant.ChannelTypeOpenRouter,
		PreserveThinkingSuffix: model_setting.ShouldPreserveThinkingSuffix,
	}
	if info != nil {
		if info.ChannelMeta != nil {
			options.ToolLossPolicy = types.ConversionLossPolicy(info.ChannelOtherSettings.ToolLossPolicy)
		}
		info.convOptions = options
	}
	return options
}

func (info *RelayInfo) SetFirstResponseTime() {
	if info.isFirstResponse {
		info.FirstResponseTime = time.Now()
		info.isFirstResponse = false
	}
}

func (info *RelayInfo) HasSendResponse() bool {
	start := info.StartTime
	if !info.AttemptStartTime.IsZero() {
		start = info.AttemptStartTime
	}
	return info.FirstResponseTime.After(start)
}

type TaskRelayInfo struct {
	// DurableSubmission identifies paid submissions handled by the asynchronous task controller.
	SandQueryPath      string
	SandArk            bool
	DurableSubmission  bool
	Action             string
	OriginTaskID       string
	OriginTaskKey      string
	OriginTaskBaseURL  string
	OriginTaskKeyIndex int
	InlineVideoResult  *TaskInfo
	// PublicTaskID 是提交时预生成的 task_xxxx 格式公开 ID，
	// 供 DoResponse 在返回给客户端时使用（避免暴露上游真实 ID）。
	PublicTaskID string

	ConsumeQuota bool

	// LockedChannel holds the full channel object when the request is bound to
	// a specific channel (e.g., remix on origin task's channel). Stored as any
	// to avoid an import cycle with model; callers type-assert to *model.Channel.
	LockedChannel any

	// AssetProject follows the authorized asset when a channel's default
	// project changes. Request-local routing metadata; never a database column.
	AssetProject *string
	// AssetAliases contains handles authorized against the current account.
	// It prevents legacy alias caches from being used after account rotation.
	AssetAliases map[string]string
	TokenStack   *TokenStackVideoOptions
}

func (info *RelayInfo) IsDurableTaskSubmission() bool {
	return info != nil && info.TaskRelayInfo != nil && info.DurableSubmission
}

// TaskSubmitAcceptedKey prevents resubmission after an upstream acknowledgement.
const TaskSubmitAcceptedKey = "task_submit_upstream_accepted"
const TaskSubmitReceiptKey = "task_submit_upstream_receipt"

// A gateway timeout or an unclassified server failure may arrive after a paid
// job was queued. Only a structured routing rejection proves it was not sent.
func UnconfirmedTaskHTTPStatus(status int, body []byte) bool {
	if status < 500 {
		return false
	}
	return !gjson.ValidBytes(body) || gjson.GetBytes(body, "error.code").String() != "model_not_found"
}

type TaskSubmitReq struct {
	Prompt                string                 `json:"prompt"`
	Model                 string                 `json:"model,omitempty"`
	Mode                  string                 `json:"mode,omitempty"`
	Image                 string                 `json:"image,omitempty"`
	Images                []string               `json:"images,omitempty"`
	Size                  string                 `json:"size,omitempty"`
	ReferenceImages       []VideoReference       `json:"reference_images,omitempty"`
	Video                 *VideoReference        `json:"video,omitempty"`
	Duration              *int                   `json:"duration,omitempty"`
	Seconds               string                 `json:"seconds,omitempty"`
	InputReference        string                 `json:"input_reference,omitempty"`
	Metadata              map[string]interface{} `json:"metadata,omitempty"`
	OmniReferenceTaskType *string                `json:"omni_reference_task_type,omitempty"`
}

type VideoReference struct {
	URL string `json:"url"`
}

func (t *TaskSubmitReq) GetPrompt() string {
	return t.Prompt
}

func (t *TaskSubmitReq) HasImage() bool {
	return len(t.Images) > 0 || len(t.ReferenceImages) > 0 || (t.Video != nil && t.Video.URL != "")
}

func (t *TaskSubmitReq) UnmarshalJSON(data []byte) error {
	type Alias TaskSubmitReq
	aux := &struct {
		Metadata json.RawMessage `json:"metadata,omitempty"`
		Duration json.RawMessage `json:"duration,omitempty"`
		Image    json.RawMessage `json:"image,omitempty"`
		*Alias
	}{
		Alias: (*Alias)(t),
	}

	if err := common.Unmarshal(data, &aux); err != nil {
		return err
	}

	if len(aux.Image) > 0 {
		if common.GetJsonType(aux.Image) == "object" {
			var ref struct {
				URL      string          `json:"url"`
				ImageURL string          `json:"image_url"`
				FileID   json.RawMessage `json:"file_id"`
			}
			if err := common.Unmarshal(aux.Image, &ref); err != nil {
				return err
			}
			t.Image = ref.URL
			if t.Image == "" {
				t.Image = ref.ImageURL
			}
			if len(ref.FileID) != 0 || strings.TrimSpace(t.Image) == "" {
				return fmt.Errorf("image requires a URL reference")
			}
		} else if err := common.Unmarshal(aux.Image, &t.Image); err != nil {
			return err
		}
	}

	if len(aux.Duration) > 0 {
		var value *dto.StringValue
		if err := common.Unmarshal(aux.Duration, &value); err != nil {
			return fmt.Errorf("duration must be an integer: %w", err)
		}
		t.Duration = nil
		if value != nil {
			duration, err := ParseTaskDuration(string(*value))
			if err != nil {
				return err
			}
			t.Duration = &duration
		}
	}

	if len(aux.Metadata) > 0 {
		var metadataStr string
		if err := common.Unmarshal(aux.Metadata, &metadataStr); err == nil && metadataStr != "" {
			var metadataObj map[string]interface{}
			if err := common.Unmarshal([]byte(metadataStr), &metadataObj); err == nil {
				t.Metadata = metadataObj
			}
		}

		var metadataObj map[string]interface{}
		if err := common.Unmarshal(aux.Metadata, &metadataObj); err == nil {
			t.Metadata = metadataObj
		}
	}

	// Generic video callers may put provider options in metadata. A top-level
	// value takes precedence, including an explicitly empty (invalid) string.
	if t.OmniReferenceTaskType == nil && t.Metadata != nil {
		if value, exists := t.Metadata["omni_reference_task_type"]; exists && value != nil {
			taskType, ok := value.(string)
			if !ok {
				return fmt.Errorf("omni_reference_task_type must be a string")
			}
			t.OmniReferenceTaskType = &taskType
		}
	}
	return nil
}

// ParseTaskDuration accepts whole seconds in JSON or string form, including 5.0.
func ParseTaskDuration(text string) (int, error) {
	if seconds, err := strconv.Atoi(text); err == nil {
		return seconds, nil
	}
	value, err := decimal.NewFromString(text)
	if err == nil {
		if value.IsZero() {
			return 0, nil
		}
		// Bound the exponent before expanding it. A nonzero value outside
		// these limits is either fractional or cannot fit in a Go int.
		if value.Exponent() <= 19 && int64(value.Exponent()) >= -int64(len(text)) && value.IsInteger() {
			if seconds, err := strconv.Atoi(value.StringFixed(0)); err == nil {
				return seconds, nil
			}
		}
	}
	return 0, fmt.Errorf("duration must be an integer")
}

func (t *TaskSubmitReq) UnmarshalMetadata(v any) error {
	metadata := t.Metadata
	if metadata != nil {
		metadataBytes, err := common.Marshal(metadata)
		if err != nil {
			return fmt.Errorf("marshal metadata failed: %w", err)
		}
		err = common.Unmarshal(metadataBytes, v)
		if err != nil {
			return fmt.Errorf("unmarshal metadata to target failed: %w", err)
		}
	}
	return nil
}

type TaskInfo struct {
	// OfficialTaskID may become available after the provider accepts the job.
	OfficialTaskID string `json:"-"`
	// PublicData holds a provider result stripped of supplier-only fields.
	PublicData []byte `json:"-"`
	// BillingResponse contains the provider's terminal usage fields without media payloads.
	// TokenUsageReported distinguishes a measured zero from missing provider counters.
	TokenUsageReported bool   `json:"-"`
	BillingResponse    []byte `json:"-"`
	Code               int    `json:"code"`
	TaskID             string `json:"task_id"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	Url                string `json:"url,omitempty"`
	RemoteUrl          string `json:"remote_url,omitempty"`
	Progress           string `json:"progress,omitempty"`
	PromptTokens       int    `json:"prompt_tokens,omitempty"`
	CompletionTokens   int    `json:"completion_tokens,omitempty"` // 用于按倍率计费
	TotalTokens        int    `json:"total_tokens,omitempty"`      // 用于按倍率计费
}

func FailTaskInfo(reason string) *TaskInfo {
	return &TaskInfo{
		Status: "FAILURE",
		Reason: reason,
	}
}

// AllowImageSafetyIdentifier applies the single-field policy used by image
// adaptors that serialize ImageRequest, including existing passthrough exemptions.
func (info *RelayInfo) AllowImageSafetyIdentifier() bool {
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled {
		return true
	}
	return info != nil && info.ChannelMeta != nil &&
		(info.ChannelSetting.PassThroughBodyEnabled || info.ChannelOtherSettings.AllowSafetyIdentifier)
}

// RemoveDisabledFields 从请求 JSON 数据中移除渠道设置中禁用的字段
// service_tier: 服务层级字段，可能导致额外计费（OpenAI、Claude、Responses API 支持）
// inference_geo: Claude 数据驻留推理区域字段（仅 Claude 支持，默认过滤）
// speed: Claude 推理速度模式字段（仅 Claude 支持，默认过滤）
// store: 数据存储授权字段，涉及用户隐私（仅 OpenAI、Responses API 支持，默认允许透传，禁用后可能导致 Codex 无法使用）
// safety_identifier: 安全标识符，用于向 OpenAI 报告违规用户（仅 OpenAI 支持，涉及用户隐私）
// stream_options.include_obfuscation: 响应流混淆控制字段（仅 OpenAI Responses API 支持）
func RemoveDisabledFields(jsonData []byte, channelOtherSettings dto.ChannelOtherSettings, channelPassThroughEnabled bool) ([]byte, error) {
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled || channelPassThroughEnabled {
		return jsonData, nil
	}
	if !hasRemovableDisabledField(jsonData, channelOtherSettings) {
		return jsonData, nil
	}

	var data map[string]interface{}
	if err := common.Unmarshal(jsonData, &data); err != nil {
		common.SysError("RemoveDisabledFields Unmarshal error :" + err.Error())
		return jsonData, nil
	}

	// 默认移除 service_tier，除非明确允许（避免额外计费风险）
	if !channelOtherSettings.AllowServiceTier {
		if _, exists := data["service_tier"]; exists {
			delete(data, "service_tier")
		}
	}

	// 默认移除 inference_geo，除非明确允许（避免在未授权情况下透传数据驻留区域）
	if !channelOtherSettings.AllowInferenceGeo {
		if _, exists := data["inference_geo"]; exists {
			delete(data, "inference_geo")
		}
	}

	// 默认移除 speed，除非明确允许（避免意外切换 Claude 推理速度模式）
	if !channelOtherSettings.AllowSpeed {
		if _, exists := data["speed"]; exists {
			delete(data, "speed")
		}
	}

	// 默认允许 store 透传，除非明确禁用（禁用可能影响 Codex 使用）
	if channelOtherSettings.DisableStore {
		if _, exists := data["store"]; exists {
			delete(data, "store")
		}
	}

	// 默认移除 safety_identifier，除非明确允许（保护用户隐私，避免向 OpenAI 报告用户信息）
	if !channelOtherSettings.AllowSafetyIdentifier {
		if _, exists := data["safety_identifier"]; exists {
			delete(data, "safety_identifier")
		}
	}

	// 默认移除 stream_options.include_obfuscation，除非明确允许（避免关闭响应流混淆保护）
	if !channelOtherSettings.AllowIncludeObfuscation {
		if streamOptionsAny, exists := data["stream_options"]; exists {
			if streamOptions, ok := streamOptionsAny.(map[string]interface{}); ok {
				if _, includeExists := streamOptions["include_obfuscation"]; includeExists {
					delete(streamOptions, "include_obfuscation")
				}
				if len(streamOptions) == 0 {
					delete(data, "stream_options")
				} else {
					data["stream_options"] = streamOptions
				}
			}
		}
	}

	jsonDataAfter, err := common.Marshal(data)
	if err != nil {
		common.SysError("RemoveDisabledFields Marshal error :" + err.Error())
		return jsonData, nil
	}
	return jsonDataAfter, nil
}

func hasRemovableDisabledField(jsonData []byte, channelOtherSettings dto.ChannelOtherSettings) bool {
	values := gjson.GetManyBytes(
		jsonData,
		"service_tier",
		"inference_geo",
		"speed",
		"store",
		"safety_identifier",
		"stream_options.include_obfuscation",
	)

	return (!channelOtherSettings.AllowServiceTier && values[0].Exists()) ||
		(!channelOtherSettings.AllowInferenceGeo && values[1].Exists()) ||
		(!channelOtherSettings.AllowSpeed && values[2].Exists()) ||
		(channelOtherSettings.DisableStore && values[3].Exists()) ||
		(!channelOtherSettings.AllowSafetyIdentifier && values[4].Exists()) ||
		(!channelOtherSettings.AllowIncludeObfuscation && values[5].Exists())
}

// RemoveGeminiDisabledFields removes disabled fields from Gemini request JSON data
// Currently supports removing functionResponse.id field which Vertex AI does not support
func RemoveGeminiDisabledFields(jsonData []byte) ([]byte, error) {
	if !model_setting.GetGeminiSettings().RemoveFunctionResponseIdEnabled {
		return jsonData, nil
	}

	var data map[string]interface{}
	if err := common.Unmarshal(jsonData, &data); err != nil {
		common.SysError("RemoveGeminiDisabledFields Unmarshal error: " + err.Error())
		return jsonData, nil
	}

	// Process contents array
	// Handle both camelCase (functionResponse) and snake_case (function_response)
	if contents, ok := data["contents"].([]interface{}); ok {
		for _, content := range contents {
			if contentMap, ok := content.(map[string]interface{}); ok {
				if parts, ok := contentMap["parts"].([]interface{}); ok {
					for _, part := range parts {
						if partMap, ok := part.(map[string]interface{}); ok {
							// Check functionResponse (camelCase)
							if funcResp, ok := partMap["functionResponse"].(map[string]interface{}); ok {
								delete(funcResp, "id")
							}
							// Check function_response (snake_case)
							if funcResp, ok := partMap["function_response"].(map[string]interface{}); ok {
								delete(funcResp, "id")
							}
						}
					}
				}
			}
		}
	}

	jsonDataAfter, err := common.Marshal(data)
	if err != nil {
		common.SysError("RemoveGeminiDisabledFields Marshal error: " + err.Error())
		return jsonData, nil
	}
	return jsonDataAfter, nil
}

// BeginAttempt keeps request timing intact for billing/logs while separating the
// upstream latency and first-token timing used by routing performance metrics.
func (info *RelayInfo) BeginAttempt() {
	info.GeminiSVGLayering = false
	info.GeminiSVGInputs = nil
	info.GeminiOverrideImages = nil
	// A rejected stream may be retried before it produced output. Keep the
	// previous attempt's terminal status out of the next stream's scanner.
	if info.StreamStatus != nil && info.StreamStatus.EndReason != StreamEndReasonNone {
		info.StreamStatus = nil
		info.ReceivedResponseCount = 0
		info.SendResponseCount = 0
	}
	info.AttemptStartTime = time.Now()
	info.AttemptSampleRecorded = false
	info.FirstResponseTime = info.AttemptStartTime.Add(-time.Second)
	info.isFirstResponse = true
}

func (info *RelayInfo) ResponsesToolState() *convmeta.ResponsesToolState {
	if info == nil {
		return nil
	}
	return info.responsesTools
}
func (info *RelayInfo) SetResponsesToolState(s *convmeta.ResponsesToolState) {
	if info != nil {
		info.responsesTools = s
	}
}
