package relay

import (
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestImageWalletHandoff(t *testing.T) {
	for _, batch := range []bool{false, true} {
		for _, local := range []bool{true, false} {
			t.Run(fmt.Sprintf("batch=%t/local=%t", batch, local), func(t *testing.T) {
				c, info := setupImageReservationAccounts(t, false, false)
				common.BatchUpdateEnabled = batch
				info.IsAsyncImageRequest, info.WalletUsageRequest, info.TrackSyncDispatch = true, true, true
				require.Nil(t, service.PreConsumeBilling(c, 10000, info))
				require.NoError(t, service.BeginSyncDispatch(info, 723))
				receipt, err := model.GetTaskSubmission(model.DB, info.RequestId)
				require.NoError(t, err)
				require.Equal(t, model.WalletUsageInFlight, receipt.Status)
				require.Equal(t, 10000, receipt.TokenQuota)
				if local {
					_, apiErr := insertLocalImageAsyncTask(info, []byte("{}"))
					require.Nil(t, apiErr)
				} else {
					require.Nil(t, insertImageAsyncTask(info, "image-wallet-transfer", []byte("{}")))
				}
				receipt, err = model.GetTaskSubmission(model.DB, info.RequestId)
				require.NoError(t, err)
				require.Equal(t, model.TaskChargeSettled, receipt.Status)
				var task model.Task
				require.NoError(t, model.DB.First(&task, receipt.ImageTaskRowID).Error)
				require.Equal(t, 10000, task.Quota)
				require.Error(t, task.InsertWithWalletReservation(info.RequestId, false))
				require.NoError(t, info.Billing.RefundNow(c))
				var u model.User
				var k model.Token
				require.NoError(t, model.DB.First(&u, 721).Error)
				require.NoError(t, model.DB.First(&k, 722).Error)
				require.Equal(t, 90000, u.Quota)
				require.Equal(t, u.Quota, k.RemainQuota)
			})
		}
	}
}

func TestAcceptedImageInsertFailureDoesNotRefund(t *testing.T) {
	c, info := setupImageReservationAccounts(t, false, false)
	info.IsAsyncImageRequest = true
	require.Nil(t, service.PreConsumeBilling(c, 10000, info))
	require.NoError(t, model.DB.Callback().Create().Before("gorm:create").Register("image:fail-insert", func(tx *gorm.DB) {
		if tx.Statement.Table == "tasks" {
			tx.AddError(fmt.Errorf("image insert unavailable"))
		}
	}))
	require.NotNil(t, insertImageAsyncTask(info, "paid-upstream", []byte("{}")))
	require.NoError(t, info.Billing.RefundNow(c))
	held, err := model.GetTaskSubmission(model.DB, info.RequestId)
	require.NoError(t, err)
	require.Equal(t, model.TaskPersistenceFailed, held.Status)
	require.Equal(t, "paid-upstream", held.UpstreamTaskID)
	require.Equal(t, 10000, held.ReservedQuota)
	var u model.User
	require.NoError(t, model.DB.First(&u, 721).Error)
	require.Equal(t, 90000, u.Quota)
}
