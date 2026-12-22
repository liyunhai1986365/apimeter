package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/gemini"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	kittypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/alicebob/miniredis/v2"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// The client sees the same error whether the database committed or rolled back.
// Execute the real transaction outcome so the subsequent task reload is authoritative.
type imageCommitReplyLoss struct {
	gorm.ConnPool
	committed bool
}

func (p *imageCommitReplyLoss) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	var tx gorm.ConnPool
	var err error
	if pool, ok := p.ConnPool.(gorm.ConnPoolBeginner); ok {
		tx, err = pool.BeginTx(ctx, opts)
	} else {
		tx, err = p.ConnPool.(gorm.TxBeginner).BeginTx(ctx, opts)
	}
	if err != nil {
		return nil, err
	}
	return &imageUnconfirmedTx{Tx: tx.(gorm.Tx), committed: p.committed}, nil
}

type imageUnconfirmedTx struct {
	gorm.Tx
	committed bool
}

func (tx *imageUnconfirmedTx) Commit() error {
	var err error
	if tx.committed {
		err = tx.Tx.Commit()
	} else {
		err = tx.Tx.Rollback()
	}
	if err != nil {
		return err
	}
	return errors.New("commit reply lost")
}

func TestImageReservationRefundAfterCommitReplyLoss(t *testing.T) {
	for _, subscription := range []bool{false, true} {
		for _, committed := range []bool{false, true} {
			t.Run(fmt.Sprintf("subscription=%t/committed=%t", subscription, committed), func(t *testing.T) {
				c, info, task := setupImageReservationRace(t, subscription)
				waitForRelayTaskTestWorkers(t)
				server := miniredis.RunT(t)
				oldRedis := common.RDB
				client := redis.NewClient(&redis.Options{Addr: server.Addr()})
				common.RDB, common.RedisEnabled = client, true
				t.Cleanup(func() {
					waitForRelayTaskTestWorkers(t)
					common.RDB, common.RedisEnabled = oldRedis, false
					_ = client.Close()
				})
				_, err := model.GetUserCache(info.UserId)
				require.NoError(t, err)
				_, err = model.GetTokenByKey(info.TokenKey, true)
				require.NoError(t, err)

				apiErr := func() *kittypes.NewAPIError {
					original := model.DB.Statement.ConnPool
					model.DB.Statement.ConnPool = &imageCommitReplyLoss{ConnPool: original, committed: committed}
					defer func() { model.DB.Statement.ConnPool = original }()
					return prepareOutboundImageCount(c, info, &dto.ImageRequest{}, &gemini.Adaptor{}, []byte(`{"instances":[{}],"parameters":{"sampleCount":3}}`))
				}()
				require.NotNil(t, apiErr)
				require.ErrorContains(t, apiErr, "commit reply lost")
				require.Equal(t, 10000, info.Billing.GetPreConsumedQuota())

				var saved model.Task
				require.NoError(t, model.DB.First(&saved, task.ID).Error)
				wantReserved := 10000
				if committed {
					wantReserved = 30000
				}
				require.Equal(t, wantReserved, saved.Quota)
				stale := saved
				finishLocalImageAsyncTask(c, info, &saved, nil, apiErr)
				finishLocalImageAsyncTask(c, info, &stale, nil, apiErr)
				info.Billing.Refund(c)
				waitForRelayTaskTestWorkers(t)

				require.NoError(t, model.DB.First(&saved, task.ID).Error)
				require.Equal(t, model.TaskStatus(model.TaskStatusFailure), saved.Status)
				var user model.User
				var token model.Token
				require.NoError(t, model.DB.First(&user, 721).Error)
				require.NoError(t, model.DB.First(&token, 722).Error)
				require.Equal(t, 100000, user.Quota)
				require.Equal(t, 100000, token.RemainQuota)
				require.Zero(t, token.UsedQuota)
				cachedWallet, err := model.GetUserQuota(info.UserId, false)
				require.NoError(t, err)
				cachedToken, err := model.GetTokenByKey(info.TokenKey, false)
				require.NoError(t, err)
				require.Equal(t, user.Quota, cachedWallet)
				require.Equal(t, token.RemainQuota, cachedToken.RemainQuota)
				if subscription {
					var sub model.UserSubscription
					var record model.SubscriptionPreConsumeRecord
					require.NoError(t, model.DB.First(&sub, 725).Error)
					require.Zero(t, sub.AmountUsed)
					require.NoError(t, model.DB.Where("request_id = ?", info.RequestId).First(&record).Error)
					require.Equal(t, "refunded", record.Status)
				}
			})
		}
	}
}

