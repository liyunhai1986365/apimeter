package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const pollingImagePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

func TestImagePollingRejectsDuplicateListsBeforeSettlement(t *testing.T) {
	truncate(t)
	seedUser(t, 941, 90000)
	seedToken(t, 942, 941, "image-poll", 90000)
	seedChannel(t, 943)
	task := makeTask(941, 943, 10000, 942, BillingSourceWallet, 0)
	task.PrivateData.AsyncImage = true
	task.PrivateData.SubmissionBaseURL = "https://api.test"
	task.PrivateData.UpstreamTaskID = "image"
	task.PrivateData.BillingContext.PerCallBilling = true
	require.NoError(t, model.DB.Create(task).Error)
	original := task.Snapshot()
	for _, body := range []string{
		`{"state":"succeeded","data":{"images":[{"url":"/a.png"}],"images":[null]}}`,
		`{"state":"succeeded","data":{"images":[{"url":"/a.png"}],"Images":[null]}}`,
		`{"state":"succeeded","data":{"images":[{"url":"/a.png"}]},"data":{"images":[null]}}`,
	} {
		err := ApplyFetchedImageTask(t.Context(), task, []byte(body))
		require.ErrorContains(t, err, "duplicate image task data.images")
		require.True(t, original.Equal(task.Snapshot()))
		require.Equal(t, 90000, getUserQuota(t, 941))
		require.Equal(t, 90000, getTokenRemainQuota(t, 942))
		require.Zero(t, countLogs(t))
	}
	body := []byte(`{"state":"succeeded","data":{"images":[null,{"url":"/a.png"}]}}`)
	require.NoError(t, ApplyFetchedImageTask(t.Context(), task, body))
	require.EqualValues(t, model.TaskStatusSuccess, task.Status)
	require.Equal(t, "https://api.test/a.png", task.PrivateData.ResultURL)
	require.EqualValues(t, 1, gjson.GetBytes(task.Data, "data.images.#").Int())
	require.NoError(t, ApplyFetchedImageTask(t.Context(), task, body))
	require.Equal(t, 90000, getUserQuota(t, 941))
	require.Equal(t, 90000, getTokenRemainQuota(t, 942))
	require.EqualValues(t, 1, countLogs(t))
}

func TestImageSettlementWithoutOriginalResponse(t *testing.T) {
	task := makeTask(941, 943, 10000, 942, BillingSourceWallet, 0)
	task.PrivateData.BillingContext.ModelRatio = 1
	for _, tc := range []struct {
		zeros bool
		want  int
	}{{true, 0}, {false, 100}} {
		usage := &dto.Usage{TotalTokens: 100, ExplicitZeroCounts: tc.zeros}
		plan := imageSettlementPlan(task, dto.ImageTaskResponse{Usage: usage}, nil)
		require.Equal(t, tc.want, plan.Quota)
		require.Equal(t, 100, plan.Usage.TotalTokens)
	}
}

