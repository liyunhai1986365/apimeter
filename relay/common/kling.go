package common

import (
	"errors"
	"strings"

	"github.com/tidwall/gjson"
)

// ValidateKlingQueryReceipt checks the requested task before a terminal response
// can update its result or billing. Numeric provider IDs retain their exact digits.
func ValidateKlingQueryReceipt(body []byte, expectedID string, turbo bool) error {
	code := gjson.GetBytes(body, "code")
	data := gjson.GetBytes(body, "data")
	if !gjson.ValidBytes(body) || code.Type != gjson.Number || code.Num != 0 || data.IsArray() != turbo {
		return errors.New("unconfirmed Kling task query result")
	}
	id := data.Get("task_id")
	if turbo {
		items := data.Array()
		if len(items) != 1 {
			return errors.New("Kling task query did not return one task")
		}
		id = items[0].Get("id")
	}
	value := id.Str
	if id.Type == gjson.Number {
		value = id.Raw
	}
	if strings.TrimSpace(expectedID) == "" || value != expectedID {
		return errors.New("Kling task query returned a different task ID")
	}
	return nil
}
