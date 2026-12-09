package middleware

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	agentservice "github.com/QuantumNous/new-api/service/agent"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

type ModelRequest struct {
	Model string `json:"model"`
	Group string `json:"group,omitempty"`
}

const (
	ContextKeyConfigurableNativeProfileID   = "configurable_native_profile_id"
	ContextKeyConfigurableNativeProfileIDs  = "configurable_native_profile_ids"
	ContextKeyConfigurableResourceProfileID = "configurable_resource_profile_id"
	ContextKeyConfigurableResourceID        = "configurable_resource_id"
)

func ConfigurableNativeProfile(profileID string, relayMode int) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(ContextKeyConfigurableNativeProfileID, profileID)
		c.Set(ContextKeyConfigurableNativeProfileIDs, configurableNativeProfileIDs(c, profileID, relayMode))
		c.Set("relay_mode", relayMode)
		c.Next()
	}
}

// Both SandAI profiles expose the same native paths. The token group chooses the provider.
func MagiNative(mode string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(relaycommon.MagiNativeModeKey, mode)
		c.Set(ContextKeyConfigurableNativeProfileID, relaycommon.HiggsfieldMagiProfileID)
		c.Set(ContextKeyConfigurableNativeProfileIDs, []string{relaycommon.HiggsfieldMagiProfileID, relaycommon.ModelSellMagiProfileID})
		relayMode := relayconstant.RelayModeVideoSubmit
		if mode == "status" {
			relayMode = relayconstant.RelayModeVideoFetchByID
		}
		c.Set("relay_mode", relayMode)
		if scheme, key, ok := strings.Cut(c.GetHeader("Authorization"), " "); ok && strings.EqualFold(scheme, "Key") {
			c.Request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(key))
		}
		c.Next()
	}
}

func configurableNativeProfileIDs(c *gin.Context, fallbackProfileID string, relayMode int) []string {
	if c == nil || c.Request == nil {
		return []string{fallbackProfileID}
	}
	if strings.HasPrefix(c.Request.URL.Path, relaycommon.SandArkTasksPath) {
		return []string{relaycommon.OfficialMagiProfileID, relaycommon.XinglangMagiProfileID}
	}
	var profiles []*configurable.Profile
	switch relayMode {
	case relayconstant.RelayModeVideoFetchByID:
		profiles = configurable.MatchNativeFetchProfiles(c.Request.Method, c.Request.URL.Path)
	default:
		profiles = configurable.MatchNativeSubmitProfiles(c.Request.Method, c.Request.URL.Path)
	}
	ids := make([]string, 0, len(profiles)+3)
	seen := map[string]bool{}
	for _, profile := range profiles {
		if profile == nil || strings.TrimSpace(profile.ID) == "" || seen[profile.ID] {
			continue
		}
		ids = append(ids, profile.ID)
		seen[profile.ID] = true
	}
	if strings.TrimSpace(fallbackProfileID) != "" && !seen[fallbackProfileID] {
		ids = append(ids, fallbackProfileID)
	}
	if c.Request.URL.Path == "/api/v3/contents/generations/tasks" || strings.HasPrefix(c.Request.URL.Path, "/api/v3/contents/generations/tasks/") {
		ids = append(ids, relaycommon.OfficialMagiProfileID, relaycommon.XinglangMagiProfileID)
	}
	return ids
}

func ConfigurableResource(profileID, resourceID string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(ContextKeyConfigurableResourceProfileID, profileID)
		c.Set(ContextKeyConfigurableResourceID, resourceID)
		c.Next()
	}
}

func Distribute() func(c *gin.Context) {
	return distribute(false)
}

// DistributeVideoTaskFetch authorizes the saved model before a video task query.
// Only routes handled by RelayTaskFetch may use this entry point: adapters can
// rewrite relay_mode without changing the handler selected by the router.
func DistributeVideoTaskFetch() func(c *gin.Context) {
	return distribute(true)
}

