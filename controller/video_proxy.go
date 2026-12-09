package controller

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
)

// videoProxyError returns a standardized OpenAI-style error response.
func videoProxyError(c *gin.Context, status int, errType, message string) {
	c.JSON(status, gin.H{
		"error": gin.H{
			"message": message,
			"type":    errType,
		},
	})
}

func VideoProxy(c *gin.Context) {
	taskID := c.Param("task_id")
	if taskID == "" {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "task_id is required")
		return
	}

	userID := c.GetInt("id")
	// Gateway IDs take precedence on the content route and use the task_id
	// index. Only native IDs need the more expensive private_data lookup.
	tokenID := c.GetInt("token_id")
	task, exists, err := service.FindVideoTask(userID, tokenID, taskID, false)
	if err == nil && !exists {
		task, exists, err = service.FindVideoTask(userID, tokenID, taskID, true)
	}
	if errors.Is(err, model.ErrAmbiguousVideoTask) {
		videoProxyError(c, http.StatusConflict, "ambiguous_task_id", err.Error())
		return
	}
	if err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Failed to query task %s: %s", taskID, err.Error()))
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to query task")
		return
	}
	if !exists || task == nil || (tokenID > 0 && !task.AllowsVideoToken(tokenID)) {
		videoProxyError(c, http.StatusNotFound, "invalid_request_error", "Task not found")
		return
	}
	// Content routes also accept dashboard sessions. Apply token restrictions
	// only when present, before accessing any stored or upstream content.
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		raw, _ := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
		limits, _ := raw.(map[string]bool)
		name := task.Properties.OriginModelName
		if _, allowed := limits[ratio_setting.FormatMatchingModelName(name)]; name == "" || !allowed {
			videoProxyError(c, http.StatusForbidden, "permission_error", "Token cannot access this task's model")
			return
		}
	}
	if raw, restricted := common.GetContextKey(c, constant.ContextKeyTokenSpecificChannelId); restricted {
		channelID, err := parseSpecificChannelID(raw)
		if err != nil || channelID != task.ChannelId {
			videoProxyError(c, http.StatusForbidden, "permission_error", "Token cannot access this task's channel")
			return
		}
	}
	if task.PrivateData.SubmissionPending {
		pending := service.VideoSettlementPendingError(c)
		videoProxyError(c, pending.StatusCode, pending.Code, pending.Message)
		return
	}
	if task.PrivateData.PendingVideoSettlement != nil {
		if won, _ := service.RetryPendingVideoSettlement(c.Request.Context(), task); !won {
			pending := service.VideoSettlementPendingError(c)
			videoProxyError(c, pending.StatusCode, pending.Code, pending.Message)
			return
		}
	}
	view, viewErr := task.ImageRetentionView(common.GetTimestamp())
	if viewErr != nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Invalid saved task result")
		return
	}
	if view.ImageContentExpired(common.GetTimestamp()) {
		c.Header("Cache-Control", "no-store")
		videoProxyError(c, http.StatusGone, "image_expired", "图片已过期")
		return
	}

	if task.Status != model.TaskStatusSuccess {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error",
			fmt.Sprintf("Task is not completed yet, current status: %s", task.Status))
		return
	}

	if task.XAIVideoModerated() {
		videoProxyError(c, http.StatusNotFound, "moderation_blocked", model.XAIVideoModerationNotice)
		return
	}
	channel, err := model.RequirePlatformChannel(model.CacheGetChannel(task.ChannelId))
	if err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Failed to get channel for task %s: %s", taskID, err.Error()))
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to retrieve channel information")
		return
	}
	baseURL := channel.GetBaseURL()
	if baseURL == "" {
		baseURL = constant.GetChannelBaseURL(channel.Type)
	}

	baseURL = task.VideoBaseURL(baseURL)

	var videoURL string
	platformEndpoint := false

	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "", nil)
	if err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Failed to create request: %s", err.Error()))
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to create proxy request")
		return
	}

	switch {
	case relaycommon.IsSandVideoProfile(task.PrivateData.MagiProfileID):
		videoURL, err = configurable.FetchSandVideoURL(ctx, channel, task)
		if err != nil {
			var limited *service.SandReadRateLimitError
			if errors.As(err, &limited) {
				c.Header("Retry-After", limited.RetryAfter)
				videoProxyError(c, http.StatusTooManyRequests, "rate_limit_exceeded", limited.Error())
				return
			}
			videoProxyError(c, http.StatusBadGateway, "server_error", "Failed to resolve Sand AI video URL")
			return
		}
	case channel.Type == constant.ChannelTypeGemini:
		apiKey := task.PrivateData.Key
		if apiKey == "" {
			logger.LogError(c.Request.Context(), fmt.Sprintf("Missing stored API key for Gemini task %s", taskID))
			videoProxyError(c, http.StatusInternalServerError, "server_error", "API key not stored for task")
			return
		}
		videoURL, err = getGeminiVideoURL(channel, task, apiKey)
		if err != nil {
			logger.LogError(c.Request.Context(), fmt.Sprintf("Failed to resolve Gemini video URL for task %s: %s", taskID, err.Error()))
			videoProxyError(c, http.StatusBadGateway, "server_error", "Failed to resolve Gemini video URL")
			return
		}
		if sameVideoOrigin(baseURL, videoURL) {
			req.Header.Set("x-goog-api-key", apiKey)
		}
	case channel.Type == constant.ChannelTypeVertexAi:
		videoURL, err = getVertexVideoURL(channel, task)
		if err != nil {
			logger.LogError(c.Request.Context(), fmt.Sprintf("Failed to resolve Vertex video URL for task %s: %s", taskID, err.Error()))
			videoProxyError(c, http.StatusBadGateway, "server_error", "Failed to resolve Vertex video URL")
			return
		}
	case channel.Type == constant.ChannelTypeMiniMax && service.StoredVideoReceiptMismatch(task):
		videoProxyError(c, http.StatusBadGateway, "server_error", "Invalid saved video receipt")
		return
	case channel.Type == constant.ChannelTypeConfigurable:
		protocol := channel.GetSetting().Protocol
		if protocol != nil && protocol.ProfileID == "seedance-yh" {
			if task.PrivateData.Key == "" {
				videoProxyError(c, http.StatusInternalServerError, "server_error", "API key not stored for task")
				return
			}
			platformEndpoint = true
			videoURL = configurable.YHURL(baseURL, "/v1/videos/"+url.PathEscape(task.GetUpstreamTaskID())+"/content")
			req.Header.Set("Authorization", "Bearer "+task.PrivateData.Key)
		} else {
			videoURL = task.GetResultURL()
		}
	case channel.Type == constant.ChannelTypeOpenAI || channel.Type == constant.ChannelTypeSora:
		platformEndpoint = true
		videoURL = fmt.Sprintf("%s/v1/videos/%s/content", baseURL, url.PathEscape(task.GetUpstreamTaskID()))
		key, keyErr := task.SubmissionKey(channel)
		if keyErr != nil {
			videoProxyError(c, http.StatusBadGateway, "upstream_query_failed", keyErr.Error())
			return
		}
		req.Header.Set("Authorization", "Bearer "+key)
	default:
		// Video URL is stored in PrivateData.ResultURL (fallback to FailReason for old data)
		videoURL = task.GetResultURL()
	}

	videoURL = strings.TrimSpace(videoURL)
	if videoURL == "" {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Video URL is empty for task %s", taskID))
		videoProxyError(c, http.StatusBadGateway, "server_error", "Failed to fetch video content")
		return
	}

	if strings.HasPrefix(videoURL, "data:") {
		if err := writeVideoDataURL(c, videoURL); err != nil {
			logger.LogError(c.Request.Context(), fmt.Sprintf("Failed to decode video data URL for task %s: %s", taskID, err.Error()))
			videoProxyError(c, http.StatusBadGateway, "server_error", "Failed to fetch video content")
		}
		return
	}

	client := service.GetSSRFProtectedHTTPClient()
	if platformEndpoint {
		client, err = service.GetHttpClientWithProxy(channel.GetSetting().Proxy)
		if err != nil {
			videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to create channel client")
			return
		}
	} else if err := service.ValidateSSRFProtectedFetchURL(videoURL); err != nil {
		videoProxyError(c, http.StatusForbidden, "server_error", "Video URL blocked")
		return
	}
	req.URL, err = url.Parse(videoURL)
	if err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Invalid video URL for task %s", task.TaskID))
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to create proxy request")
		return
	}

	forwardContentRange(c, req)
	resp, err := fetchVideoContent(c, req, client, service.GetSSRFProtectedHTTPClient())
	if err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Failed to fetch video for task %s", task.TaskID))
		videoProxyError(c, http.StatusBadGateway, "server_error", "Failed to fetch video content")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Upstream returned status %d for video task %s", resp.StatusCode, task.TaskID))
		videoProxyError(c, http.StatusBadGateway, "server_error",
			fmt.Sprintf("Upstream service returned status %d", resp.StatusCode))
		return
	}

	if err = writeProtectedContent(c, resp); err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("Failed to stream video content: %s", err.Error()))
	}
}