// Interleave the timeout immediately before the atomic reservation handoff.
// No sleeps or scheduler timing are needed to exercise either CAS winner.
type imageReservationInterleave struct {
	relaycommon.BillingSettler
	beforeReserve func()
	commitErr     error
}

func (s *imageReservationInterleave) ReserveWithCommit(quota int, commit func(*gorm.DB, int) error) error {
	if s.beforeReserve != nil {
		s.beforeReserve()
	}
	return s.BillingSettler.ReserveWithCommit(quota, func(tx *gorm.DB, actual int) error {
		if s.commitErr != nil {
			return s.commitErr
		}
		return commit(tx, actual)
	})
}

func setupImageReservationSession(t *testing.T, subscription, dedicated bool) (*gin.Context, *relaycommon.RelayInfo) {
	t.Helper()
	c, info := setupImageReservationAccounts(t, subscription, dedicated)
	if common.RedisEnabled {
		_, err := model.GetTokenByKey(info.TokenKey, false)
		require.NoError(t, err)
	}
	require.Nil(t, service.PreConsumeBilling(c, 10000, info))
	return c, info
}

func setupImageReservationAccounts(t *testing.T, subscription, dedicated bool) (*gin.Context, *relaycommon.RelayInfo) {
	t.Helper()
	setupImageTaskTestDB(t)
	// Quota helpers also enqueue cache updates. Drain them before restoring
	// global DB/Redis state, including when an assertion fails mid-test.
	t.Cleanup(func() {
		require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, time.Second, time.Millisecond)
	})
	model.InitColForTest()
	oldBatch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = false
	t.Cleanup(func() { common.BatchUpdateEnabled = oldBatch })
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Log{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}))
	require.NoError(t, model.DB.Create(&model.User{Id: 721, Username: "reservation-race", Quota: 100000, Status: common.UserStatusEnabled}).Error)
	require.NoError(t, model.DB.Create(&model.Token{Id: 722, UserId: 721, Key: "reservation-race-token", Status: common.TokenStatusEnabled, RemainQuota: 100000}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 723, Type: constant.ChannelTypeGemini, Name: "race", Key: "dummy"}).Error)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/images/generations", nil)
	info := &relaycommon.RelayInfo{
		RequestId: "image-reservation-race", UserId: 721, TokenId: 722, TokenKey: "reservation-race-token", ForcePreConsume: true,
		ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 723, ChannelType: constant.ChannelTypeGemini},
		PriceData:   types.PriceData{UsePrice: true, ModelPrice: .02, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}, OtherRatios: map[string]float64{"n": 1}},
	}
	if subscription {
		require.NoError(t, model.DB.Create(&model.SubscriptionPlan{Id: 724, Title: "image plan", TotalAmount: 100000, Enabled: true}).Error)
		require.NoError(t, model.DB.Create(&model.UserSubscription{Id: 725, UserId: 721, PlanId: 724, AmountTotal: 100000, Status: "active", StartTime: time.Now().Unix() - 60, EndTime: time.Now().Unix() + 3600}).Error)
		info.BillingSource = service.BillingSourceSubscription
		info.TokenUserSubscriptionId = 725
		if dedicated {
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", info.TokenId).Updates(map[string]any{
				"billing_source": info.BillingSource, "user_subscription_id": 725, "subscription_plan_id": 724,
			}).Error)
			require.NoError(t, model.DB.Model(&model.UserSubscription{}).Where("id = ?", 725).UpdateColumn("token_id", info.TokenId).Error)
		}
	}
	return c, info
}

func setupImageReservationRace(t *testing.T, subscription bool) (*gin.Context, *relaycommon.RelayInfo, *model.Task) {
	t.Helper()
	c, info := setupImageReservationSession(t, subscription, false)
	task, apiErr := insertLocalImageAsyncTask(info, []byte(`{"n":1}`))
	require.Nil(t, apiErr)
	// startLocalImageAsyncTask gives the worker a separate pricing map.
	info.PriceData.OtherRatios = cloneImageAsyncRatios(info.PriceData.OtherRatios)
	task.Status = model.TaskStatusInProgress
	won, err := task.UpdateWithStatus(model.TaskStatusSubmitted)
	require.NoError(t, err)
	require.True(t, won)
	c.Set(localImageAsyncWorkerKey, true)
	c.Set(localImageAsyncTaskKey, task)
	return c, info, task
}

