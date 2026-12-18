package gemini

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/imageconv"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const testBananaPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

func bananaRequestContext() (*gin.Context, *relaycommon.RelayInfo) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	return c, &relaycommon.RelayInfo{
		OriginModelName: "image-alias",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gemini-nano-banana-3",
			ChannelType:       constant.ChannelTypeGemini,
		},
	}
}

func TestGeminiImageStorageFailure(t *testing.T) {
	const png = `{"inlineData":{"mimeType":"image/png","data":"` + testBananaPNG + `"}}`
	const svg = `{"inlineData":{"mimeType":"image/svg+xml","data":"PHN2Zy8+"}}`
	const prediction = `{"bytesBase64Encoded":"` + testBananaPNG + `"}`
	for _, tc := range []struct {
		name, body     string
		handler        func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
		expectedTokens int
	}{
		{"generateContent", `{"candidates":[{"content":{"parts":[` + png + "," + png + `]}}]}`, GeminiGenerateContentImageHandler, 1120},
		{"imagen", `{"predictions":[` + prediction + "," + prediction + `]}`, GeminiImageHandler, 258},
		{"failed SVG with preview", `{"candidates":[{"content":{"parts":[` + svg + "," + png + `]}}]}`, GeminiGenerateContentImageHandler, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, failAll := range []bool{false, true} {
				c, info := bananaRequestContext()
				info.RelayMode = relayconstant.RelayModeImagesGenerations
				calls := 0
				info.ImageDataNormalizer = func(_ *gin.Context, _ *relaycommon.RelayInfo, image dto.ImageData) (dto.ImageData, error) {
					calls++
					if failAll || calls == 1 {
						return dto.ImageData{}, errors.New("image storage unavailable")
					}
					return dto.ImageData{Url: "https://example.test/second.png"}, nil
				}
				resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body))}
				usage, failure := tc.handler(c, info, resp)
				if failAll || tc.expectedTokens == 0 {
					require.ErrorContains(t, failure, "image storage unavailable")
					require.Nil(t, usage)
					require.False(t, c.Writer.Written())
					continue
				}
				require.Nil(t, failure)
				require.Equal(t, tc.expectedTokens, usage.TotalTokens)
				require.NotNil(t, info.BillingImageCount)
				require.Equal(t, 1, *info.BillingImageCount)
				require.True(t, info.ImageResponseNormalized)
				require.Equal(t, 2, calls)
			}
		})
	}
}

func TestNanoBananaImageRequest(t *testing.T) {
	for _, tc := range []struct{ size, want string }{
		{"10880x6120", `{"imageSize":"8K","aspectRatio":"16:9"}`},
		{"4096x1024", `{"imageSize":"2K","aspectRatio":"4:1"}`},
		{"1920x1080", `{"imageSize":"1920x1080"}`},
		{"8k", `{"imageSize":"8K"}`},
	} {
		t.Run(tc.size, func(t *testing.T) {
			c, info := bananaRequestContext()
			request := dto.ImageRequest{Model: "image-alias", Prompt: "scene", Size: tc.size}
			got, err := ConvertOpenAIImageToGenerateContent(c, info, request)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(got.GenerationConfig.ImageConfig))
		})
	}
}

func TestNanoBananaImagesConfigAliases(t *testing.T) {
	for _, fields := range []string{
		`"imageConfig":{"imageSize":"8K","aspectRatio":"16:9"}`,
		`"image_config":{"image_size":"8K","aspect_ratio":"16:9"}`,
		`"imageConfig":{"imageSize":"2K","aspectRatio":"16:9"},"extra_body":{"google":{"image_config":{"image_size":"8K"}}}`,
	} {
		c, info := bananaRequestContext()
		var request dto.ImageRequest
		require.NoError(t, common.UnmarshalJsonStr(`{"prompt":"scene","size":"1024x1024",`+fields+`}`, &request))
		copied, err := common.DeepCopy(&request)
		require.NoError(t, err)
		got, err := ConvertOpenAIImageToGenerateContent(c, info, *copied)
		require.NoError(t, err)
		require.JSONEq(t, `{"imageSize":"8K","aspectRatio":"16:9"}`, string(got.GenerationConfig.ImageConfig))
	}
}

func TestNanoBananaImageReferenceUsage(t *testing.T) {
	c, info := bananaRequestContext()
	info.SetEstimatePromptTokens(2)
	const png = `"data:image/png;base64,` + testBananaPNG + `"`
	for _, tc := range []struct {
		input  string
		images int
	}{
		{png, 1},
		{"[" + png + "," + png + "]", 2},
		{"", 0},
	} {
		request := dto.ImageRequest{Prompt: "sky", Image: []byte(tc.input)}
		_, err := ConvertOpenAIImageToGenerateContent(c, info, request)
		require.NoError(t, err)
		response := &dto.GeminiChatResponse{}
		usage := buildUsageFromGeminiResponse(c, info, response)
		require.Equal(t, 2+tc.images*1120, usage.PromptTokens)
		require.Equal(t, tc.images*1120, usage.PromptTokensDetails.ImageTokens)
		require.True(t, usage.BillingUsage.Estimated)
		metadata := usage.BillingUsage.GeminiUsageMetadata
		require.Equal(t, usage.PromptTokens, metadata.PromptTokenCount)
		if tc.images > 0 {
			require.ElementsMatch(t, []dto.GeminiPromptTokensDetails{
				{Modality: "IMAGE", TokenCount: tc.images * 1120},
				{Modality: "TEXT", TokenCount: 2},
			}, metadata.PromptTokensDetails)
		}
		response.UsageMetadata = dto.GeminiUsageMetadata{
			PromptTokenCount: 95, CandidatesTokenCount: 10, TotalTokenCount: 105,
			PromptTokensDetails: []dto.GeminiPromptTokensDetails{{Modality: "IMAGE", TokenCount: 91}, {Modality: "TEXT", TokenCount: 4}},
		}
		actual := buildUsageFromGeminiResponse(c, info, response)
		require.False(t, actual.BillingUsage.Estimated)
		require.Equal(t, 95, actual.PromptTokens)
		require.Equal(t, 91, actual.PromptTokensDetails.ImageTokens)
		require.Equal(t, 105, actual.TotalTokens)
	}
}

