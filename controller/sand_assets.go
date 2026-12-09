package controller

import (
	"context"
	"errors"

	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func sandAssetModelRequired(ch *model.Channel) bool {
	p, ok := configurable.GetProfile(ch.GetSetting().Protocol.ProfileID)
	return ok && p.Sand != nil && p.Sand.AssetModelRequired
}

func sandAssetSnapshot(c *gin.Context, ch *model.Channel, modelName, credential string) (model.SandAssetSnapshot, error) {
	settings := ch.GetSetting()
	p := settings.Protocol
	query, err := configurable.SandOperationPath(p, "asset_query")
	if err != nil {
		return model.SandAssetSnapshot{}, err
	}
	del, err := configurable.SandOperationPath(p, "asset_delete")
	if err != nil {
		return model.SandAssetSnapshot{}, err
	}
	snapshot := model.SandAssetSnapshot{Profile: p.ProfileID, Account: model.SandChannelAccount(p, credential), BaseURL: ch.GetBaseURL(), Credential: credential, Proxy: settings.Proxy, QueryPath: query, DeletePath: del, ClientModel: modelName}
	if sandAssetModelRequired(ch) {
		if modelName == "" {
			return snapshot, errors.New("model query parameter is required")
		}
		common.SetContextKey(c, constant.ContextKeyChannelModelMapping, ch.GetModelMapping())
		info := &relaycommon.RelayInfo{OriginModelName: modelName, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: modelName}}
		if err := helper.ModelMappedHelper(c, info, nil); err != nil {
			return snapshot, err
		}
		snapshot.UpstreamModel = info.UpstreamModelName
	}
	return snapshot, nil
}

func sandAssetUploadBody(c *gin.Context) (io.ReadCloser, int64, error) {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return nil, 0, err
	}
	if storage.Size() > 201048576 {
		return nil, 0, common.ErrRequestBodyTooLarge
	}
	_, params, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil {
		return nil, 0, err
	}
	reader, err := storage.NewReader()
	if err != nil {
		return nil, 0, err
	}
	defer reader.Close()
	form := multipart.NewReader(reader, params["boundary"])
	file, err := form.NextPart()
	if err != nil || file.FormName() != "file" || filepath.Ext(file.FileName()) == "" {
		return nil, 0, errors.New("expected a single file with an extension in the file field")
	}
	size, err := io.Copy(io.Discard, file)
	if err != nil || size == 0 {
		return nil, 0, errors.New("empty or incomplete uploaded file")
	}
	if _, err := form.NextPart(); err != io.EOF {
		return nil, 0, errors.New("expected exactly one file field")
	}
	body, err := storage.NewReader()
	return body, storage.Size(), err
}

func sandAssetCall(ctx context.Context, snapshot model.SandAssetSnapshot, method, path, id, contentType string, body io.Reader, size int64) (*http.Response, []byte, error) {
	address, err := configurable.SandOperationURL(snapshot.BaseURL, path, id)
	if err != nil {
		return nil, nil, err
	}
	if snapshot.UpstreamModel != "" {
		address += "?" + url.Values{"model": {snapshot.UpstreamModel}}.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return nil, nil, err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+snapshot.Credential)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	client, err := service.GetHttpClientWithProxy(snapshot.Proxy)
	if err != nil {
		return nil, nil, err
	}
	client = service.WithoutRedirects(client)
	var resp *http.Response
	if method == http.MethodPost {
		resp, err = client.Do(req)
	} else {
		resp, err = service.DoSandRead(client, req, snapshot.Profile, snapshot.Account, service.SandAssetRead)
	}
	if err != nil {
		return nil, nil, errors.New("upstream asset request could not be completed")
	}
	defer resp.Body.Close()
	const maxResponse = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse {
		return nil, nil, errors.New("incomplete or oversized asset response")
	}
	return resp, data, nil
}

func sandAssetReceipt(data []byte) (string, error) {
	root := gjson.ParseBytes(data)
	if !gjson.ValidBytes(data) || !root.IsObject() {
		return "", errors.New("invalid asset response")
	}
	if err := validateAssetJSON(root, 0); err != nil {
		return "", err
	}
	id := root.Get("id")
	value, err := strconv.ParseInt(id.Raw, 10, 64)
	if id.Type != gjson.Number || err != nil || value <= 0 || strconv.FormatInt(value, 10) != id.Raw {
		return "", errors.New("expected numeric int64 asset receipt")
	}
	return id.Raw, nil
}

