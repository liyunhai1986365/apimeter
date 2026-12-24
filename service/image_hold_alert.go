package service

import (
	"context"
	"fmt"
	"html"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/bytedance/gopkg/util/gopool"
)

func recordImagePollCheck(ctx context.Context, task *model.Task, checkedAt int64, reason string) error {
	err := model.RecordImageHoldCheck(ctx, task, checkedAt, reason)
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("保存异步图片核查信息失败，任务行 %d", task.ID))
	}
	return err
}

// Older rows may lack reservation evidence. Preserve their ordinary polling
// behavior, but never authorize a financial transition on a failed check.
func retainUnknownImageHold(ctx context.Context, task *model.Task, checkedAt int64, reason string) bool {
	if err := recordImagePollCheck(ctx, task, checkedAt, reason); err != nil {
		return true
	}
	held, err := model.HasImageHoldCheck(ctx, task.ID)
	return err != nil || held
}

// A slow notification destination must never delay the poller, the monitoring
// ticker or future settlements. At most one delivery can run on this node.
var imageHoldAlertRunning atomic.Bool

func scheduleImageHoldAlert() {
	if !imageHoldAlertRunning.CompareAndSwap(false, true) {
		return
	}
	gopool.Go(func() {
		defer imageHoldAlertRunning.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := sendImageHoldAlert(ctx, common.GetTimestamp()); err != nil {
			logger.LogError(ctx, "异步图片预扣告警检查或通知失败，请在异步任务中核查未决预扣")
		}
	})
}

func sendImageHoldAlert(ctx context.Context, now int64) error {
	page, err := model.ClaimImageHoldAlert(ctx, now)
	if err != nil || page.Total == 0 {
		return err
	}
	message := imageHoldAlertMessage(page, now)
	logger.LogWarn(ctx, model.ImageHoldAlertType+" "+message.Content)
	var root model.User
	if err := model.DB.WithContext(ctx).Select("id", "email", "setting").
		Where("role = ? AND status = ?", common.RoleRootUser, common.UserStatusEnabled).First(&root).Error; err != nil {
		return err
	}
	return NotifyUser(root.Id, root.Email, root.GetSetting(), message)
}

func imageHoldAlertMessage(page model.ImageHoldPage, now int64) dto.Notify {
	var body strings.Builder
	fmt.Fprintf(&body, "异步图片有 %d 笔超龄未决任务，共预扣 %d 额度，最长等待 %d 秒。请在异步任务中查看全部未决预扣。", page.Total, page.TotalQuota, now-page.OldestSubmitTime)
	// These identifiers can originate outside the gateway. Keep one line per
	// alert and prevent provider text from being interpreted as email markup.
	safe := func(text string) string { return html.EscapeString(truncateSingleLine(text, 191)) }
	for _, item := range page.Items {
		last := "尚未查询"
		if item.LastCheckedAt > 0 {
			last = time.Unix(item.LastCheckedAt, 0).UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(&body, " ｜ 任务 %s，用户 %d，渠道 %d，上游任务 %s，预扣 %d 额度，最近核查 %s，%s。",
			safe(item.TaskID), item.UserID, item.ChannelID, safe(item.UpstreamTaskID), item.Quota, last, safe(item.Reason))
	}
	return dto.NewNotify(model.ImageHoldAlertType, "异步图片超龄未决预扣", body.String(), nil)
}