func TestNanoBananaNativeReferenceUsage(t *testing.T) {
	previous := constant.CountToken
	constant.CountToken = true
	t.Cleanup(func() { constant.CountToken = previous })
	for _, media := range []string{
		`"inlineData":{"mimeType":"image/png","data":"` + testBananaPNG + `"}`,
		`"file_data":{"mime_type":"image/png","file_uri":"gs://bucket/test.png"}`,
		`"fileData":{"mimeType":"image/png","fileUri":"https://example.test/image.png"}`,
	} {
		c, info := bananaRequestContext()
		info.RelayFormat = types.RelayFormatGemini
		info.OriginModelName = info.UpstreamModelName
		common.SetContextKey(c, constant.ContextKeyOriginalModel, info.OriginModelName)
		var req dto.GeminiChatRequest
		require.NoError(t, common.UnmarshalJsonStr(`{"contents":[{"parts":[{"text":"sky"},{`+media+`}]}]}`, &req))
		info.Request = &req
		total, err := service.EstimateRequestToken(c, req.GetTokenCountMeta(), info)
		require.NoError(t, err)
		info.SetEstimatePromptTokens(total)
		require.Equal(t, 1122, total)
		usage := buildUsageFromGeminiResponse(c, info, &dto.GeminiChatResponse{})
		require.Equal(t, total, usage.PromptTokens)
		require.Equal(t, 1120, usage.PromptTokensDetails.ImageTokens)
		require.Equal(t, 2, usage.PromptTokensDetails.TextTokens)
		require.True(t, usage.BillingUsage.Estimated)
		require.Equal(t, total, usage.BillingUsage.GeminiUsageMetadata.PromptTokenCount)
		require.Equal(t, 1120, usage.BillingUsage.GeminiUsageMetadata.PromptTokensDetails[0].TokenCount)
	}
}

func TestNanoBananaMappedReferenceUsage(t *testing.T) {
	previous := constant.CountToken
	constant.CountToken = true
	t.Cleanup(func() { constant.CountToken = previous })
	c, info := bananaRequestContext()
	info.RelayFormat = types.RelayFormatGemini
	common.SetContextKey(c, constant.ContextKeyOriginalModel, info.OriginModelName)
	var req dto.GeminiChatRequest
	require.NoError(t, common.UnmarshalJsonStr(`{"contents":[{"parts":[
		{"text":"sky"},
		{"fileData":{"mimeType":"image/png","fileUri":"gs://bucket/one"},"mediaResolution":{"level":"MEDIA_RESOLUTION_LOW"}},
		{"fileData":{"mimeType":"image/png","fileUri":"gs://bucket/two"},"mediaResolution":{"level":"MEDIA_RESOLUTION_MEDIUM"}}
	]}]}`, &req))
	total, err := service.EstimateRequestToken(c, req.GetTokenCountMeta(), info)
	require.NoError(t, err)
	info.SetEstimatePromptTokens(total)
	textTokens := total - info.EstimatedPromptImageTokens
	usage := buildUsageFromGeminiResponse(c, info, &dto.GeminiChatResponse{})
	require.Equal(t, 350, usage.PromptTokensDetails.ImageTokens)
	require.Equal(t, textTokens, usage.PromptTokensDetails.TextTokens)
	require.Equal(t, textTokens+350, usage.PromptTokens)
}

