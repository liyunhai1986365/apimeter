package billingexpr_test

import (
	"os"
	"testing"

	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/stretchr/testify/require"
)

// The default frontend's video-usage-pricing test pins its generated rules to
// the same fixtures. Run them here with the engine used by async settlement.
func TestVideoUsagePricingPartialResponse(t *testing.T) {
	for _, model := range []struct {
		name          string
		fiveSeconds   int
		fortyFiveSecs int
	}{
		{"happywan", 220588, 1985294},
		{"happywan-prime", 330882, 2977941},
	} {
		t.Run(model.name, func(t *testing.T) {
			expression, err := os.ReadFile("../../web/default/tests/fixtures/video-usage-pricing/" + model.name + ".expr")
			require.NoError(t, err)
			snapshot := &billingexpr.BillingSnapshot{
				ExprString: string(expression), ExprHash: billingexpr.ExprHashString(string(expression)),
				GroupRatio: 1, QuotaPerUnit: 500000,
			}
			for _, tc := range []struct {
				name, request, tier string
			}{
				{"native text", `{"input":{"prompt":"bird"}}`, "actual"},
				{"generic text", `{"prompt":"bird"}`, "actual"},
				{"generic no media", `{"prompt":"bird","metadata":{"input":{"media":[]}}}`, "actual"},
				{"native image", `{"input":{"media":[{"type":"reference_image"}]}}`, "actual"},
				{"native video among images", `{"input":{"media":[{"type":"first_frame"},{"type":"reference_video"}]}}`, "estimate"},
				{"unknown media", `{"input":{"prompt":"bird","media":[{"type":"link"}]}}`, "estimate"},
				{"generic video", `{"prompt":"bird","video":{"url":"clip"}}`, "estimate"},
				{"generic metadata video", `{"prompt":"bird","metadata":{"input":{"media":[{"type":"reference_video"}]}}}`, "estimate"},
				{"encoded metadata", `{"prompt":"bird","metadata":"{\"input\":{\"media\":[{\"type\":\"reference_video\"}]}}"}`, "estimate"},
				{"missing snapshot", "", "estimate"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					request := billingexpr.RequestInput{
						Body: []byte(tc.request), ResponseBody: []byte(`{"usage":{"output_video_duration":5,"SR":720}}`),
					}
					actual, err := billingexpr.ComputeTieredQuotaWithRequest(snapshot, billingexpr.TokenParams{}, request)
					require.NoError(t, err)
					require.Equal(t, tc.tier, actual.MatchedTier)
					expected := model.fiveSeconds
					if tc.tier == "estimate" {
						expected = model.fortyFiveSecs
					}
					require.Equal(t, expected, actual.ActualQuotaAfterGroup)
				})
			}
		})
	}
}