func distribute(videoTaskFetch bool) func(c *gin.Context) {
	return func(c *gin.Context) {
		var channel *model.Channel
		channelId, ok := common.GetContextKey(c, constant.ContextKeyTokenSpecificChannelId)
		modelRequest, shouldSelectChannel, err := getModelRequest(c)
		if err != nil {
			abortWithOpenAiMessage(c, http.StatusBadRequest, i18n.T(c, i18n.MsgDistributorInvalidRequest, map[string]any{"Error": err.Error()}))
			return
		}
		if ok {
			id, err := strconv.Atoi(channelId.(string))
			if err != nil {
				abortWithOpenAiMessage(c, http.StatusBadRequest, i18n.T(c, i18n.MsgDistributorInvalidChannelId))
				return
			}
			channel, err = model.GetChannelById(id, true)
			if err != nil {
				abortWithOpenAiMessage(c, http.StatusBadRequest, i18n.T(c, i18n.MsgDistributorInvalidChannelId))
				return
			}
			if channel.Status != common.ChannelStatusEnabled {
				abortWithOpenAiMessage(c, http.StatusForbidden, i18n.T(c, i18n.MsgDistributorChannelDisabled))
				return
			}
		} else {
			// Select a channel for the user
			// check token model mapping
			modelLimitEnable := common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled)
			if modelLimitEnable {
				if videoTaskFetch || (c.Param("video_id") != "" && strings.HasSuffix(c.Request.URL.Path, "/remix")) {
					task, _, lookupErr := service.LookupVideoTask(c)
					if lookupErr != nil {
						failure := service.VideoTaskLookupError(lookupErr)
						c.AbortWithStatusJSON(failure.StatusCode, failure)
						return
					}
					if denied := service.CheckVideoTaskAccess(c, task); denied != nil {
						c.AbortWithStatusJSON(denied.StatusCode, denied)
						return
					}
					modelRequest.Model = task.Properties.OriginModelName
				}
				s, ok := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
				if !ok {
					// token model limit is empty, all models are not allowed
					abortWithOpenAiMessage(c, http.StatusForbidden, i18n.T(c, i18n.MsgDistributorTokenNoModelAccess))
					return
				}
				var tokenModelLimit map[string]bool
				tokenModelLimit, ok = s.(map[string]bool)
				if !ok {
					tokenModelLimit = map[string]bool{}
				}
				matchName := ratio_setting.FormatMatchingModelName(modelRequest.Model) // match gpts & thinking-*
				if _, ok := tokenModelLimit[matchName]; !ok || (videoTaskFetch && modelRequest.Model == "") {
					abortWithOpenAiMessage(c, http.StatusForbidden, i18n.T(c, i18n.MsgDistributorTokenModelForbidden, map[string]any{"Model": modelRequest.Model}))
					return
				}
			}

			if shouldSelectChannel {
				if modelRequest.Model == "" {
					abortWithOpenAiMessage(c, http.StatusBadRequest, i18n.T(c, i18n.MsgDistributorModelNameRequired))
					return
				}
				var selectGroup string
				usingGroup := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
				channelGroup := usingGroup
				agentCtx, _ := common.GetContextKeyType[*types.AgentContext](c, constant.ContextKeyAgentContext)
				policyGroups := service.ResolveTokenGroupChain(c, usingGroup)
				if model.IsUserOwnedProviderGroup(channelGroup) && len(policyGroups) == 0 {
					ownedChannel, ownedErr := model.GetUserOwnedProviderChannelForGroup(c.GetInt("id"), channelGroup, modelRequest.Model)
					if ownedErr != nil {
						abortWithOpenAiMessage(c, http.StatusForbidden, ownedErr.Error(), types.ErrorCodeModelNotFound)
						return
					}
					channel = ownedChannel
					selectGroup = channelGroup
				}
				// check path is /pg/chat/completions
				if strings.HasPrefix(c.Request.URL.Path, "/pg/chat/completions") {
					playgroundRequest := &dto.PlayGroundRequest{}
					err = common.UnmarshalBodyReusable(c, playgroundRequest)
					if err != nil {
						abortWithOpenAiMessage(c, http.StatusBadRequest, i18n.T(c, i18n.MsgDistributorInvalidPlayground, map[string]any{"Error": err.Error()}))
						return
					}
					requestedGroup := playgroundRequest.Group
					if agentCtx != nil {
						memberGroup, err := agentservice.GetUserGroup(agentCtx, c.GetInt("id"), common.GetContextKeyString(c, constant.ContextKeyUserGroup))
						if errors.Is(err, gorm.ErrRecordNotFound) {
							abortWithOpenAiMessage(c, http.StatusForbidden, i18n.T(c, i18n.MsgDistributorGroupAccessDenied))
							return
						}
						if err != nil {
							abortWithOpenAiMessage(c, http.StatusInternalServerError, i18n.T(c, i18n.MsgDatabaseError))
							return
						}
						common.SetContextKey(c, constant.ContextKeyUserGroup, memberGroup)
						if requestedGroup == "" {
							requestedGroup = service.AutoGroupName
						}
						if err := service.ValidateExplicitTokenGroupForUserWithAgent(requestedGroup, memberGroup, c.GetInt("id"), agentCtx); err != nil {
							abortWithOpenAiMessage(c, http.StatusForbidden, i18n.T(c, i18n.MsgDistributorGroupAccessDenied))
							return
						}
					} else if requestedGroup != "" && requestedGroup != usingGroup && !service.GroupInUserUsableGroups(usingGroup, requestedGroup) {
						abortWithOpenAiMessage(c, http.StatusForbidden, i18n.T(c, i18n.MsgDistributorGroupAccessDenied))
						return
					}
					if requestedGroup != "" {
						usingGroup = requestedGroup
						common.SetContextKey(c, constant.ContextKeyUsingGroup, usingGroup)
						channelGroup = usingGroup
						if model.IsUserOwnedProviderGroup(channelGroup) {
							ownedChannel, ownedErr := model.GetUserOwnedProviderChannelForGroup(c.GetInt("id"), channelGroup, modelRequest.Model)
							if ownedErr != nil {
								abortWithOpenAiMessage(c, http.StatusForbidden, ownedErr.Error(), types.ErrorCodeModelNotFound)
								return
							}
							channel = ownedChannel
							selectGroup = channelGroup
						}
					}
				}

				if channel == nil {
					if preferredChannelID, found := service.GetPreferredChannelByAffinity(c, modelRequest.Model, usingGroup); found {
						preferred, err := model.CacheGetChannel(preferredChannelID)
						if err == nil && preferred != nil {
							groups := policyGroups
							if len(groups) == 0 {
								groups = service.ResourceRoutingGroups(c)
							}
							affinityGroup := ""
							if len(groups) > 0 {
								affinityGroup = groups[0]
							}
							param := &service.RetryParam{Ctx: c, ModelName: modelRequest.Model, TokenGroup: usingGroup}
							if affinityGroup == "" || !service.ChannelMatchesAffinityProtocol(param, affinityGroup, preferred) {
								service.ClearChannelAffinityContext(c)
							} else if preferred.Status != common.ChannelStatusEnabled {
								if service.ShouldSkipRetryAfterChannelAffinityFailure(c) {
									abortWithOpenAiMessage(c, http.StatusForbidden, i18n.T(c, i18n.MsgDistributorAffinityChannelDisabled))
									return
								}
							} else if model.IsChannelEnabledForGroupModel(affinityGroup, modelRequest.Model, preferred.Id) {
								channel, selectGroup = preferred, affinityGroup
								if usingGroup == "auto" || agentCtx != nil || len(policyGroups) > 0 {
									service.SetSelectedAutoGroup(c, affinityGroup)
								}
								service.MarkChannelAffinityUsed(c, affinityGroup, preferred.Id)
							} else {
								service.ClearChannelAffinityContext(c)
							}
						}
					}
				}

				if channel == nil {
					channel, selectGroup, err = service.CacheGetRandomSatisfiedChannel(&service.RetryParam{
						Ctx:        c,
						ModelName:  modelRequest.Model,
						TokenGroup: usingGroup,
						Retry:      common.GetPointer(0),
					})
					if err != nil {
						showGroup := usingGroup
						if usingGroup == "auto" {
							showGroup = fmt.Sprintf("auto(%s)", selectGroup)
						}
						message := i18n.T(c, i18n.MsgDistributorGetChannelFailed, map[string]any{"Group": showGroup, "Model": modelRequest.Model, "Error": err.Error()})
						// 如果错误，但是渠道不为空，说明是数据库一致性问题
						//if channel != nil {
						//	common.SysError(fmt.Sprintf("渠道不存在：%d", channel.Id))
						//	message = "数据库一致性已被破坏，请联系管理员"
						//}
						abortChannelSelection(c, modelRequest.Model, selectGroup, message)
						return
					}
					if channel == nil {
						showGroup := usingGroup
						if agentCtx == nil && len(policyGroups) > 1 {
							showGroup = strings.Join(policyGroups, " → ")
						}
						abortChannelSelection(c, modelRequest.Model, selectGroup, i18n.T(c, i18n.MsgDistributorNoAvailableChannel, map[string]any{"Group": showGroup, "Model": modelRequest.Model}))
						return
					}
				}
			}
		}
		if err := service.ValidateProtocolChannel(&service.RetryParam{
			Ctx:        c,
			ModelName:  modelRequest.Model,
			TokenGroup: common.GetContextKeyString(c, constant.ContextKeyUsingGroup),
		}, channel); err != nil {
			abortChannelSelection(c, modelRequest.Model, "", err.Error())
			return
		}
		common.SetContextKey(c, constant.ContextKeyRequestStartTime, time.Now())
		if err := SetupContextForSelectedChannel(c, channel, modelRequest.Model); err != nil {
			service.MarkSmartRetryChannelFailure(c, channel, modelRequest.Model, true)
			// Let the controller perform failover using the same candidate plan.
			c.Set("relay_initial_channel_error", err)
		}
		c.Next()
		if channel != nil && c.Writer != nil && c.Writer.Status() < http.StatusBadRequest {
			if success, exists := c.Get("relay_route_final_success"); !exists || success == true {
				service.RecordChannelAffinity(c, common.GetContextKeyInt(c, constant.ContextKeyChannelId))
			}
		}
	}
}

