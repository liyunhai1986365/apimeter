package service

import (
	"fmt"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

const (
	BillingSourceWallet            = "wallet"
	BillingSourceSubscription      = "subscription"
	BillingSourceUserOwnedProvider = "user_owned_provider"
)

// SetChannelBillingSource retains the authenticated token's funding choice
// while an ordered or recovery route temporarily uses a personal provider.
func SetChannelBillingSource(c *gin.Context, channel *model.Channel) {
	const original = "platform_token_billing_source"
	source := common.GetContextKeyString(c, constant.ContextKeyTokenBillingSource)
	if channel.Scope == model.ChannelScopeUserOwned {
		if source != BillingSourceUserOwnedProvider {
			c.Set(original, source)
			common.SetContextKey(c, constant.ContextKeyTokenBillingSource, BillingSourceUserOwnedProvider)
		}
	} else if source == BillingSourceUserOwnedProvider {
		common.SetContextKey(c, constant.ContextKeyTokenBillingSource, c.GetString(original))
	}
}

// RetryFunding retains a platform reservation while the same request tries a
// personal provider. Returning to the platform must reuse its subscription
// pre-consume record, whose idempotency key is the gateway request ID.
type RetryFunding struct {
	platform *BillingSession
}

func (r *RetryFunding) Select(c *gin.Context, info *relaycommon.RelayInfo) {
	source := common.GetContextKeyString(c, constant.ContextKeyTokenBillingSource)
	personal := source == BillingSourceUserOwnedProvider
	if personal == (info.BillingSource == BillingSourceUserOwnedProvider) {
		return
	}
	if personal {
		r.platform, _ = info.Billing.(*BillingSession)
		session := &BillingSession{relayInfo: info, funding: &UserOwnedProviderFunding{}}
		info.Billing = session
		session.syncRelayInfo()
		return
	}
	info.Billing, info.BillingSource, info.FinalPreConsumedQuota = nil, source, 0
	if r.platform != nil {
		info.Billing = r.platform
		r.platform.syncRelayInfo()
		r.platform = nil
	}
}

func (r *RetryFunding) ReleaseUnused(c *gin.Context) {
	if r.platform != nil {
		if err := r.platform.RefundNow(c); err != nil {
			logger.LogError(c, fmt.Sprintf("refund unused platform reservation: %v", err))
		}
	}
}

// A free base price still permits metered tools and must retain their usage.
// Admission for a genuinely free route does not require a positive balance.
func PrepareFreeWalletUsage(info *relaycommon.RelayInfo) *types.NewAPIError {
	if !info.WalletUsageRequest || info.Billing != nil || info.TokenUserSubscriptionId > 0 ||
		info.BillingSource == BillingSourceUserOwnedProvider || info.BillingSource == BillingSourceSubscription {
		return nil
	}
	session := &BillingSession{relayInfo: info, funding: &WalletFunding{userId: info.UserId}, walletUsage: true, freeWalletAdmission: true}
	if err := session.reserveSubmission(0, true); err != nil {
		return err
	}
	info.Billing = session
	return nil
}

// PreConsumeBilling 根据用户计费偏好创建 BillingSession 并执行预扣费。
// 会话存储在 relayInfo.Billing 上，供后续 Settle / Refund 使用。
func PreConsumeBilling(c *gin.Context, preConsumedQuota int, relayInfo *relaycommon.RelayInfo) *types.NewAPIError {
	if relayInfo != nil && relayInfo.QuotaClamp != nil {
		clamp := relayInfo.QuotaClamp
		return types.NewErrorWithStatusCode(
			clamp,
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if preConsumedQuota < 0 {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("pre-consume quota cannot be negative: %d", preConsumedQuota),
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	session, apiErr := NewBillingSession(c, relayInfo, preConsumedQuota)
	if apiErr != nil {
		return apiErr
	}
	relayInfo.Billing = session
	return nil
}

// ---------------------------------------------------------------------------
// SettleBilling — 后结算辅助函数
// ---------------------------------------------------------------------------

// SettleBilling 执行计费结算。如果 RelayInfo 上有 BillingSession 则通过 session 结算，
// 否则回退到旧的 PostConsumeQuota 路径（兼容按次计费等场景）。
func SettleBilling(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, actualQuota int) error {
	if relayInfo.Billing != nil {
		preConsumed := relayInfo.Billing.GetPreConsumedQuota()
		if err := relayInfo.Billing.Settle(actualQuota); err != nil {
			return err
		}
		if s := relayInfo.SubscriptionSettlement; s != nil {
			actualQuota = int(s.Consumed)
		}
		delta := actualQuota - preConsumed

		if delta > 0 {
			logger.LogInfo(ctx, fmt.Sprintf("预扣费后补扣费：%s（实际消耗：%s，预扣费：%s）",
				logger.FormatQuota(delta),
				logger.FormatQuota(actualQuota),
				logger.FormatQuota(preConsumed),
			))
		} else if delta < 0 {
			logger.LogInfo(ctx, fmt.Sprintf("预扣费后返还扣费：%s（实际消耗：%s，预扣费：%s）",
				logger.FormatQuota(-delta),
				logger.FormatQuota(actualQuota),
				logger.FormatQuota(preConsumed),
			))
		} else {
			logger.LogInfo(ctx, fmt.Sprintf("预扣费与实际消耗一致，无需调整：%s（按次计费）",
				logger.FormatQuota(actualQuota),
			))
		}

		notifyBillingSettlement(relayInfo, actualQuota, preConsumed)
		return nil
	}

	// 回退：无 BillingSession 时使用旧路径
	quotaDelta := actualQuota - relayInfo.FinalPreConsumedQuota
	if quotaDelta != 0 {
		return PostConsumeQuota(relayInfo, quotaDelta, relayInfo.FinalPreConsumedQuota, true)
	}
	return nil
}

func notifyBillingSettlement(relayInfo *relaycommon.RelayInfo, actualQuota, preConsumed int) {
	// 发送额度通知（订阅计费使用订阅剩余额度）
	if actualQuota != 0 {
		if relayInfo.BillingSource == BillingSourceSubscription {
			checkAndSendSubscriptionQuotaNotify(relayInfo)
		} else {
			checkAndSendQuotaNotify(relayInfo, actualQuota-preConsumed, preConsumed)
		}
	}
}
