package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/require"
)

// Exercise the real wallet and token reservation, hand-off, and background
// polling path. No client task lookup or synthetic terminal update is needed.
func reserveHoldAlertTask(t *testing.T, id string, submitted int64) *model.Task {
	t.Helper()
	task := makeTask(12, 35, 100, 42, BillingSourceWallet, 0)
	task.Platform, task.Action = "1", constant.TaskActionGenerate
	task.TaskID, task.Status, task.TokenId = id, model.TaskStatusSubmitted, 42
	task.SubmitTime, task.CreatedAt = submitted, submitted
	task.PrivateData.AsyncImage = true
	task.PrivateData.UpstreamTaskID = "remote-" + id
	task.PrivateData.SubmissionBaseURL, task.PrivateData.Key = "https://image.example.invalid", "test-private-key"
	task.PrivateData.BillingContext.ModelRatio = 1
	task.PrivateData.BillingContext.CompletionRatio = 1
	issue := &model.TaskSubmissionIssue{
		RequestID: common.NewRequestId(), CreatedAt: submitted, UserID: task.UserId, ChannelID: task.ChannelId,
		TokenID: task.TokenId, FundingSource: model.BillingSourceWallet, ReservedQuota: task.Quota,
	}
	require.NoError(t, model.ReserveWalletUsage(issue, -1, "none", false, false, false))
	require.NoError(t, task.InsertWithWalletReservation(issue.RequestID, false))
	return task
}

func pollHoldAlertResponse(t *testing.T, code int, body string) model.ImageHoldPage {
	t.Helper()
	ConfigurableImageTaskFetcher = func(context.Context, *model.Channel, *model.Task, string, string, string) ([]byte, int, bool, error) {
		return []byte(body), code, true, nil
	}
	_, err := runTaskPollPage(t.Context(), new(model.TaskPollCursor), nil)
	require.NoError(t, err)
	page, err := model.ListImageHolds(t.Context(), model.ImageHoldFilter{Page: 1, PageSize: 10})
	require.NoError(t, err)
	return page
}

func TestImageHoldAlertPollRecovery(t *testing.T) {
	for _, tc := range []struct {
		terminal string
		body     string
		balance  int
		quota    int
	}{
		{model.TaskStatusSuccess, `{"id":"remote-paid","state":"succeeded","data":{"images":[{"url":"https://img.example.invalid/test.png"}]},"usage":{"input_tokens":80,"output_tokens":100,"total_tokens":180}}`, 9720, 180},
		{model.TaskStatusFailure, `{"id":"remote-paid","state":"failed","error":{"message":"generation failed"}}`, 9900, 0},
	} {
		t.Run(tc.terminal, func(t *testing.T) {
			reopen := pollRecoveryFixture(t)
			now := common.GetTimestamp()
			task := reserveHoldAlertTask(t, "paid", now-model.ImageHoldAgeSeconds-10)
			for _, step := range []struct {
				code int
				body string
			}{
				{503, "provider-private-response"},
				{200, `{"state":"succeeded","id":"remote-paid","usage":{"input_tokens":"bad"}}`},
				{200, `{"id":"remote-paid","state":"unknown","progress":29}`},
				{200, `{"id":"different","state":"failed"}`},
			} {
				page := pollHoldAlertResponse(t, step.code, step.body)
				require.EqualValues(t, 1, page.Total)
				require.EqualValues(t, 100, page.TotalQuota)
				require.Len(t, page.Items, 1)
				item := page.Items[0]
				require.Equal(t, task.ID, item.ID)
				require.GreaterOrEqual(t, item.LastCheckedAt, now)
				require.NotEmpty(t, item.Reason)
				require.NotContains(t, item.Reason, "provider-private-response")
				require.Equal(t, 9800, getUserQuota(t, 12))
				require.Equal(t, 9800, getTokenRemainQuota(t, 42))
				require.Zero(t, countLogs(t))
			}
			pool, err := model.DB.DB()
			require.NoError(t, err)
			require.NoError(t, pool.Close())
			reopen()
			held, err := model.HasImageHoldCheck(t.Context(), task.ID)
			require.NoError(t, err)
			require.True(t, held)
			for range 2 {
				require.Zero(t, pollHoldAlertResponse(t, 200, tc.body).Total)
			}
			var saved model.Task
			require.NoError(t, model.DB.First(&saved, task.ID).Error)
			require.EqualValues(t, tc.terminal, saved.Status)
			require.Equal(t, tc.quota, saved.Quota)
			require.Equal(t, tc.balance, getUserQuota(t, 12))
			require.Equal(t, tc.balance, getTokenRemainQuota(t, 42))
			require.EqualValues(t, 1, countLogs(t))
			require.True(t, saved.ImageQuotaSettled())
		})
	}
}

