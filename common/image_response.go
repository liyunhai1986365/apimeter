package common

import (
	"bytes"
	"errors"
	"io"
	"net/http"
)

// ReadImageResponse reads the complete response and closes its body. Only use
// modest Content-Length values as allocation hints, never as a read limit.
func ReadImageResponse(resp *http.Response) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, errors.New("missing upstream image response")
	}
	defer resp.Body.Close()
	// A large or unknown declaration should not cause a large up-front allocation.
	if resp.ContentLength <= 0 || resp.ContentLength > 16<<20 {
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		return data, nil
	}
	var data bytes.Buffer
	data.Grow(int(resp.ContentLength) + bytes.MinRead)
	if _, err := data.ReadFrom(resp.Body); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}