func TestAsyncImageAcceptedAfterSubscriptionReset(t *testing.T) {
	for _, mode := range []string{"native", "local", "rejected"} {
		for _, dedicated := range []bool{false, true} {
			for _, topUp := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/dedicated=%t/top_up=%t", mode, dedicated, topUp), func(t *testing.T) {
					c, info := setupImageReservationSession(t, true, dedicated)
					info.IsAsyncImageRequest = true
					info.RelayMode = relayconstant.RelayModeImagesGenerations
					db := model.DB
					var sub model.UserSubscription
					var plan model.SubscriptionPlan
					require.NoError(t, db.First(&sub, info.SubscriptionId).Error)
					require.NoError(t, db.First(&plan, sub.PlanId).Error)
					require.EqualValues(t, 10000, sub.AmountUsed)
					// The upstream acknowledges after the subscription cycle changes.
					require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
						if err := tx.Model(&sub).UpdateColumn("last_reset_time", common.GetTimestamp()).Error; err != nil {
							return err
						}
						return model.RefreshSubscriptionTokenQuotaTx(tx, &sub, &plan)
					}))
					require.NoError(t, model.PostConsumeUserSubscriptionDelta(sub.Id, 300))
					if dedicated {
						reserved, err := model.TryReserveTokenQuota(info.TokenId, info.TokenKey, 300, false)
						require.NoError(t, err)
						require.True(t, reserved)
					}
					if topUp {
						require.NoError(t, info.Billing.Reserve(12000))
					}
					if mode == "rejected" {
						require.NoError(t, info.Billing.RefundNow(c))
						require.NoError(t, info.Billing.RefundNow(c))
					} else {
						var task *model.Task
						if mode == "local" {
							var apiErr *kittypes.NewAPIError
							task, apiErr = insertLocalImageAsyncTask(info, []byte(`{"n":1}`))
							require.Nil(t, apiErr)
						} else {
							require.Nil(t, recordImageAsyncSubmitResponse(info, []byte(`{"id":"7154f43c-7765-4e77-d51e-0db4eee107b0"}`)))
							var found bool
							var err error
							task, found, err = model.GetByTaskId(info.UserId, "7154f43c-7765-4e77-d51e-0db4eee107b0")
							require.NoError(t, err)
							require.True(t, found)
						}
						require.NoError(t, db.First(task, task.ID).Error)
						if mode == "local" {
							failure := newImageSubmitUncertainError(errors.New("image failed"), kittypes.ErrorCodeBadResponse, 502)
							finishLocalImageAsyncTask(c, info, task, nil, failure)
							require.NoError(t, info.Billing.RefundNow(c))
						} else {
							task.Status = model.TaskStatusFailure
							won, err := service.PersistPolledTask(t.Context(), task, model.TaskStatusSubmitted)
							require.NoError(t, err)
							require.True(t, won)
						}
						require.NoError(t, db.First(task, task.ID).Error)
						require.Equal(t, model.TaskStatus(model.TaskStatusFailure), task.Status)
						require.Zero(t, task.Quota)
					}
					require.NoError(t, db.First(&sub, sub.Id).Error)
					require.EqualValues(t, 300, sub.AmountUsed)
					var token model.Token
					require.NoError(t, db.First(&token, info.TokenId).Error)
					wantRemain := 100000
					if dedicated {
						wantRemain -= 300
					}
					require.Equal(t, wantRemain, token.RemainQuota)
					if common.RedisEnabled {
						cached, err := model.GetTokenByKey(info.TokenKey, false)
						require.NoError(t, err)
						require.Equal(t, token.RemainQuota, cached.RemainQuota)
						require.Equal(t, token.UsedQuota, cached.UsedQuota)
					}
				})
			}
		}
	}
}

