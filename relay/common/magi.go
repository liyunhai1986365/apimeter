package common

const (
	HiggsfieldMagiProfileID = "sandai-higgsfield-magi-2"
	ModelSellMagiProfileID  = "sandai-modelsell-magi-2"
	OfficialMagiProfileID   = "sandai-official-magi-2"
	XinglangMagiProfileID   = "sand-xinglang-v1"
	SandReceiptProfileID    = "sandai-official-magi-2-receipts"
	SandGenerationsPath     = "/v2/generations"
	SandArkTasksPath        = "/compatible/ark/api/v3/contents/generations/tasks"
	MagiNativeModeKey       = "magi_native_mode"
	MagiModel               = "magi-2"
)

func IsMagiVideoProfile(id string) bool {
	return id == HiggsfieldMagiProfileID || id == ModelSellMagiProfileID || IsSandVideoProfile(id)
}

// CanonicalTaskProfile maps the receipt-aware rollout setting to the provider
// identity used by routing and historical tasks. Older gateways cannot resolve it.
func CanonicalTaskProfile(id string) string {
	if id == SandReceiptProfileID {
		return OfficialMagiProfileID
	}
	return id
}

func IsSandVideoProfile(id string) bool {
	return CanonicalTaskProfile(id) == OfficialMagiProfileID || id == XinglangMagiProfileID
}