func TestNanoBananaPartialUsageAcrossHandlers(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const output = `"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + testBananaPNG + `"}}]}}]`
	for _, tc := range []struct {
		name, metadata string
		thoughts       int
	}{
		{"only output", `{"candidatesTokenCount":1120}`, 0},
		{"only output details", `{"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}]}`, 0},
		{"missing candidates", `{"promptTokenCount":1122,"thoughtsTokenCount":10,"totalTokenCount":2252}`, 10},
		{"missing classifications", `{"promptTokenCount":1122,"candidatesTokenCount":1120,"totalTokenCount":2242}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := bananaRequestContext()
			info.SetEstimatePromptTokens(2)
			_, err := ConvertOpenAIImageToGenerateContent(c, info, dto.ImageRequest{Prompt: "sky", Image: []byte(`"data:image/png;base64,` + testBananaPNG + `"`)})
			require.NoError(t, err)
			var response dto.GeminiChatResponse
			require.NoError(t, common.UnmarshalJsonStr(`{`+output+`,"usageMetadata":`+tc.metadata+`}`, &response))
			plain := buildUsageFromGeminiResponse(c, info, &response)
			body := "data: {" + output + "}\n\ndata: {\"usageMetadata\":" + tc.metadata + "}\n\n"
			resp := &http.Response{Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
			streamed, failure := geminiStreamHandler(c, info, resp, func(string, *dto.GeminiChatResponse) bool { return true })
			require.Nil(t, failure)
			for _, usage := range []*dto.Usage{&plain, streamed} {
				require.Equal(t, 2242+tc.thoughts, usage.TotalTokens)
				require.Equal(t, 1120+tc.thoughts, usage.CompletionTokens)
				require.True(t, usage.BillingUsage.Estimated)
				require.Equal(t, 1122, usage.BillingUsage.GeminiUsageMetadata.PromptTokenCount)
				require.Equal(t, 1120, usage.BillingUsage.GeminiUsageMetadata.CandidatesTokenCount)
				params := service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars("p + c + img + img_o"))
				require.Equal(t, 2.0, params.P)
				require.Equal(t, 1120.0, params.Img)
				require.Equal(t, 1120.0, params.ImgO)
				require.Equal(t, float64(tc.thoughts), params.C)
			}
		})
	}
}

func TestNanoBananaPartialModality(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const output = `{"candidates":[{"content":{"parts":[{"text":"ok"},{"inlineData":{"mimeType":"image/png","data":"` + testBananaPNG + `"}}]}}]}`
	const details = `"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":1}]`
	for _, tc := range []struct {
		name, fields              string
		inputImages, outputImages int
	}{
		{"text only", `"promptTokenCount":5`, 0, 1120},
		{"reported output limit", `"promptTokenCount":5,"candidatesTokenCount":91`, 0, 90},
		{"reported total limit", `"promptTokenCount":5,"totalTokenCount":96`, 0, 90},
		{"missing input and output images", `"promptTokensDetails":[{"modality":"TEXT","tokenCount":5}]`, 1120, 1120},
		{"text details with total", `"totalTokenCount":2246,"promptTokensDetails":[{"modality":"TEXT","tokenCount":5}]`, 1120, 1120},
		{"output text with total", `"totalTokenCount":2246`, 1120, 1120},
		{"partial output budget", `"totalTokenCount":1216,"promptTokensDetails":[{"modality":"TEXT","tokenCount":5}]`, 1120, 90},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := bananaRequestContext()
			info.SetEstimatePromptTokens(5)
			info.EstimatedImageInputTokens = tc.inputImages
			metadata := "{" + tc.fields + "," + details + "}"
			var response dto.GeminiChatResponse
			require.NoError(t, common.UnmarshalJsonStr(output[:len(output)-1]+`,"usageMetadata":`+metadata+"}", &response))
			plain := buildUsageFromGeminiResponse(c, info, &response)
			body := "data: " + output + "\n\ndata: {\"usageMetadata\":" + metadata + "}\n\n"
			resp := &http.Response{Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
			streamed, failure := geminiStreamHandler(c, info, resp, func(string, *dto.GeminiChatResponse) bool { return true })
			require.Nil(t, failure)
			for _, usage := range []*dto.Usage{&plain, streamed} {
				require.Equal(t, tc.outputImages, usage.CompletionTokenDetails.ImageTokens)
				require.Equal(t, tc.inputImages, usage.PromptTokensDetails.ImageTokens)
				require.Equal(t, 6+tc.inputImages+tc.outputImages, usage.TotalTokens)
				require.True(t, usage.BillingUsage.Estimated)
				require.Equal(t, 1+tc.outputImages, usage.BillingUsage.GeminiUsageMetadata.CandidatesTokenCount)
				require.Equal(t, 5+tc.inputImages, usage.BillingUsage.GeminiUsageMetadata.PromptTokenCount)
				params := service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars("p + c + img + img_o"))
				require.Equal(t, 5.0, params.P)
				require.Equal(t, 1.0, params.C)
				require.Equal(t, float64(tc.inputImages), params.Img)
				require.Equal(t, float64(tc.outputImages), params.ImgO)
			}
		})
	}
}

func TestNanoBananaUsageSnapshotConsistency(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const output = `"candidates":[{"content":{"parts":[{"thought":true,"text":"This is the reasoning text"},{"inlineData":{"mimeType":"image/png","data":"` + testBananaPNG + `"}}]}}]`
	for _, tc := range []struct {
		name, metadata         string
		text, images, thoughts int
	}{
		{"output only", `{"candidatesTokenCount":1120}`, 2, 1120, 0},
		{"classified input", `{"promptTokensDetails":[{"modality":"IMAGE","tokenCount":90},{"modality":"TEXT","tokenCount":5}],"candidatesTokenCount":1120}`, 5, 90, 0},
		{"partial image detail", `{"totalTokenCount":1215,"candidatesTokenCount":1120,"promptTokensDetails":[{"modality":"IMAGE","tokenCount":90}]}`, 5, 90, 0},
		{"partial text detail", `{"totalTokenCount":1215,"candidatesTokenCount":1120,"promptTokensDetails":[{"modality":"TEXT","tokenCount":5}]}`, 5, 90, 0},
		{"partial input with thoughts", `{"totalTokenCount":1225,"candidatesTokenCount":1120,"thoughtsTokenCount":10,"promptTokensDetails":[{"modality":"TEXT","tokenCount":5}]}`, 5, 90, 10},
		{"thoughts with missing candidates", `{"promptTokenCount":1122,"thoughtsTokenCount":10}`, 2, 1120, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := bananaRequestContext()
			info.SetEstimatePromptTokens(2)
			info.EstimatedImageInputTokens = 1120
			last := `{` + output + `,"usageMetadata":` + tc.metadata + `}`
			var response dto.GeminiChatResponse
			require.NoError(t, common.UnmarshalJsonStr(last, &response))
			plain := buildUsageFromGeminiResponse(c, info, &response)
			body := "data: " + `{"usageMetadata":` + tc.metadata + `}` + "\n\ndata: " + last + "\n\n"
			resp := &http.Response{Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
			streamed, failure := geminiStreamHandler(c, info, resp, func(string, *dto.GeminiChatResponse) bool { return true })
			require.Nil(t, failure)
			for _, usage := range []*dto.Usage{&plain, streamed} {
				require.Equal(t, tc.text+tc.images, usage.PromptTokens)
				require.Equal(t, tc.text+tc.images+1120+tc.thoughts, usage.TotalTokens)
				snapshot := usage.BillingUsage.GeminiUsageMetadata
				require.Equal(t, usage.PromptTokens, snapshot.PromptTokenCount)
				require.Equal(t, 1120, snapshot.CandidatesTokenCount)
				require.Equal(t, tc.thoughts, snapshot.ThoughtsTokenCount)
				params := service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars("p + c + img + img_o"))
				require.Equal(t, float64(tc.text), params.P)
				require.Equal(t, float64(tc.images), params.Img)
				require.Equal(t, 1120.0, params.ImgO)
				require.Equal(t, float64(tc.thoughts), params.C)
			}
		})
	}
}

func TestNanoBananaChatMergesConfigAndFiltersSampling(t *testing.T) {
	c, info := bananaRequestContext()
	var request dto.GeneralOpenAIRequest
	require.NoError(t, common.UnmarshalJsonStr(`{
		"model":"image-alias","messages":[{"role":"user","content":"scene"}],
		"tools":[{"type":"function","function":{"name":"googleSearch"}},{"type":"function","function":{"name":"urlContext"}},{"type":"function","function":{"name":"custom"}}],
		"imageConfig":{"imageSize":"1K","aspectRatio":"3:2"},
		"temperature":0,"top_p":0.5,"top_k":2,"seed":0,"reasoning_effort":"low",
		"extra_body":{"google":{"image_config":{"image_size":"8K","background":"transparent"}}}
	}`, &request))
	converted, err := (&Adaptor{}).ConvertOpenAIRequest(c, info, &request)
	require.NoError(t, err)
	config := converted.(*dto.GeminiChatRequest).GenerationConfig
	require.JSONEq(t, `[{"googleSearch":{}}]`, string(converted.(*dto.GeminiChatRequest).Tools))
	require.JSONEq(t, `{"aspectRatio":"3:2","imageSize":"8K","background":"TRANSPARENT"}`, string(config.ImageConfig))
	require.Equal(t, []string{"TEXT", "IMAGE"}, config.ResponseModalities)
	require.Nil(t, config.Temperature)
	require.Nil(t, config.TopP)
	require.Nil(t, config.TopK)
	require.Nil(t, config.Seed)
	require.NotNil(t, config.ThinkingConfig)
	require.Equal(t, "minimal", config.ThinkingConfig.ThinkingLevel)
}

func TestNanoBananaResponseFormatsAndTaskTools(t *testing.T) {
	for _, tc := range []struct {
		body    string
		allowed bool
	}{
		{`{"generationConfig":{"responseFormat":{"text":{"mimeType":"APPLICATION_JSON","schema":{"type":"object"}}}}}`, false},
		{`{"generation_config":{"response_format":{"text":{"mime_type":"APPLICATION_JSON"}}}}`, false},
		{`{"generationConfig":{"responseFormat":{"image":{"mimeType":"IMAGE_PNG"}}}}`, true},
		{`{"tools":[{"googleSearch":{}}],"generationConfig":{"imageConfig":{"task":"svg_layering"}}}`, false},
		{`{"tools":[{"googleSearch":{}}],"generationConfig":{"imageConfig":{"task":"UPSCALE"}}}`, false},
		{`{"tools":[{"googleSearch":{}}]}`, true},
	} {
		c, info := bananaRequestContext()
		var req dto.GeminiChatRequest
		require.NoError(t, common.UnmarshalJsonStr(tc.body, &req))
		req.Contents = []dto.GeminiChatContent{{Role: "user", Parts: []dto.GeminiPart{{Text: "scene"}}}}
		_, err := (&Adaptor{}).ConvertGeminiRequest(c, info, &req)
		require.Equal(t, tc.allowed, err == nil, tc.body)
	}
}

func TestNanoBananaStructuredOutput(t *testing.T) {
	for _, model := range []string{"gemini-nano-banana-3", "gemini-2.5-flash"} {
		for _, entry := range []string{"chat", "responses", "native"} {
			t.Run(model+"/"+entry, func(t *testing.T) {
				c, info := bananaRequestContext()
				info.UpstreamModelName = model
				adaptor := &Adaptor{}
				var converted any
				var err error
				switch entry {
				case "chat":
					var req dto.GeneralOpenAIRequest
					require.NoError(t, common.UnmarshalJsonStr(`{"model":"image-alias","messages":[{"role":"user","content":"scene"}],"response_format":{"type":"json_object"}}`, &req))
					converted, err = adaptor.ConvertOpenAIRequest(c, info, &req)
				case "responses":
					var req dto.OpenAIResponsesRequest
					require.NoError(t, common.UnmarshalJsonStr(`{"model":"image-alias","input":"scene","text":{"format":{"type":"json_schema","name":"result","schema":{"type":"object"}}}}`, &req))
					converted, err = adaptor.ConvertOpenAIResponsesRequest(c, info, req)
				case "native":
					var req dto.GeminiChatRequest
					require.NoError(t, common.UnmarshalJsonStr(`{"contents":[{"parts":[{"text":"scene"}]}],"generationConfig":{"responseMimeType":"application/json"}}`, &req))
					converted, err = adaptor.ConvertGeminiRequest(c, info, &req)
				}
				if model == "gemini-nano-banana-3" {
					require.ErrorContains(t, err, "does not support structured output")
					return
				}
				require.NoError(t, err)
				require.Equal(t, "application/json", converted.(*dto.GeminiChatRequest).GenerationConfig.ResponseMimeType)
			})
		}
	}
}

func TestNanoBananaNativeSnakeConfig(t *testing.T) {
	c, info := bananaRequestContext()
	var request dto.GeminiChatRequest
	require.NoError(t, common.UnmarshalJsonStr(`{
		"contents":[{"parts":[{"file_data":{"file_uri":"gs://bucket/image","mime_type":"image/png"},
			"imageMetadata":{"referenceType":"BASE_IMAGE"},"image_metadata":null,
			"media_resolution":{"level":"MEDIA_RESOLUTION_LOW"}}]}],
		"generation_config":{"temperature":0,"top_p":0,"top_k":0,"seed":0,"response_logprobs":false,"logprobs":0,
			"max_output_tokens":0,"response_modalities":["IMAGE"],
			"thinking_config":{"include_thoughts":false,"thinking_level":"HIGH"},
			"image_config":{"image_size":"1920x1080","aspect_ratio":"1:1"}}
	}`, &request))
	_, err := (&Adaptor{}).ConvertGeminiRequest(c, info, &request)
	require.NoError(t, err)
	encoded, err := common.Marshal(request.GenerationConfig)
	require.NoError(t, err)
	require.JSONEq(t, `{"responseModalities":["IMAGE"],"maxOutputTokens":0,
		"thinkingConfig":{"includeThoughts":false,"thinkingLevel":"high"},
		"imageConfig":{"imageSize":"1920x1080"}}`, string(encoded))
	part := request.Contents[0].Parts[0]
	require.Equal(t, "gs://bucket/image", part.FileData.FileUri)
	require.JSONEq(t, `{"referenceType":"BASE_IMAGE"}`, string(part.ImageMetadata))
	require.JSONEq(t, `{"level":"MEDIA_RESOLUTION_LOW"}`, string(part.MediaResolution))
}

func TestNanoBananaIndexedReferences(t *testing.T) {
	files := map[string][]*multipart.FileHeader{
		"image[10]": {{Filename: "last"}},
		"image[2]":  {{Filename: "second"}},
		"image[0]":  {{Filename: "base"}},
		"mask":      {{Filename: "mask"}},
	}
	got := imageconv.MultipartImageFiles(files)
	require.Len(t, got, 3)
	require.Equal(t, "base", got[0].Filename)
	require.Equal(t, "second", got[1].Filename)
	require.Equal(t, "last", got[2].Filename)
}

func TestNanoBananaMultipartMask(t *testing.T) {
	c, info := bananaRequestContext()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	require.NoError(t, writer.WriteField("model", "image-alias"))
	require.NoError(t, writer.WriteField("prompt", "replace the sky"))
	require.NoError(t, writer.WriteField("background", "transparent"))
	require.NoError(t, writer.WriteField("output_format", "png"))
	require.NoError(t, writer.WriteField("thinking_level", "high"))
	require.NoError(t, writer.WriteField("imageConfig", `{"aspectRatio":"16:9"}`))
	png, err := base64.StdEncoding.DecodeString(testBananaPNG)
	require.NoError(t, err)
	for _, name := range []string{"image", "mask"} {
		part, err := writer.CreateFormFile(name, name+".png")
		require.NoError(t, err)
		_, err = part.Write(png)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", &body)
	c.Request.Header.Set("Content-Type", writer.FormDataContentType())
	request, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesEdits)
	require.NoError(t, err)
	got, err := ConvertOpenAIImageToGenerateContent(c, info, *request)
	require.NoError(t, err)
	parts := got.Contents[0].Parts
	require.Len(t, parts, 3)
	require.JSONEq(t, `{"referenceType":"BASE_IMAGE"}`, string(parts[1].ImageMetadata))
	require.JSONEq(t, `{"referenceType":"MASK"}`, string(parts[2].ImageMetadata))
	require.JSONEq(t, `{"background":"TRANSPARENT","aspectRatio":"16:9"}`, string(got.GenerationConfig.ImageConfig))
	require.Equal(t, 2240, info.EstimatedImageInputTokens)
	require.JSONEq(t, `{"image":{"mimeType":"IMAGE_PNG"}}`, string(got.GenerationConfig.ResponseFormat))
	require.Equal(t, "high", got.GenerationConfig.ThinkingConfig.ThinkingLevel)
}

func TestNanoBananaEditConfigParity(t *testing.T) {
	for key, thinking := range map[string]string{
		"thinking_config": `{"thinking_level":"high","include_thoughts":false}`,
		"thinkingConfig":  `{"thinkingLevel":"high","includeThoughts":false}`,
	} {
		t.Run(key, func(t *testing.T) {
			checkNanoBananaEditConfigParity(t, key, thinking)
		})
	}
}

func checkNanoBananaEditConfigParity(t *testing.T, thinkingKey, thinking string) {
	t.Helper()
	const extra = `{"google":{"image_config":{"aspect_ratio":"4:3"}}}`
	const options = `{"mime_type":"image/jpeg","compression_quality":75}`
	const imageURL = "data:image/png;base64," + testBananaPNG
	for _, form := range []bool{false, true} {
		c, info := bananaRequestContext()
		var body bytes.Buffer
		contentType := "application/json"
		if form {
			writer := multipart.NewWriter(&body)
			for key, value := range map[string]string{
				"model": "image-alias", "prompt": "scene", "image": imageURL,
				"extra_body": extra, thinkingKey: thinking, "image_output_options": options,
			} {
				require.NoError(t, writer.WriteField(key, value))
			}
			require.NoError(t, writer.Close())
			contentType = writer.FormDataContentType()
		} else {
			body.WriteString(`{"model":"image-alias","prompt":"scene","image":"` + imageURL + `","extra_body":` + extra + `,"` + thinkingKey + `":` + thinking + `,"image_output_options":` + options + `}`)
		}
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", &body)
		c.Request.Header.Set("Content-Type", contentType)
		request, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesEdits)
		require.NoError(t, err)
		got, err := ConvertOpenAIImageToGenerateContent(c, info, *request)
		require.NoError(t, err)
		config := got.GenerationConfig
		require.JSONEq(t, `{"aspectRatio":"4:3"}`, string(config.ImageConfig))
		require.JSONEq(t, `{"image":{"mimeType":"IMAGE_JPEG"}}`, string(config.ResponseFormat))
		require.NotNil(t, config.ThinkingConfig)
		require.Equal(t, "high", config.ThinkingConfig.ThinkingLevel)
		require.Equal(t, common.GetPointer(false), config.ThinkingConfig.IncludeThoughts)
	}
}

func TestNanoBananaUsagePrefersMetadata(t *testing.T) {
	c, info := bananaRequestContext()
	response := &dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{Content: dto.GeminiChatContent{Parts: []dto.GeminiPart{
			{Thought: true, InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: testBananaPNG}},
			{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: testBananaPNG}},
		}}}},
	}
	for _, prompt := range []int{0, 12} {
		response.UsageMetadata.PromptTokenCount = prompt
		usage := buildUsageFromGeminiResponse(c, info, response)
		require.Equal(t, 1120, usage.CompletionTokenDetails.ImageTokens)
		require.Equal(t, 1120+prompt, usage.TotalTokens)
		require.True(t, usage.BillingUsage.Estimated)
		require.Equal(t, []dto.GeminiPromptTokensDetails{{Modality: "IMAGE", TokenCount: 1120}}, usage.BillingUsage.GeminiUsageMetadata.CandidatesTokensDetails)
	}
	response.UsageMetadata.CandidatesTokenCount = 987
	response.UsageMetadata.CandidatesTokensDetails = []dto.GeminiPromptTokensDetails{{Modality: "IMAGE", TokenCount: 987}}
	usage := buildUsageFromGeminiResponse(c, info, response)
	require.Equal(t, 987, usage.CompletionTokenDetails.ImageTokens)
	require.False(t, usage.BillingUsage.Estimated)
	response.UsageMetadata.CandidatesTokenCount = 0
	usage = buildUsageFromGeminiResponse(c, info, response)
	require.Equal(t, 987, usage.CompletionTokens)
	require.Equal(t, 999, usage.TotalTokens)
	require.False(t, usage.BillingUsage.Estimated)
}

func TestNanoBananaSVGMissingUsage(t *testing.T) {
	for _, tc := range []struct {
		name          string
		layer, reused bool
		wantImages    int
	}{
		{"vector", false, false, 0},
		{"generated layer", true, false, 1120},
		{"reused input", true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := bananaRequestContext()
			var req dto.GeminiChatRequest
			req.GenerationConfig.ImageConfig = []byte(`{"task":"SVG_LAYERING"}`)
			if tc.reused {
				req.Contents = []dto.GeminiChatContent{{Parts: []dto.GeminiPart{{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: testBananaPNG}}}}}
			}
			info.RecordGeminiImageTask(&req)
			doc := `<svg><text>Hello</text>`
			if tc.layer {
				doc += `<image href="data:image/png;base64,` + testBananaPNG + `"/>`
			}
			encoded := base64.StdEncoding.EncodeToString([]byte(doc + "</svg>"))
			var response dto.GeminiChatResponse
			require.NoError(t, common.UnmarshalJsonStr(`{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/svg+xml","data":"`+encoded+`"}}]}}]}`, &response))
			u := buildUsageFromGeminiResponse(c, info, &response)
			require.Greater(t, u.CompletionTokens, tc.wantImages)
			require.Equal(t, tc.wantImages, u.CompletionTokenDetails.ImageTokens)
			require.True(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
		})
	}
}

