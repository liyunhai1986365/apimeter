package controller

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/configurable"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const officialBatchFileLimit = 200 << 20
const xinglangBatchFileLimit = 16000000

var sandIdempotencyKey = regexp.MustCompile("^[a-zA-Z0-9._-]{1,128}$")

func eachBatchLine(r io.Reader, visit func([]byte) error) error {
	reader := bufio.NewReader(r)
	for number := 1; ; number++ {
		line, err := reader.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return err
		}
		if raw := bytes.TrimSpace(line); len(raw) > 0 {
			if err := validateBatchObject(raw); err != nil {
				return fmt.Errorf("line %d: %w", number, err)
			}
			if err := visit(raw); err != nil {
				return fmt.Errorf("line %d: %w", number, err)
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

func batchRoutingModels(form *multipart.Form, file multipart.File) ([]string, error) {
	if value := form.Value["model"]; len(value) > 0 && value[0] != "" {
		return []string{value[0]}, nil
	}
	var names []string
	seen := map[string]bool{}
	err := eachBatchLine(file, func(line []byte) error {
		name := gjson.GetBytes(line, "body.model").Str
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, errors.New("batch model is required in form or body.model")
	}
	return names, nil
}

func sandBatchWindow(form *multipart.Form, contract string) (key, value string, err error) {
	key = "completionWindow"
	if contract == model.SandXinglangBatch {
		key = "completion_window"
	}
	for name, items := range form.Value {
		if len(items) != 1 || (name != key && !(contract == model.SandXinglangBatch && name == "model")) {
			return "", "", fmt.Errorf("unexpected or repeated form field %q", name)
		}
	}
	values := form.Value[key]
	if len(values) == 0 {
		return key, "", nil
	}
	value = values[0]
	hours := value
	if contract == model.SandOfficialBatch {
		var found bool
		if hours, found = strings.CutSuffix(value, "h"); !found {
			return "", "", errors.New("completionWindow must end in h")
		}
	}
	n, e := strconv.Atoi(hours)
	if e != nil || n < 1 || n > 168 || strconv.Itoa(n) != hours {
		return "", "", fmt.Errorf("invalid %s", key)
	}
	return key, value, nil
}

type sandBatchPayload struct {
	file        *os.File
	contentType string
	lines       []model.SandBatchLine
	seconds     int
	quota       int
	models      []string
	digest      string
}

func batchModelAllowed(c *gin.Context, name string) bool {
	if !common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) {
		return true
	}
	allowed, _ := common.GetContextKeyType[map[string]bool](c, constant.ContextKeyTokenModelLimit)
	_, ok := allowed[ratio_setting.FormatMatchingModelName(name)]
	return ok
}

func batchModelMapping(ch *model.Channel) (map[string]string, error) {
	var mapped map[string]string
	if value := ch.GetModelMapping(); value != "" {
		if err := common.UnmarshalJsonStr(value, &mapped); err != nil {
			return nil, err
		}
	}
	return mapped, nil
}

func validateBatchObject(raw []byte) error {
	if !utf8.Valid(raw) || !gjson.ValidBytes(raw) {
		return errors.New("invalid batch JSON")
	}
	root := gjson.ParseBytes(raw)
	if !root.IsObject() {
		return errors.New("expected a batch JSON object")
	}
	if !uniqueBatchFields(root) {
		return errors.New("duplicate batch JSON field")
	}
	return nil
}

// Some parsers use the first occurrence and others use the last. Reject
// duplicate names at every depth before routing, settling or serving bytes.
func uniqueBatchFields(value gjson.Result) bool {
	if !value.IsObject() && !value.IsArray() {
		return true
	}
	var seen map[string]bool
	if value.IsObject() {
		seen = make(map[string]bool)
	}
	valid := true
	value.ForEach(func(key, child gjson.Result) bool {
		if seen != nil {
			if seen[key.Str] {
				valid = false
				return false
			}
			seen[key.Str] = true
		}
		valid = uniqueBatchFields(child)
		return valid
	})
	return valid
}

func removeBatchFile(f *os.File) { f.Close(); os.Remove(f.Name()) }

func prepareBatchPayload(c *gin.Context, ch *model.Channel, profile *configurable.Profile, info *relaycommon.RelayInfo, form *multipart.Form, source multipart.File, name string) (*sandBatchPayload, error) {
	contract := profile.Sand.BatchContract
	key, window, err := sandBatchWindow(form, contract)
	if err != nil {
		return nil, err
	}
	mapping, err := batchModelMapping(ch)
	if err != nil {
		return nil, err
	}
	mapped := func(n string) string {
		if value := mapping[n]; value != "" {
			return value
		}
		return n
	}
	file, err := os.CreateTemp("", "sand-batch-*")
	if err != nil {
		return nil, err
	}
	done := false
	defer func() {
		if !done {
			removeBatchFile(file)
		}
	}()
	writer := multipart.NewWriter(file)
	if contract == model.SandXinglangBatch {
		if len(form.Value["model"]) != 1 {
			return nil, errors.New("model is required in Xinglang batch form")
		}
		if err = writer.WriteField("model", mapped(name)); err != nil {
			return nil, err
		}
	}
	if window != "" {
		if err = writer.WriteField(key, window); err != nil {
			return nil, err
		}
	}
	part, err := writer.CreateFormFile("file", "input.jsonl")
	if err != nil {
		return nil, err
	}
	out := &sandBatchPayload{file: file, contentType: writer.FormDataContentType()}
	seen := map[string]bool{}
	unitPrices := map[string]decimal.Decimal{}
	maxRows, maxBytes := 50000, int64(officialBatchFileLimit)
	if contract == model.SandXinglangBatch {
		maxRows, maxBytes = 10000, xinglangBatchFileLimit
	}
	if form.File["file"][0].Size > maxBytes {
		return nil, errors.New("batch file size exceeds provider limit")
	}
	fingerprint := sha256.New()
	fmt.Fprintf(fingerprint, "%s\x00%s\x00%s\x00", contract, name, window)
	wireHash := sha256.New()
	err = eachBatchLine(io.TeeReader(source, fingerprint), func(raw []byte) error {
		line := gjson.ParseBytes(raw)
		id, body := line.Get("custom_id"), line.Get("body")
		if id.Type != gjson.String || strings.TrimSpace(id.Str) == "" || utf8.RuneCountInString(id.Str) > 64 || strings.IndexFunc(id.Str, unicode.IsControl) >= 0 || seen[id.Str] {
			return errors.New("invalid or duplicate custom_id")
		}
		if !body.IsObject() {
			return errors.New("body must be an object")
		}
		seen[id.Str] = true
		if len(seen) > maxRows {
			return errors.New("batch row limit exceeded")
		}
		nameHere := name
		if contract == model.SandOfficialBatch {
			fields := 0
			line.ForEach(func(k, v gjson.Result) bool { fields++; return true })
			if fields != 2 {
				return errors.New("only custom_id and body are accepted")
			}
			nameHere = body.Get("model").Str
		}
		if nameHere == "" || !batchModelAllowed(c, nameHere) {
			return errors.New("unauthorized or missing row model")
		}
		unit, ok := unitPrices[nameHere]
		if !ok {
			if !configurableResourceChannelAbilityEnabled(ch, info.UsingGroup, nameHere) {
				return errors.New("row model is unavailable in the selected channel and group")
			}
			if billing_setting.GetBillingMode(nameHere) == billing_setting.BillingModeTieredExpr {
				return errors.New("batch billing requires a configured price per second")
			}
			info.OriginModelName = nameHere
			price, err := helper.ModelPriceHelperPerCall(c, info)
			if err != nil {
				return err
			}
			if !price.UsePrice {
				return fmt.Errorf("configure batch price per second for %s", nameHere)
			}
			if nameHere == name {
				info.PriceData = price
			}
			unit = decimal.NewFromFloat(price.ModelPrice).Mul(decimal.NewFromFloat(price.GroupRatioInfo.GroupRatio)).Mul(decimal.NewFromFloat(common.QuotaPerUnit))
			unitPrices[nameHere] = unit
			out.models = append(out.models, nameHere)
		}
		duration := body.Get("duration")
		seconds := profile.Sand.DefaultDuration
		if duration.Exists() {
			n, err := strconv.Atoi(duration.Raw)
			if err != nil || n <= 0 || contract == model.SandXinglangBatch && (n < 4 || n > 30) {
				if contract == model.SandXinglangBatch {
					return errors.New("duration must be 4–30 seconds")
				}
				seconds = 0
			} else {
				seconds = n
			}
		}
		quota, clamp := common.QuotaFromFloatChecked(unit.Mul(decimal.NewFromInt(int64(seconds))).Truncate(0).InexactFloat64())
		if clamp != nil || quota < 0 || out.quota > common.MaxQuota-quota {
			return errors.New("batch price exceeds quota range")
		}
		if seconds > math.MaxInt-out.seconds {
			return errors.New("batch total duration exceeds range")
		}
		out.quota += quota
		out.seconds += seconds
		out.lines = append(out.lines, model.SandBatchLine{ID: id.Str, Seconds: seconds, Quota: quota})
		payload, err := resolveSandBatchAssets(c, ch, info.ApiKey, []byte(body.Raw))
		if err != nil {
			return err
		}
		if contract == model.SandOfficialBatch && mapped(nameHere) != nameHere {
			payload, err = sjson.SetBytes(payload, "model", mapped(nameHere))
			if err != nil {
				return err
			}
		}
		raw, err = sjson.SetRawBytes(raw, "body", payload)
		if err != nil {
			return err
		}
		wireHash.Write(raw)
		wireHash.Write([]byte{10})
		if _, err = part.Write(raw); err != nil {
			return err
		}
		_, err = part.Write([]byte("\n"))
		return err
	})
	info.OriginModelName = name
	if err != nil {
		return nil, err
	}
	if len(out.lines) == 0 {
		return nil, errors.New("batch contains no requests")
	}
	if err = writer.Close(); err != nil {
		return nil, err
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	out.digest = fmt.Sprintf("%x.%x", fingerprint.Sum(nil), wireHash.Sum(nil))
	done = true
	return out, nil
}