func TestImageHoldAlertExcludesHealthyAndYoungTasks(t *testing.T) {
	pollRecoveryFixture(t)
	now := common.GetTimestamp()
	task := reserveHoldAlertTask(t, "long", now-model.ImageHoldAgeSeconds-30)
	fresh := reserveHoldAlertTask(t, "fresh", now-30)
	require.False(t, model.IsImageHoldCandidate(task, task.SubmitTime+model.ImageHoldAgeSeconds))
	require.False(t, model.IsImageHoldCandidate(fresh, now))
	page := pollHoldAlertResponse(t, 503, "service unavailable")
	require.EqualValues(t, 1, page.Total)
	require.Equal(t, task.ID, page.Items[0].ID)
	require.Zero(t, pollHoldAlertResponse(t, 200, `{"id":"remote-long","state":"running","progress":35}`).Total)
	for _, original := range []*model.Task{task, fresh} {
		var saved model.Task
		require.NoError(t, model.DB.First(&saved, original.ID).Error)
		require.EqualValues(t, model.TaskStatusInProgress, saved.Status)
		require.Equal(t, 100, saved.Quota)
		require.False(t, saved.ImageQuotaSettled())
	}
	require.Equal(t, 9700, getUserQuota(t, 12))
	require.Equal(t, 9700, getTokenRemainQuota(t, 42))
	require.Zero(t, countLogs(t))
}

func TestImageHoldAlertAggregateDeliveryAndRestartSuppression(t *testing.T) {
	reopen := pollRecoveryFixture(t)
	count, duration := constant.NotifyLimitCount, constant.NotificationLimitDurationMinute
	constant.NotifyLimitCount, constant.NotificationLimitDurationMinute = 2, 10
	root := model.User{Id: 300001, Role: common.RoleRootUser, Status: common.UserStatusEnabled, Username: "root-hold", AffCode: "f04root"}
	root.SetSetting(dto.UserSetting{NotifyType: dto.NotifyTypeWebhook, WebhookUrl: "https://alert.example.invalid/events", WebhookFormat: dto.WebhookFormatGeneric})
	require.NoError(t, model.DB.Create(&root).Error)
	t.Cleanup(func() {
		constant.NotifyLimitCount, constant.NotificationLimitDurationMinute = count, duration
		notifyLimitStore.Delete(fmt.Sprintf("%d:%s:%s", root.Id, model.ImageHoldAlertType, time.Now().Format("2006010215")))
	})
	var alerts []WebhookPayload
	mockWebhookDelivery(t, false, http.StatusOK, "ok", func(target string, _ map[string]string, body []byte) {
		var payload WebhookPayload
		require.NoError(t, common.Unmarshal(body, &payload))
		require.Equal(t, "https://alert.example.invalid/events", target)
		require.Equal(t, model.ImageHoldAlertType, payload.Type)
		alerts = append(alerts, payload)
	})
	now := common.GetTimestamp()
	require.NoError(t, sendImageHoldAlert(t.Context(), now))
	require.Empty(t, alerts)
	for i := range 5 {
		reserveHoldAlertTask(t, fmt.Sprintf("paid-%d", i), now-9000+int64(i))
	}
	page := pollHoldAlertResponse(t, 503, "provider-private-response")
	require.EqualValues(t, 5, page.Total)
	require.NoError(t, sendImageHoldAlert(t.Context(), now))
	require.Len(t, alerts, 1)
	message := alerts[0].Content
	for _, part := range []string{"5 笔", "500 额度", "9000 秒", "用户 12", "渠道 35", "上游任务 remote-paid-", "最近核查", "HTTP 503"} {
		require.Contains(t, message, part)
	}
	require.Equal(t, 3, strings.Count(message, "上游任务"))
	require.NotContains(t, message, "provider-private-response")
	require.NotContains(t, message, "test-private-key")
	pool, err := model.DB.DB()
	require.NoError(t, err)
	require.NoError(t, pool.Close())
	reopen()
	require.NoError(t, sendImageHoldAlert(t.Context(), now+3599))
	require.Len(t, alerts, 1)
	require.NoError(t, model.ExpireStaleSystemTaskLocks(now+3600))
	require.NoError(t, sendImageHoldAlert(t.Context(), now+3600))
	require.Len(t, alerts, 2)
	require.Equal(t, 9400, getUserQuota(t, 12))
	require.Equal(t, 9400, getTokenRemainQuota(t, 42))
	require.Zero(t, countLogs(t))
}