func TestNanoBananaSVGOverrideAndValidation(t *testing.T) {
	_, info := bananaRequestContext()
	req := dto.GeminiChatRequest{Contents: []dto.GeminiChatContent{{Role: "user", Parts: []dto.GeminiPart{{Text: "scene"}}}}}
	info.RecordGeminiImageTask(&req)
	raw, err := common.Marshal(req)
	require.NoError(t, err)
	info.ParamOverride = map[string]any{"generationConfig": map[string]any{"imageConfig": map[string]any{"task": "SVG_LAYERING"}}}
	_, err = relaycommon.ApplyParamOverrideWithRelayInfo(raw, info)
	require.NoError(t, err)
	require.True(t, info.GeminiSVGLayering)
	count := func(data string) int {
		doc := `<svg><image href="data:image/png;base64,` + data + `"/></svg>`
		_, layers := nanoBananaSVGEstimate(t.Context(), base64.StdEncoding.EncodeToString([]byte(doc)), info.GeminiSVGInputs)
		return layers
	}
	require.Equal(t, 1120, count(testBananaPNG))
	require.Zero(t, count(testBananaPNG[:44]))
	info.ParamOverride["contents"] = []dto.GeminiChatContent{{Parts: []dto.GeminiPart{{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: testBananaPNG}}}}}
	_, err = relaycommon.ApplyParamOverrideWithRelayInfo(raw, info)
	require.NoError(t, err)
	require.Zero(t, count(testBananaPNG))
	require.Len(t, info.GeminiOverrideImages, 1)
	delete(info.ParamOverride, "contents")
	_, err = relaycommon.ApplyParamOverrideWithRelayInfo(raw, info)
	require.NoError(t, err)
	require.Equal(t, 1120, count(testBananaPNG))
	require.NotNil(t, info.GeminiOverrideImages)
	require.Empty(t, info.GeminiOverrideImages)
	info.BeginAttempt()
	require.Nil(t, info.GeminiOverrideImages)
	require.Nil(t, info.GeminiSVGInputs)
	require.False(t, info.GeminiSVGLayering)
}