func abortChannelSelection(c *gin.Context, modelName, group, message string) {
	common.SetContextKey(c, constant.ContextKeyOriginalModel, modelName)
	err := types.NewErrorWithStatusCode(errors.New(message), types.ErrorCodeModelNotFound, http.StatusServiceUnavailable)
	service.RecordRelayErrorLogForGroup(c, nil, err, group)
	abortWithOpenAiMessage(c, err.StatusCode, message, err.GetErrorCode())
}

// getModelFromRequest 从请求中读取模型信息
// 根据 Content-Type 自动处理：
// - application/json
// - application/x-www-form-urlencoded
// - multipart/form-data
func getModelFromRequest(c *gin.Context) (*ModelRequest, error) {
	if strings.HasPrefix(c.Request.Header.Get("Content-Type"), "application/json") {
		modelRequest, err := getModelFromJSONBody(c)
		if err != nil {
			return nil, errors.New(i18n.T(c, i18n.MsgDistributorInvalidRequest, map[string]any{"Error": err.Error()}))
		}
		return modelRequest, nil
	}

	var modelRequest ModelRequest
	err := common.UnmarshalBodyReusable(c, &modelRequest)
	if err != nil {
		return nil, errors.New(i18n.T(c, i18n.MsgDistributorInvalidRequest, map[string]any{"Error": err.Error()}))
	}
	return &modelRequest, nil
}

