package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	holdSuccess = `{"id":"remote-review","state":"succeeded","data":{"images":[{"url":"https://img.example.invalid/file.png"}]},"usage":{"input_tokens":80,"output_tokens":100,"total_tokens":180}}`
	holdFailure = `{"id":"remote-review","state":"failed","error":{"message":"explicit failure"}}`
)

func reviewFixture(t *testing.T) *model.Task {
	t.Helper()
	pollRecoveryFixture(t)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 35).Update("type", 1).Error)
	task := reserveHoldAlertTask(t, "review", common.GetTimestamp()-8000)
	require.EqualValues(t, 1, pollHoldAlertResponse(t, 503, "secret upstream response").Total)
	return task
}

func assertReviewedImage(t *testing.T, task *model.Task, success bool) {
	t.Helper()
	var saved model.Task
	require.NoError(t, model.DB.First(&saved, task.ID).Error)
	status, cost, kind, amount := model.TaskStatusFailure, 0, model.LogTypeRefund, 100
	if success {
		status, cost, kind, amount = model.TaskStatusSuccess, 180, model.LogTypeConsume, 180
	}
	require.EqualValues(t, status, saved.Status)
	require.Equal(t, cost, saved.Quota)
	require.Nil(t, saved.PrivateData.PendingImageSettlement)
	var settled int
	for _, id := range *saved.PrivateData.ImageQuotaReceipts {
		if strings.HasPrefix(id, "settled:") {
			settled++
		}
	}
	require.Equal(t, 1, settled)
	require.Equal(t, 9900-cost, getUserQuota(t, 12))
	require.Equal(t, 9900-cost, getTokenRemainQuota(t, 42))
	require.EqualValues(t, 1, countLogs(t))
	log := getLastLog(t)
	require.Equal(t, kind, log.Type)
	require.Equal(t, amount, log.Quota)
	var bills []model.BillingUsageItem
	require.NoError(t, model.DB.Find(&bills).Error)
	require.Len(t, bills, 1)
	require.EqualValues(t, cost, bills[0].SettlementAmount)
	page, err := model.ListImageHolds(t.Context(), model.ImageHoldFilter{})
	require.NoError(t, err)
	require.Zero(t, page.Total)
	t.Logf("task=%s status=%s initial=9900 reserved=100 wallet=%d token=%d log_type=%d log_quota=%d billed=%d receipts=%d", task.TaskID, status, getUserQuota(t, 12), getTokenRemainQuota(t, 42), log.Type, log.Quota, bills[0].SettlementAmount, settled)
}