func TestNanoBananaSVGPartialUsage(t *testing.T) {
	for _, tc := range []struct {
		name             string
		candidate, total int
		text             *int
		want             int
	}{
		{"image only", 0, 0, nil, 1284},
		{"candidate limit", 1130, 0, nil, 1130},
		{"total limit", 0, 1135, nil, 1130},
		{"explicit zero", 0, 0, common.GetPointer(0), 1120},
		{"reported text", 0, 0, common.GetPointer(10), 1130},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := bananaRequestContext()
			meta := &dto.GeminiUsageMetadata{PromptTokenCount: 5, CandidatesTokenCount: tc.candidate, TotalTokenCount: tc.total,
				CandidatesTokensDetails: []dto.GeminiPromptTokensDetails{{Modality: "IMAGE", TokenCount: 1120}}}
			if tc.text != nil {
				meta.CandidatesTokensDetails = append(meta.CandidatesTokensDetails, dto.GeminiPromptTokensDetails{Modality: "TEXT", TokenCount: *tc.text})
			}
			u := nanoBananaUsage(c, info, meta, "", 1120, 164)
			require.Equal(t, tc.want, u.CompletionTokens)
			require.Equal(t, 1120, u.CompletionTokenDetails.ImageTokens)
			require.Equal(t, 5+tc.want, u.TotalTokens)
			require.Equal(t, tc.want, u.BillingUsage.GeminiUsageMetadata.CandidatesTokenCount)
			require.Equal(t, tc.name == "image only", u.BillingUsage.Estimated)
			if tc.text == nil {
				require.Len(t, meta.CandidatesTokensDetails, 1)
			}
		})
	}
}

