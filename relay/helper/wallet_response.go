package helper

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// WalletResponse holds a completed HTTP result until its measured charge is durable.
// Ordinary stream frames and preparation pings continue to reach the client.
type WalletResponse struct {
	gin.ResponseWriter
	pending     bytes.Buffer
	file        *os.File
	streamFrame bytes.Buffer
	mediaTail   []byte
	terminal    bool
	writeErr    error
	released    bool

	// The adapter supplied a native failure body that is part of a billed
	// HTTP 200 response. Release it only after the usage has been recorded.
	BilledFailure bool
}

func (w *WalletResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *WalletResponse) StopStreamKeepAlive() {
	if parent, ok := w.ResponseWriter.(interface{ StopStreamKeepAlive() }); ok {
		parent.StopStreamKeepAlive()
	}
}

func (w *WalletResponse) stream() bool {
	return strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream")
}

func (w *WalletResponse) media() bool {
	kind := w.Header().Get("Content-Type")
	return strings.HasPrefix(kind, "audio/") || strings.HasPrefix(kind, "video/") || strings.HasPrefix(kind, "application/octet-stream")
}

func (w *WalletResponse) WriteHeaderNow() {
	if w.released || w.media() || w.stream() && !w.terminal {
		w.ResponseWriter.WriteHeaderNow()
	}
}

func (w *WalletResponse) WriteString(p string) (int, error) { return w.Write([]byte(p)) }

func (w *WalletResponse) Write(p []byte) (int, error) {
	if w.released {
		return w.ResponseWriter.Write(p)
	}
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if w.media() && len(p) > 0 {
		// Binary streams have no terminal event. Retain the last byte so
		// Content-Length clients cannot see a complete body before settlement.
		if len(w.mediaTail) > 0 {
			if _, err := w.ResponseWriter.Write(w.mediaTail); err != nil {
				w.writeErr = err
				return 0, err
			}
		}
		if len(p) > 1 {
			if _, err := w.ResponseWriter.Write(p[:len(p)-1]); err != nil {
				w.writeErr = err
				return 0, err
			}
		}
		w.mediaTail = append(w.mediaTail[:0], p[len(p)-1])
		return len(p), nil
	}
	if w.terminal || !w.stream() {
		return w.hold(p)
	}
	// Writers may split the event name, data and blank line across calls.
	// SSE events only become observable when the blank line arrives.
	w.streamFrame.Write(p)
	for {
		data := w.streamFrame.Bytes()
		end := bytes.Index(data, []byte("\n\n"))
		skip := 2
		if cr := bytes.Index(data, []byte("\r\n\r\n")); cr >= 0 && (end < 0 || cr < end) {
			end, skip = cr, 4
		}
		if end < 0 {
			break
		}
		event := w.streamFrame.Next(end + skip)
		if walletTerminalEvent(event) {
			w.terminal = true
			if _, err := w.hold(event); err != nil {
				return 0, err
			}
			_, err := w.hold(w.streamFrame.Next(w.streamFrame.Len()))
			if err != nil {
				return 0, err
			}
			break
		}
		if _, err := w.ResponseWriter.Write(event); err != nil {
			w.writeErr = err
			return 0, err
		}
	}
	return len(p), nil
}

func walletTerminalEvent(event []byte) bool {
	for _, line := range bytes.Split(event, []byte("\n")) {
		value, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		value = bytes.TrimSpace(value)
		if bytes.Equal(value, []byte("[DONE]")) {
			return true
		}
		frame := gjson.ParseBytes(value)
		switch frame.Get("type").String() {
		case "message_stop", "response.completed", "response.incomplete", "image_generation.completed", "image_edit.completed":
			return true
		}
		if frame.Get("choices.#(finish_reason!=null).finish_reason").Exists() || frame.Get("candidates.#(finishReason!=null).finishReason").Exists() {
			return true
		}
		if frame.Get("usage").IsObject() && frame.Get("choices.#").Int() == 0 && !frame.Get("type").Exists() {
			return true
		}
	}
	return false
}

func (w *WalletResponse) hold(data []byte) (int, error) {
	if w.file == nil && w.pending.Len()+len(data) <= 1<<20 {
		return w.pending.Write(data)
	}
	if w.file == nil {
		file, err := newWalletResponseFile()
		if err != nil {
			w.writeErr = err
			return 0, err
		}
		w.file = file
		if _, err = w.pending.WriteTo(file); err != nil {
			w.writeErr = err
			return 0, err
		}
	}
	n, err := w.file.Write(data)
	w.writeErr = err
	return n, err
}

func (w *WalletResponse) Flush() {
	if w.released || w.media() || w.stream() && !w.terminal {
		w.ResponseWriter.Flush()
	}
}

func (w *WalletResponse) Deliver() {
	if err := w.Finish(true); err != nil {
		w.writeErr = err
	}
}

func (w *WalletResponse) Finish(deliver bool) error {
	if w.released {
		return w.writeErr
	}
	w.released = true
	defer func() {
		if w.file != nil {
			_ = w.file.Close()
		}
	}()
	if w.writeErr != nil || !deliver {
		if !w.ResponseWriter.Written() {
			w.Header().Del("Content-Length")
			w.Header().Del("Content-Encoding")
		}
		return w.writeErr
	}
	if len(w.mediaTail) > 0 {
		if _, err := w.hold(w.mediaTail); err != nil {
			return err
		}
	}
	if w.streamFrame.Len() > 0 {
		if _, err := w.hold(w.streamFrame.Bytes()); err != nil {
			return err
		}
	}
	var data io.Reader = &w.pending
	if w.file != nil {
		if _, err := w.file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		data = w.file
	}
	_, err := io.Copy(w.ResponseWriter, data)
	if err == nil {
		w.ResponseWriter.Flush()
	}
	return err
}

var ErrWalletUsageNotSaved = errors.New("wallet usage outcome could not be recorded")
