package openai

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// A native in-band rejection with accepted usage must stay in-band. A 5xx
// would invite SDKs to submit a second billable request. The internal failure,
// skip-retry flag and settlement snapshot are independent of the wire format.
func nativeBilledFailure(info *relaycommon.RelayInfo, resp *http.Response, usage *dto.Usage, format types.RelayFormat) bool {
	if resp.StatusCode != http.StatusOK || info.RelayFormat != format || usage == nil || usage.ExplicitZeroCounts {
		return false
	}
	if format == types.RelayFormatOpenAI && info.RelayMode != relayconstant.RelayModeChatCompletions {
		return false
	}
	return usage.PromptTokens > 0 || usage.CompletionTokens > 0 || usage.InputTokens > 0 || usage.OutputTokens > 0 || usage.TotalTokens > 0
}

func markBilledFailure(c *gin.Context) {
	if wallet, ok := c.Writer.(*helper.WalletResponse); ok {
		wallet.BilledFailure = true
	}
}

// Preserve vendor fields and expose missing Chat counters without changing
// the accepted billing snapshot or estimating tokens for a rejection.
func publicChatFailure(body []byte, usage *dto.Usage) []byte {
	display := *usage
	filled, err := fillMissingChatUsage(body, &display, func() int { return usage.PromptTokens }, func() int { return usage.CompletionTokens })
	if err != nil {
		return body
	}
	return filled
}

func writeChatFailure(c *gin.Context, info *relaycommon.RelayInfo, frame string, usage *dto.Usage) {
	event, err := sjson.Delete(frame, "usage")
	if err != nil {
		return
	}
	markBilledFailure(c)
	common.SetContextKey(c, constant.ContextKeyRelayStreamErrorSent, true)
	_ = helper.StringData(c, event)
	body := publicChatFailure([]byte(frame), usage)
	writeChatTrailer(c, info, frame, usage, []byte(gjson.GetBytes(body, "usage").Raw))
}
