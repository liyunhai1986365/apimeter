package controller

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func sandBatchError(c *gin.Context, status int, err error) {
	c.JSON(status, gin.H{"error": gin.H{"message": err.Error()}})
}

func sandBatchReadRoute(ch *model.Channel, credential string) (model.SandBatchRead, error) {
	p := ch.GetSetting().Protocol
	if p == nil {
		return model.SandBatchRead{}, errors.New("missing channel protocol")
	}
	profile, ok := configurable.GetProfile(p.ProfileID)
	if !ok || profile.Sand == nil || profile.Sand.BatchContract == "" {
		return model.SandBatchRead{}, errors.New("unsupported batch channel")
	}
	snap := model.SandBatchRead{Profile: p.ProfileID, Contract: profile.Sand.BatchContract, BaseURL: ch.GetBaseURL(), Account: model.SandChannelAccount(p, credential), Proxy: ch.GetSetting().Proxy}
	var err error
	if snap.QueryPath, err = configurable.SandOperationPath(p, "batch_query"); err != nil {
		return snap, err
	}
	snap.ResultPath, err = configurable.SandOperationPath(p, "batch_result")
	return snap, err
}

func CreateSandBatch(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 201<<20)
	if err := c.Request.ParseMultipartForm(2 << 20); err != nil {
		sandBatchError(c, 400, err)
		return
	}
	form := c.Request.MultipartForm
	defer form.RemoveAll()
	if len(form.File) != 1 || len(form.File["file"]) != 1 {
		sandBatchError(c, 400, errors.New("exactly one file is required"))
		return
	}
	file, err := form.File["file"][0].Open()
	if err != nil {
		sandBatchError(c, 400, err)
		return
	}
	defer file.Close()
	names, err := batchRoutingModels(form, file)
	if err != nil {
		sandBatchError(c, 400, err)
		return
	}
	name := names[0]
	for _, name := range names {
		if !batchModelAllowed(c, name) {
			sandBatchError(c, 403, errors.New("model is not permitted"))
			return
		}
	}
	ch, err := selectSandResourceChannel(c, name, func(ch *model.Channel) bool {
		p := ch.GetSetting().Protocol
		if p == nil {
			return false
		}
		candidate, ok := configurable.GetProfile(p.ProfileID)
		if !ok || candidate.Sand == nil {
			return false
		}
		formModel := len(form.Value["model"]) > 0
		if formModel != (candidate.Sand.BatchContract == model.SandXinglangBatch) {
			return false
		}
		_, err := configurable.SandOperationPath(p, "batch_create")
		return err == nil
	}, names[1:]...)
	if err != nil {
		sandBatchError(c, 503, err)
		return
	}
	if e := middleware.SetupContextForSelectedChannel(c, ch, name); e != nil {
		sandBatchError(c, e.StatusCode, e)
		return
	}
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		sandBatchError(c, 400, err)
		return
	}
	info.InitChannelMeta(c)
	info.UsingGroup = common.GetContextKeyString(c, constant.ContextKeyAutoGroup)
	if info.UsingGroup == "" {
		info.UsingGroup = common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	}
	info.OriginModelName, info.RequestModelName, info.CurrentModelName = name, name, name
	info.PublicTaskID = model.GenerateTaskID()
	info.DurableSubmission, info.ForcePreConsume = true, true
	info.Action = model.SandBatchPlatform
	p := ch.GetSetting().Protocol
	profile, _ := configurable.GetProfile(p.ProfileID)
	read, err := sandBatchReadRoute(ch, info.ApiKey)
	if err != nil {
		sandBatchError(c, 400, err)
		return
	}
	submitPath, err := configurable.SandOperationPath(p, "batch_create")
	if err != nil {
		sandBatchError(c, 400, err)
		return
	}
	endpoint, err := configurable.SandOperationURL(read.BaseURL, submitPath, "")
	if err != nil {
		sandBatchError(c, 400, err)
		return
	}
	key := common.GetUUID()
	if read.Contract == model.SandOfficialBatch {
		if supplied := c.GetHeader("Idempotency-Key"); supplied != "" {
			if !sandIdempotencyKey.MatchString(supplied) {
				sandBatchError(c, 400, errors.New("invalid Idempotency-Key"))
				return
			}
			key = supplied
		}
		c.Header("Idempotency-Key", key)
		id, e := rand.Int(rand.Reader, big.NewInt(1<<63-1))
		if e != nil {
			sandBatchError(c, 500, e)
			return
		}
		info.PublicTaskID = strconv.FormatInt(id.Int64()+1, 10)
	}
	payload, err := prepareBatchPayload(c, ch, profile, info, form, file, name)
	if err != nil {
		sandBatchError(c, 400, err)
		return
	}
	defer removeBatchFile(payload.file)
	read.Models = payload.models
	info.PriceData.Quota = payload.quota
	info.PriceData.AddOtherRatio("seconds", float64(payload.seconds))
	attempt := model.SandBatchAttempt{PublicID: info.PublicTaskID, RequestID: info.RequestId, User: info.UserId, Token: info.TokenId, Read: read, Channel: ch.Id,
		Digest: payload.digest, CreateURL: endpoint, Group: info.UsingGroup, Model: name, Price: info.PriceData, Key: info.ApiKey, Agent: info.AgentBillingSnapshot}
	var prior *model.SandBatchAttempt
	if read.Contract == model.SandOfficialBatch {
		prior, err = model.FindSandBatchClaim(c, attempt, key)
	}
	if err != nil {
		batchClaimError(c, err)
		return
	}
	if prior == nil {
		if e := service.PreConsumeBilling(c, payload.quota, info); e != nil {
			sandBatchError(c, e.StatusCode, e)
			return
		}
		issue := &model.TaskSubmissionIssue{RequestID: info.RequestId, UserID: info.UserId, TokenID: info.TokenId, ChannelID: ch.Id, ModelName: name, PublicTaskID: info.PublicTaskID, FundingSource: info.BillingSource, SubscriptionID: info.SubscriptionId, ReservedQuota: payload.quota}
		prior, err = model.ClaimSandBatch(c, attempt, key, payload.lines, issue)
		if err != nil || prior != nil {
			if info.Billing != nil {
				info.Billing.Refund(c)
				info.Billing = nil
			}
			if err != nil {
				batchClaimError(c, err)
				return
			}
		}
	}
	if prior != nil {
		saved, found, e := model.GetByTaskId(info.UserId, prior.PublicID)
		if e != nil {
			sandBatchError(c, 500, e)
			return
		}
		if found {
			if saved.Platform != model.SandBatchPlatform || saved.TokenId != info.TokenId {
				sandBatchError(c, 409, model.ErrSandBatchOwner)
				return
			}
			c.Header("Location", "/v2/batches/"+prior.PublicID)
			c.Data(202, "application/json", saved.Data)
			return
		}
		if prior.Read.Contract != model.SandOfficialBatch || prior.Digest != attempt.Digest {
			sandBatchError(c, 409, errors.New("pending batch requires its original idempotency key and input"))
			return
		}
		original, e := model.GetTaskSubmission(model.DB, prior.RequestID)
		if e != nil {
			sandBatchError(c, 500, e)
			return
		}
		now := common.GetTimestamp()
		if original.Status != model.TaskSubmissionUnconfirmed || prior.Lease > now {
			c.Header("Retry-After", "30")
			sandBatchError(c, 409, errors.New("batch submission in progress"))
			return
		}
		won, e := model.SetSandBatchLease(prior.PublicID, prior.Lease, now+120)
		if e != nil {
			sandBatchError(c, 500, e)
			return
		}
		if !won {
			sandBatchError(c, 409, errors.New("batch submission in progress"))
			return
		}
		attempt = *prior
		info.RequestId, info.PublicTaskID, info.ChannelId, info.ApiKey = prior.RequestID, prior.PublicID, prior.Channel, prior.Key
		info.BillingSource, info.SubscriptionId, info.FinalPreConsumedQuota = original.FundingSource, original.SubscriptionID, original.ReservedQuota
		info.UsingGroup, info.PriceData, info.AgentBillingSnapshot = prior.Group, prior.Price, prior.Agent
		c.Set(common.RequestIdKey, prior.RequestID)
		read, endpoint = prior.Read, prior.CreateURL
	}
	release := false
	defer func() {
		if release {
			if err := model.RefundRejectedSandBatch(attempt.PublicID, attempt.RequestID); err != nil {
				common.SysError("refund rejected Sand batch: " + err.Error())
			}
		}
	}()
	client, err := service.NewProxyHttpClient(read.Proxy)
	if err != nil {
		// A first attempt has never reached the network. An earlier uncertain
		// dispatch still needs its existing reservation and idempotency key.
		release = prior == nil
		sandBatchError(c, 500, err)
		return
	}
	client = service.WithoutRedirects(client)
	var resp *http.Response
	hadUncertainAttempt := prior != nil
	replay := read.Contract == model.SandOfficialBatch
	// Only the official batch operation accepts an organization-scoped key.
	for n := 0; n < 2; n++ {
		if _, err = payload.file.Seek(0, io.SeekStart); err != nil {
			break
		}
		req, e := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, endpoint, io.NopCloser(payload.file))
		if e != nil {
			err = e
			break
		}
		req.Header.Set("Content-Type", payload.contentType)
		req.Header.Set("Authorization", "Bearer "+info.ApiKey)
		if stat, e := payload.file.Stat(); e == nil {
			req.ContentLength = stat.Size()
		}
		if replay {
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err = client.Do(req)
		if !replay || n == 1 || c.Request.Context().Err() != nil || (err == nil && resp.StatusCode < 500) {
			break
		}
		hadUncertainAttempt = true
		if resp != nil {
			resp.Body.Close()
		}
	}
	unconfirmed := func(id string) {
		if _, e := model.SetSandBatchLease(info.PublicTaskID, -1, 0); e != nil {
			common.SysError("release Sand batch replay lease: " + e.Error())
		}
		service.RecordTaskSubmissionIssue(c, info, model.TaskSubmissionUnconfirmed, id)
		c.JSON(502, gin.H{"id": info.PublicTaskID, "request_id": info.RequestId, "error": gin.H{"message": "batch submission unconfirmed; contact administrator before resubmitting"}})
	}
	if err != nil {
		unconfirmed("")
		return
	}
	defer resp.Body.Close()
	service.CaptureUpstreamRequestID(c, resp.Header)
	body, err := readBatchEnvelope(resp.Body)
	if err != nil {
		unconfirmed("")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		codePath := "code"
		if read.Contract == model.SandXinglangBatch {
			codePath = "error.code"
		}
		definite := !hadUncertainAttempt && gjson.GetBytes(body, codePath).Str != "" && resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 408 && resp.StatusCode != 409
		if !definite {
			unconfirmed("")
			return
		}
		release = true
		if v := resp.Header.Get("Retry-After"); v != "" {
			c.Header("Retry-After", v)
		}
		c.Data(resp.StatusCode, "application/json", body)
		return
	}
	id := gjson.GetBytes(body, "id").Str
	if strings.TrimSpace(id) == "" || read.Contract == model.SandOfficialBatch && !canonicalBatchID(id) {
		unconfirmed("")
		return
	}
	body, err = sjson.SetBytes(body, "id", info.PublicTaskID)
	if err != nil {
		unconfirmed(id)
		return
	}
	task := model.InitTask(model.SandBatchPlatform, info)
	task.PrivateData.MagiProfileID = ""
	task.PrivateData.SandBatch = &read
	task.PrivateData.UpstreamTaskID = id
	task.PrivateData.BillingSource = info.BillingSource
	task.PrivateData.SubscriptionId = info.SubscriptionId
	task.PrivateData.TokenId = info.TokenId
	task.PrivateData.BillingContext = configurableResourceTaskBillingContext(info)
	task.TokenName = c.GetString("token_name")
	task.Quota = info.PriceData.Quota
	task.Status = model.TaskStatusQueued
	task.Progress = "0%"
	task.Action = info.Action
	task.Data = body
	old, err := service.PersistTaskSubmission(c, info, task)
	if err != nil {
		service.RecordTaskSubmissionIssue(c, info, model.TaskPersistenceFailed, id)
		sandBatchError(c, 500, errors.New("accepted batch awaits reconciliation"))
		return
	}
	if old != nil {
		release = old.TaskID != info.PublicTaskID
		if old.UserId != info.UserId || old.TokenId != info.TokenId {
			sandBatchError(c, 409, model.ErrSandBatchOwner)
			return
		}
		task = old
		body = old.Data
	}
	c.Header("Location", "/v2/batches/"+task.TaskID)
	c.Data(resp.StatusCode, "application/json", body)
}