func TestImageHoldConcurrentReview(t *testing.T) {
	for _, background := range []bool{false, true} {
		for _, success := range []bool{false, true} {
			t.Run(fmt.Sprintf("background=%t/success=%t", background, success), func(t *testing.T) {
				task := reviewFixture(t)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				ready, release, done := make(chan bool, 2), make(chan struct{}), make(chan error, 2)
				body, opposite := holdFailure, holdSuccess
				if success {
					body, opposite = opposite, body
				}
				ConfigurableImageTaskFetcher = func(ctx context.Context, ch *model.Channel, got *model.Task, id, key, proxy string) ([]byte, int, bool, error) {
					ready <- id == "remote-review" && ch.Id == 35 && key == "test-private-key" && got.UserId == 12
					select {
					case <-release:
					case <-ctx.Done():
						return nil, 0, true, ctx.Err()
					}
					return []byte(body), 200, true, nil
				}
				for i := range 2 {
					go func() {
						if i == 1 && background {
							_, err := runTaskPollPage(ctx, new(model.TaskPollCursor), nil)
							done <- err
							return
						}
						_, err := RecheckImageHold(ctx, 701+i, task.ID, task.TaskID, "供应商工单复核")
						done <- err
					}()
				}
				for range 2 {
					select {
					case ok := <-ready:
						require.True(t, ok)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				close(release)
				for range 2 {
					err := <-done
					if err != nil {
						require.ErrorIs(t, err, model.ErrImageHoldChanged)
					}
				}
				// Both a duplicate click and stale polls with opposite evidence
				// must lose to the original terminal receipt.
				_, err := RecheckImageHold(ctx, 701, task.ID, task.TaskID, "重试")
				require.Error(t, err)
				for _, stale := range []string{body, opposite} {
					snapshot := *task
					require.NoError(t, ApplyFetchedImageTask(ctx, &snapshot, []byte(stale)))
				}
				assertReviewedImage(t, task, success)
				var audits []model.SystemTask
				require.NoError(t, model.DB.Where("type = ?", model.ImageHoldAuditType).Find(&audits).Error)
				count := 3
				if background {
					count = 2
				}
				require.Len(t, audits, count)
				for _, audit := range audits {
					require.Contains(t, audit.Payload, "actor_id")
					require.NotContains(t, audit.State, "test-private-key")
					if strings.Contains(audit.Payload, "供应商工单复核") {
						require.Contains(t, audit.Error, "response_sha256")
						require.Contains(t, audit.State, "remote-review")
						require.NotContains(t, audit.Error, "file.png")
					}
				}
			})
		}
	}
}

// Adapt the fixture's plain *sql.DB to the existing acknowledgment-loss driver.
type imageHoldBeginner struct{ *sql.DB }

func (p imageHoldBeginner) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	return p.DB.BeginTx(ctx, opts)
}

func TestImageHoldReviewCommitAckLost(t *testing.T) {
	for _, success := range []bool{true, false} {
		t.Run(fmt.Sprintf("success=%t", success), func(t *testing.T) {
			task := reviewFixture(t)
			db := model.DB
			pool, e := db.DB()
			require.NoError(t, e)
			fault := &imageAccountingPool{ConnPool: imageHoldBeginner{pool}}
			model.DB = db.Session(&gorm.Session{NewDB: true, Context: t.Context()})
			model.DB.Statement.ConnPool = fault
			model.LOG_DB = model.DB
			// Arm the existing lost-ack driver only in the actual account
			// transaction, never on a pending plan or an audit INSERT.
			var injected int
			require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:f04_ack", func(tx *gorm.DB) {
				if tx.Statement.Table == "tokens" && tx.RowsAffected == 1 {
					injected++
					fault.stage = "lost-ack"
				}
			}))
			ConfigurableImageTaskFetcher = func(context.Context, *model.Channel, *model.Task, string, string, string) ([]byte, int, bool, error) {
				if success {
					return []byte(holdSuccess), 200, true, nil
				}
				return []byte(holdFailure), 200, true, nil
			}
			result, err := RecheckImageHold(t.Context(), 701, task.ID, task.TaskID, "核对供应商终态")
			require.NoError(t, err)
			require.NotEmpty(t, result.AuditID)
			require.Equal(t, 1, injected)
			require.Empty(t, fault.stage, "account COMMIT actually lost its reply")
			_, err = RecheckImageHold(t.Context(), 702, task.ID, task.TaskID, "重复查询")
			require.Error(t, err)
			assertReviewedImage(t, task, success)
		})
	}
}

func TestImageHoldReviewRejectsUnknownAndUnverified(t *testing.T) {
	task := reviewFixture(t)
	for _, body := range []string{
		"invalid", `{"id":"other","state":"failed"}`, `{"state":"failed"}`,
		`{"id":"remote-review","state":"succeeded"}`,
		`{"id":"remote-review","state":"failed","state":"success"}`,
		`{"id":"remote-review","state":"failed","data":{"images":[{"url":"https://example.org/a.png"}]}}`,
		`{"id":"remote-review","state":"unknown","data":{"images":[{"url":"https://example.org/a.png"}]}}`,
		`{"id":"remote-review","state":"success","data":{"images":[{"b64_json":"!"}]}}`,
		`{"id":"remote-review","state":"succeeded","usage":{"input_tokens":"bad"}}`,
	} {
		ConfigurableImageTaskFetcher = func(context.Context, *model.Channel, *model.Task, string, string, string) ([]byte, int, bool, error) {
			return []byte(body), http.StatusOK, true, nil
		}
		result, err := RecheckImageHold(t.Context(), 701, task.ID, task.TaskID, "确认上游证据")
		require.NoError(t, err)
		require.EqualValues(t, model.TaskStatusSubmitted, result.Status)
		var audit model.SystemTask
		require.NoError(t, model.DB.Where("task_id = ?", result.AuditID).First(&audit).Error)
		require.Contains(t, audit.Error, "response_sha256")
		require.NotContains(t, audit.Error, `"reason":""`)
	}
	ConfigurableImageTaskFetcher = func(context.Context, *model.Channel, *model.Task, string, string, string) ([]byte, int, bool, error) {
		t.Fatal("unverified operation reached upstream")
		return nil, 0, true, nil
	}
	_, err := RecheckImageHold(t.Context(), 701, task.ID, "another", "任务不匹配")
	require.Error(t, err)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = 42").Update("user_id", 999).Error)
	_, err = RecheckImageHold(t.Context(), 701, task.ID, task.TaskID, "令牌归属不符")
	require.Error(t, err)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = 42").Update("user_id", 12).Error)
	require.NoError(t, model.DB.Model(&model.Task{}).Where("id = ?", task.ID).UpdateColumn("quota", 999).Error)
	_, err = RecheckImageHold(t.Context(), 701, task.ID, task.TaskID, "费用不符")
	require.Error(t, err)
	require.Equal(t, 9800, getUserQuota(t, 12))
	require.Equal(t, 9800, getTokenRemainQuota(t, 42))
	require.Zero(t, countLogs(t))
}

