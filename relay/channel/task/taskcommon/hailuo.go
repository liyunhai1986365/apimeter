package taskcommon

import (
	"errors"

	"github.com/tidwall/gjson"
)

// The H3 query endpoint returns a task in an envelope or as the response itself.
func H3QueryTask(raw gjson.Result) gjson.Result {
	if task := raw.Get("task"); task.IsObject() {
		return task
	}
	if raw.Get("id").Exists() && raw.Get("status").Exists() {
		return raw
	}
	return gjson.Result{}
}

func ValidateH3VideoReceipt(expected string, body []byte) error {
	if !gjson.ValidBytes(body) || expected == "" {
		return errors.New("invalid H3 task response")
	}
	raw := gjson.ParseBytes(body)
	task := H3QueryTask(raw)
	// An H3 task can also be embedded in a query error. Check every supplied
	// receipt before the caller decides whether to retry or refund.
	for _, id := range []gjson.Result{raw.Get("id"), raw.Get("task_id"), task.Get("id")} {
		if id.Exists() && (id.Type != gjson.String || id.Str != expected) {
			return errors.New("H3 task ID does not match the requested task")
		}
	}
	if !task.Exists() {
		if !raw.Get("task").Exists() && raw.Get("error.message").Type == gjson.String {
			return nil // Standalone query errors do not carry a task object.
		}
		return errors.New("expected an H3 task or query error")
	}
	// Older query envelopes omit the optional id.
	return nil
}
