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
	// Size each stage from bytes already received. Work back from the
	// declared length so the final allocation normally fits exactly. With
	// 8x growth the intermediate copies total about 1/7 of the body.
	size := int(resp.ContentLength)
	target := size
	for target > 32<<10 {
		target = (target + 7) / 8
	}
	var data bytes.Buffer
	for target < size {
		data.Grow(target - data.Len() + bytes.MinRead)
		need := int64(target - data.Len())
		n, err := data.ReadFrom(io.LimitReader(resp.Body, need))
		if err != nil {
			return nil, err
		}
		if n < need {
			return data.Bytes(), nil
		}
		target = min(size, data.Len()*8)
	}
	// A short or understated Content-Length must never truncate the body.
	data.Grow(size - data.Len() + bytes.MinRead)
	if _, err := data.ReadFrom(resp.Body); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}