func TestImageHoldProgressOnly(t *testing.T) {
	for _, success := range []bool{true, false} {
		t.Run(fmt.Sprintf("success=%t", success), func(t *testing.T) {
			task := reviewFixture(t)
			const progress = `{"id":"remote-review","state":"in_progress","progress":33}`
			for _, body := range []string{
				`{"state":"in_progress"}`,
				`{"id":"other","state":"in_progress"}`,
				`{"id":"remote-review","state":"in_progress","error":{"message":"conflict"}}`,
				`{"id":"remote-review","state":"in_progress","data":{"images":[{"url":"https://example.invalid/preview.png"}]}}`,
			} {
				require.EqualValues(t, 1, pollHoldAlertResponse(t, 200, body).Total)
			}
			require.Zero(t, pollHoldAlertResponse(t, 200, progress).Total)
			var saved model.Task
			require.NoError(t, model.DB.First(&saved, task.ID).Error)
			require.EqualValues(t, model.TaskStatusInProgress, saved.Status)
			require.Equal(t, "33%", saved.Progress)
			require.False(t, saved.ImageQuotaSettled())

			// An unchanged progress report past the normal timeout is a reason
			// to investigate, never permission for the timeout sweep to refund.
			constant.TaskTimeoutMinutes = 120
			for range 2 {
				page := pollHoldAlertResponse(t, 200, progress)
				require.EqualValues(t, 1, page.Total)
				require.Contains(t, page.Items[0].Reason, "进度")
			}
			require.Equal(t, 9800, getUserQuota(t, 12))
			require.Equal(t, 9800, getTokenRemainQuota(t, 42))
			require.Zero(t, countLogs(t))

			terminal := holdFailure
			if success {
				terminal = holdSuccess
			}
			require.Zero(t, pollHoldAlertResponse(t, 200, terminal).Total)
			assertReviewedImage(t, task, success)
		})
	}
}

func TestImageHoldMissingChannelWithoutProof(t *testing.T) {
	pollRecoveryFixture(t)
	task := reserveHoldAlertTask(t, "orphan", common.GetTimestamp()-8000)
	// Remove the receipt from view without changing either balance.
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Where("status = ?", model.TaskChargeSettled).UpdateColumn("status", "hidden").Error)
	require.NoError(t, model.DB.Delete(&model.Channel{}, 35).Error)
	for range 2 {
		_, err := runTaskPollPage(t.Context(), new(model.TaskPollCursor), nil)
		require.NoError(t, err)
	}
	var saved model.Task
	require.NoError(t, model.DB.First(&saved, task.ID).Error)
	require.EqualValues(t, model.TaskStatusSubmitted, saved.Status)
	require.False(t, saved.ImageQuotaSettled())
	require.Equal(t, 9800, getUserQuota(t, 12))
	require.Equal(t, 9800, getTokenRemainQuota(t, 42))
	require.Zero(t, countLogs(t))
	_, err := model.LoadImageHold(t.Context(), task.ID, task.TaskID)
	require.Error(t, err)
	page, err := model.ClaimImageHoldAlert(t.Context(), common.GetTimestamp())
	require.NoError(t, err)
	require.Zero(t, page.TotalQuota)
	require.Zero(t, page.Total)
	require.Contains(t, imageHoldAlertMessage(page, common.GetTimestamp()).Content, "预扣凭据")
	require.Contains(t, imageHoldAlertMessage(page, common.GetTimestamp()).Content, "remote-orphan")

	// Restore the same evidence. The observation must become actionable
	// without a new task revision, duplicate row or a second precharge.
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Where("status = ?", "hidden").UpdateColumn("status", model.TaskChargeSettled).Error)
	page = pollHoldAlertResponse(t, 503, "")
	require.EqualValues(t, 1, page.Total)
	require.EqualValues(t, 100, page.TotalQuota)
	require.Zero(t, page.Items[0].LastCheckedAt)
	var n int64
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Where("type = ?", "image_hold_check").Count(&n).Error)
	require.EqualValues(t, 1, n)
}

