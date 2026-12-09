package model

import (
	"context"
	"fmt"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestTokenStackTerminalResultRevisions(t *testing.T) {
	const originalURL = "https://cdn.invalid/original"
	const freshURL = "https://cdn.invalid/fresh"
	const official = "cgt-late"
	task := Task{
		TaskID: "task_concurrent_terminal", UserId: 1, Quota: 123, Status: TaskStatusSuccess, UpdatedAt: 100,
		PrivateData: TaskPrivateData{
			UpstreamTaskID: "platform-1", TokenStack: &relaycommon.TokenStackVideoOptions{Duration: 5},
			ResultURL: originalURL, BillingContext: &TaskBillingContext{DeferredCost: true},
		},
	}
	result := func(url, officialID string) *relaycommon.TaskInfo {
		display, volc := "platform-1", "null"
		if officialID != "" {
			display, volc = officialID, fmt.Sprintf("%q", officialID)
		}
		return &relaycommon.TaskInfo{
			Status: TaskStatusSuccess, Url: url, OfficialTaskID: officialID,
			PublicData: []byte(fmt.Sprintf(`{"id":%q,"platform_task_id":"platform-1","volc_task_id":%s,"status":"succeeded","content":{"video_url":%q}}`, display, volc, url)),
		}
	}
	task.Data = result(originalURL, "").PublicData
	require.NoError(t, DB.Create(&task).Error)
	t.Cleanup(func() { DB.Delete(&Task{}, task.ID) })
	read := func() Task {
		t.Helper()
		var latest Task
		require.NoError(t, DB.First(&latest, task.ID).Error)
		return latest
	}

	billing, lateID, olderMedia, unchanged := read(), read(), read(), read()
	require.NoError(t, task.RefreshTokenStackResult(context.Background(), result(freshURL, ""), originalURL))
	require.NoError(t, billing.MarkCostSettled())
	// This earlier poll can contribute the first official ID, but its media
	// was already superseded by the time it returned.
	require.NoError(t, lateID.RefreshTokenStackResult(context.Background(), result("https://cdn.invalid/stale", official), originalURL))
	require.NoError(t, olderMedia.RefreshTokenStackResult(context.Background(), result("https://cdn.invalid/stale", ""), originalURL))
	require.NoError(t, unchanged.RefreshTokenStackResult(context.Background(), result(originalURL, ""), originalURL))
	require.Equal(t, official, unchanged.GetNativeTaskID())
	require.Equal(t, freshURL, gjson.GetBytes(unchanged.Data, "content.video_url").Str)
	saved, found, err := GetByTaskIDOrUpstreamID(1, official)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, freshURL, saved.GetResultURL())
	require.Equal(t, official, gjson.GetBytes(saved.Data, "id").Str)
	require.Equal(t, official, gjson.GetBytes(saved.Data, "volc_task_id").Str)
	require.Equal(t, freshURL, gjson.GetBytes(saved.Data, "content.video_url").Str)
	require.True(t, saved.PrivateData.BillingContext.CostSettled)
	require.Equal(t, 123, saved.Quota)
	require.EqualValues(t, 100, saved.UpdatedAt)
	version := saved.ImageBase64Version
	require.NoError(t, saved.RefreshTokenStackResult(context.Background(), result(freshURL, official), freshURL))
	require.Equal(t, version, read().ImageBase64Version)

	// If settlement wins first, the in-flight poll still publishes its new
	// media while preserving the settlement marker.
	require.NoError(t, task.RefreshTokenStackResult(context.Background(), result("https://cdn.invalid/next", official), freshURL))
	latest := read()
	require.True(t, latest.PrivateData.BillingContext.CostSettled)
	require.Equal(t, "https://cdn.invalid/next", latest.GetResultURL())
}
