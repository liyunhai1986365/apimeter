package configurable

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/QuantumNous/new-api/dto"
)

type SandContract struct {
	AssetModelRequired bool              `yaml:"asset_model_required"`
	BatchContract      string            `yaml:"batch_contract"`
	NativeReceipt      string            `yaml:"native_receipt"`
	ArkDefault         bool              `yaml:"ark_default"`
	Watermark          bool              `yaml:"watermark"`
	DefaultDuration    int               `yaml:"default_duration"`
	DefaultRatio       string            `yaml:"default_ratio"`
	Operations         map[string]string `yaml:"operations"`
}

func SandOperationPath(protocol *dto.ChannelProtocolSettings, operation string) (string, error) {
	if protocol == nil {
		return "", fmt.Errorf("Sand protocol is required")
	}
	profile, ok := GetProfile(protocol.ProfileID)
	if !ok || profile.Sand == nil {
		return "", fmt.Errorf("channel does not support Sand operations")
	}
	path, ok := profile.Sand.Operations[operation]
	if !ok {
		return "", fmt.Errorf("unsupported Sand operation %q", operation)
	}
	needsID := strings.Contains(path, "{id}")
	if protocol.Sand != nil {
		if override, ok := protocol.Sand.Paths[operation]; ok && override != "" {
			path = override
		}
	}
	if err := validateSandPath(path, needsID); err != nil {
		return "", fmt.Errorf("%s: %w", operation, err)
	}
	return path, nil
}

func validateSandPath(path string, needsID bool) error {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsAny(path, "?#%\\") {
		return fmt.Errorf("expected a relative HTTP path starting with /")
	}
	placeholders := 0
	for _, part := range strings.Split(path, "/") {
		if part == "{id}" {
			placeholders++
			continue
		}
		if part == "." || part == ".." || strings.ContainsAny(part, "{}") {
			return fmt.Errorf("invalid relative path segment")
		}
	}
	if needsID && placeholders != 1 || !needsID && placeholders != 0 {
		return fmt.Errorf("incorrect {id} placeholder count")
	}
	return nil
}

func SandOperationURL(baseURL, path, id string) (string, error) {
	if err := validateSandPath(path, id != ""); err != nil {
		return "", err
	}
	base, err := url.Parse(baseURL)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return "", fmt.Errorf("invalid Sand base URL")
	}
	escaped := url.PathEscape(id)
	// Some proxies normalize dot segments even when adjacent delimiters are escaped.
	if id == "." || id == ".." {
		escaped = strings.ReplaceAll(id, ".", "%2E")
	}
	return strings.TrimRight(base.String(), "/") + strings.Replace(path, "{id}", escaped, 1), nil
}
