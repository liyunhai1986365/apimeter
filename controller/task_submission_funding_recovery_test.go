package controller

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSyncSubscriptionFundingRecovery(t *testing.T) {
	for _, tc := range []struct {
		name             string
		alreadyProjected bool
	}{{"pending", false}, {"already_projected", true}} {
		t.Run(tc.name, func(t *testing.T) {
			const path = "/kling/v1/videos/identify-face"
			r := seedanceTestRouter(t, "https://local.invalid", "unit", "kling_image_recognize")
			db := model.DB
			channel, err := model.GetChannelById(20, true)
			require.NoError(t, err)
			channel.Type = constant.ChannelTypeConfigurable
			channel.SetSetting(dto.ChannelSettings{Protocol: &dto.ChannelProtocolSettings{ProfileID: "kling-video"}})
			require.NoError(t, db.Save(channel).Error)
			prev := common.LogConsumeEnabled
			common.LogConsumeEnabled = true
			t.Cleanup(func() { common.LogConsumeEnabled = prev })
			sub := useTaskTestSubscription(t)
			logDB := testdb.AssetOpener(t, "file:funding_recovery_"+tc.name+"?mode=memory&cache=shared")()
			require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.BillingStatementEvent{}, &model.BillingUsageItem{}, &model.AccountLedgerEntry{}, &model.BillingStatement{},
				&model.BillingStatementSummary{}, &model.BillingStatementAdjustment{}))
			model.LOG_DB = logDB
			blockTaskLogKind(t, logDB, model.LogTypeConsume)
			r.POST(path, middleware.ConfigurableResource("", ""), middleware.TokenAuth(), RelayConfigurableResource)
			useSubmissionTransport(t, func(*http.Request) (*http.Response, error) {
				return tokenStackTestResponse(`{"code":0,"data":{"face_id":"accepted"}}`), nil
			})
			res := seedanceCall(r, http.MethodPost, path, `{"video_url":"https://media.invalid/source"}`, 1)
			require.Equal(t, http.StatusOK, res.Code, res.Body.String())
			issue := submissionByRequest(t, db, res.Header().Get(common.RequestIdKey))
			require.Equal(t, model.ResourceChargePending, issue.Status)
			require.NoError(t, logDB.Exec("DROP TRIGGER block_task_log").Error)

			// The remote transaction committed on the previous version. Its stored
			// metadata can contain fields that were never in the primary snapshot.
			var work model.TaskSubmissionCharge
			require.NoError(t, common.UnmarshalJsonStr(issue.ChargeData, &work))
			work.Log.RequestId = ""
			work.Log.Other = `{"frozen":true}`
			payload, err := common.Marshal(work)
			require.NoError(t, err)
			require.NoError(t, updateSubmissionPayload(t, db, issue.RequestID, string(payload)))
			work.Log.RequestId = issue.RequestID
			work.Log.Other = `{"remote_counter":9007199254740993}`
			now := time.Now().UTC()
			paidAt := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Add(-time.Hour)
			work.Log.CreatedAt = paidAt.Unix()
			month := paidAt.Format("2006-01")
			if tc.alreadyProjected {
				require.NoError(t, logDB.Create(&model.Log{UserId: issue.UserID, CreatedAt: paidAt.Unix(), Type: model.LogTypeTopup, Quota: 2000}).Error)
				require.NoError(t, logDB.Create(&model.Log{UserId: issue.UserID, CreatedAt: paidAt.Unix(), Type: model.LogTypeConsume, Quota: 100, Other: `{"billing_source":"subscription"}`}).Error)
			}
			require.NoError(t, model.WriteTaskConsumeLog(work.Log))
			if tc.alreadyProjected {
				require.NoError(t, logDB.Create(&model.Log{UserId: issue.UserID, CreatedAt: paidAt.Unix(), Type: model.LogTypeConsume, Quota: 20}).Error)
				require.NoError(t, logDB.Create(&model.Log{UserId: issue.UserID, CreatedAt: paidAt.Unix(), Type: model.LogTypeRefund, Quota: 5, Other: `{"billing_source":"subscription"}`}).Error)
				backfilled, err := model.BackfillBillingV2FromLogs(model.BillingV2BackfillOptions{})
				require.NoError(t, err)
				require.Zero(t, backfilled.Failed)
				require.EqualValues(t, 5, backfilled.LedgerCreated)
				var old model.BillingUsageItem
				require.NoError(t, logDB.Where("log_id = ?", work.Log.Id).Take(&old).Error)
				require.Equal(t, model.BillingSourceWallet, old.BillingSource)
			}
			issued, _, err := model.GenerateMonthlyBillingStatement(issue.UserID, month)
			require.NoError(t, err)
			issued, err = model.ConfirmBillingStatement(issued.StatementNo, issue.UserID, issued.Revision, "customer")
			require.NoError(t, err)
			for range 2 {
				require.NoError(t, service.RetryTaskSubmissionAccounting(t.Context(), 100))
			}
			issue = submissionByRequest(t, db, issue.RequestID)
			require.Equal(t, model.TaskChargeSettled, issue.Status)
			require.NoError(t, db.First(sub, sub.Id).Error)
			require.EqualValues(t, 500, sub.AmountUsed)
			var user model.User
			require.NoError(t, db.First(&user, issue.UserID).Error)
			require.Equal(t, 10000000, user.Quota)
			require.Equal(t, 500, user.UsedQuota)
			require.Equal(t, 1, user.RequestCount)
			var stored model.Log
			require.NoError(t, logDB.First(&stored, work.Log.Id).Error)
			var items []model.BillingUsageItem
			require.Eventually(t, func() bool {
				return logDB.Where("log_id = ?", stored.Id).Find(&items).RowsAffected == 1
			}, 2*time.Second, 10*time.Millisecond)
			require.Len(t, items, 1)
			item := items[0]
			require.Equal(t, model.BillingSourceSubscription, item.BillingSource)
			require.EqualValues(t, 500, item.SettlementAmount)
			if tc.alreadyProjected {
				var entries []model.AccountLedgerEntry
				require.NoError(t, logDB.Where("user_id = ?", issue.UserID).Order("id").Find(&entries).Error)
				require.Len(t, entries, 5)
				for i, want := range []struct {
					source        string
					before, after int64
				}{
					{"wallet", 0, 2000}, {"subscription", 0, -100}, {"subscription", -100, -600},
					{"wallet", 2000, 1980}, {"subscription", -600, -595},
				} {
					require.Equal(t, want.source, entries[i].AccountType)
					require.Equal(t, want.before, entries[i].BalanceBefore)
					require.Equal(t, want.after, entries[i].BalanceAfter)
				}
			}
			checkStatement := func() {
				t.Helper()
				detail, err := model.GetBillingStatementByNo(issued.StatementNo, issued.UserId)
				require.NoError(t, err)
				require.Equal(t, issued.Revision+1, detail.Revision)
				require.Equal(t, issued.Revision, detail.ConfirmedRevision)
				require.Equal(t, model.BillingStatementConfirmationPending, detail.ConfirmationStatus)
				require.Equal(t, issued.SettlementAmount, detail.SettlementAmount)
				require.Equal(t, issued.RequestCount, detail.RequestCount)
				lines, err := model.GetBillingStatementSummaries(issued.StatementNo)
				require.NoError(t, err)
				bySource := map[string]int64{}
				for _, line := range lines {
					bySource[line.BillingSource] += line.SettlementAmount
				}
				expected := map[string]int64{model.BillingSourceSubscription: 500}
				if tc.alreadyProjected {
					expected[model.BillingSourceWallet] = 20
					expected[model.BillingSourceSubscription] += 100 - 5
				}
				require.Equal(t, expected, bySource)
			}
			checkStatement()
			_, err = model.ConfirmBillingStatement(issued.StatementNo, issued.UserId, issued.Revision, "customer")
			require.ErrorIs(t, err, model.ErrBillingStatementRevisionChanged)
			_, _, err = model.GenerateMonthlyBillingStatement(issue.UserID, month)
			require.NoError(t, err)
			checkStatement()
			for _, other := range []string{stored.Other, item.PriceSnapshot} {
				require.Equal(t, model.BillingSourceSubscription, gjson.Get(other, "billing_source").String())
				require.Equal(t, strconv.Itoa(sub.Id), gjson.Get(other, "subscription_id").Raw)
				require.Equal(t, "9007199254740993", gjson.Get(other, "remote_counter").Raw)
				require.False(t, gjson.Get(other, "frozen").Exists())
			}
		})
	}
}
