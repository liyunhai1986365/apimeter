package service

import (
	"errors"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaytypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestRelayRetryFunding(t *testing.T) {
	const userID, tokenID, subscriptionID, planID = 9211, 9212, 9213, 9214
	const balance, initialReserve, largerReserve, actual = 1000, 100, 180, 125
	platform, personal := model.ChannelScopePlatform, model.ChannelScopeUserOwned
	for _, tokenSource := range []string{"", BillingSourceSubscription} {
		fundingSource := BillingSourceWallet
		if tokenSource == BillingSourceSubscription {
			fundingSource = BillingSourceSubscription
		}
		for _, route := range []struct {
			name   string
			scopes []string
		}{
			{"returns_to_platform", []string{platform, personal, platform}},
			{"ends_on_personal", []string{platform, personal}},
			{"starts_on_personal", []string{personal, platform}},
		} {
			t.Run(fundingSource+"/"+route.name, func(t *testing.T) {
				truncate(t)
				seedUser(t, userID, balance)
				token := model.Token{Id: tokenID, UserId: userID, Key: "retry-funding", Status: common.TokenStatusEnabled, RemainQuota: balance, BillingSource: tokenSource}
				if tokenSource == BillingSourceSubscription {
					plan := model.SubscriptionPlan{Id: planID, Title: "retry funding", DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1, TotalAmount: balance}
					require.NoError(t, model.DB.Create(&plan).Error)
					seedSubscription(t, subscriptionID, userID, balance, 0)
					require.NoError(t, model.DB.Model(&model.UserSubscription{}).Where("id = ?", subscriptionID).Update("plan_id", planID).Error)
					token.UserSubscriptionId, token.SubscriptionPlanId = subscriptionID, planID
				}
				require.NoError(t, model.DB.Create(&token).Error)

				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
				common.SetContextKey(c, constant.ContextKeyTokenBillingSource, tokenSource)
				info := &relaycommon.RelayInfo{
					RequestId: "retry-" + fundingSource + "-" + route.name,
					UserId:    userID, TokenId: tokenID, TokenKey: token.Key, ForcePreConsume: true,
					TokenUserSubscriptionId: token.UserSubscriptionId, TokenSubscriptionPlanId: token.SubscriptionPlanId,
					OriginModelName: "retry-model",
				}
				checkBalance := func(charged int) {
					t.Helper()
					require.Equal(t, balance-charged, getTokenRemainQuota(t, tokenID))
					require.Equal(t, charged, getTokenUsedQuota(t, tokenID))
					if tokenSource == BillingSourceSubscription {
						require.Equal(t, balance, getUserQuota(t, userID))
						require.Equal(t, int64(charged), getSubscriptionUsed(t, subscriptionID))
					} else {
						require.Equal(t, balance-charged, getUserQuota(t, userID))
					}
				}
				var funding RetryFunding
				var platformBilling relaycommon.BillingSettler
				reserved := 0
				for i, scope := range route.scopes {
					ch := &model.Channel{Scope: scope}
					SetChannelBillingSource(c, ch)
					SetChannelBillingSource(c, ch) // A repeated selection must retain the original token funding.
					if i == 0 {
						info.BillingSource = common.GetContextKeyString(c, constant.ContextKeyTokenBillingSource)
					}
					funding.Select(c, info)
					info.PriceData.QuotaToPreConsume = initialReserve
					require.Nil(t, PrepareBillingForSelectedGroup(c, info))
					if scope == personal {
						require.Equal(t, BillingSourceUserOwnedProvider, info.BillingSource)
						require.Zero(t, info.SubscriptionId)
						require.Zero(t, info.Billing.GetPreConsumedQuota())
					} else {
						require.Equal(t, tokenSource, common.GetContextKeyString(c, constant.ContextKeyTokenBillingSource))
						require.Equal(t, fundingSource, info.BillingSource)
						require.Equal(t, token.UserSubscriptionId, info.SubscriptionId)
						if platformBilling != nil {
							require.Same(t, platformBilling, info.Billing)
							require.Equal(t, largerReserve, info.FinalPreConsumedQuota)
						} else {
							platformBilling = info.Billing
							checkBalance(initialReserve)
						}
						info.PriceData.QuotaToPreConsume = largerReserve
						require.Nil(t, PrepareBillingForSelectedGroup(c, info))
						reserved = largerReserve
					}
					checkBalance(reserved)
				}
				require.NoError(t, info.Billing.Settle(actual))
				require.NoError(t, info.Billing.Settle(actual))
				funding.ReleaseUnused(c)
				funding.ReleaseUnused(c)
				finalCharge := actual
				endedOnPersonal := route.scopes[len(route.scopes)-1] == personal
				if endedOnPersonal {
					finalCharge = 0
				}
				checkBalance(finalCharge)

				var receipts []model.SubscriptionPreConsumeRecord
				require.NoError(t, model.DB.Where("request_id = ?", info.RequestId).Find(&receipts).Error)
				if tokenSource == BillingSourceSubscription {
					require.Len(t, receipts, 1)
					require.Equal(t, subscriptionID, receipts[0].UserSubscriptionId)
					require.Equal(t, int64(initialReserve), receipts[0].PreConsumed)
					if endedOnPersonal {
						require.Equal(t, "refunded", receipts[0].Status)
					} else {
						require.Len(t, receipts[0].Status, 32)
						encoded, found := strings.CutPrefix(receipts[0].Status, "settled/")
						require.True(t, found)
						amount, nonce, found := strings.Cut(encoded, ".")
						require.True(t, found)
						charged, err := strconv.ParseInt(amount, 36, 64)
						require.NoError(t, err)
						require.EqualValues(t, actual, charged)
						require.Regexp(t, "^[A-Z2-7]+$", nonce)
					}
				} else {
					require.Empty(t, receipts)
				}
			})
		}
	}
}

func TestUserOwnedRelayUsagePreservesEstimate(t *testing.T) {
	for _, format := range []string{"text", "audio"} {
		t.Run(format, func(t *testing.T) {
			resetQuotaAgentTables(t)
			info := newRealtimeAgentRelayInfo()
			seedRealtimeBillingUserAndToken(t, info.TokenKey)
			info.BillingSource = BillingSourceUserOwnedProvider
			info.StartTime = time.Now()
			info.AgentBillingSnapshot = &types.AgentBillingSnapshot{
				AgentID: 3, BaseGroupRatio: 1, ChargedGroupRatio: 2,
			}
			info.PriceData = types.PriceData{
				ModelRatio: 1, CompletionRatio: 1, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 2},
			}
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			require.Nil(t, PreConsumeBilling(ctx, 200, info))
			usage := &dto.Usage{PromptTokens: 100, TotalTokens: 100}
			usage.PromptTokensDetails.TextTokens = 100
			if format == "text" {
				PostTextConsumeQuota(ctx, info, usage, nil)
			} else {
				PostAudioConsumeQuota(ctx, info, usage, "")
			}
			var log model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).First(&log).Error)
			other, err := common.StrToMap(log.Other)
			require.NoError(t, err)
			require.Equal(t, BillingSourceUserOwnedProvider, other["billing_source"])
			require.NotContains(t, other, "agent_profit_quota")
			require.Equal(t, float64(0), other["profit_quota"])
			require.Equal(t, 200, log.Quota)
			stats, err := model.GetUserOwnedProviderStats(info.UserId, []int{info.ChannelId})
			require.NoError(t, err)
			require.Equal(t, model.UserOwnedProviderStats{ChannelId: info.ChannelId, RequestCount: 1, PromptTokens: 100, Quota: 200}, stats[info.ChannelId])
			totals, err := model.SumUsedQuotaByUser(info.UserId, model.LogTypeConsume, 0, 0, "", "", 0, "", "", nil)
			require.NoError(t, err)
			require.Zero(t, totals.Quota)
			require.Zero(t, totals.ProfitQuota)
			profit, err := model.SumModelProfitStats(model.LogTypeConsume, 0, 0, "", "", "", 0, "")
			require.NoError(t, err)
			require.Equal(t, []model.ModelProfitStat{{ModelName: info.OriginModelName, RequestCount: 1}}, profit.Items)
			history, err := model.GetQuotaDatesFromLogs(0, 0, "", "", "", info.UserId, nil)
			require.NoError(t, err)
			require.Len(t, history, 1)
			require.Zero(t, history[0].Quota)
			require.Equal(t, 100, history[0].TokenUsed)
			subStats, err := model.GetSubscriptionKeyUsageStats(info.UserId, info.TokenId, 1, time.Now())
			require.NoError(t, err)
			require.Zero(t, subStats.TotalQuota)
			require.Equal(t, 1, subStats.TotalRequests)
			var ledgerCount int64
			require.NoError(t, model.DB.Model(&model.AgentLedger{}).Count(&ledgerCount).Error)
			require.Zero(t, ledgerCount)
			used, requests := getUserUsageAccounting(t, info.UserId)
			require.Zero(t, used)
			require.Equal(t, 1, requests)
			require.Equal(t, 10000, getUserQuota(t, info.UserId))
			require.Equal(t, 10000, getTokenRemainQuota(t, info.TokenId))
			require.Zero(t, getTokenUsedQuota(t, info.TokenId))
		})
	}
}

func TestUserOwnedRelayViolationFee(t *testing.T) {
	resetQuotaAgentTables(t)
	info := newRealtimeAgentRelayInfo()
	seedRealtimeBillingUserAndToken(t, info.TokenKey)
	info.BillingSource = BillingSourceUserOwnedProvider
	info.PriceData.GroupRatioInfo.GroupRatio = 1
	cfg := model_setting.GetGrokSettings()
	before := *cfg
	t.Cleanup(func() { *cfg = before })
	cfg.ViolationDeductionAmount, cfg.ViolationDeductionEnabled = 0.001, true
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	err := relaytypes.NewErrorWithStatusCode(errors.New(CSAMViolationMarker), relaytypes.ErrorCodeBadResponse, 400)
	require.False(t, ChargeViolationFeeIfNeeded(ctx, info, NormalizeViolationFeeError(err)))
	require.Equal(t, 10000, getUserQuota(t, info.UserId))
	require.Equal(t, 10000, getTokenRemainQuota(t, info.TokenId))
	var fees int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("type = ?", model.LogTypeConsume).Count(&fees).Error)
	require.Zero(t, fees)
}
