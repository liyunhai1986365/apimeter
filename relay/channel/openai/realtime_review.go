package openai

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

type realtimeReviewEvidence struct {
	RequestID      string            `json:"request_id"`
	IdentitySHA256 string            `json:"identity_sha256"`
	Source         string            `json:"source"`
	Usage          dto.RealtimeUsage `json:"usage"`
}

// Keep ambiguous evidence separate from the connection's cumulative charge.
// This is a manual reconciliation receipt, never an automatic debit or refund.
// The first lookup error ends the session, so at most one such turn is saved.
func reviewRealtimeTurn(info *relaycommon.RelayInfo, digest [32]byte, usage *dto.RealtimeUsage, estimate dto.RealtimeUsage) error {
	source := "upstream"
	if usage == nil {
		usage, source = &estimate, "estimate"
	}
	data, err := common.Marshal(realtimeReviewEvidence{
		RequestID: info.RequestId, IdentitySHA256: fmt.Sprintf("%x", digest), Source: source, Usage: *usage,
	})
	if err != nil {
		return err
	}
	key := sha256.Sum256([]byte(fmt.Sprintf("%s:%x", info.RequestId, digest)))
	issue := model.TaskSubmissionIssue{
		RequestID: fmt.Sprintf("rt-review-%x", key), Status: "realtime_review",
		UserID: info.UserId, TokenID: info.TokenId, ChannelID: info.GetChannelID(),
		ModelName: info.OriginModelName, FundingSource: info.BillingSource, SubscriptionID: info.SubscriptionId,
		ChargeData: string(data),
	}
	// Independent of client cancellation. Retrying the same receipt is safe
	// even if a previous COMMIT succeeded but its acknowledgment was lost.
	if model.DB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for attempt := range 3 {
			if attempt > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
				}
			}
			err = model.DB.WithContext(ctx).Transaction(issue.RecordTx)
			if err == nil {
				common.SysError(fmt.Sprintf("realtime usage requires reconciliation request=%s receipt=%s", info.RequestId, issue.RequestID))
				return nil
			}
			if ctx.Err() != nil {
				break
			}
		}
	} else {
		err = errors.New("database unavailable")
	}
	common.SysError(fmt.Sprintf("failed to persist realtime review user=%d token=%d evidence=%s: %v", info.UserId, info.TokenId, data, err))
	return err
}