func serveSandAsset(c *gin.Context) bool {
	if c.Request.Method == http.MethodPost && c.Request.URL.Path == "/v1/assets" && c.ContentType() == gin.MIMEMultipartPOSTForm {
		sandUploadAsset(c)
		return true
	}
	if c.Param("id") == "" || c.Request.URL.Path != "/v1/assets/"+c.Param("id") || (c.Request.Method != http.MethodGet && c.Request.Method != http.MethodDelete) {
		return false
	}
	row, err := model.FindSandAsset(c.Request.Context(), c.Param("id"))
	if err != nil {
		respondAssetAccessError(c, errAssetStateUnavailable)
		return true
	}
	if row == nil {
		return false
	}
	if err = sandAssetOwned(c, row); err != nil {
		assetAccessError(c, http.StatusForbidden, "asset_access_denied", err)
		return true
	}
	if row.Status != model.ConfigurableResourceStateStatusActive {
		respondAssetAccessError(c, model.ErrAssetNotOwned)
		return true
	}
	var snapshot model.SandAssetSnapshot
	if err := common.UnmarshalJsonStr(row.Metadata, &snapshot); err != nil {
		respondAssetAccessError(c, errAssetStateUnavailable)
		return true
	}
	if snapshot.UpstreamModel != "" && (c.Query("model") != snapshot.ClientModel || len(c.Request.URL.Query()["model"]) != 1) {
		assetAccessError(c, 400, "invalid_model", errors.New("model must match the original asset upload"))
		return true
	}
	path := snapshot.QueryPath
	if c.Request.Method == http.MethodDelete {
		path = snapshot.DeletePath
	}
	resp, data, err := sandAssetCall(c.Request.Context(), snapshot, c.Request.Method, path, row.StateValue, "", nil, 0)
	if err != nil {
		assetAccessError(c, 502, "asset_read_failed", err)
		return true
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if retry := resp.Header.Get("Retry-After"); retry != "" {
			c.Header("Retry-After", retry)
		}
		c.Data(resp.StatusCode, "application/json", data)
		return true
	}
	receipt, err := sandAssetReceipt(data)
	if err != nil || receipt != row.StateValue {
		assetAccessError(c, 502, "invalid_asset_receipt", errors.New("response does not identify the requested asset"))
		return true
	}
	if c.Request.Method == http.MethodDelete {
		if err := model.MarkConfigurableResourceStateInvalid(row); err != nil {
			respondAssetAccessError(c, errAssetStateUnavailable)
			return true
		}
	}
	data, err = sjson.SetBytes(data, "id", model.PublicSandAssetID(row))
	if err != nil {
		respondAssetAccessError(c, err)
		return true
	}
	c.Data(resp.StatusCode, "application/json", data)
	return true
}