func TestImagenLocalAsyncReservationTimeoutRace(t *testing.T) {
	for _, subscription := range []bool{false, true} {
		for _, order := range []string{"reservation_first", "timeout_before_reserve", "timeout_refund_after_handoff_rejected", "save_error"} {
			t.Run(fmt.Sprintf("subscription=%v/%s", subscription, order), func(t *testing.T) {
				c, info, task := setupImageReservationRace(t, subscription)
				var timeoutSnapshot model.Task
				require.NoError(t, model.DB.First(&timeoutSnapshot, task.ID).Error)
				initialVersion := task.ImageBase64Version
				timeout := func(refund bool) {
					timeoutSnapshot.Status = model.TaskStatusFailure
					timeoutSnapshot.FailReason = "timeout"
					won, err := timeoutSnapshot.UpdateWithStatus(model.TaskStatusInProgress)
					require.NoError(t, err)
					require.True(t, won)
					if refund {
						require.True(t, service.RefundTaskQuota(context.Background(), &timeoutSnapshot, "timeout"))
					}
				}
				switch order {
				case "timeout_before_reserve":
					timeout(true)
				case "timeout_refund_after_handoff_rejected":
					info.Billing = &imageReservationInterleave{BillingSettler: info.Billing, beforeReserve: func() { timeout(false) }}
				case "save_error":
					info.Billing = &imageReservationInterleave{BillingSettler: info.Billing, commitErr: errors.New("task database unavailable")}
				}
				apiErr := prepareOutboundImageCount(c, info, &dto.ImageRequest{}, &gemini.Adaptor{}, []byte(`{"instances":[{}],"parameters":{"sampleCount":3}}`))
				if order == "reservation_first" {
					require.Nil(t, apiErr)
					require.Equal(t, 30000, task.Quota)
					require.Greater(t, task.ImageBase64Version, initialVersion)
					// The scanner's old snapshot must lose, even with unchanged status.
					timeoutSnapshot.Status = model.TaskStatusFailure
					won, err := timeoutSnapshot.UpdateWithStatus(model.TaskStatusInProgress)
					require.NoError(t, err)
					require.False(t, won)
					require.Equal(t, initialVersion, timeoutSnapshot.ImageBase64Version)
					require.NoError(t, model.DB.First(&timeoutSnapshot, task.ID).Error)
					require.Equal(t, 30000, timeoutSnapshot.Quota)
					timeout(true)
				} else {
					require.NotNil(t, apiErr)
					require.True(t, kittypes.IsSkipRetryError(apiErr))
					require.Equal(t, 10000, info.Billing.GetPreConsumedQuota(), "failed handoff leaves the initial reservation unchanged")
					require.Equal(t, 10000, info.FinalPreConsumedQuota)
					require.Equal(t, 10000, task.Quota, "failed save must not mutate the worker snapshot")
					require.Equal(t, float64(1), task.PrivateData.BillingContext.OtherRatios["n"])
					if subscription {
						require.EqualValues(t, 10000, info.SubscriptionPreConsumed)
					}
					if order == "timeout_refund_after_handoff_rejected" {
						require.True(t, service.RefundTaskQuota(context.Background(), &timeoutSnapshot, "timeout"))
					}
				}
				var reloaded model.Task
				require.NoError(t, model.DB.First(&reloaded, task.ID).Error)
				finishLocalImageAsyncTask(c, info, &reloaded, nil, kittypes.NewError(errors.New("request stopped"), kittypes.ErrorCodeBadResponse))
				require.Eventually(t, func() bool {
					var user model.User
					var token model.Token
					if model.DB.First(&user, 721).Error != nil || model.DB.First(&token, 722).Error != nil || user.Quota != 100000 || token.RemainQuota != 100000 {
						return false
					}
					if subscription {
						var sub model.UserSubscription
						return model.DB.First(&sub, 725).Error == nil && sub.AmountUsed == 0
					}
					return true
				}, time.Second, time.Millisecond)
			})
		}
	}
}