func TestNanoBananaSVGModalitySnapshots(t *testing.T) {
	for _, modality := range []string{"IMAGE", "image", " Image "} {
		c, info := bananaRequestContext()
		last := &dto.GeminiUsageMetadata{PromptTokenCount: 5, CandidatesTokensDetails: []dto.GeminiPromptTokensDetails{
			{Modality: modality, TokenCount: 1120}, {Modality: "TEXT", TokenCount: 0},
		}}
		merged := dto.MergeGeminiUsageMetadataNonZero(&dto.GeminiUsageMetadata{PromptTokenCount: 5}, last)
		trailer := dto.MergeGeminiUsageMetadataNonZero(merged, &dto.GeminiUsageMetadata{
			CandidatesTokensDetails: []dto.GeminiPromptTokensDetails{{Modality: "IMAGE", TokenCount: 0}},
		})
		for _, meta := range []*dto.GeminiUsageMetadata{last, merged, trailer} {
			u := nanoBananaUsage(c, info, meta, "", 1120, 164)
			require.Equal(t, 1125, u.TotalTokens)
			require.Equal(t, 1120, u.CompletionTokenDetails.ImageTokens)
			require.False(t, u.BillingUsage.Estimated)
		}
		require.Equal(t, modality, last.CandidatesTokensDetails[0].Modality)
		last.CandidatesTokensDetails = last.CandidatesTokensDetails[:1]
		require.Equal(t, 1289, nanoBananaUsage(c, info, last, "", 1120, 164).TotalTokens)
	}
}