func fetchVideoContent(c *gin.Context, req *http.Request, initial, public *http.Client) (*http.Response, error) {
	resp, err := service.WithoutRedirects(initial).Do(req)
	if err != nil || resp.Header.Get("Location") == "" {
		return resp, err
	}
	switch resp.StatusCode {
	case 301, 302, 303, 307, 308:
	default:
		return resp, nil
	}
	resp.Body.Close()
	location, err := resp.Location()
	if err != nil {
		return nil, err
	}
	// Signed media redirects are anonymous and never inherit a channel proxy.
	next, err := http.NewRequestWithContext(req.Context(), http.MethodGet, location.String(), nil)
	if err != nil {
		return nil, err
	}
	forwardContentRange(c, next)
	return public.Do(next)
}

func writeVideoDataURL(c *gin.Context, dataURL string) error {
	parts := strings.SplitN(dataURL, ",", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid data url")
	}

	header := parts[0]
	payload := parts[1]
	if !strings.HasPrefix(header, "data:") || !strings.Contains(header, ";base64") {
		return fmt.Errorf("unsupported data url")
	}

	mimeType := strings.TrimPrefix(header, "data:")
	mimeType = strings.TrimSuffix(mimeType, ";base64")
	if mimeType == "" {
		mimeType = "video/mp4"
	}

	videoBytes, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		videoBytes, err = base64.RawStdEncoding.DecodeString(payload)
		if err != nil {
			return err
		}
	}

	c.Writer.Header().Set("Content-Type", mimeType)
	c.Writer.Header().Set("Cache-Control", "private, no-store")
	c.Writer.WriteHeader(http.StatusOK)
	_, err = c.Writer.Write(videoBytes)
	return err
}
