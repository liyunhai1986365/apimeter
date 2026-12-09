package controller

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestMonthlyStatementVideoSettlement(t *testing.T) {
	const name = "gemini-omni-1.2-flash"
	r := submissionTestRouter(t, name, constant.ChannelTypeVertexAi, vertexTestCredentials(t), false)
	tokenStackTestPrice(t, name, `tier("video", c)`)
	orig := service.GetTaskAdaptorFunc
	service.GetTaskAdaptorFunc = func(p constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(p) }
	t.Cleanup(func() { service.GetTaskAdaptorFunc = orig })
	output := 0
	useSubmissionTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "www.googleapis.com" {
			return tokenStackTestResponse(`{"access_token":"demo","expires_in":3600}`), nil
		}
		if req.Method == "POST" {
			return tokenStackTestResponse(`{"id":"A"}`), nil
		}
		return tokenStackTestResponse(fmt.Sprintf(`{"id":"A","object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"type":"video","mime_type":"video/mp4","data":"dmlkZW8="}]}],"usage":{"total_output_tokens":%d}}`, output)), nil
	})
	res := seedanceCall(r, "POST", "/v1/videos", `{"model":"gemini-omni-1.2-flash","prompt":"hi"}`, 1)
	require.Equal(t, 200, res.Code, res.Body.String())
	var task model.Task
	require.NoError(t, model.DB.First(&task).Error)
	pre := task.Quota
	output = (pre + 300) * 2
	res = seedanceCall(r, "GET", "/v1/videos/"+task.TaskID, "", 1)
	require.Equal(t, 200, res.Code, res.Body.String())
	require.Equal(t, "completed", gjson.GetBytes(res.Body.Bytes(), "status").Str)
	require.NoError(t, model.DB.First(&task, task.ID).Error)
	require.Equal(t, pre+300, task.Quota)
	var user model.User
	require.NoError(t, model.DB.First(&user, 1).Error)
	require.Equal(t, task.Quota, 10000000-user.Quota)
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.BillingStatement{}, &model.BillingStatementSummary{}, &model.BillingStatementAdjustment{}, &model.BillingStatementEvent{}))
	month := time.Now().UTC().Format("2006-01")
	check := func(statement model.BillingStatement, lines []model.BillingStatementSummary) {
		t.Helper()
		require.EqualValues(t, task.Quota, statement.SettlementAmount)
		require.EqualValues(t, task.Quota, statement.ConsumeAmount)
		require.Zero(t, statement.DifferenceAmount)
		require.EqualValues(t, 1, statement.RequestCount)
		require.Len(t, lines, 1)
		require.EqualValues(t, task.Quota, lines[0].SettlementAmount)
		require.EqualValues(t, 1, lines[0].RequestCount)
	}
	raw, lines, err := model.GenerateMonthlyBillingStatement(1, month)
	require.NoError(t, err)
	check(raw, lines)
	initial, err := model.ConfirmBillingStatement(raw.StatementNo, 1, raw.Revision, "customer")
	require.NoError(t, err)
	for attempt := range 3 {
		if attempt > 0 {
			backfill, err := model.BackfillBillingV2FromLogs(model.BillingV2BackfillOptions{})
			require.NoError(t, err)
			require.Zero(t, backfill.Failed)
			totals, err := model.GetBillingUsageTotals(model.BillingUsageItemQuery{UserId: 1, BillingMonth: month})
			require.NoError(t, err)
			require.EqualValues(t, task.Quota, totals.SettlementAmount)
			require.EqualValues(t, 1, totals.RequestCount)
			breakdown, err := model.GetBillingBreakdownRows(model.BillingBreakdownQuery{UserId: 1, Month: month})
			require.NoError(t, err)
			require.Len(t, breakdown, 1)
			require.EqualValues(t, 1, breakdown[0].RequestCount)
			daily, err := model.GetDailyBillingReconciliations(model.BillingStatementQuery{UserId: 1, StartMonth: month, EndMonth: month})
			require.NoError(t, err)
			require.Len(t, daily, 1)
			require.EqualValues(t, 1, daily[0].RequestCount)
			require.Zero(t, daily[0].DifferenceAmount)
		}
		generated, err := model.GenerateMonthlyBillingStatementsForMonth(month)
		require.NoError(t, err)
		require.Empty(t, generated.FailedUsers)
		posted, err := model.GetBillingStatementByNo(raw.StatementNo, 1)
		require.NoError(t, err)
		lines, err := model.GetBillingStatementSummaries(raw.StatementNo)
		require.NoError(t, err)
		check(posted, lines)
		require.Equal(t, initial.Revision, posted.Revision)
		require.Equal(t, model.BillingStatementConfirmationConfirmed, posted.ConfirmationStatus)
	}
}
