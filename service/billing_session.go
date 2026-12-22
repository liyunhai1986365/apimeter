package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	hosttypes "github.com/QuantumNous/new-api/types"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// BillingSession — 统一计费会话
// ---------------------------------------------------------------------------

// BillingSession 封装单次请求的预扣费/结算/退款生命周期。
// 实现 relaycommon.BillingSettler 接口。
type BillingSession struct {
	confirmedRealtimeOwner string

	dispatched          bool
	realtimeRecorded    bool
	imageTransferred    bool // The task now owns the reservation and its refund.
	freeWalletAdmission bool // A free route may later retry on a paid group.
	walletUsage         bool // The request owns a durable synchronous wallet reservation.
	relayInfo           *relaycommon.RelayInfo
	funding             FundingSource
	preConsumedQuota    int  // 实际预扣额度（信任用户可能为 0）
	tokenConsumed       int  // 令牌额度实际扣减量
	extraReserved       int  // 发送前补充预扣的额度（订阅退款时需要单独回滚）
	trusted             bool // 是否命中信任额度旁路
	fundingSettled      bool // funding.Settle 已成功，资金来源已提交
	settled             bool // Settle 全部完成（资金 + 令牌）
	refunded            bool // Refund 已调用
	refundRequested     bool // A durable refund owns the reservation until it completes.
	mu                  sync.Mutex
}