func getModelFromJSONBody(c *gin.Context) (*ModelRequest, error) {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return nil, err
	}
	requestBody, err := storage.Bytes()
	if err != nil {
		return nil, err
	}
	if !gjson.ValidBytes(requestBody) {
		return nil, errors.New("invalid JSON request body")
	}

	values := gjson.GetManyBytes(requestBody, "model", "group")
	model, err := getJSONStringValue(values[0], "model")
	if err != nil {
		return nil, err
	}
	group, err := getJSONStringValue(values[1], "group")
	if err != nil {
		return nil, err
	}

	if _, seekErr := storage.Seek(0, io.SeekStart); seekErr != nil {
		return nil, seekErr
	}
	c.Request.Body = io.NopCloser(storage)

	return &ModelRequest{
		Model: model,
		Group: group,
	}, nil
}

func getJSONStringValue(result gjson.Result, field string) (string, error) {
	if !result.Exists() || result.Type == gjson.Null {
		return "", nil
	}
	if result.Type != gjson.String {
		return "", fmt.Errorf("field %s must be a string", field)
	}
	return result.String(), nil
}

func getModelRequest(c *gin.Context) (*ModelRequest, bool, error) {
	if mode := c.GetString(relaycommon.MagiNativeModeKey); mode != "" {
		return &ModelRequest{Model: relaycommon.MagiModel}, mode != "status", nil
	}
	var modelRequest ModelRequest
	shouldSelectChannel := true
	var err error
	if profileID := c.GetString(ContextKeyConfigurableNativeProfileID); profileID != "" {
		profile, ok := configurable.GetProfile(profileID)
		if !ok {
			return nil, false, fmt.Errorf("configurable native profile %s not found", profileID)
		}
		if c.Request.Method == http.MethodGet {
			shouldSelectChannel = false
		} else {
			modelName, err := configurable.ExtractNativeModel(c, profile)
			if err != nil {
				return nil, false, err
			}
			modelRequest.Model = modelName
		}
	} else if strings.HasPrefix(c.Request.URL.Path, "/v1/tasks/") && c.Request.Method == http.MethodGet {
		c.Set("relay_mode", relayconstant.RelayModeImageTaskFetchByID)
		shouldSelectChannel = false
	} else if strings.Contains(c.Request.URL.Path, "/mj/") {
		relayMode := relayconstant.Path2RelayModeMidjourney(c.Request.URL.Path)
		if relayMode == relayconstant.RelayModeMidjourneyTaskFetch ||
			relayMode == relayconstant.RelayModeMidjourneyTaskFetchByCondition ||
			relayMode == relayconstant.RelayModeMidjourneyNotify ||
			relayMode == relayconstant.RelayModeMidjourneyTaskImageSeed {
			shouldSelectChannel = false
		} else {
			midjourneyRequest := taskdto.MidjourneyRequest{}
			err = common.UnmarshalBodyReusable(c, &midjourneyRequest)
			if err != nil {
				return nil, false, errors.New(i18n.T(c, i18n.MsgDistributorInvalidMidjourney, map[string]any{"Error": err.Error()}))
			}
			midjourneyModel, mjErr, success := service.GetMjRequestModel(relayMode, &midjourneyRequest)
			if mjErr != nil {
				return nil, false, fmt.Errorf("%s", mjErr.Description)
			}
			if midjourneyModel == "" {
				if !success {
					return nil, false, fmt.Errorf("%s", i18n.T(c, i18n.MsgDistributorInvalidParseModel))
				} else {
					// task fetch, task fetch by condition, notify
					shouldSelectChannel = false
				}
			}
			modelRequest.Model = midjourneyModel
		}
		c.Set("relay_mode", relayMode)
	} else if strings.Contains(c.Request.URL.Path, "/suno/") {
		relayMode := relayconstant.Path2RelaySuno(c.Request.Method, c.Request.URL.Path)
		if relayMode == relayconstant.RelayModeSunoFetch ||
			relayMode == relayconstant.RelayModeSunoFetchByID {
			shouldSelectChannel = false
		} else {
			modelName := service.CoverTaskActionToModelName(constant.TaskPlatformSuno, c.Param("action"))
			modelRequest.Model = modelName
		}
		c.Set("platform", string(constant.TaskPlatformSuno))
		c.Set("relay_mode", relayMode)
	} else if strings.Contains(c.Request.URL.Path, "/v1/videos/") && strings.HasSuffix(c.Request.URL.Path, "/remix") {
		relayMode := relayconstant.RelayModeVideoSubmit
		c.Set("relay_mode", relayMode)
		shouldSelectChannel = false
	} else if strings.Contains(c.Request.URL.Path, "/v1/videos") {
		//curl https://api.openai.com/v1/videos \
		//  -H "Authorization: Bearer $OPENAI_API_KEY" \
		//  -F "model=sora-2" \
		//  -F "prompt=A calico cat playing a piano on stage"
		//	-F input_reference="@image.jpg"
		relayMode := relayconstant.RelayModeUnknown
		if c.Request.Method == http.MethodPost {
			relayMode = relayconstant.RelayModeVideoSubmit
			req, err := getModelFromRequest(c)
			if err != nil {
				return nil, false, err
			}
			if req != nil {
				modelRequest.Model = req.Model
			}
		} else if c.Request.Method == http.MethodGet {
			relayMode = relayconstant.RelayModeVideoFetchByID
			shouldSelectChannel = false
		}
		c.Set("relay_mode", relayMode)
	} else if strings.Contains(c.Request.URL.Path, "/v1/video/generations") {
		relayMode := relayconstant.RelayModeUnknown
		if c.Request.Method == http.MethodPost {
			req, err := getModelFromRequest(c)
			if err != nil {
				return nil, false, err
			}
			modelRequest.Model = req.Model
			relayMode = relayconstant.RelayModeVideoSubmit
		} else if c.Request.Method == http.MethodGet {
			relayMode = relayconstant.RelayModeVideoFetchByID
			shouldSelectChannel = false
		}
		if _, ok := c.Get("relay_mode"); !ok {
			c.Set("relay_mode", relayMode)
		}
	} else if strings.HasPrefix(c.Request.URL.Path, "/v1beta/models/") || strings.HasPrefix(c.Request.URL.Path, "/v1/models/") {
		// Gemini API 路径处理: /v1beta/models/gemini-2.0-flash:generateContent
		relayMode := relayconstant.RelayModeGemini
		modelName := extractModelNameFromGeminiPath(c.Request.URL.Path)
		if modelName != "" {
			modelRequest.Model = modelName
		}
		c.Set("relay_mode", relayMode)
	} else if !strings.HasPrefix(c.Request.URL.Path, "/v1/audio/transcriptions") && !strings.Contains(c.Request.Header.Get("Content-Type"), "multipart/form-data") {
		req, err := getModelFromRequest(c)
		if err != nil {
			return nil, false, err
		}
		modelRequest.Model = req.Model
	}
	if strings.HasPrefix(c.Request.URL.Path, "/v1/realtime") {
		//wss://api.openai.com/v1/realtime?model=gpt-4o-realtime-preview-2024-10-01
		modelRequest.Model = c.Query("model")
	}
	if strings.HasPrefix(c.Request.URL.Path, "/v1/moderations") {
		if modelRequest.Model == "" {
			modelRequest.Model = "text-moderation-stable"
		}
	}
	if strings.HasSuffix(c.Request.URL.Path, "embeddings") {
		if modelRequest.Model == "" {
			modelRequest.Model = c.Param("model")
		}
	}
	if strings.HasPrefix(c.Request.URL.Path, "/v1/images/generations") {
		modelRequest.Model = common.GetStringIfEmpty(modelRequest.Model, "dall-e")
	} else if strings.HasPrefix(c.Request.URL.Path, "/v1/images/edits") {
		//modelRequest.Model = common.GetStringIfEmpty(c.PostForm("model"), "gpt-image-1")
		contentType := c.ContentType()
		if slices.Contains([]string{gin.MIMEPOSTForm, gin.MIMEMultipartPOSTForm}, contentType) {
			req, err := getModelFromRequest(c)
			if err == nil && req.Model != "" {
				modelRequest.Model = req.Model
			}
		}
	}
	if strings.HasPrefix(c.Request.URL.Path, "/v1/audio") {
		relayMode := relayconstant.RelayModeAudioSpeech
		if strings.HasPrefix(c.Request.URL.Path, "/v1/audio/speech") {

			modelRequest.Model = common.GetStringIfEmpty(modelRequest.Model, "tts-1")
		} else if strings.HasPrefix(c.Request.URL.Path, "/v1/audio/translations") {
			// 先尝试从请求读取
			if req, err := getModelFromRequest(c); err == nil && req.Model != "" {
				modelRequest.Model = req.Model
			}
			modelRequest.Model = common.GetStringIfEmpty(modelRequest.Model, "whisper-1")
			relayMode = relayconstant.RelayModeAudioTranslation
		} else if strings.HasPrefix(c.Request.URL.Path, "/v1/audio/transcriptions") {
			// 先尝试从请求读取
			if req, err := getModelFromRequest(c); err == nil && req.Model != "" {
				modelRequest.Model = req.Model
			}
			modelRequest.Model = common.GetStringIfEmpty(modelRequest.Model, "whisper-1")
			relayMode = relayconstant.RelayModeAudioTranscription
		}
		c.Set("relay_mode", relayMode)
	}
	if strings.HasPrefix(c.Request.URL.Path, "/pg/chat/completions") {
		// playground chat completions
		req, err := getModelFromRequest(c)
		if err != nil {
			return nil, false, err
		}
		modelRequest.Model = req.Model
		modelRequest.Group = req.Group
		common.SetContextKey(c, constant.ContextKeyTokenGroup, modelRequest.Group)
	}

	return &modelRequest, shouldSelectChannel, nil
}