func TestNanoBananaSVGZeroDetailsAcrossHandlers(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	doc := `<svg><image href="data:image/png;base64,` + testBananaPNG + `"/></svg>`
	svg := base64.StdEncoding.EncodeToString([]byte(doc))
	output := `"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/svg+xml","data":"` + svg + `"}}]},"finishReason":"STOP"}]`
	const prompt = `"promptTokenCount":5`
	const text = `{"modality":" text ","tokenCount":0}`
	const image = `{"modality":"IMAGE","tokenCount":1120}`
	const zero = `{"modality":"image","tokenCount":0}`
	details := func(values ...string) string {
		return `"candidatesTokensDetails":[` + strings.Join(values, ",") + `]`
	}
	for _, tc := range []struct {
		name, detail string
		tokens       int
	}{
		{"reported image", image, 1120},
		{"explicit zero image", zero, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(usage *dto.Usage) {
				t.Helper()
				require.NotNil(t, usage)
				require.Equal(t, 5+tc.tokens, usage.TotalTokens)
				require.Equal(t, tc.tokens, usage.CompletionTokens)
				require.Equal(t, tc.tokens, usage.CompletionTokenDetails.ImageTokens)
				require.Zero(t, usage.CompletionTokenDetails.TextTokens)
				require.NotNil(t, usage.BillingUsage)
				require.False(t, usage.BillingUsage.Estimated)
				snapshot := usage.BillingUsage.GeminiUsageMetadata
				require.Equal(t, tc.tokens, snapshot.CandidatesTokenCount)
				require.ElementsMatch(t, []dto.GeminiPromptTokensDetails{
					{Modality: "IMAGE", TokenCount: tc.tokens}, {Modality: "TEXT"},
				}, snapshot.CandidatesTokensDetails)
				params := service.BuildTieredTokenParams(usage, false, billingexpr.UsedVars("p + c + img_o"))
				require.Equal(t, 5.0, params.P)
				require.Zero(t, params.C)
				require.Equal(t, float64(tc.tokens), params.ImgO)
			}
			frame := prompt + "," + details(tc.detail, text)
			for _, parts := range [][]string{
				{frame},
				{prompt + "," + details(tc.detail), details(text)},
				{details(text), details(tc.detail), prompt},
				{details(zero), prompt, details(tc.detail), details(text), details(zero)},
			} {
				c, info := bananaRequestContext()
				info.RelayFormat = types.RelayFormatOpenAI
				info.ShouldIncludeUsage = true
				info.GeminiSVGInputs = make(map[[32]byte]bool)
				body := "data: {" + output + "}\n\n"
				for _, fields := range parts {
					body += `data: {"usageMetadata":{` + fields + "}}\n\n"
				}
				resp := &http.Response{Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
				usage, failure := GeminiChatStreamHandler(c, info, resp)
				require.Nil(t, failure)
				check(usage)
			}
			c, info := bananaRequestContext()
			info.GeminiSVGInputs = make(map[[32]byte]bool)
			body := "{" + output + `,"usageMetadata":{` + frame + "}}"
			resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
			usage, failure := GeminiGenerateContentImageHandler(c, info, resp)
			require.Nil(t, failure)
			check(usage)
		})
	}
}

func TestNanoBananaZeroInputModality(t *testing.T) {
	for _, tc := range []struct {
		name         string
		details      []dto.GeminiPromptTokensDetails
		text, images int
	}{
		{"no image", []dto.GeminiPromptTokensDetails{{Modality: "IMAGE"}}, 5, 0},
		{"no text", []dto.GeminiPromptTokensDetails{{Modality: "TEXT"}}, 0, 1120},
		{"both zero", []dto.GeminiPromptTokensDetails{{Modality: "TEXT"}, {Modality: "IMAGE"}}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := bananaRequestContext()
			info.SetEstimatePromptTokens(5)
			info.EstimatedImageInputTokens = 1120
			metadata := &dto.GeminiUsageMetadata{PromptTokensDetails: tc.details, CandidatesTokenCount: 7}
			usage := nanoBananaUsage(c, info, metadata, "", 0, 0)
			require.Equal(t, tc.text+tc.images+7, usage.TotalTokens)
			require.Equal(t, tc.text, usage.PromptTokensDetails.TextTokens)
			require.Equal(t, tc.images, usage.PromptTokensDetails.ImageTokens)
			require.Equal(t, tc.text+tc.images, usage.BillingUsage.GeminiUsageMetadata.PromptTokenCount)
			require.Equal(t, tc.text+tc.images > 0, usage.BillingUsage.Estimated)
		})
	}
}

