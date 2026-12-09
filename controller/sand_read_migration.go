package controller

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// MigrateSandRead probes the resource on the channel's current endpoint before
// changing that one object's historical read address.
func MigrateSandRead(c *gin.Context) {
	var input struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || c.ShouldBindJSON(&input) != nil || input.ID == "" {
		common.ApiError(c, errors.New("expected a channel ID, resource kind and public ID"))
		return
	}
	ch, err := model.RequirePlatformChannel(model.GetChannelById(id, true))
	if err == nil {
		protocol := ch.GetSetting().Protocol
		if ch.Type != constant.ChannelTypeConfigurable || protocol == nil || !relaycommon.IsSandVideoProfile(protocol.ProfileID) {
			err = errors.New("expected a Sand channel")
		} else {
			switch input.Kind {
			case "video":
				err = migrateSandVideoRead(c, ch, input.ID)
			case "asset":
				err = MigrateSandAssetRead(c, ch, input.ID)
			case "batch":
				err = MigrateSandBatchRead(c, ch, input.ID)
			default:
				err = errors.New("expected kind video, asset or batch")
			}
		}
	}
	if err != nil {
		common.ApiError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

func migrateSandVideoRead(c *gin.Context, ch *model.Channel, publicID string) error {
	var matches []model.Task
	if err := model.DB.Where("channel_id = ? AND task_id = ?", ch.Id, publicID).Limit(2).Find(&matches).Error; err != nil {
		return err
	}
	if len(matches) != 1 || matches[0].TaskID != publicID {
		return errors.New("expected one matching public task in this channel")
	}
	t := &matches[0]
	settings := ch.GetSetting()
	if t.PrivateData.MagiProfileID != relaycommon.CanonicalTaskProfile(settings.Protocol.ProfileID) {
		return errors.New("task protocol mismatch")
	}
	// Probe with a key from the destination account. A matching ID alone cannot
	// identify the owner when two different providers reuse the same receipt.
	scope := t.PrivateData.SandAccount
	if scope == "" {
		scope = model.SandAccountScope("", t.PrivateData.Key)
	}
	if t.PrivateData.Key == "" {
		return errors.New("original generation credential is unavailable")
	}
	key, _, keyErr := ch.GetNextEnabledKeyMatching(func(candidate string, _ int) bool {
		return model.SandChannelAccount(settings.Protocol, candidate) == scope
	})
	if keyErr != nil || model.SandChannelAccount(settings.Protocol, key) != scope {
		return errors.New("task belongs to a different Sand account")
	}
	op := "native_query"
	if t.PrivateData.SandArk {
		op = "ark_query"
	}
	path, err := configurable.SandOperationPath(settings.Protocol, op)
	if err != nil {
		return err
	}
	endpoint, err := configurable.SandOperationURL(ch.GetBaseURL(), path, t.GetUpstreamTaskID())
	if err != nil {
		return err
	}
	client, err := service.GetHttpClientWithProxySettings(settings.Proxy, settings)
	if err != nil {
		return err
	}
	probe := service.WithoutRedirects(client)
	operation := service.SandGenerationQuery
	if t.PrivateData.SandArk {
		operation = service.SandArkQuery
	}
	adaptor := &configurable.TaskAdaptor{}
	adaptor.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: ch.Type, ChannelSetting: settings}})
	verify := func(credential string) ([]byte, error) {
		req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+credential)
		resp, err := service.DoSandRead(probe, req, t.PrivateData.MagiProfileID, scope, operation)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("destination returned HTTP %d", resp.StatusCode)
		}
		const maxReceipt = 2 << 20
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxReceipt+1))
		if err != nil {
			return nil, err
		}
		if len(body) > maxReceipt {
			return nil, errors.New("generation response exceeds the maximum size")
		}
		if err := configurable.ValidateSandQueryID(body, t.GetUpstreamTaskID()); err != nil {
			return nil, err
		}
		if err := adaptor.ValidateTaskStatus(body); err != nil {
			return nil, err
		}
		return body, nil
	}
	original, err := verify(t.PrivateData.Key)
	if err != nil {
		return fmt.Errorf("original credential could not verify the task at the destination: %w", err)
	}
	before, known := sandTaskCreationTime(original, t.PrivateData.SandArk)
	if saved, ok := sandTaskCreationTime(t.Data, t.PrivateData.SandArk); ok && known && !before.Equal(saved) {
		return errors.New("destination generation creation time differs from the stored generation")
	}
	if key != t.PrivateData.Key {
		replacement, err := verify(key)
		if err != nil {
			return fmt.Errorf("replacement credential could not verify the task at the destination: %w", err)
		}
		// Same IDs can occur in separate organizations. Compare the documented
		// immutable creation timestamp rather than transient status or signed URLs.
		after, confirmed := sandTaskCreationTime(replacement, t.PrivateData.SandArk)
		if !known || !confirmed || !before.Equal(after) {
			return errors.New("credentials do not confirm the same generation creation time")
		}
	}
	// The API does not expose an organization identifier. Keep using the
	// original credential even if the replacement sees an identical receipt.
	return model.MigrateSandVideoRead(t, ch.GetBaseURL(), path)
}

func sandTaskCreationTime(body []byte, ark bool) (time.Time, bool) {
	if ark {
		v := gjson.GetBytes(body, "created_at")
		if v.Type != gjson.Number {
			return time.Time{}, false
		}
		seconds, err := strconv.ParseInt(v.Raw, 10, 64)
		return time.Unix(seconds, 0), err == nil && seconds > 0
	}
	v := gjson.GetBytes(body, "createdAt")
	created, err := time.Parse(time.RFC3339, v.Str)
	return created, err == nil
}