// WalletResponseState describes the admitted wallet and its durable terminal outcome.
func WalletResponseState(info *relaycommon.RelayInfo) (admitted bool, recorded bool) {
	session, ok := info.Billing.(*BillingSession)
	if !ok {
		return false, false
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.walletUsage, session.settled || session.imageTransferred
}

// Settle 根据实际消耗额度进行结算。
// 资金来源和令牌额度分两步提交：若资金来源已提交但令牌调整失败，
// 会标记 fundingSettled 防止 Refund 对已提交的资金来源执行退款。
func (s *BillingSession) Settle(actualQuota int) error {
	return s.settle(actualQuota, nil)
}

func (s *BillingSession) settle(actualQuota int, stage func(*gorm.DB, hosttypes.SubscriptionSettlement) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.imageTransferred {
		return errors.New("image task owns the reservation")
	}
	if s.refundRequested {
		return errors.New("task reservation is being refunded")
	}
	if s.settled && stage == nil {
		return nil
	}
	delta := actualQuota - s.preConsumedQuota
	if funding, ok := s.funding.(*SubscriptionFunding); ok && funding.hold.ReceiptID > 0 && !s.relayInfo.IsDurableTaskSubmission() {
		info := s.relayInfo
		settlement, err := model.SettleSubscriptionRequestWithUsage(info.RequestId, model.ImageTaskQuotaReservation{
			UserID: info.UserId, TokenID: info.TokenId, TokenKey: info.TokenKey, SubscriptionID: funding.subscriptionId, SkipToken: info.IsPlayground,
		}, funding.hold, s.preConsumedQuota, actualQuota, stage)
		if err != nil {
			return err
		}
		info.SubscriptionSettlement = &settlement
		info.SubscriptionPostDelta = settlement.Applied
		s.fundingSettled, s.settled = true, true
		return nil
	}
	if delta == 0 {
		s.settled = true
		return nil
	}
	if s.funding.Source() == BillingSourceUserOwnedProvider {
		s.settled = true
		return nil
	}
	// 1) 调整资金来源（仅在尚未提交时执行，防止重复调用）
	if !s.fundingSettled {
		if err := s.funding.Settle(delta); err != nil {
			return err
		}
		s.fundingSettled = true
	}
	// 2) 调整令牌额度
	var tokenErr error
	if !s.relayInfo.IsPlayground {
		if delta > 0 {
			tokenErr = model.DecreaseTokenQuota(s.relayInfo.TokenId, s.relayInfo.TokenKey, delta)
		} else {
			tokenErr = model.IncreaseTokenQuota(s.relayInfo.TokenId, s.relayInfo.TokenKey, -delta)
		}
		if tokenErr != nil {
			// 资金来源已提交，令牌调整失败只能记录日志；标记 settled 防止 Refund 误退资金
			common.SysLog(fmt.Sprintf("error adjusting token quota after funding settled (userId=%d, tokenId=%d, delta=%d): %s",
				s.relayInfo.UserId, s.relayInfo.TokenId, delta, tokenErr.Error()))
		}
	}
	// 3) 更新 relayInfo 上的订阅 PostDelta（用于日志）
	if s.funding.Source() == BillingSourceSubscription {
		s.relayInfo.SubscriptionPostDelta += int64(delta)
	}
	s.settled = true
	return tokenErr
}

// Refund 退还所有预扣费，幂等安全，异步执行。
func (s *BillingSession) Refund(c *gin.Context) {
	if s.walletUsage || s.relayInfo.IsDurableTaskSubmission() || s.funding.Source() == BillingSourceSubscription {
		if err := s.RefundNow(c); err != nil {
			logger.LogError(c, fmt.Sprintf("task refund pending request=%s: %v", s.relayInfo.RequestId, err))
		}
		return
	}
	_ = s.refund(c, 0, true)
}

func (s *BillingSession) RefundNow(c *gin.Context) error {
	if !s.relayInfo.IsDurableTaskSubmission() && s.funding.Source() == BillingSourceSubscription {
		return s.refundSubscriptionRequest(nil, "")
	}
	if !s.walletUsage && !s.relayInfo.IsDurableTaskSubmission() {
		return s.refund(c, 0, false)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.imageTransferred || s.settled || s.refunded || !s.walletUsage && !s.needsRefundLocked() {
		return nil
	}
	if s.walletUsage {
		s.refundRequested = true
		info := s.relayInfo
		issue := model.TaskSubmissionIssue{RequestID: info.RequestId, UserID: info.UserId, TokenID: info.TokenId, Status: model.TaskRefundPending, ModelName: info.OriginModelName}
		if info.ChannelMeta != nil {
			issue.ChannelID = info.ChannelId
		}
		if err := issue.FinishWalletUsage(); err != nil {
			return err
		}
		if err := model.RefundTaskSubmission(context.Background(), info.RequestId); err != nil {
			return err
		}
		s.refunded = true
		return nil
	}
	s.refundRequested = true
	issue := taskSubmissionIssue(c, s.relayInfo, model.TaskRefundPending, "", s.preConsumedQuota)
	issue.ExtraReserved = s.extraReserved
	issue.TokenQuota = s.tokenConsumed
	if s.relayInfo.IsPlayground {
		issue.TokenQuota = 0
	}
	switch funding := s.funding.(type) {
	case *WalletFunding:
		issue.ReservedQuota = funding.consumed
	case *SubscriptionFunding:
		issue.SubscriptionID = funding.subscriptionId
		issue.ReservedQuota = int(funding.preConsumed) + s.extraReserved
	}
	if err := issue.Record(); err != nil {
		return err
	}
	if err := model.RefundTaskSubmission(context.Background(), issue.RequestID); err != nil {
		return err
	}
	s.refunded = true
	return nil
}

func (s *BillingSession) RefundImageTask(c *gin.Context, persistedQuota int) {
	_ = s.refund(c, persistedQuota, true)
}

// A native upstream can return its task ID after the subscription resets.
// Use the period locked by the debit, including any subsequent top-up.
func ImageSubscriptionHold(info *relaycommon.RelayInfo) *model.SubscriptionHold {
	session, ok := info.Billing.(*BillingSession)
	if !ok {
		return nil
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if funding, ok := session.funding.(*SubscriptionFunding); ok {
		hold := funding.hold
		return &hold
	}
	return nil
}

// A local worker may fail after an additional reservation committed but its
// acknowledgement was lost. The task row owns the authoritative reservation.
func RefundLocalImageSubscription(info *relaycommon.RelayInfo, task *model.Task, from model.TaskStatus) (bool, error) {
	if info == nil || task.PrivateData.SubscriptionHold == nil {
		return false, nil
	}
	s, ok := info.Billing.(*BillingSession)
	if !ok || s.funding.Source() != BillingSourceSubscription {
		return false, nil
	}
	return true, s.refundSubscriptionRequest(task, from)
}

func (s *BillingSession) refundSubscriptionRequest(task *model.Task, from model.TaskStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.needsRefundLocked() {
		return nil
	}
	funding := s.funding.(*SubscriptionFunding)
	hold, quota := funding.hold, s.preConsumedQuota
	if task != nil {
		hold, quota = *task.SubscriptionReservation(), task.Quota
	}
	payload, err := common.Marshal(hold)
	if err != nil {
		return err
	}
	info := s.relayInfo
	issue := model.TaskSubmissionIssue{RequestID: info.RequestId, Status: model.TaskRefundPending,
		FundingSource: funding.Source(), SubscriptionID: funding.subscriptionId, UserID: info.UserId, TokenID: info.TokenId,
		ReservedQuota: quota, ChargeData: string(payload)}
	if !info.IsPlayground {
		issue.TokenQuota = quota
	}
	won := true
	var staged model.Task
	err = model.DB.Transaction(func(tx *gorm.DB) error {
		if task != nil {
			staged = *task
			staged.Quota = 0
			won, err = staged.UpdateWithStatusTx(tx, from)
			if err != nil || !won {
				return err
			}
			issue.PublicTaskID, issue.ChannelID = task.TaskID, task.ChannelId
		}
		return issue.RecordTx(tx)
	})
	if err != nil {
		return err
	}
	s.refunded = true
	if !won {
		return nil
	}
	if task != nil {
		*task = staged
	}
	return model.RefundTaskSubmission(context.Background(), issue.RequestID)
}

func (s *BillingSession) refund(c *gin.Context, persistedQuota int, async bool) error {
	s.mu.Lock()
	if s.refunded || s.settled || s.fundingSettled {
		s.mu.Unlock()
		return nil
	}
	// The failed task's CAS confirms this reservation even if the earlier
	// COMMIT reply never reached the session. No second debit is needed.
	if persistedQuota > s.preConsumedQuota {
		s.recordImageReservationLocked(persistedQuota)
	}
	if !s.needsRefundLocked() {
		s.mu.Unlock()
		return nil
	}
	s.refunded = true
	s.mu.Unlock()

	logger.LogInfo(c, fmt.Sprintf("用户 %d 请求失败, 返还预扣费（token_quota=%s, funding=%s）",
		s.relayInfo.UserId,
		logger.FormatQuota(s.tokenConsumed),
		s.funding.Source(),
	))

	// 复制需要的值到闭包中
	tokenId := s.relayInfo.TokenId
	tokenKey := s.relayInfo.TokenKey
	isPlayground := s.relayInfo.IsPlayground
	tokenConsumed := s.tokenConsumed
	extraReserved := s.extraReserved
	funding := s.funding
	var subscriptionId int
	if sub, ok := funding.(*SubscriptionFunding); ok {
		subscriptionId = sub.subscriptionId
	}

	apply := func() error {
		var result error
		// 1) 退还资金来源
		if err := funding.Refund(); err != nil {
			common.SysLog("error refunding billing source: " + err.Error())
			result = err
		}
		if extraReserved > 0 && funding.Source() == BillingSourceSubscription && subscriptionId > 0 {
			if err := model.PostConsumeUserSubscriptionDelta(subscriptionId, -int64(extraReserved)); err != nil {
				common.SysLog("error refunding subscription extra reserved quota: " + err.Error())
				result = errors.Join(result, err)
			}
		}
		// 2) 退还令牌额度
		if tokenConsumed > 0 && !isPlayground {
			if err := model.IncreaseTokenQuota(tokenId, tokenKey, tokenConsumed); err != nil {
				common.SysLog("error refunding token quota: " + err.Error())
				result = errors.Join(result, err)
			}
		}
		return result
	}
	if async {
		gopool.Go(func() { _ = apply() })
		return nil
	}
	return apply()
}

// NeedsRefund 返回是否存在需要退还的预扣状态。
func (s *BillingSession) NeedsRefund() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.needsRefundLocked()
}

func (s *BillingSession) needsRefundLocked() bool {
	if s.imageTransferred {
		return false
	}
	if s.settled || s.refunded || s.fundingSettled {
		// fundingSettled 时资金来源已提交结算，不能再退预扣费
		return false
	}
	if wallet, ok := s.funding.(*WalletFunding); ok && wallet.consumed > 0 {
		return true
	}
	if s.tokenConsumed > 0 {
		return true
	}
	// 订阅可能在 tokenConsumed=0 时仍预扣了额度
	if sub, ok := s.funding.(*SubscriptionFunding); ok && sub.preConsumed > 0 {
		return true
	}
	return false
}

// GetPreConsumedQuota 返回实际预扣的额度。
func (s *BillingSession) GetPreConsumedQuota() int {
	return s.preConsumedQuota
}

func (s *BillingSession) Reserve(targetQuota int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reserveLocked(targetQuota)
}

// ReserveWithCommit is the local async image handoff. The task CAS and extra
// account debits share a transaction, so a failed handoff never creates an
// unpublished debit requiring a second, potentially failing, refund write.
func (s *BillingSession) ReserveWithCommit(targetQuota int, commit func(*gorm.DB, int) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if commit == nil {
		return errors.New("reservation commit is required")
	}
	if s.settled || s.refunded || s.refundRequested || s.fundingSettled {
		return errors.New("billing session is already closed")
	}
	reserved := max(targetQuota, s.preConsumedQuota)
	if s.trusted || s.funding.Source() == BillingSourceUserOwnedProvider {
		reserved = s.preConsumedQuota
	}
	delta := reserved - s.preConsumedQuota
	accounts := model.ImageTaskQuotaReservation{
		UserID: s.relayInfo.UserId, TokenID: s.relayInfo.TokenId, TokenKey: s.relayInfo.TokenKey,
		SkipToken: s.relayInfo.IsPlayground, TokenUnlimited: s.relayInfo.TokenUnlimited,
	}
	switch funding := s.funding.(type) {
	case *WalletFunding:
		accounts.UserID = funding.userId
	case *SubscriptionFunding:
		accounts.SubscriptionID = funding.subscriptionId
	case *UserOwnedProviderFunding:
	default:
		return fmt.Errorf("unsupported funding source: %s", s.funding.Source())
	}
	if err := model.ReserveImageTaskQuota(accounts, delta, func(tx *gorm.DB) error {
		return commit(tx, reserved)
	}); err != nil {
		if errors.Is(err, model.ErrImageTaskSubscriptionReservation) {
			return types.NewErrorWithStatusCode(err, types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		if errors.Is(err, model.ErrImageTaskTokenReservation) {
			return types.NewErrorWithStatusCode(err, types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		return err
	}
	s.recordImageReservationLocked(reserved)
	return nil
}

func (s *BillingSession) recordImageReservationLocked(reserved int) {
	delta := reserved - s.preConsumedQuota
	if delta > 0 {
		if funding, ok := s.funding.(*WalletFunding); ok {
			funding.consumed += delta
		}
		s.preConsumedQuota = reserved
		s.tokenConsumed += delta
		s.extraReserved += delta
	}
	s.syncRelayInfo()
}

func (s *BillingSession) reserveLocked(targetQuota int) error {
	if s.imageTransferred {
		return errors.New("image task owns the reservation")
	}
	if s.refundRequested {
		return errors.New("task reservation is being refunded")
	}
	if s.settled || s.refunded || s.trusted || targetQuota <= s.preConsumedQuota {
		return nil
	}
	if s.funding.Source() == BillingSourceUserOwnedProvider {
		return nil
	}

	delta := targetQuota - s.preConsumedQuota
	if delta <= 0 {
		return nil
	}

	if s.walletUsage || s.relayInfo.IsDurableTaskSubmission() {
		if apiErr := s.reserveSubmission(targetQuota, !s.walletUsage && s.preConsumedQuota == 0); apiErr != nil {
			return apiErr
		}
		return nil
	}

	if funding, ok := s.funding.(*SubscriptionFunding); ok {
		info := s.relayInfo
		reserved, hold, err := model.ExtendSubscriptionRequest(info.RequestId, model.ImageTaskQuotaReservation{
			UserID: info.UserId, TokenID: info.TokenId, TokenKey: info.TokenKey, SubscriptionID: funding.subscriptionId,
			TokenUnlimited: info.TokenUnlimited, SkipToken: info.IsPlayground,
		}, targetQuota)
		if errors.Is(err, model.ErrImageTaskTokenReservation) {
			return types.NewErrorWithStatusCode(err, types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		if errors.Is(err, model.ErrImageTaskSubscriptionReservation) {
			return types.NewErrorWithStatusCode(err, types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		if err != nil {
			return err
		}
		funding.hold = hold
		s.recordImageReservationLocked(reserved)
		return nil
	}

	if err := s.reserveFunding(delta); err != nil {
		return err
	}
	if err := s.reserveToken(delta); err != nil {
		if rollbackErr := s.rollbackFundingReserve(delta); rollbackErr != nil {
			common.SysLog("error rolling back funding reserve: " + rollbackErr.Error())
		}
		return err
	}

	s.preConsumedQuota += delta
	s.tokenConsumed += delta
	s.extraReserved += delta
	s.syncRelayInfo()
	return nil
}

// ---------------------------------------------------------------------------
// PreConsume — 统一预扣费入口（含信任额度旁路）
// ---------------------------------------------------------------------------

// preConsume 执行预扣费：信任检查 -> 令牌预扣 -> 资金来源预扣。
// 任一步骤失败时原子回滚已完成的步骤。
func (s *BillingSession) preConsume(c *gin.Context, quota int) *types.NewAPIError {
	effectiveQuota := quota
	if s.funding.Source() == BillingSourceUserOwnedProvider {
		effectiveQuota = 0
	}

	// ---- 信任额度旁路 ----
	if s.shouldTrust(c) {
		s.trusted = true
		effectiveQuota = 0
		logger.LogInfo(c, fmt.Sprintf("用户 %d 额度充足, 信任且不需要预扣费 (funding=%s)", s.relayInfo.UserId, s.funding.Source()))
	} else if effectiveQuota > 0 {
		logger.LogInfo(c, fmt.Sprintf("用户 %d 需要预扣费 %s (funding=%s)", s.relayInfo.UserId, logger.FormatQuota(effectiveQuota), s.funding.Source()))
	}

	if s.walletUsage || s.relayInfo.IsDurableTaskSubmission() && effectiveQuota > 0 {
		return s.reserveSubmission(effectiveQuota, true)
	}

	if funding, ok := s.funding.(*SubscriptionFunding); ok {
		info := s.relayInfo
		result, err := model.ReserveSubscriptionRequest(info.RequestId, model.ImageTaskQuotaReservation{
			UserID: info.UserId, TokenID: info.TokenId, TokenKey: info.TokenKey, SubscriptionID: funding.userSubscriptionId, TrackSyncDispatch: s.tracksSubscriptionDispatch(),
			TokenUnlimited: info.TokenUnlimited, SkipToken: info.IsPlayground,
		}, effectiveQuota)
		if err != nil {
			switch {
			case errors.Is(err, model.ErrImageTaskTokenReservation):
				return types.NewErrorWithStatusCode(err, types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
			case strings.Contains(err.Error(), "subscription quota insufficient"), strings.Contains(err.Error(), "no active subscription"):
				return types.NewErrorWithStatusCode(err, types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
			default:
				return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
			}
		}
		funding.setReservation(result)
		s.preConsumedQuota = int(result.PreConsumed)
		if !info.IsPlayground {
			s.tokenConsumed = s.preConsumedQuota
		}
		s.syncRelayInfo()
		return nil
	}

	// ---- 1) 预扣令牌额度 ----
	if effectiveQuota > 0 {
		if err := PreConsumeTokenQuota(s.relayInfo, effectiveQuota); err != nil {
			return types.NewErrorWithStatusCode(err, types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		s.tokenConsumed = effectiveQuota
	}

	// ---- 2) 预扣资金来源 ----
	if err := s.funding.PreConsume(effectiveQuota); err != nil {
		// 预扣费失败，回滚令牌额度
		if s.tokenConsumed > 0 && !s.relayInfo.IsPlayground {
			rollbackErr := model.IncreaseTokenQuota(s.relayInfo.TokenId, s.relayInfo.TokenKey, s.tokenConsumed)
			if rollbackErr != nil {
				common.SysLog(fmt.Sprintf("error rolling back token quota (userId=%d, tokenId=%d, amount=%d, fundingErr=%s): %s",
					s.relayInfo.UserId, s.relayInfo.TokenId, s.tokenConsumed, err.Error(), rollbackErr.Error()))
			}
			s.tokenConsumed = 0
		}
		// TODO: model 层应定义哨兵错误（如 ErrNoActiveSubscription），用 errors.Is 替代字符串匹配
		if errors.Is(err, ErrInsufficientWalletQuota) {
			userQuota, quotaErr := model.GetUserQuota(s.relayInfo.UserId, false)
			if quotaErr != nil {
				userQuota = 0
			}
			return types.NewErrorWithStatusCode(
				fmt.Errorf("用户额度不足, 剩余额度: %s", logger.FormatQuota(userQuota)),
				types.ErrorCodeInsufficientUserQuota, http.StatusForbidden,
				types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		errMsg := err.Error()
		if strings.Contains(errMsg, "no active subscription") || strings.Contains(errMsg, "subscription quota insufficient") {
			return types.NewErrorWithStatusCode(fmt.Errorf("订阅额度不足或未配置订阅: %s", errMsg), types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}

	s.preConsumedQuota = effectiveQuota

	// ---- 同步 RelayInfo 兼容字段 ----
	s.syncRelayInfo()

	return nil
}

func (s *BillingSession) reserveSubmission(target int, initial bool) *types.NewAPIError {
	info := s.relayInfo
	issue := &model.TaskSubmissionIssue{RequestID: info.RequestId, UserID: info.UserId, TokenID: info.TokenId,
		ModelName: info.OriginModelName, FundingSource: s.funding.Source(), ReservedQuota: target}
	if info.TaskRelayInfo != nil {
		issue.PublicTaskID = info.PublicTaskID
	}
	if info.ChannelMeta != nil {
		issue.ChannelID = info.ChannelId
	}
	if f, ok := s.funding.(*SubscriptionFunding); ok {
		issue.SubscriptionID = f.subscriptionId
		if initial {
			issue.SubscriptionID = f.userSubscriptionId
		}
	}
	previous := s.preConsumedQuota
	if initial {
		previous = -1
		if earlier, ok := info.Billing.(*BillingSession); s.walletUsage && ok && earlier.freeWalletAdmission {
			// The free route created a zero reservation. Its first paid
			// replacement still goes through normal admission and trust checks.
			previous = 0
			if target == 0 {
				s.syncRelayInfo()
				return nil
			}
		}
	}
	var result *model.SubscriptionPreConsumeResult
	var err error
	if s.walletUsage {
		if info.TrackSyncDispatch && initial {
			issue.Status = model.SyncReady
		}
		issue.ConfirmedRealtimeOwner = s.confirmedRealtimeOwner
		err = model.ReserveWalletUsage(issue, previous, info.TokenKey, info.TokenUnlimited, info.IsPlayground, !initial)
		if err == nil {
			s.confirmedRealtimeOwner = issue.ConfirmedRealtimeOwner
		}
	} else {
		result, err = model.ReserveTaskSubmission(issue, previous, info.TokenKey, info.TokenUnlimited, info.IsPlayground)
	}

	if err != nil {
		code, status := types.ErrorCodeUpdateDataError, http.StatusInternalServerError
		switch {
		case errors.Is(err, model.ErrImageTaskTokenReservation):
			code, status = types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden
		case errors.Is(err, model.ErrTaskWalletReservation), strings.Contains(err.Error(), "subscription quota insufficient"), strings.Contains(err.Error(), "no active subscription"), strings.Contains(err.Error(), "subscription used exceeds total"):
			code, status = types.ErrorCodeInsufficientUserQuota, http.StatusForbidden
		}
		return types.NewErrorWithStatusCode(err, code, status, types.ErrOptionWithSkipRetry())
	}
	if fund, ok := s.funding.(*SubscriptionFunding); ok && result != nil {
		fund.setReservation(result)
	}
	if fund, ok := s.funding.(*WalletFunding); ok {
		fund.consumed = target
	}
	s.preConsumedQuota, s.tokenConsumed, s.extraReserved = target, issue.TokenQuota, issue.ExtraReserved
	s.syncRelayInfo()
	return nil
}

func (s *BillingSession) reserveFunding(delta int) error {
	switch funding := s.funding.(type) {
	case *WalletFunding:
		// A retry's higher quote must be affordable before its upstream POST.
		if s.relayInfo.TaskRelayInfo != nil {
			if err := funding.PreConsume(delta); err != nil {
				if errors.Is(err, ErrInsufficientWalletQuota) {
					return types.NewErrorWithStatusCode(err, types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
				}
				return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
			}
			return nil
		}
		// 与结算补扣（SettleBilling 正差额 → WalletFunding.Settle）语义一致：
		// 全额无条件扣减，余额不足的部分记为欠费（余额可为负），不中断请求，
		// 保证日志记录的预扣额度与用户余额的实际变动始终对账一致。
		// DecreaseUserQuota 仅在数据库错误时失败。
		if err := model.DecreaseUserQuota(funding.userId, delta, false); err != nil {
			return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
		funding.consumed += delta
		return nil
	default:
		if s.funding.Source() == BillingSourceUserOwnedProvider {
			return nil
		}
		return types.NewError(fmt.Errorf("unsupported funding source: %s", s.funding.Source()), types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}
}

func (s *BillingSession) rollbackFundingReserve(delta int) error {
	switch funding := s.funding.(type) {
	case *WalletFunding:
		if err := model.IncreaseUserQuota(funding.userId, delta, false); err != nil {
			return err
		}
		funding.consumed -= delta
	}
	return nil
}

func (s *BillingSession) reserveToken(delta int) error {
	if delta <= 0 || s.relayInfo.IsPlayground || s.funding.Source() == BillingSourceUserOwnedProvider {
		return nil
	}
	if err := PreConsumeTokenQuota(s.relayInfo, delta); err != nil {
		return types.NewErrorWithStatusCode(err, types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	}
	return nil
}

// shouldTrust 统一信任额度检查，适用于钱包和订阅。
func (s *BillingSession) shouldTrust(c *gin.Context) bool {
	// 异步任务（ForcePreConsume=true）必须预扣全额，不允许信任旁路
	if s.relayInfo.ForcePreConsume {
		return false
	}

	trustQuota := common.GetTrustQuota()
	if trustQuota <= 0 {
		return false
	}

	// 检查令牌是否充足
	tokenTrusted := s.relayInfo.TokenUnlimited
	if !tokenTrusted {
		tokenQuota := c.GetInt("token_quota")
		tokenTrusted = tokenQuota > trustQuota
		if tokenTrusted && common.RedisEnabled && s.relayInfo.TrackSyncDispatch {
			// A stale high value after reconnect must not enable a trust bypass.
			token, err := model.GetTokenById(s.relayInfo.TokenId)
			tokenTrusted = err == nil && token.UserId == s.relayInfo.UserId && token.RemainQuota > trustQuota
		}
	}
	if !tokenTrusted {
		return false
	}

	switch s.funding.Source() {
	case BillingSourceWallet:
		return s.relayInfo.UserQuota > trustQuota
	case BillingSourceSubscription:
		// 订阅不能启用信任旁路。原因：
		// 1. PreConsumeUserSubscription 要求 amount>0 来创建预扣记录并锁定订阅
		// 2. SubscriptionFunding.PreConsume 忽略参数，始终用 s.amount 预扣
		// 3. 若信任旁路将 effectiveQuota 设为 0，会导致 preConsumedQuota 与实际订阅预扣不一致
		return false
	default:
		return false
	}
}

// syncRelayInfo 将 BillingSession 的状态同步到 RelayInfo 的兼容字段上。
func (s *BillingSession) syncRelayInfo() {
	info := s.relayInfo
	info.FinalPreConsumedQuota = s.preConsumedQuota
	info.BillingSource = s.funding.Source()
	info.SubscriptionSettlement = nil

	if sub, ok := s.funding.(*SubscriptionFunding); ok {
		info.SubscriptionId = sub.subscriptionId
		info.SubscriptionPreConsumed = sub.preConsumed + int64(s.extraReserved)
		info.SubscriptionPostDelta = 0
		info.SubscriptionAmountTotal = sub.AmountTotal
		info.SubscriptionAmountUsedAfterPreConsume = sub.AmountUsedAfter + int64(s.extraReserved)
		info.SubscriptionPlanId = sub.PlanId
		info.SubscriptionPlanTitle = sub.PlanTitle
	} else {
		info.SubscriptionId = 0
		info.SubscriptionPreConsumed = 0
	}
}

// ---------------------------------------------------------------------------
// NewBillingSession 工厂 — 根据计费偏好创建会话并处理回退
// ---------------------------------------------------------------------------

// NewBillingSession 根据令牌类型创建 BillingSession。
// 只有订阅专属 key 才使用订阅额度；普通/系统 key 始终使用钱包额度。
func NewBillingSession(c *gin.Context, relayInfo *relaycommon.RelayInfo, preConsumedQuota int) (*BillingSession, *types.NewAPIError) {
	if relayInfo == nil {
		return nil, types.NewError(fmt.Errorf("relayInfo is nil"), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}

	if relayInfo.BillingSource == BillingSourceUserOwnedProvider {
		session := &BillingSession{
			relayInfo: relayInfo,
			funding:   &UserOwnedProviderFunding{},
		}
		if apiErr := session.preConsume(c, 0); apiErr != nil {
			return nil, apiErr
		}
		return session, nil
	}

	// 钱包路径需要先检查用户额度
	tryWallet := func() (*BillingSession, *types.NewAPIError) {
		userQuota, err := model.GetUserQuota(relayInfo.UserId, relayInfo.TrackSyncDispatch)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		if userQuota <= 0 {
			relayInfo.UserQuota = userQuota
			checkAndSendInsufficientQuotaNotify(relayInfo, userQuota)
			return nil, types.NewErrorWithStatusCode(
				fmt.Errorf("用户额度不足, 剩余额度: %s", logger.FormatQuota(userQuota)),
				types.ErrorCodeInsufficientUserQuota, http.StatusForbidden,
				types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		if userQuota-preConsumedQuota < 0 {
			relayInfo.UserQuota = userQuota
			checkAndSendInsufficientQuotaNotify(relayInfo, userQuota-preConsumedQuota)
			return nil, types.NewErrorWithStatusCode(
				fmt.Errorf("预扣费额度失败, 用户剩余额度: %s, 需要预扣费额度: %s", logger.FormatQuota(userQuota), logger.FormatQuota(preConsumedQuota)),
				types.ErrorCodeInsufficientUserQuota, http.StatusForbidden,
				types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		relayInfo.UserQuota = userQuota

		session := &BillingSession{
			relayInfo:   relayInfo,
			funding:     &WalletFunding{userId: relayInfo.UserId, durable: relayInfo.IsDurableTaskSubmission()},
			walletUsage: relayInfo.WalletUsageRequest || relayInfo.IsAsyncImageRequest && !relayInfo.IsDurableTaskSubmission(),
		}
		if session.walletUsage && relayInfo.RequestId == "" {
			relayInfo.RequestId = common.NewRequestId()
		}
		if apiErr := session.preConsume(c, preConsumedQuota); apiErr != nil {
			return nil, apiErr
		}
		return session, nil
	}

	trySubscription := func() (*BillingSession, *types.NewAPIError) {
		subConsume := int64(preConsumedQuota)
		if subConsume <= 0 {
			subConsume = 1
		}
		session := &BillingSession{
			relayInfo: relayInfo,
			funding: &SubscriptionFunding{
				requestId:          relayInfo.RequestId,
				userId:             relayInfo.UserId,
				modelName:          relayInfo.OriginModelName,
				amount:             subConsume,
				userSubscriptionId: relayInfo.TokenUserSubscriptionId,
			},
		}
		// 必须传 subConsume 而非 preConsumedQuota，保证 SubscriptionFunding.amount、
		// preConsume 参数和 FinalPreConsumedQuota 三者一致，避免订阅多扣费。
		if apiErr := session.preConsume(c, int(subConsume)); apiErr != nil {
			return nil, apiErr
		}
		return session, nil
	}

	if relayInfo.BillingSource == BillingSourceSubscription || relayInfo.TokenUserSubscriptionId > 0 {
		return trySubscription()
	}
	return tryWallet()
}

// InsertImageTask publishes the initial reservation, not an additional charge.
// The local worker can still grow it via ReserveWithCommit after handoff.
func InsertImageTask(info *relaycommon.RelayInfo, task *model.Task) error {
	session, ok := info.Billing.(*BillingSession)
	if !ok || session.funding.Source() != BillingSourceWallet {
		return task.Insert()
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.refundRequested || session.refunded || session.settled || session.imageTransferred {
		return errors.New("image reservation already closed")
	}
	if !session.walletUsage {
		if err := task.Insert(); err != nil {
			return err
		}
		session.imageTransferred = true
		return nil
	}
	if err := task.InsertWithWalletReservation(info.RequestId, info.IsPlayground); err != nil {
		if task.PrivateData.UpstreamTaskID != "" {
			session.imageTransferred = true
			return errors.Join(err, model.MarkImagePersistenceFailure(info.RequestId, task))
		}
		return err
	}
	session.imageTransferred = true
	return nil
}

// Asynchronous images transfer a subscription hold to the task itself.
func (s *BillingSession) tracksSubscriptionDispatch() bool {
	info := s.relayInfo
	asyncImage := info.IsAsyncImageRequest && (info.RelayMode == relayconstant.RelayModeImagesGenerations || info.RelayMode == relayconstant.RelayModeImagesEdits)
	return info.TrackSyncDispatch && !asyncImage && s.funding.Source() == BillingSourceSubscription && !info.IsDurableTaskSubmission()
}

func BeginSyncDispatch(info *relaycommon.RelayInfo, channelID int) error {
	s, ok := info.Billing.(*BillingSession)
	if !ok || !info.TrackSyncDispatch {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dispatched || (!s.walletUsage && !s.tracksSubscriptionDispatch()) {
		return nil
	}
	if err := model.BeginSyncDispatch(info.RequestId, info.UserId, info.TokenId, channelID, info.OriginModelName); err != nil {
		return err
	}
	s.dispatched = true
	return nil
}
