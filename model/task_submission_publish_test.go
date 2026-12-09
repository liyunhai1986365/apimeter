package model

import (
	"errors"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

func TestSubmissionPublishPreservesTaskJSON(t *testing.T) {
	oldDB := DB
	DB = testdb.AssetOpener(t, "file:submission_publish_json?mode=memory&cache=shared")()
	t.Cleanup(func() { DB = oldDB })
	require.NoError(t, DB.AutoMigrate(&Task{}, &SystemTask{}, &UserSubscription{}))
	sub := UserSubscription{UserId: 48, AmountTotal: 1000, AmountUsed: 100, LastResetTime: 123}
	require.NoError(t, DB.Create(&sub).Error)
	task := Task{TaskID: "publish-json", UserId: sub.UserId, Status: TaskStatusSubmitted, ImageBase64Version: 8}
	require.NoError(t, DB.Create(&task).Error)
	const original = `{"submission_pending":true,"upstream_task_id":"provider-B","future_provider_data":{"id":9007199254740993,"parts":[false,"视频"]},"subscription_hold":{"subscription_period":42,"subscription_period_quota":75}}`
	require.NoError(t, DB.Model(&task).UpdateColumn("private_data", original).Error)
	heldOnToken := 0
	hold := &SubscriptionHold{Period: 123, Quota: 100, ReceiptID: 51, ReceiptAt: 124, TokenQuota: &heldOnToken}
	charge := TaskSubmissionCharge{TaskRowID: task.ID, Status: TaskStatusQueued, Quota: 100, SkipToken: true, SubscriptionHold: hold}
	frozen, err := common.Marshal(charge)
	require.NoError(t, err)
	issue := TaskSubmissionIssue{RequestID: "publish-json-request", Status: TaskChargePending, UserID: sub.UserId, SubscriptionID: sub.Id,
		ReservedQuota: charge.Quota, ChargeData: string(frozen)}
	require.NoError(t, issue.Record())

	// A rollback after the SQL patch must keep the original hold and must
	// leave a genuinely pending task invisible to both worker paths.
	interrupted := errors.New("rollback publication")
	require.ErrorIs(t, DB.Transaction(func(tx *gorm.DB) error {
		if err := completeSubmissionTaskTx(tx, &charge); err != nil {
			return err
		}
		return interrupted
	}), interrupted)
	var stored Task
	require.NoError(t, DB.First(&stored, task.ID).Error)
	require.True(t, stored.PrivateData.SubmissionPending)
	require.EqualValues(t, 42, stored.PrivateData.SubscriptionHold.Period)
	require.Equal(t, TaskStatus(TaskStatusSubmitted), stored.Status)
	require.EqualValues(t, 8, stored.ImageBase64Version)
	require.Empty(t, GetAllUnFinishSyncTasks(10))
	require.Empty(t, GetTimedOutUnfinishedTasks(common.GetTimestamp(), 10))

	posts := 0
	post := func(*gorm.DB, *TaskSubmissionIssue, *TaskSubmissionCharge) error { posts++; return nil }
	for range 2 {
		require.NoError(t, ApplyTaskSubmission(t.Context(), issue.RequestID, post))
	}
	require.Equal(t, 1, posts)
	var published Task
	require.NoError(t, DB.First(&published, task.ID).Error)
	require.Equal(t, TaskStatus(TaskStatusQueued), published.Status)
	require.EqualValues(t, 9, published.ImageBase64Version)
	require.Equal(t, "provider-B", published.PrivateData.UpstreamTaskID)
	require.False(t, published.PrivateData.SubmissionPending)
	require.Equal(t, hold, published.PrivateData.SubscriptionHold)
	var raw string
	require.NoError(t, DB.Model(&Task{}).Where("id = ?", task.ID).Select("private_data").Row().Scan(&raw))
	require.False(t, gjson.Get(raw, "submission_pending").Exists())
	require.Equal(t, "9007199254740993", gjson.Get(raw, "future_provider_data.id").Raw)
	require.Equal(t, gjson.False, gjson.Get(raw, "future_provider_data.parts.0").Type)
	require.Equal(t, "视频", gjson.Get(raw, "future_provider_data.parts.1").String())
	require.Equal(t, "0", gjson.Get(raw, "subscription_hold.subscription_token_hold").Raw)
	again, err := GetTaskSubmission(DB, issue.RequestID)
	require.NoError(t, err)
	require.Equal(t, TaskChargeSettled, again.Status)
	poll, err := new(TaskPollCursor).Next(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, poll, 1)
	require.Equal(t, task.ID, poll[0].ID)
}

func TestPollingLegacySubmissionMarkers(t *testing.T) {
	oldDB := DB
	DB = testdb.AssetOpener(t, "file:polling_legacy_markers?mode=memory&cache=shared")()
	t.Cleanup(func() { DB = oldDB })
	require.NoError(t, DB.AutoMigrate(&Task{}))
	rows := []struct {
		name        string
		privateData any
	}{
		{"no-private-data", nil},
		{"missing", `{"upstream_task_id":"A"}`},
		{"false", `{"submission_pending":false,"pending_video_settlement":null}`},
		{"null", `{"submission_pending":null,"pending_image_settlement":null}`},
		{"pending", `{"submission_pending":true}`},
		{"settlement", `{"submission_pending":false,"pending_video_settlement":{"quota":1}}`},
	}
	for _, row := range rows {
		task := Task{TaskID: row.name, Status: TaskStatusInProgress, SubmitTime: 1}
		require.NoError(t, DB.Create(&task).Error)
		require.NoError(t, DB.Model(&task).UpdateColumn("private_data", row.privateData).Error)
	}

	want := []string{"no-private-data", "missing", "false", "null"}
	ids := func(tasks []*Task) []string {
		var ids []string
		for _, task := range tasks {
			ids = append(ids, task.TaskID)
		}
		return ids
	}
	require.True(t, HasUnfinishedSyncTasks())
	batch, err := new(TaskPollCursor).Next(t.Context(), 20)
	require.NoError(t, err)
	require.ElementsMatch(t, want, ids(batch))
	require.ElementsMatch(t, want, ids(GetAllUnFinishSyncTasks(20)))
	require.ElementsMatch(t, want, ids(GetTimedOutUnfinishedTasks(common.GetTimestamp(), 20)))
}