func TestNanoBananaSVGReportedTotal(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		prompt, image, total, candidate int
	}{
		{"explicit zero image", 0, 0, 36, 31},
		{"partial image", 0, 1120, 1156, 1151},
		{"zero candidate budget", 5, 1120, 5, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := bananaRequestContext()
			metadata := &dto.GeminiUsageMetadata{
				PromptTokenCount: tc.prompt, TotalTokenCount: tc.total,
				PromptTokensDetails:     []dto.GeminiPromptTokensDetails{{Modality: "TEXT", TokenCount: 5}},
				CandidatesTokensDetails: []dto.GeminiPromptTokensDetails{{Modality: "IMAGE", TokenCount: tc.image}},
			}
			usage := nanoBananaUsage(c, info, metadata, "", 1120, 31)
			require.Equal(t, 5, usage.PromptTokens)
			require.Equal(t, tc.candidate, usage.CompletionTokens)
			require.Equal(t, tc.total, usage.TotalTokens)
			require.Equal(t, min(tc.image, tc.candidate), usage.CompletionTokenDetails.ImageTokens)
			require.Equal(t, tc.candidate, usage.BillingUsage.GeminiUsageMetadata.CandidatesTokenCount)
			require.Equal(t, tc.image, metadata.CandidatesTokensDetails[0].TokenCount)
		})
	}
}

func TestNanoBananaSVGPreviewInSeparateFrame(t *testing.T) {
	var estimate geminiImageEstimate
	preview := dto.GeminiPart{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: testBananaPNG}}
	estimate.observe(t.Context(), "gemini-nano-banana-3", preview)
	require.Equal(t, 1120, estimate.tokens)
	estimate.observe(t.Context(), "gemini-nano-banana-3", dto.GeminiPart{InlineData: &dto.GeminiInlineData{MimeType: "image/svg+xml", Data: "PHN2Zy8+"}})
	estimate.observe(t.Context(), "gemini-nano-banana-3", preview)
	require.Zero(t, estimate.tokens)
	_, info := bananaRequestContext()
	svg := dto.GeminiPart{InlineData: &dto.GeminiInlineData{MimeType: "image/svg+xml", Data: "PHN2Zy8+"}}
	response := &dto.GeminiChatResponse{Candidates: []dto.GeminiChatCandidate{
		{Content: dto.GeminiChatContent{Parts: []dto.GeminiPart{svg, preview}}},
		{Content: dto.GeminiChatContent{Parts: []dto.GeminiPart{preview}}},
	}}
	tokens, _ := geminiOutputEstimate(t.Context(), info, response)
	require.Equal(t, 1120, tokens)
}

func TestNanoBananaLayeringPreviewUsage(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const png = `{"inlineData":{"mimeType":"image/png","data":"` + testBananaPNG + `"}}`
	const svg = `{"inlineData":{"mimeType":"image/svg+xml","data":"PHN2Zy8+"}}`
	const report = `{"promptTokenCount":15,"candidatesTokenCount":800,"thoughtsTokenCount":6,"totalTokenCount":821}`
	for _, tc := range []struct {
		name, task, metadata string
		parts                []string
		images, output       int
	}{
		{"normal PNG", "", "{}", []string{png}, 1120, 1120},
		{"orphan preview", "SVG_LAYERING", "{}", []string{png}, 0, 0},
		{"orphan with usage", "SVG_LAYERING", report, []string{png}, 0, 806},
		{"preview first", "SVG_LAYERING", report, []string{png, svg}, 0, 806},
		{"SVG first", "SVG_LAYERING", report, []string{svg, png}, 0, 806},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := bananaRequestContext()
			var req dto.GeminiChatRequest
			require.NoError(t, common.UnmarshalJsonStr(`{"generation_config":{"image_config":{"task":"`+tc.task+`"}}}`, &req))
			_, err := (&Adaptor{}).ConvertGeminiRequest(c, info, &req)
			require.NoError(t, err)
			require.Equal(t, tc.task != "", info.GeminiSVGLayering)
			var response dto.GeminiChatResponse
			require.NoError(t, common.UnmarshalJsonStr(`{"candidates":[{"content":{"parts":[`+strings.Join(tc.parts, ",")+`]}}],"usageMetadata":`+tc.metadata+`}`, &response))
			plain := buildUsageFromGeminiResponse(c, info, &response)
			var frames strings.Builder
			for _, part := range tc.parts {
				frames.WriteString("data: " + `{"candidates":[{"content":{"parts":[` + part + `]}}]}` + "\n\n")
			}
			frames.WriteString("data: " + `{"usageMetadata":` + tc.metadata + `}` + "\n\n")
			resp := &http.Response{Body: io.NopCloser(strings.NewReader(frames.String())), Header: make(http.Header)}
			streamed, failure := geminiStreamHandler(c, info, resp, func(string, *dto.GeminiChatResponse) bool { return true })
			require.Nil(t, failure)
			for _, usage := range []*dto.Usage{&plain, streamed} {
				require.Equal(t, tc.images, usage.CompletionTokenDetails.ImageTokens)
				require.Equal(t, tc.output, usage.CompletionTokens)
				if tc.metadata == report {
					require.Equal(t, 15, usage.PromptTokens)
					require.Equal(t, 6, usage.CompletionTokenDetails.ReasoningTokens)
				}
			}
		})
	}
}

func TestNanoBananaTaskAndLegacyModel(t *testing.T) {
	c, info := bananaRequestContext()
	var request dto.ImageRequest
	require.NoError(t, common.UnmarshalJsonStr(`{"image":"data:image/png;base64,`+testBananaPNG+`","task":"upscale","image_size":"8k"}`, &request))
	got, err := ConvertOpenAIImageToGenerateContent(c, info, request)
	require.NoError(t, err)
	require.Equal(t, []string{"IMAGE"}, got.GenerationConfig.ResponseModalities)
	require.JSONEq(t, `{"imageSize":"8K","task":"UPSCALE"}`, string(got.GenerationConfig.ImageConfig))
	require.Len(t, got.Contents[0].Parts, 1)

	info.UpstreamModelName = "gemini-3.1-flash-image"
	var native dto.GeminiChatRequest
	require.NoError(t, common.UnmarshalJsonStr(`{"generationConfig":{"seed":0,"topP":0,"temperature":0,"responseLogprobs":false}}`, &native))
	_, err = (&Adaptor{}).ConvertGeminiRequest(c, info, &native)
	require.NoError(t, err)
	raw, err := common.Marshal(native.GenerationConfig)
	require.NoError(t, err)
	require.JSONEq(t, `{"seed":0,"topP":0,"temperature":0,"responseLogprobs":false}`, string(raw))
}