func SetupContextForSelectedChannel(c *gin.Context, channel *model.Channel, modelName string) *types.NewAPIError {
	return setupContextForSelectedChannel(c, channel, modelName, true)
}

// SetupContextForSelectedChannelWithIndependentAuth initializes channel metadata
// without selecting or advancing channel keys. The caller must authenticate the
// upstream request with its independent credentials.
func SetupContextForSelectedChannelWithIndependentAuth(c *gin.Context, channel *model.Channel, modelName string) *types.NewAPIError {
	return setupContextForSelectedChannel(c, channel, modelName, false)
}

func setupContextForSelectedChannel(c *gin.Context, channel *model.Channel, modelName string, selectChannelKey bool) *types.NewAPIError {
	c.Set("original_model", modelName) // for retry
	if channel == nil {
		return types.NewError(errors.New("channel is nil"), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	if channel.Scope == model.ChannelScopeUserOwned {
		err := service.ValidateUserProvider(channel)
		if err == nil && (c.Request == nil || c.Request.URL == nil || !personalRelayPath(c.Request.URL.Path)) {
			err = errors.New("this endpoint is not supported for user-owned providers")
		}
		if err != nil {
			return types.NewError(err, types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
		}
	}
	service.SetChannelBillingSource(c, channel)
	c.Set("relay_selected_channel", channel)
	common.SetContextKey(c, constant.ContextKeyChannelId, channel.Id)
	common.SetContextKey(c, constant.ContextKeyChannelName, channel.Name)
	common.SetContextKey(c, constant.ContextKeyChannelType, channel.Type)
	common.SetContextKey(c, constant.ContextKeyChannelCreateTime, channel.CreatedTime)
	channelRatio := 1.0
	if channel.ChannelRatio != nil {
		channelRatio = *channel.ChannelRatio
	}
	common.SetContextKey(c, constant.ContextKeyChannelRatio, channelRatio)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, channel.GetSetting())
	common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, channel.GetOtherSettings())
	paramOverride := channel.GetParamOverride()
	headerOverride := channel.GetHeaderOverride()
	if mergedParam, applied := service.ApplyChannelAffinityOverrideTemplate(c, paramOverride); applied {
		paramOverride = mergedParam
	}
	common.SetContextKey(c, constant.ContextKeyChannelParamOverride, paramOverride)
	common.SetContextKey(c, constant.ContextKeyChannelHeaderOverride, headerOverride)
	common.SetContextKey(c, constant.ContextKeyChannelOrganization, "")
	if channel.OpenAIOrganization != nil {
		common.SetContextKey(c, constant.ContextKeyChannelOrganization, *channel.OpenAIOrganization)
	}
	common.SetContextKey(c, constant.ContextKeyChannelAutoBan, channel.GetAutoBan())
	common.SetContextKey(c, constant.ContextKeyChannelRetryEnabled, channel.IsRetryEnabled())
	common.SetContextKey(c, constant.ContextKeyChannelModelMapping, channel.GetModelMapping())
	common.SetContextKey(c, constant.ContextKeyChannelStatusCodeMapping, channel.GetStatusCodeMapping())

	if selectChannelKey {
		key, index, newAPIError := channel.GetNextEnabledKeyMatching(func(key string, _ int) bool {
			return service.ChannelRetryKeyAllowed(c, channel, modelName, key)
		})
		if newAPIError != nil {
			return newAPIError
		}
		if channel.ChannelInfo.IsMultiKey {
			common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, true)
			common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, index)
		} else {
			// 必须设置为 false，否则在重试到单个 key 的时候会导致日志显示错误
			common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, false)
		}
		common.SetContextKey(c, constant.ContextKeyChannelKey, key)
	} else {
		// Do not retain a video credential or multi-key state from an earlier attempt.
		common.SetContextKey(c, constant.ContextKeyChannelKey, "")
		common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, false)
		common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, 0)
	}
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, channel.GetBaseURL())

	common.SetContextKey(c, constant.ContextKeySystemPromptOverride, false)

	// TODO: api_version统一
	switch channel.Type {
	case constant.ChannelTypeAzure:
		c.Set("api_version", channel.Other)
	case constant.ChannelTypeVertexAi:
		c.Set("region", channel.Other)
	case constant.ChannelTypeXunfei:
		c.Set("api_version", channel.Other)
	case constant.ChannelTypeGemini:
		c.Set("api_version", channel.Other)
	case constant.ChannelTypeAli:
		c.Set("plugin", channel.Other)
	case constant.ChannelCloudflare:
		c.Set("api_version", channel.Other)
	case constant.ChannelTypeMokaAI:
		c.Set("api_version", channel.Other)
	case constant.ChannelTypeCoze:
		c.Set("bot_id", channel.Other)
	}
	return nil
}

