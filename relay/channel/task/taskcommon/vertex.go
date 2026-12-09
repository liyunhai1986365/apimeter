package taskcommon

import (
	"errors"
	"strings"

	"github.com/tidwall/gjson"
)

// Vertex uses interactions for Omni and long-running operations for Veo.
func IsVertexInteraction(payload gjson.Result) bool {
	return payload.Get("id").Exists() || payload.Get("status").Exists() ||
		payload.Get("object").String() == "interaction" || payload.Get("steps").IsArray()
}

func ValidateGeminiVideoReceipt(upstreamTaskID string, body []byte) error {
	return validateGoogleVideoReceipt(upstreamTaskID, body, false)
}

func ValidateVertexVideoReceipt(upstreamTaskID string, body []byte) error {
	return validateGoogleVideoReceipt(upstreamTaskID, body, true)
}

func validateGoogleVideoReceipt(upstreamTaskID string, body []byte, allowInteraction bool) error {
	name, err := DecodeLocalTaskID(upstreamTaskID)
	if err != nil {
		return err
	}
	if !gjson.ValidBytes(body) {
		return errors.New("invalid Google video task response")
	}
	raw := gjson.ParseBytes(body)
	operationName := raw.Get("name")
	operation := operationName.Exists() || raw.Get("done").Exists() || raw.Get("response").Exists()
	interaction := IsVertexInteraction(raw)
	expected, omni := strings.CutPrefix(name, "interaction:")
	if allowInteraction && omni {
		if operation || !interaction || expected == "" {
			return errors.New("expected a Vertex interaction response")
		}
		// Older interaction responses omit id, including on content downloads.
		if id := raw.Get("id"); id.Exists() && (id.Type != gjson.String || id.Str != expected) {
			return errors.New("Vertex interaction ID does not match the requested task")
		}
		return nil
	}
	if interaction || operationName.Type != gjson.String || name == "" || operationName.Str != name {
		return errors.New("Google operation name does not match the requested task")
	}
	return nil
}