func sandUploadAsset(c *gin.Context) {
	name := strings.TrimSpace(c.Query("model"))
	if len(c.Request.URL.Query()["model"]) > 1 {
		assetAccessError(c, 400, "invalid_model", errors.New("ambiguous model query parameter"))
		return
	}
	if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		limits, _ := c.Get("token_model_limit")
		names, _ := limits.(map[string]bool)
		if !names[ratio_setting.FormatMatchingModelName(name)] {
			assetAccessError(c, 403, "model_not_allowed", errors.New("asset upload requires an authorized model"))
			return
		}
	}
	ch, err := selectSandResourceChannel(c, name, func(ch *model.Channel) bool {
		p := ch.GetSetting().Protocol
		if p == nil || !relaycommon.IsSandVideoProfile(p.ProfileID) || (p.AssetLibrary != nil && p.AssetLibrary.Backend != "" && p.AssetLibrary.Backend != "inherit") {
			return false
		}
		_, err := configurable.SandOperationPath(p, "asset_upload")
		return err == nil && (name != "" || !sandAssetModelRequired(ch))
	})
	if err != nil {
		assetAccessError(c, 400, "unsupported_asset_upload", err)
		return
	}
	key, _, keyErr := ch.GetNextEnabledKey()
	if keyErr != nil {
		assetAccessError(c, 503, "asset_account_unavailable", errors.New("no enabled upstream key"))
		return
	}
	snapshot, err := sandAssetSnapshot(c, ch, name, key)
	if err != nil {
		respondAssetAccessError(c, err)
		return
	}
	path, err := configurable.SandOperationPath(ch.GetSetting().Protocol, "asset_upload")
	if err != nil {
		respondAssetAccessError(c, err)
		return
	}
	body, size, err := sandAssetUploadBody(c)
	if err != nil {
		status := 400
		if errors.Is(err, common.ErrRequestBodyTooLarge) {
			status = 413
		}
		assetAccessError(c, status, "invalid_upload", err)
		return
	}
	defer body.Close()
	row, err := model.BeginSandAssetUpload(c.Request.Context(), ch.Id, common.GetContextKeyInt(c, constant.ContextKeyUserId), common.GetContextKeyInt(c, constant.ContextKeyTokenId), snapshot)
	if err != nil {
		respondAssetAccessError(c, errAssetStateUnavailable)
		return
	}
	resp, data, err := sandAssetCall(c.Request.Context(), snapshot, http.MethodPost, path, "", c.GetHeader("Content-Type"), body, size)
	if err != nil {
		assetAccessError(c, 502, "asset_upload_unknown", err)
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if retry := resp.Header.Get("Retry-After"); retry != "" {
			c.Header("Retry-After", retry)
		}
		c.Data(resp.StatusCode, "application/json", data)
		return
	}
	receipt, err := sandAssetReceipt(data)
	if err != nil {
		assetAccessError(c, 502, "invalid_asset_receipt", err)
		return
	}
	row, err = model.FinishSandAssetUpload(row, receipt)
	if err != nil {
		assetAccessError(c, 502, "asset_registration_failed", errors.New("could not bind uploaded asset"))
		return
	}
	c.JSON(resp.StatusCode, gin.H{"id": model.PublicSandAssetID(row)})
}

func sandAssetOwned(c *gin.Context, row *model.ConfigurableResourceState) error {
	if row.UserID <= 0 || row.UserID != common.GetContextKeyInt(c, constant.ContextKeyUserId) || row.TokenID != common.GetContextKeyInt(c, constant.ContextKeyTokenId) {
		return model.ErrAssetNotOwned
	}
	if pinned, ok := common.GetContextKey(c, constant.ContextKeyTokenSpecificChannelId); ok {
		id, err := parseSpecificChannelID(pinned)
		if err != nil || id != row.ChannelID {
			return model.ErrAssetNotOwned
		}
	}
	return nil
}

// An address migration is explicit and affects one receipt only. The target
// must prove knowledge of that receipt using a credential for its saved account.
func MigrateSandAssetRead(c *gin.Context, ch *model.Channel, publicID string) error {
	row, err := model.FindSandAsset(c.Request.Context(), publicID)
	if err != nil {
		return err
	}
	if row == nil || row.ChannelID != ch.Id || row.Status != model.ConfigurableResourceStateStatusActive {
		return model.ErrAssetNotOwned
	}
	var saved model.SandAssetSnapshot
	if err := common.UnmarshalJsonStr(row.Metadata, &saved); err != nil {
		return err
	}
	p := ch.GetSetting().Protocol
	if p == nil || p.ProfileID != saved.Profile {
		return errors.New("asset protocol changed")
	}
	key, _, keyErr := ch.GetNextEnabledKeyMatching(func(key string, _ int) bool { return model.SandChannelAccount(p, key) == saved.Account })
	if keyErr != nil || model.SandChannelAccount(p, key) != saved.Account {
		return errors.New("asset belongs to a different upstream account")
	}
	target, err := sandAssetSnapshot(c, ch, saved.ClientModel, key)
	if err != nil {
		return err
	}
	target.UpstreamModel = saved.UpstreamModel
	verify := func(key string) error {
		probe := target
		probe.Credential = key
		resp, data, err := sandAssetCall(c.Request.Context(), probe, http.MethodGet, probe.QueryPath, row.StateValue, "", nil, 0)
		if err != nil {
			return err
		}
		receipt, err := sandAssetReceipt(data)
		if resp.StatusCode != 200 || err != nil || receipt != row.StateValue {
			return errors.New("destination could not verify the original asset")
		}
		return nil
	}
	if key != saved.Credential {
		if err := verify(saved.Credential); err != nil {
			return errors.New("original credential could not verify the asset at the destination")
		}
	}
	if err := verify(key); err != nil {
		return err
	}
	target.Credential = saved.Credential
	return model.ChangeSandAssetReadAddress(c.Request.Context(), row, target)
}