func TestImagenReservationSameValueUpdateWithChangedRows(t *testing.T) {
	c, info, task := setupImageReservationRace(t, false)
	now := time.Now().Truncate(time.Second)
	model.DB.NowFunc = func() time.Time { return now }
	// Normalize every timestamp before simulating MySQL's changed-rows result.
	require.NoError(t, task.Update())
	version := task.ImageBase64Version
	cols, err := model.DB.Migrator().ColumnTypes(&model.Task{})
	require.NoError(t, err)
	var conditions []string
	for _, column := range cols {
		conditions = append(conditions, fmt.Sprintf(`NEW."%s" IS OLD."%s"`, column.Name(), column.Name()))
	}
	// SQLite normally returns matched rows. Ignore updates only if every
	// column is identical, matching default MySQL affected-row semantics.
	require.NoError(t, model.DB.Exec(`CREATE TRIGGER mysql_noop_rows BEFORE UPDATE ON tasks WHEN `+strings.Join(conditions, " AND ")+` BEGIN SELECT RAISE(IGNORE); END;`).Error)
	apiErr := prepareOutboundImageCount(c, info, &dto.ImageRequest{}, &gemini.Adaptor{}, []byte(`{"instances":[{}],"parameters":{"sampleCount":1}}`))
	require.Nil(t, apiErr)
	var saved model.Task
	require.NoError(t, model.DB.First(&saved, task.ID).Error)
	require.Equal(t, 10000, saved.Quota)
	require.Equal(t, version+1, saved.ImageBase64Version)
	require.Equal(t, model.TaskStatus(model.TaskStatusInProgress), saved.Status)
}

func TestSubscriptionRequestRefreshesBeforeTokenReservation(t *testing.T) {
	const price = 10000
	for _, tc := range []struct {
		name                      string
		dedicated                 bool
		oldBalance, nextAllowance int
		accepted                  bool
	}{
		{"spent_dedicated_key", true, 0, 100000, true},
		{"funded_dedicated_key", true, 60000, 100000, true},
		{"independent_key", false, 60000, 100000, true},
		{"insufficient_independent_key", false, 4000, 100000, false},
		{"insufficient_new_plan", true, 60000, 4000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := setupImageReservationAccounts(t, true, tc.dedicated)
			db := model.DB
			info.RequestId = common.NewRequestId()
			info.TokenKey = "request" + strings.ReplaceAll(common.GetUUID(), "-", "")
			now := model.GetDBTimestamp()
			previousReset := now - 3601
			require.NoError(t, db.Model(&model.SubscriptionPlan{}).Where("id = ?", 724).Updates(map[string]any{"quota_reset_period": model.SubscriptionResetCustom, "quota_reset_custom_seconds": 3600, "quota_reset_amount": tc.nextAllowance}).Error)
			require.NoError(t, db.Model(&model.UserSubscription{}).Where("id = ?", 725).UpdateColumns(map[string]any{"last_reset_time": previousReset, "next_reset_time": now - 1, "amount_used": 100000 - tc.oldBalance}).Error)
			require.NoError(t, db.Model(&model.Token{}).Where("id = ?", info.TokenId).Updates(map[string]any{"key": info.TokenKey, "remain_quota": tc.oldBalance, "used_quota": 100000 - tc.oldBalance}).Error)
			if common.RedisEnabled {
				cached, err := model.GetTokenByKey(info.TokenKey, false)
				require.NoError(t, err)
				require.Equal(t, tc.oldBalance, cached.RemainQuota)
			}
			for range 2 {
				// A replay enters with a fresh billing session and the original request ID.
				request := *info
				apiErr := service.PreConsumeBilling(c, price, &request)
				if tc.accepted {
					require.Nil(t, apiErr)
					require.Equal(t, price, request.Billing.GetPreConsumedQuota())
				} else {
					require.NotNil(t, apiErr)
				}
			}
			var sub model.UserSubscription
			var token model.Token
			var user model.User
			var receipts int64
			require.NoError(t, db.First(&sub, 725).Error)
			require.NoError(t, db.First(&token, info.TokenId).Error)
			require.NoError(t, db.First(&user, info.UserId).Error)
			require.NoError(t, db.Model(&model.SubscriptionPreConsumeRecord{}).Where("request_id = ?", info.RequestId).Count(&receipts).Error)
			require.Equal(t, 100000, user.Quota)
			if tc.accepted {
				require.Equal(t, now-1, sub.LastResetTime)
				require.EqualValues(t, price, sub.AmountUsed)
				require.EqualValues(t, 1, receipts)
				base, used := tc.oldBalance, 100000-tc.oldBalance
				if tc.dedicated {
					base, used = tc.nextAllowance, 0
				}
				require.Equal(t, base-price, token.RemainQuota)
				require.Equal(t, used+price, token.UsedQuota)
			} else {
				require.Equal(t, previousReset, sub.LastResetTime)
				require.EqualValues(t, 100000-tc.oldBalance, sub.AmountUsed)
				require.Zero(t, receipts)
				require.Equal(t, tc.oldBalance, token.RemainQuota)
				require.Equal(t, 100000-tc.oldBalance, token.UsedQuota)
				var allReceipts int64
				require.NoError(t, db.Model(&model.SubscriptionPreConsumeRecord{}).Count(&allReceipts).Error)
				require.Zero(t, allReceipts)
			}
			if common.RedisEnabled {
				cached, err := model.GetTokenByKey(info.TokenKey, false)
				require.NoError(t, err)
				require.Equal(t, token.RemainQuota, cached.RemainQuota)
				require.Equal(t, token.UsedQuota, cached.UsedQuota)
			}
		})
	}
}