func personalRelayPath(path string) bool {
	switch path {
	case "/v1/chat/completions", "/pg/chat/completions", "/v1/messages", "/v1/completions",
		"/v1/embeddings", "/v1/responses", "/v1/responses/compact", "/v1/moderations":
		return true
	}
	return (strings.HasPrefix(path, "/v1beta/models/") || strings.HasPrefix(path, "/v1/models/")) &&
		(strings.HasSuffix(path, ":generateContent") || strings.HasSuffix(path, ":streamGenerateContent") ||
			strings.HasSuffix(path, ":embedContent") || strings.HasSuffix(path, ":batchEmbedContents"))
}

// extractModelNameFromGeminiPath 从 Gemini API URL 路径中提取模型名
// 输入格式: /v1beta/models/gemini-2.0-flash:generateContent
// 输出: gemini-2.0-flash
func extractModelNameFromGeminiPath(path string) string {
	// 查找 "/models/" 的位置
	modelsPrefix := "/models/"
	modelsIndex := strings.Index(path, modelsPrefix)
	if modelsIndex == -1 {
		return ""
	}

	// 从 "/models/" 之后开始提取
	startIndex := modelsIndex + len(modelsPrefix)
	if startIndex >= len(path) {
		return ""
	}

	// 查找 ":" 的位置，模型名在 ":" 之前
	colonIndex := strings.Index(path[startIndex:], ":")
	if colonIndex == -1 {
		// 如果没有找到 ":"，返回从 "/models/" 到路径结尾的部分
		return path[startIndex:]
	}

	// 返回模型名部分
	return path[startIndex : startIndex+colonIndex]
}
