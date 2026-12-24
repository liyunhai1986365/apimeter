package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

type ImageHoldReview struct {
	Status  model.TaskStatus `json:"status"`
	AuditID string           `json:"audit_id"`
}

func ValidImageHoldReason(reason string) bool {
	return strings.TrimSpace(reason) != "" && utf8.ValidString(reason) && utf8.RuneCountInString(reason) <= 256 && strings.IndexFunc(reason, unicode.IsControl) < 0
}

// This is an audit trail, never a second queue of financial instructions.
// Persist the actor and reason before the GET, and the evidence before the CAS.
// A crash at "verified" is reconciled against the task's own settlement receipt.
func RecheckImageHold(ctx context.Context, actor int, id int64, taskID, reason string) (review ImageHoldReview, err error) {
	if actor <= 0 || id <= 0 || taskID == "" || !ValidImageHoldReason(reason) {
		return review, model.ErrImageHoldChanged
	}
	auditID, err := model.GenerateSystemTaskID()
	if err != nil {
		return review, err
	}
	request, err := common.Marshal(map[string]any{"actor_id": actor, "reason": reason, "row_id": id, "task_id": taskID, "confirmed": true})
	if err != nil {
		return review, err
	}
	audit := model.SystemTask{Type: model.ImageHoldAuditType, TaskID: auditID, Status: "requested", LockedBy: strconv.Itoa(actor), Payload: string(request)}
	if err = model.DB.WithContext(ctx).Create(&audit).Error; err != nil {
		return review, err
	}
	review.AuditID = auditID
	save := func(ctx context.Context, stage string, fields map[string]any) error {
		fields["status"] = stage
		fields["updated_at"] = common.GetTimestamp()
		result := model.DB.WithContext(ctx).Model(&model.SystemTask{}).Where("id = ? AND task_id = ? AND type = ?", audit.ID, auditID, model.ImageHoldAuditType).UpdateColumns(fields)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("核查审计未写入")
		}
		return nil
	}
	defer func() {
		// A client disconnect must not discard the result of a committed CAS.
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		stage := "observed"
		if err != nil {
			stage = "interrupted"
		}
		err = errors.Join(err, save(finish, stage, map[string]any{"result": string(review.Status)}))
	}()
	task, err := model.LoadImageHold(ctx, id, taskID)
	if err != nil {
		return review, err
	}
	review.Status = task.Status
	p := &task.PrivateData
	identity, err := common.Marshal(map[string]any{
		"user_id": task.UserId, "channel_id": task.ChannelId, "upstream_task_id": p.UpstreamTaskID,
		"token_id": task.TokenId, "quota": task.Quota, "billing_source": p.BillingSource, "subscription_id": p.SubscriptionId,
		"model": p.BillingContext.OriginModelName, "version": task.ImageBase64Version,
	})
	if err != nil {
		return review, err
	}
	if err = save(ctx, "querying", map[string]any{"state": string(identity)}); err != nil {
		return review, err
	}
	ch, err := model.RequirePlatformChannel(model.GetChannelByIdContext(ctx, task.ChannelId, true))
	if err != nil || ch == nil || ch.Id != task.ChannelId || strconv.Itoa(ch.Type) != string(task.Platform) ||
		p.Key == "" || p.SubmissionBaseURL == "" || strings.ContainsAny(p.UpstreamTaskID, "/?#\\\r\n") || p.UpstreamTaskID == "." || p.UpstreamTaskID == ".." {
		_ = recordImagePollCheck(ctx, task, 0, "原渠道或提交凭据无法核实")
		return review, model.ErrImageHoldChanged
	}
	key, err := task.SubmissionKey(ch)
	if err != nil {
		return review, err
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	body, code, fetchErr := fetchImageTaskResultForChannel(fetchCtx, ch, task, p.UpstreamTaskID, key, ch.GetSetting().Proxy, p.SubmissionBaseURL)
	cancel()
	at := common.GetTimestamp()
	res, data, problem := inspectImageHold(ctx, task, at, body, code, fetchErr)
	if problem == "" && res.ID != p.UpstreamTaskID {
		problem = "上游未返回任务 ID"
	}
	evidence := map[string]any{"checked_at": at, "http_status": code, "response_sha256": fmt.Sprintf("%x", sha256.Sum256(body)), "reason": problem}
	stage := "unknown"
	if problem == "" {
		stage = "verified"
		evidence["state"] = res.State
		evidence["image_count"] = len(res.Data.Images)
		if res.Usage != nil {
			evidence["input_tokens"], evidence["output_tokens"] = res.Usage.InputTokens, res.Usage.OutputTokens
		}
	}
	summary, err := common.Marshal(evidence)
	if err != nil {
		return review, err
	}
	if err = save(ctx, stage, map[string]any{"error": string(summary)}); err != nil {
		return review, err
	}
	if problem != "" {
		err = recordImagePollCheck(ctx, task, at, problem)
	} else {
		// Do not keep database locks across network I/O. A concurrent poll
		// invalidates this read. The original task CAS closes the last race.
		current, check := model.LoadImageHold(ctx, id, taskID)
		if check != nil || current.ImageBase64Version != task.ImageBase64Version || current.UserId != task.UserId ||
			current.ChannelId != task.ChannelId || current.Quota != task.Quota || current.TokenId != task.TokenId ||
			current.PrivateData.UpstreamTaskID != p.UpstreamTaskID {
			err = model.ErrImageHoldChanged
		} else {
			err = applyCheckedImage(ctx, task, at, res, data)
		}
	}
	// An in-memory staged object is not proof that this operator won.
	var saved model.Task
	if readErr := model.DB.WithContext(ctx).Select("status").Where("id = ? AND user_id = ?", id, task.UserId).Take(&saved).Error; readErr != nil {
		return review, errors.Join(err, readErr)
	}
	review.Status = saved.Status
	return review, err
}