func batchClaimError(c *gin.Context, err error) {
	code := 500
	if errors.Is(err, model.ErrSandBatchOwner) {
		code = 409
	}
	sandBatchError(c, code, err)
}

func canonicalBatchID(id string) bool {
	n, e := strconv.ParseInt(id, 10, 64)
	return e == nil && n > 0 && strconv.FormatInt(n, 10) == id
}
func readBatchEnvelope(r io.Reader) ([]byte, error) {
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("batch response exceeds size limit")
	}
	return data, validateBatchObject(data)
}

func fetchBatch(ctx context.Context, task *model.Task, route model.SandBatchRead, operation string) (*http.Response, error) {
	path := route.QueryPath
	if operation == service.SandBatchResult {
		path = route.ResultPath
	}
	endpoint, err := configurable.SandOperationURL(route.BaseURL, path, task.PrivateData.UpstreamTaskID)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+task.PrivateData.Key)
	client, err := service.NewProxyHttpClient(route.Proxy)
	if err != nil {
		return nil, err
	}
	return service.DoSandRead(service.WithoutRedirects(client), req, route.Profile, route.Account, operation)
}

func MigrateSandBatchRead(c *gin.Context, ch *model.Channel, publicID string) error {
	var task model.Task
	if err := model.DB.Where("task_id = ? AND channel_id = ? AND platform = ?", publicID, ch.Id, model.SandBatchPlatform).First(&task).Error; err != nil {
		return err
	}
	read := task.PrivateData.SandBatch
	if read == nil {
		return errors.New("batch snapshot unavailable")
	}
	settings := ch.GetSetting()
	key, _, keyErr := ch.GetNextEnabledKeyMatching(func(candidate string, _ int) bool {
		return model.SandChannelAccount(settings.Protocol, candidate) == read.Account
	})
	if keyErr != nil || key == "" || task.PrivateData.Key == "" {
		return errors.New("batch account differs from channel account")
	}
	route, err := sandBatchReadRoute(ch, key)
	if err != nil {
		return err
	}
	if route.Account != read.Account || route.Profile != read.Profile {
		return errors.New("batch account or profile differs")
	}
	route.Models = read.Models
	verify := func(credential string) ([]byte, error) {
		probe := task
		probe.PrivateData.Key = credential
		resp, err := fetchBatch(c, &probe, route, service.SandBatchQuery)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		body, err := readBatchEnvelope(resp.Body)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK || gjson.GetBytes(body, "id").Str != task.PrivateData.UpstreamTaskID {
			return nil, errors.New("destination did not verify batch receipt")
		}
		status := gjson.GetBytes(body, "status").Str
		if status != "running" && status != "finished" {
			return nil, errors.New("destination did not return a batch status")
		}
		return body, nil
	}
	original, err := verify(task.PrivateData.Key)
	if err != nil {
		return err
	}
	before, known := sandTaskCreationTime(original, false)
	if saved, ok := sandTaskCreationTime(task.Data, false); ok && (!known || !before.Equal(saved)) {
		return errors.New("destination batch creation time differs from original")
	}
	if key != task.PrivateData.Key {
		replacement, err := verify(key)
		if err != nil {
			return err
		}
		after, ok := sandTaskCreationTime(replacement, false)
		if !known || !ok || !after.Equal(before) {
			return errors.New("credentials do not confirm the same batch creation time")
		}
	}
	return model.MoveSandBatchRead(&task, route)
}
