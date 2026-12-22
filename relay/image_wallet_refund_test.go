package relay

import (
	"errors"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	kit "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"testing"
)

func TestLocalImageRefundRetry(t *testing.T) {
	for _, table := range []string{"users", "tokens", "normal"} {
		t.Run(table, func(t *testing.T) {
			c, info := setupImageReservationAccounts(t, false, false)
			common.BatchUpdateEnabled = true
			info.IsAsyncImageRequest = true
			require.Nil(t, service.PreConsumeBilling(c, 10000, info))
			task, apiErr := insertLocalImageAsyncTask(info, []byte("{}"))
			require.Nil(t, apiErr)
			task.Status = model.TaskStatusInProgress
			won, err := task.UpdateWithStatus(model.TaskStatusSubmitted)
			require.NoError(t, err)
			require.True(t, won)
			prev, timeout := constant.TaskQueryLimit, constant.TaskTimeoutMinutes
			constant.TaskQueryLimit, constant.TaskTimeoutMinutes = 100, 1440
			t.Cleanup(func() { constant.TaskQueryLimit, constant.TaskTimeoutMinutes = prev, timeout })
			db := model.DB
			require.NoError(t, db.AutoMigrate(&model.AccountLedgerEntry{}, &model.BillingStatementEvent{}))
			down := true
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("local:outage", func(q *gorm.DB) {
				if down && q.Statement.Table == table {
					q.AddError(errors.New("account temporarily unavailable"))
				}
			}))
			check := func(want int) {
				var u model.User
				var k model.Token
				require.NoError(t, db.First(&u, 721).Error)
				require.NoError(t, db.First(&k, 722).Error)
				require.Equal(t, want, u.Quota)
				require.Equal(t, want, k.RemainQuota)
			}
			stale := *task
			failure := newImageSubmitUncertainError(errors.New("provider error"), kit.ErrorCodeBadResponse, 502)
			finishLocalImageAsyncTask(c, info, task, nil, failure)
			if table != "normal" {
				check(90000)
				require.NotNil(t, task.PrivateData.PendingImageSettlement)
			}
			down = false
			for range 2 {
				_, err := service.RunTaskPollingOnceWithError(t.Context(), nil)
				require.NoError(t, err)
			}
			finishLocalImageAsyncTask(c, info, &stale, nil, failure)
			info.Billing.Refund(c)
			check(100000)
			var final model.Task
			require.NoError(t, db.First(&final, task.ID).Error)
			require.EqualValues(t, model.TaskStatusFailure, final.Status)
			require.Nil(t, final.PrivateData.PendingImageSettlement)
			require.Zero(t, final.Quota)
			var n int64
			require.NoError(t, db.Model(&model.Log{}).Where("type = ?", model.LogTypeRefund).Count(&n).Error)
			require.EqualValues(t, 1, n)
		})
	}
}