func TestSubscriptionRequestSettlesAcrossReset(t *testing.T) {
	const initial, newRequest = 10000, 700
	for _, reset := range []string{"scheduled", "manual"} {
		for _, dedicated := range []bool{false, true} {
			for _, final := range []int{0, 6000, initial, 13000} {
				t.Run(fmt.Sprintf("%s/dedicated=%t/final=%d", reset, dedicated, final), func(t *testing.T) {
					c, info := setupImageReservationAccounts(t, true, dedicated)
					db := model.DB
					info.TokenKey = "settle" + strings.ReplaceAll(common.GetUUID(), "-", "")
					require.NoError(t, db.Model(&model.Token{}).Where("id = ?", info.TokenId).Update("key", info.TokenKey).Error)
					if common.RedisEnabled {
						_, err := model.GetTokenByKey(info.TokenKey, false)
						require.NoError(t, err)
					}
					reserve := func(requestID string, quota int) *relaycommon.RelayInfo {
						t.Helper()
						request := *info
						request.RequestId = requestID
						require.Nil(t, service.PreConsumeBilling(c, quota, &request))
						return &request
					}
					first := reserve(common.NewRequestId(), initial)
					replay := reserve(first.RequestId, initial)
					lateFailure := reserve(first.RequestId, initial)
					if reset == "manual" {
						_, err := model.AdminResetUserSubscriptionsByPlan(info.UserId, 724, false)
						require.NoError(t, err)
					} else {
						runReservationScheduledReset(t)
					}
					reserve(common.NewRequestId(), newRequest)
					// The second session replays a late response for the same receipt.
					for _, request := range []*relaycommon.RelayInfo{first, first, replay} {
						require.NoError(t, request.Billing.Settle(final))
						require.NoError(t, request.Billing.RefundNow(c))
					}
					require.NoError(t, lateFailure.Billing.RefundNow(c))
					currentUsed := newRequest + max(final-initial, 0)
					keyUsed := newRequest + final
					if dedicated && reset == "scheduled" {
						keyUsed = currentUsed
					}
					var sub model.UserSubscription
					var token model.Token
					var user model.User
					require.NoError(t, db.First(&sub, 725).Error)
					require.NoError(t, db.First(&token, info.TokenId).Error)
					require.NoError(t, db.First(&user, info.UserId).Error)
					require.EqualValues(t, currentUsed, sub.AmountUsed)
					require.Equal(t, keyUsed, token.UsedQuota)
					require.Equal(t, 100000-keyUsed, token.RemainQuota)
					require.Equal(t, 100000, user.Quota)
					if common.RedisEnabled {
						cached, err := model.GetTokenByKey(info.TokenKey, false)
						require.NoError(t, err)
						require.Equal(t, token.RemainQuota, cached.RemainQuota)
						require.Equal(t, token.UsedQuota, cached.UsedQuota)
					}
				})
			}
		}
	}
}

func runReservationScheduledReset(t *testing.T) {
	t.Helper()
	now := model.GetDBTimestamp()
	db := model.DB
	require.NoError(t, db.Model(&model.SubscriptionPlan{}).Where("id = ?", 724).Updates(map[string]any{
		"quota_reset_period": model.SubscriptionResetCustom, "quota_reset_custom_seconds": 3600,
	}).Error)
	model.InvalidateSubscriptionPlanCache(724)
	t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(724) })
	require.NoError(t, db.Model(&model.UserSubscription{}).Where("id = ?", 725).UpdateColumns(map[string]any{
		"last_reset_time": now - 3601, "next_reset_time": now - 1,
	}).Error)
	count, err := model.ResetDueSubscriptions(1)
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