func TestImageHoldEvidenceWriteFailureStopsBeforeSettlement(t *testing.T) {
	task := reviewFixture(t)
	ConfigurableImageTaskFetcher = func(context.Context, *model.Channel, *model.Task, string, string, string) ([]byte, int, bool, error) {
		return []byte(holdSuccess), 200, true, nil
	}
	fail := errors.New("audit unavailable")
	require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("test:f04_audit", func(tx *gorm.DB) {
		if fields, ok := tx.Statement.Dest.(map[string]any); ok && tx.Statement.Table == "system_tasks" && fields["status"] == "verified" {
			tx.AddError(fail)
		}
	}))
	_, err := RecheckImageHold(t.Context(), 701, task.ID, task.TaskID, "核查")
	require.ErrorIs(t, err, fail)
	require.Equal(t, 9800, getUserQuota(t, 12))
	require.Equal(t, 9800, getTokenRemainQuota(t, 42))
	require.Zero(t, countLogs(t))
}

func TestImageHoldProofAndPendingPlan(t *testing.T) {
	pollRecoveryFixture(t)
	now := common.GetTimestamp()
	task := makeTask(12, 35, 100, 42, BillingSourceWallet, 0)
	task.TokenId, task.SubmitTime = 42, now-7500
	task.PrivateData.AsyncImage = true
	task.PrivateData.UpstreamTaskID = "remote-test"
	require.NoError(t, model.DB.Create(task).Error)
	check := func(task *model.Task, total int64) {
		t.Helper()
		require.NoError(t, model.RecordImageHoldCheck(t.Context(), task, now, "HTTP 503"))
		page, err := model.ListImageHolds(t.Context(), model.ImageHoldFilter{Page: 1, PageSize: 10, UserID: 12, ChannelID: 35, TaskID: task.TaskID})
		require.NoError(t, err)
		require.Equal(t, total, page.Total)
	}
	check(task, 0) // Positive task quota alone is not a receipt.
	paid := reserveHoldAlertTask(t, "confirmed", now-7500)
	check(paid, 1)
	require.NoError(t, model.RecordImageHoldCheck(t.Context(), paid, 0, "渠道不可用"))
	page, err := model.ListImageHolds(t.Context(), model.ImageHoldFilter{PageSize: 10})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, now, page.Items[0].LastCheckedAt)
	require.Equal(t, "渠道不可用", page.Items[0].Reason)
	paid.PrivateData.PendingImageSettlement = &model.ImageSettlement{Quota: 180}
	won, err := paid.UpdateWithStatus(paid.Status)
	require.NoError(t, err)
	require.True(t, won)
	check(paid, 0)
	_, err = model.LoadImageHold(t.Context(), paid.ID, paid.TaskID)
	require.Error(t, err)
	require.Equal(t, 9800, getUserQuota(t, 12))
	require.Equal(t, 9800, getTokenRemainQuota(t, 42))
}

func TestImageHoldSubscriptionReceipt(t *testing.T) {
	pollRecoveryFixture(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}))
	seedSubscription(t, 971, 12, 1000, 100)
	task := makeTask(12, 35, 100, 42, BillingSourceSubscription, 971)
	task.TokenId, task.SubmitTime = 42, common.GetTimestamp()-7500
	task.PrivateData.AsyncImage = true
	task.PrivateData.UpstreamTaskID = "remote-sub"
	receipt := model.SubscriptionPreConsumeRecord{RequestId: "review-sub", UserId: 12, UserSubscriptionId: 971, PreConsumed: 100, Status: "consumed"}
	require.NoError(t, model.DB.Create(&receipt).Error)
	task.PrivateData.SubscriptionHold = &model.SubscriptionHold{Quota: 100, ReceiptID: receipt.Id, ReceiptAt: receipt.CreatedAt}
	require.NoError(t, model.DB.Create(task).Error)
	require.NoError(t, model.RecordImageHoldCheck(t.Context(), task, common.GetTimestamp(), "HTTP 503"))
	page, err := model.ListImageHolds(t.Context(), model.ImageHoldFilter{PageSize: 20})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, "subscription", page.Items[0].FundingSource)
	_, err = model.LoadImageHold(t.Context(), task.ID, task.TaskID)
	require.NoError(t, err)
	require.NoError(t, model.DB.Model(&receipt).Update("status", "refunded").Error)
	_, err = model.LoadImageHold(t.Context(), task.ID, task.TaskID)
	require.Error(t, err)
}

func TestImageHoldTerminalTaskIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, body     string
		admin, success bool
	}{
		{"completed", strings.Replace(holdSuccess, "succeeded", "completed", 1), false, true},
		{"task_id", strings.Replace(holdFailure, `"id"`, `"task_id"`, 1), false, false},
		{"taskId", strings.Replace(holdSuccess, `"id"`, `"taskId"`, 1), true, true},
		{"data.task_id", `{"state":"failed","data":{"task_id":"remote-review"}}`, true, false},
		{"data.taskId", strings.Replace(strings.Replace(holdSuccess, `"id":"remote-review",`, "", 1), `"images":`, `"taskId":"remote-review","images":`, 1), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := reviewFixture(t)
			if tc.admin {
				ConfigurableImageTaskFetcher = func(context.Context, *model.Channel, *model.Task, string, string, string) ([]byte, int, bool, error) {
					return []byte(tc.body), http.StatusOK, true, nil
				}
				_, err := RecheckImageHold(t.Context(), 701, task.ID, task.TaskID, "核实原渠道任务号")
				require.NoError(t, err)
			} else {
				require.Zero(t, pollHoldAlertResponse(t, 200, tc.body).Total)
			}
			// A late client GET on the pre-settlement revision must not settle twice.
			stale := *task
			require.NoError(t, ApplyFetchedImageTask(t.Context(), &stale, []byte(tc.body)))
			assertReviewedImage(t, task, tc.success)
		})
	}
}

func TestImageHoldAmbiguousTerminalStaysPending(t *testing.T) {
	task := reviewFixture(t)
	for _, body := range []string{
		`{"state":"failed","error":{"message":"explicit reject"}}`,
		strings.Replace(holdSuccess, `"id":"remote-review",`, "", 1),
		`{"state":"failed","task_id":"other"}`,
		`{"state":"failed","id":"other","taskId":"remote-review"}`,
		`{"state":"failed","id":"remote-review","data":{"task_id":"other"}}`,
		`{"state":"failed","taskId":"other","taskId":"remote-review"}`,
		`{"state":"failed","data":{"task_id":"remote-review","task_id":"remote-review"}}`,
		`{"state":"failed","task_id":null,"taskId":"remote-review"}`,
		`{"state":"failed","id":"","task_id":"remote-review"}`,
		`{"state":"failed","task_id":1,"id":"remote-review"}`,
		`{"state":"failed","TaskId":"remote-review"}`,
		`{"state":"failed","task_id":"remote-review","data":{"taskId":"other"}}`,
		`{"state":"failed","task_id":"remote-review","status":"failed","status":"failed"}`,
		`{"state":"failed","task_id":" remote-review "}`,
		`{"state":"completed","taskId":"remote-review","data":{"images":[{"b64_json":"!"}]}}`,
		`{"state":"failed","task_id":"remote-review","status":"running"}`,
		`{"state":"failed","data":{"id":"remote-review"}}`,
		`{"state":"completed","id":"remote-review"}`,
		strings.Replace(holdSuccess, `"succeeded"`, `"completed","error":{"message":"conflict"}`, 1),
		strings.Replace(holdSuccess, `"succeeded"`, `"completed","status":"failed"`, 1),
	} {
		require.EqualValues(t, 1, pollHoldAlertResponse(t, 200, body).Total, body)
	}
	require.EqualValues(t, 1, pollHoldAlertResponse(t, 503, holdFailure).Total)
	require.Equal(t, 9800, getUserQuota(t, 12))
	require.Equal(t, 9800, getTokenRemainQuota(t, 42))
	require.Zero(t, countLogs(t))
	require.Zero(t, pollHoldAlertResponse(t, 200, holdFailure).Total)
	assertReviewedImage(t, task, false)
}