func TestImageHoldBoundaryAndAdminProgress(t *testing.T) {
	task := reviewFixture(t)
	for _, age := range []int64{7199, 7200, 7201} {
		require.Equal(t, age > 7200, model.IsImageHoldCandidate(task, task.SubmitTime+age))
	}
	ConfigurableImageTaskFetcher = func(context.Context, *model.Channel, *model.Task, string, string, string) ([]byte, int, bool, error) {
		return []byte(`{"id":"remote-review","state":"in_progress","progress":34}`), 200, true, nil
	}
	review, err := RecheckImageHold(t.Context(), 701, task.ID, task.TaskID, "向原渠道核实进度")
	require.NoError(t, err)
	require.EqualValues(t, model.TaskStatusInProgress, review.Status)
	var audit model.SystemTask
	require.NoError(t, model.DB.Where("task_id = ?", review.AuditID).Take(&audit).Error)
	require.Contains(t, audit.Error, `"state":"in_progress"`)
	require.Contains(t, audit.Payload, "向原渠道核实进度")
	held, err := model.HasImageHoldCheck(t.Context(), task.ID)
	require.NoError(t, err)
	require.False(t, held)
	require.Equal(t, 9800, getUserQuota(t, 12))
	require.Equal(t, 9800, getTokenRemainQuota(t, 42))
	require.Zero(t, countLogs(t))
	constant.TaskTimeoutMinutes = 120
	require.Zero(t, pollHoldAlertResponse(t, 200, `{"id":"remote-review","state":"in_progress","progress":35}`).Total)
	require.EqualValues(t, 1, pollHoldAlertResponse(t, 200, `{"state":"failed"}`).Total)
	require.Zero(t, pollHoldAlertResponse(t, 200, holdSuccess).Total)
	assertReviewedImage(t, task, true)
}

func TestImageHoldMixedEvidenceAndClock(t *testing.T) {
	pollRecoveryFixture(t)
	now := common.GetTimestamp()
	for i := range 4 {
		reserveHoldAlertTask(t, fmt.Sprintf("missing-%d", i), now-9000)
	}
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Where("status = ?", model.TaskChargeSettled).UpdateColumn("status", "hidden").Error)
	verified := reserveHoldAlertTask(t, "verified", now-8000)
	var tasks []model.Task
	require.NoError(t, model.DB.Order("id").Find(&tasks).Error)
	require.Len(t, tasks, 5)
	for i := range tasks {
		require.NoError(t, model.RecordImageHoldCheck(t.Context(), &tasks[i], now-10, "HTTP 503"))
	}
	page, err := model.ClaimImageHoldAlert(t.Context(), now)
	require.NoError(t, err)
	require.EqualValues(t, 4, page.UnverifiedTotal)
	require.Len(t, page.UnverifiedItems, 3)
	require.EqualValues(t, 1, page.Total)
	require.EqualValues(t, 100, page.TotalQuota)
	require.Equal(t, verified.SubmitTime, page.OldestSubmitTime)
	require.Len(t, page.Items, 1)
	require.Equal(t, verified.ID, page.Items[0].ID)
	body, err := common.Marshal(page)
	require.NoError(t, err)
	require.NotContains(t, string(body), "missing-")
	suppressed, err := model.ClaimImageHoldAlert(t.Context(), now+3599)
	require.NoError(t, err)
	require.Zero(t, suppressed.UnverifiedTotal)
	require.Zero(t, suppressed.Total)

	// Repair one receipt on a new GET. No GET for the others, so preserve
	// their last real query times. Late observations must not overwrite either.
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Where("status = ?", "hidden").UpdateColumn("status", model.TaskChargeSettled).Error)
	for i := range tasks {
		if i == 0 {
			require.NoError(t, model.RecordImageHoldCheck(t.Context(), &tasks[i], now, "HTTP 504"))
		} else {
			require.NoError(t, model.RecordImageHoldCheck(t.Context(), &tasks[i], 0, "原渠道不可用"))
		}
		require.NoError(t, model.RecordImageHoldCheck(t.Context(), &tasks[i], now-20, "过期响应"))
	}
	page, err = model.ListImageHolds(t.Context(), model.ImageHoldFilter{PageSize: 5})
	require.NoError(t, err)
	require.Zero(t, page.UnverifiedTotal)
	require.Len(t, page.Items, 5)
	for _, item := range page.Items {
		if item.ID == tasks[0].ID {
			require.Equal(t, now, item.LastCheckedAt)
			require.Equal(t, "HTTP 504", item.Reason)
			continue
		}
		require.Equal(t, now-10, item.LastCheckedAt)
		require.Equal(t, "原渠道不可用", item.Reason)
	}
	require.Equal(t, 9400, getUserQuota(t, 12))
	require.Equal(t, 9400, getTokenRemainQuota(t, 42))
	require.Zero(t, countLogs(t))
}