func TestSubscriptionRequestTopUpAcrossReset(t *testing.T) {
	const initial, target, settled, other = 10000, 13000, 11600, 700
	for _, dedicated := range []bool{false, true} {
		for _, refund := range []bool{false, true} {
			t.Run(fmt.Sprintf("dedicated=%t/refund=%t", dedicated, refund), func(t *testing.T) {
				c, template := setupImageReservationAccounts(t, true, dedicated)
				db := model.DB
				template.TokenKey = "topup" + strings.ReplaceAll(common.GetUUID(), "-", "")
				require.NoError(t, db.Model(&model.Token{}).Where("id = ?", template.TokenId).Update("key", template.TokenKey).Error)
				if common.RedisEnabled {
					_, err := model.GetTokenByKey(template.TokenKey, false)
					require.NoError(t, err)
				}
				reserve := func(requestID string, quota int) *relaycommon.RelayInfo {
					t.Helper()
					info := *template
					info.RequestId = requestID
					require.Nil(t, service.PreConsumeBilling(c, quota, &info))
					return &info
				}
				check := func(planUsed, keyUsed int) {
					t.Helper()
					var sub model.UserSubscription
					var token model.Token
					var user model.User
					require.NoError(t, db.First(&sub, 725).Error)
					require.NoError(t, db.First(&token, template.TokenId).Error)
					require.NoError(t, db.First(&user, template.UserId).Error)
					require.EqualValues(t, planUsed, sub.AmountUsed)
					require.Equal(t, keyUsed, token.UsedQuota)
					require.Equal(t, 100000-keyUsed, token.RemainQuota)
					require.Equal(t, 100000, user.Quota)
					if common.RedisEnabled {
						cached, err := model.GetTokenByKey(template.TokenKey, false)
						require.NoError(t, err)
						require.Equal(t, token.UsedQuota, cached.UsedQuota)
						require.Equal(t, token.RemainQuota, cached.RemainQuota)
					}
				}
				first := reserve(common.NewRequestId(), initial)
				replay := reserve(first.RequestId, initial)
				stale := reserve(first.RequestId, initial)
				runReservationScheduledReset(t)
				reserve(common.NewRequestId(), other)
				if !dedicated {
					// The new plan has 99,300 available, the independent key 89,300.
					// Growing by 90,000 must roll back the funding debit as well.
					require.Error(t, first.Billing.Reserve(initial+90000))
					require.Equal(t, initial, first.Billing.GetPreConsumedQuota())
					check(other, initial+other)
				}

				// A reset can commit between two independent debits. Observe the
				// actual SQL transactions to rule out that interleaving deterministically.
				var subscriptionTx, tokenTx *sql.Tx
				const callback = "test:subscription_topup_tx"
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
					transaction, _ := tx.Statement.ConnPool.(*sql.Tx)
					switch tx.Statement.Table {
					case "user_subscriptions":
						subscriptionTx = transaction
					case "tokens":
						tokenTx = transaction
					}
				}))
				err := first.Billing.Reserve(target)
				require.NoError(t, db.Callback().Update().Remove(callback))
				require.NoError(t, err)
				require.NotNil(t, subscriptionTx)
				require.NotNil(t, tokenTx)
				if subscriptionTx != tokenTx {
					t.Error("subscription and token top-up used different SQL transactions")
				}
				require.NoError(t, replay.Billing.Reserve(target))
				keyBase := initial
				if dedicated {
					keyBase = 0
				}
				check(other+target-initial, other+keyBase+target-initial)
				if refund {
					require.NoError(t, stale.Billing.RefundNow(c))
					require.NoError(t, replay.Billing.RefundNow(c))
					require.NoError(t, first.Billing.RefundNow(c))
					check(other, other)
				} else {
					require.NoError(t, stale.Billing.Settle(settled))
					require.NoError(t, first.Billing.Settle(settled))
					require.NoError(t, replay.Billing.Settle(settled))
					require.NoError(t, replay.Billing.RefundNow(c))
					check(other+settled-initial, other+keyBase+settled-initial)
				}
			})
		}
	}
}