func TestImagePollingRelativePathAndExplicitZeros(t *testing.T) {
	for _, tc := range []struct {
		name, base, wantURL, usage string
		quota                      int
	}{
		{"legacy task", "", "/output/img.png?sig=abc", `{"total_tokens":100}`, 100},
		{"missing output", "https://api.test/v1", "https://api.test/output/img.png?sig=abc", `{"total_tokens":100,"input_tokens":20}`, 180},
		{"explicit zeros", "https://api.test", "https://api.test/output/img.png?sig=abc", `{"total_tokens":100,"input_tokens":0,"output_tokens":0}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			truncate(t)
			seedUser(t, 941, 90000)
			seedToken(t, 942, 941, "image-poll", 90000)
			seedChannel(t, 943)
			task := makeTask(941, 943, 10000, 942, BillingSourceWallet, 0)
			task.PrivateData.AsyncImage = true
			task.PrivateData.UpstreamTaskID = "image"
			task.PrivateData.SubmissionBaseURL = tc.base
			bc := task.PrivateData.BillingContext
			bc.ModelRatio, bc.CompletionRatio = 1, 2
			require.NoError(t, model.DB.Create(task).Error)
			body := []byte(`{"state":"succeeded","data":{"images":[{"url":"/output/img.png?sig=abc","extra":9007199254740993}]},"usage":` + tc.usage + `}`)
			require.NoError(t, ApplyFetchedImageTask(t.Context(), task, body))
			require.EqualValues(t, model.TaskStatusSuccess, task.Status)
			require.Equal(t, tc.wantURL, task.PrivateData.ResultURL)
			require.Equal(t, tc.wantURL, gjson.GetBytes(task.Data, "data.images.0.url").String())
			require.Equal(t, "9007199254740993", gjson.GetBytes(task.Data, "data.images.0.extra").Raw)
			require.Equal(t, tc.quota, task.Quota)
			require.Equal(t, 100000-tc.quota, getUserQuota(t, 941))
			require.Equal(t, 100000-tc.quota, getTokenRemainQuota(t, 942))
		})
	}
}

func TestImagePollingValidatesImagesAndUsage(t *testing.T) {
	const valid = `{"b64_json":"` + pollingImagePNG + `","extension":9007199254740993}`
	const invalid = `{"b64_json":"%%%bad%%%"}`
	const details = `{"input_tokens_details":{"text_tokens":3,"image_tokens":7},"output_tokens_details":{"image_tokens":20}}`
	for _, tc := range []struct {
		name, entries, usage string
		quota, input, output int
	}{
		{"valid among invalid", invalid + "," + valid + "," + invalid, details, 30, 10, 20},
		{"valid URL with damaged base64", `{"url":"https://example.test/result.png","b64_json":"%%%bad%%%","extension":9007199254740993}`, details, 30, 10, 20},
		{"valid base64 with damaged URL", `{"url":"https://",` + valid[1:], details, 30, 10, 20},
		{"total only", valid, `{"total_tokens":30}`, 30, 30, 0},
		{"explicit output zero", valid, `{"input_tokens":10,"output_tokens":0,"completion_tokens":99,"output_tokens_details":{"image_tokens":20}}`, 10, 10, 0},
		{"explicit input zero", valid, `{"input_tokens":0,"output_tokens":20,"input_tokens_details":{"image_tokens":7}}`, 20, 0, 20},
		{"stale input details", valid, `{"input_tokens":0,"output_tokens":20,"prompt_cache_hit_tokens":9,"input_tokens_details":{"text_tokens":10,"cached_tokens":7},"prompt_tokens_details":{"text_tokens":12,"cached_tokens":8}}`, 20, 0, 20},
		{"output exceeds total", valid, `{"total_tokens":10,"completion_tokens_details":{"image_tokens":20}}`, 10, 0, 10},
		{"invalid inline image", invalid, details, 0, 0, 0},
		{"truncated PNG", `{"url":"data:image/png;base64,` + pollingImagePNG[:44] + `"}`, details, 0, 0, 0},
		{"invalid URL", `{"url":"https://"}`, details, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			truncate(t)
			const initial, reserved = 100000, 10000
			seedUser(t, 941, initial-reserved)
			seedToken(t, 942, 941, "image-task-poll", initial-reserved)
			seedChannel(t, 943)
			task := makeTask(941, 943, reserved, 942, BillingSourceWallet, 0)
			task.PrivateData.AsyncImage = true
			task.PrivateData.UpstreamTaskID = "upstream"
			task.PrivateData.ResultURL = "https://example.test/preview.png"
			bc := task.PrivateData.BillingContext
			bc.ModelRatio, bc.ImageRatio, bc.CompletionRatio = 1, 1, 1
			bc.CacheRatio = 1
			require.NoError(t, model.DB.Create(task).Error)
			body := []byte(`{"state":"succeeded","data":{"images":[` + tc.entries + `]},"usage":` + tc.usage + `}`)
			require.NoError(t, ApplyFetchedImageTask(t.Context(), task, body))
			require.NoError(t, ApplyFetchedImageTask(t.Context(), task, body))
			var saved model.Task
			require.NoError(t, model.DB.First(&saved, task.ID).Error)
			require.Equal(t, initial-tc.quota, getUserQuota(t, 941))
			require.Equal(t, initial-tc.quota, getTokenRemainQuota(t, 942))
			require.NotContains(t, string(saved.Data), "%%%bad%%%")
			require.NotEqual(t, "https://example.test/preview.png", saved.PrivateData.ResultURL)
			if tc.quota == 0 {
				require.Equal(t, model.TaskStatus(model.TaskStatusFailure), saved.Status)
				require.Empty(t, saved.PrivateData.ResultURL)
				return
			}
			require.Equal(t, model.TaskStatus(model.TaskStatusSuccess), saved.Status)
			require.Equal(t, tc.quota, saved.Quota)
			require.EqualValues(t, 1, gjson.GetBytes(saved.Data, "data.images.#").Int())
			require.Equal(t, "9007199254740993", gjson.GetBytes(saved.Data, "data.images.0.extension").Raw)
			require.EqualValues(t, 1, countLogs(t))
			log := getLastLog(t)
			require.Equal(t, tc.input, log.PromptTokens)
			require.Equal(t, tc.output, log.CompletionTokens)
			require.LessOrEqual(t, gjson.GetBytes(saved.Data, "usage.prompt_cache_hit_tokens").Int(), int64(tc.input))
			for _, key := range []string{"input_tokens_details", "prompt_tokens_details"} {
				details := gjson.GetBytes(saved.Data, "usage."+key)
				require.LessOrEqual(t, details.Get("cached_tokens").Int(), int64(tc.input))
				require.LessOrEqual(t, details.Get("text_tokens").Int(), int64(tc.input))
			}
			for key, limit := range map[string]int{
				"input_tokens_details": tc.input, "prompt_tokens_details": tc.input,
				"output_tokens_details": tc.output, "completion_tokens_details": tc.output,
			} {
				count := gjson.GetBytes(saved.Data, "usage."+key+".image_tokens")
				require.LessOrEqual(t, count.Int(), int64(limit), key)
			}
		})
	}
}

func TestImageTaskPriceExcludesLocalPreviews(t *testing.T) {
	task := makeTask(941, 943, 20000, 942, BillingSourceWallet, 0)
	bc := task.PrivateData.BillingContext
	bc.PerCallBilling, bc.ModelPrice, bc.GroupRatio = true, .02, 1
	bc.FixedQuotaPerUnit = common.GetPointer(500000.0)
	result := dto.ImageTaskResponse{
		BillingImageCount: common.GetPointer(1),
		Data:              dto.ImageTaskData{Images: []dto.ImageTaskImage{{B64Json: "cG5n"}, {B64Json: "PHN2Zy8+"}}},
	}
	require.Equal(t, 10000, deliveredImageTaskQuota(task, result))
	require.Equal(t, 1.0, bc.OtherRatios["n"])
	require.Len(t, result.Data.Images, 2)
}

func TestImageTaskPricePollingWithIncompleteUsage(t *testing.T) {
	for _, tc := range []struct {
		name                string
		requested, reserved int
		actual, delivered   int
		group, quality      float64
		fixedUnit           *float64
		images              string
	}{
		{name: "single image", requested: 1, reserved: 10000, actual: 10000, delivered: 1, group: 1, quality: 1,
			images: `[{"url":"https://example.invalid/image.png"}]`},
		{name: "unit changed after submission", requested: 1, reserved: 5000, actual: 5000, delivered: 1, group: 1, quality: 1,
			fixedUnit: common.GetPointer(250000.0), images: `[{"url":"https://example.invalid/image.png"}]`},
		{name: "zero unit at submission", requested: 1, reserved: 0, actual: 0, delivered: 1, group: 1, quality: 1,
			fixedUnit: common.GetPointer(0.0), images: `[{"url":"https://example.invalid/image.png"}]`},
		{name: "partial result with frozen ratios", requested: 3, reserved: 90000, actual: 60000, delivered: 2, group: 2, quality: 1.5,
			images: `[{"url":"https://example.invalid/image.png"},{"b64_json":"` + pollingImagePNG + `"},{"url":" "}]`},
		{name: "legacy result without image list", requested: 3, reserved: 90000, actual: 90000, delivered: 3, group: 2, quality: 1.5,
			images: `[]`},
	} {
		for _, funding := range []string{BillingSourceWallet, BillingSourceSubscription} {
			for _, usageCase := range []struct {
				name, field string
				total       int
			}{
				{name: "total only", field: `,"usage":{"total_tokens":258}`, total: 258},
				{name: "omitted"},
				{name: "null", field: `,"usage":null`},
				{name: "empty", field: `,"usage":{}`},
			} {
				t.Run(tc.name+"/"+funding+"/"+usageCase.name, func(t *testing.T) {
					truncate(t)
					const initial = 200000
					walletBefore := initial
					if funding == BillingSourceWallet {
						walletBefore -= tc.reserved
					}
					seedUser(t, 941, walletBefore)
					seedToken(t, 942, 941, "image-task-total-only", initial-tc.reserved)
					seedChannel(t, 943)
					seedSubscription(t, 944, 941, initial, int64(tc.reserved))
					task := makeTask(941, 943, tc.reserved, 942, funding, 944)
					task.Status = model.TaskStatusSubmitted
					task.PrivateData.AsyncImage = true
					bc := task.PrivateData.BillingContext
					bc.PerCallBilling = true
					bc.ModelPrice = .02
					bc.FixedQuotaPerUnit = tc.fixedUnit
					bc.GroupRatio = tc.group
					bc.OtherRatios = map[string]float64{"n": float64(tc.requested), "quality": tc.quality}
					requestBody, err := common.Marshal(map[string]int{"n": tc.requested})
					require.NoError(t, err)
					bc.BillingRequestInput = &billingexpr.RequestInput{Body: requestBody}
					require.NoError(t, model.DB.Create(task).Error)

					// Exercise polling, response normalization and the terminal-state
					// update: this upstream reports no input/output token breakdown.
					body := []byte(`{"state":"succeeded","data":{"images":` + tc.images + `}` + usageCase.field + `}`)
					originalFetch := ConfigurableImageTaskFetcher
					t.Cleanup(func() { ConfigurableImageTaskFetcher = originalFetch })
					ConfigurableImageTaskFetcher = func(_ context.Context, _ *model.Channel, _ *model.Task, _, _, _ string) ([]byte, int, bool, error) {
						return body, http.StatusOK, true, nil
					}
					ch := &model.Channel{Id: 943, Type: 1, Key: "dummy"}
					require.NoError(t, updateImageSingleTask(context.Background(), ch, task))
					// Repeated successful polling must neither refund nor log twice.
					require.NoError(t, updateImageSingleTask(context.Background(), ch, task))
					require.Equal(t, model.TaskStatus(model.TaskStatusSuccess), task.Status)
					require.Equal(t, tc.actual, task.Quota)
					require.Equal(t, initial-tc.actual, getTokenRemainQuota(t, 942))
					if funding == BillingSourceWallet {
						require.Equal(t, initial-tc.actual, getUserQuota(t, 941))
					} else {
						require.Equal(t, walletBefore, getUserQuota(t, 941))
						require.EqualValues(t, tc.actual, getSubscriptionUsed(t, 944))
					}
					var saved model.Task
					require.NoError(t, model.DB.First(&saved, task.ID).Error)
					require.Equal(t, tc.actual, saved.Quota)
					require.EqualValues(t, tc.delivered, saved.PrivateData.BillingContext.OtherRatios["n"])
					require.JSONEq(t, string(requestBody), string(saved.PrivateData.BillingContext.BillingRequestInput.Body))
					log := getLastLog(t)
					require.NotNil(t, log)
					require.Equal(t, tc.actual, log.Quota)
					require.Zero(t, log.PromptTokens)
					require.Zero(t, log.CompletionTokens)
					var other map[string]any
					require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
					require.Equal(t, float64(usageCase.total), other["actual_total_tokens"])
					require.Equal(t, float64(tc.actual), other["actual_quota"])
					require.Equal(t, float64(tc.delivered), other["n"])
					require.Equal(t, tc.quality, other["quality"])
					require.EqualValues(t, 1, countLogs(t))
					require.EqualValues(t, tc.actual, getChannelUsedQuota(t, 943))
					usedQuota, requests := getUserUsageAccounting(t, 941)
					require.Equal(t, tc.actual, usedQuota)
					require.Equal(t, 1, requests)
				})
			}
		}
	}
}

func TestLateImageSettlementPreservesRetentionCleanup(t *testing.T) {
	truncate(t)
	seedUser(t, 941, 70000)
	seedToken(t, 942, 941, "late-image", 70000)
	seedChannel(t, 943)
	task := makeTask(941, 943, 30000, 942, BillingSourceWallet, 0)
	task.PrivateData.BillingContext.PerCallBilling = true
	task.PrivateData.AsyncImage = true
	require.NoError(t, model.DB.Create(task).Error)
	task.Status = model.TaskStatusSuccess
	task.PrivateData.ResultURL = "data:image/png;base64,QUJD"
	task.Data = []byte(`{"data":{"images":[{"url":"data:image/png;base64,QUJD"}]}}`)
	won, err := task.UpdateWithStatus(model.TaskStatusInProgress)
	require.NoError(t, err)
	require.True(t, won)
	now := common.GetTimestamp() + model.TaskImageRetentionSeconds + 1
	changed, _, _, err := model.MaintainTaskImage(t.Context(), task.ID, now)
	require.NoError(t, err)
	require.True(t, changed)

	// The worker still holds the task as it was before retention ran.
	SettleImageTaskUsage(t.Context(), task, nil, nil)
	var saved model.Task
	require.NoError(t, model.DB.First(&saved, task.ID).Error)
	require.Equal(t, model.TaskImageCleared, saved.ImageBase64State)
	require.Empty(t, saved.PrivateData.ResultURL)
	require.NotContains(t, string(saved.Data), "QUJD")
	require.Equal(t, 10000, saved.Quota)
	require.Equal(t, 90000, getUserQuota(t, 941))
	require.Equal(t, 90000, getTokenRemainQuota(t, 942))
}

func TestImageTaskPriceUsesDeliveredCountAndFrozenRatios(t *testing.T) {
	for _, funding := range []string{BillingSourceWallet, BillingSourceSubscription, BillingSourceUserOwnedProvider} {
		t.Run(funding, func(t *testing.T) {
			truncate(t)
			// $0.02/image * group 2 * quality 1.5 = 30000 quota/image.
			// Three images reserved, only one delivered.
			const initial, reserved, actual = 200000, 90000, 30000
			seedUser(t, 941, initial-reserved)
			seedToken(t, 942, 941, "image-task-price", initial-reserved)
			seedChannel(t, 943)
			seedSubscription(t, 944, 941, initial, reserved)
			task := makeTask(941, 943, reserved, 942, funding, 944)
			if funding == BillingSourceUserOwnedProvider {
				task.Quota = 0
			}
			bc := task.PrivateData.BillingContext
			bc.PerCallBilling = true
			bc.GroupRatio = 2
			bc.OtherRatios = map[string]float64{"n": 3, "quality": 1.5}
			bc.BillingRequestInput = &billingexpr.RequestInput{Body: []byte(`{"n":3}`)}
			task.Data = []byte(`{"data":{"images":[{"url":"https://example.invalid/image.png"},{"url":""}]}}`)
			require.NoError(t, model.DB.Create(task).Error)
			SettleImageTaskUsage(context.Background(), task, &dto.Usage{InputTokens: 1, TotalTokens: 1}, nil)
			want := actual
			switch funding {
			case BillingSourceWallet:
				require.Equal(t, initial-actual, getUserQuota(t, 941))
				require.Equal(t, initial-actual, getTokenRemainQuota(t, 942))
			case BillingSourceSubscription:
				require.EqualValues(t, actual, getSubscriptionUsed(t, 944))
				require.Equal(t, initial-reserved, getUserQuota(t, 941))
				require.Equal(t, initial-actual, getTokenRemainQuota(t, 942))
			case BillingSourceUserOwnedProvider:
				want = 0
				require.Equal(t, initial-reserved, getUserQuota(t, 941))
				require.Equal(t, initial-reserved, getTokenRemainQuota(t, 942))
			}
			var saved model.Task
			require.NoError(t, model.DB.First(&saved, task.ID).Error)
			require.Equal(t, want, saved.Quota)
			require.JSONEq(t, `{"n":3}`, string(saved.PrivateData.BillingContext.BillingRequestInput.Body))
			log := getLastLog(t)
			require.NotNil(t, log)
			require.Equal(t, want, log.Quota)
			if want > 0 {
				var other map[string]any
				require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
				require.Equal(t, float64(reserved), other["pre_consumed_quota"])
				require.Equal(t, float64(actual), other["actual_quota"])
				require.Equal(t, float64(1), other["n"])
				require.Equal(t, 1.5, other["quality"])
			}
		})
	}
}

func TestImageTaskExpressionSettlesDeliveredCount(t *testing.T) {
	truncate(t)
	const initial, reserved, actual = 100000, 15000, 5000
	seedUser(t, 941, initial-reserved)
	seedToken(t, 942, 941, "image-expression-count", initial-reserved)
	seedChannel(t, 943)
	task := makeTask(941, 943, reserved, 942, BillingSourceWallet, 0)
	bc := task.PrivateData.BillingContext
	const original = `{"n":3,"seed":9007199254740993}`
	bc.BillingRequestInput = &billingexpr.RequestInput{Body: []byte(original)}
	bc.TieredBillingSnapshot = &billingexpr.BillingSnapshot{
		BillingMode: "tiered_expr", ExprString: `tier("images", param("n") * 10000)`,
		GroupRatio: 1, QuotaPerUnit: common.QuotaPerUnit,
	}
	task.Data = []byte(`{"data":{"images":[{"url":"https://example.invalid/image.png"},{"url":""}]}}`)
	require.NoError(t, model.DB.Create(task).Error)
	SettleImageTaskUsage(context.Background(), task, nil, task.Data)
	var saved model.Task
	require.NoError(t, model.DB.First(&saved, task.ID).Error)
	require.Equal(t, actual, saved.Quota)
	require.Equal(t, initial-actual, getUserQuota(t, 941))
	require.Equal(t, initial-actual, getTokenRemainQuota(t, 942))
	require.Equal(t, original, string(saved.PrivateData.BillingContext.BillingRequestInput.Body))
	require.Equal(t, actual, getLastLog(t).Quota)
}

func TestImageTaskExpressionExcludesOrphanPreview(t *testing.T) {
	task := makeTask(941, 943, 15000, 942, BillingSourceWallet, 0)
	task.Status = model.TaskStatusFailure
	bc := task.PrivateData.BillingContext
	bc.BillingRequestInput = &billingexpr.RequestInput{Body: []byte(`{"n":3}`)}
	bc.TieredBillingSnapshot = &billingexpr.BillingSnapshot{
		BillingMode: "tiered_expr", ExprString: `tier("images", param("n") * 10000 + p * 2)`,
		GroupRatio: 1, QuotaPerUnit: 500000,
	}
	result := dto.ImageTaskResponse{
		BillingImageCount: common.GetPointer(0),
		Usage:             &dto.Usage{PromptTokens: 12, TotalTokens: 12},
	}
	plan := imageSettlementPlan(task, result, nil)
	require.Equal(t, 12, plan.Quota)
	require.Equal(t, `{"n":3}`, string(bc.BillingRequestInput.Body))
}

func TestImageTaskMissingUsageKeepsTokenAndExpressionReservations(t *testing.T) {
	for _, billingMode := range []string{"tokens", "tiered_expr"} {
		for _, usage := range []*dto.Usage{nil, {}} {
			t.Run(billingMode, func(t *testing.T) {
				truncate(t)
				const remaining, reserved = 90000, 10000
				seedUser(t, 941, remaining)
				seedToken(t, 942, 941, "image-missing-usage", remaining)
				seedChannel(t, 943)
				task := makeTask(941, 943, reserved, 942, BillingSourceWallet, 0)
				bc := task.PrivateData.BillingContext
				bc.ModelRatio = 1
				bc.CompletionRatio = 1
				if billingMode == "tiered_expr" {
					bc.TieredBillingSnapshot = &billingexpr.BillingSnapshot{
						BillingMode: "tiered_expr", ExprString: `p + c`,
						GroupRatio: 1, QuotaPerUnit: common.QuotaPerUnit,
					}
				}
				task.Data = []byte(`{"data":{"images":[{"url":"https://example.invalid/image.png"}]}}`)
				require.NoError(t, model.DB.Create(task).Error)
				SettleImageTaskUsage(context.Background(), task, usage, task.Data)
				require.Equal(t, reserved, task.Quota)
				require.Equal(t, remaining, getUserQuota(t, 941))
				require.Equal(t, remaining, getTokenRemainQuota(t, 942))
				require.Zero(t, countLogs(t))
			})
		}
	}
}

func TestImageTaskPriceWithoutUsageKeepsUserOwnedProviderFree(t *testing.T) {
	truncate(t)
	const initial = 200000
	seedUser(t, 941, initial)
	seedToken(t, 942, 941, "image-owned-without-usage", initial)
	seedChannel(t, 943)
	task := makeTask(941, 943, 0, 942, BillingSourceUserOwnedProvider, 0)
	task.PrivateData.BillingContext.PerCallBilling = true
	task.PrivateData.BillingContext.OtherRatios = map[string]float64{"n": 3}
	task.Data = []byte(`{"data":{"images":[{"url":"https://example.invalid/image.png"}]}}`)
	require.NoError(t, model.DB.Create(task).Error)
	SettleImageTaskUsage(context.Background(), task, nil, task.Data)
	require.Zero(t, task.Quota)
	require.Equal(t, initial, getUserQuota(t, 941))
	require.Equal(t, initial, getTokenRemainQuota(t, 942))
	log := getLastLog(t)
	require.NotNil(t, log)
	require.Zero(t, log.Quota)
}
