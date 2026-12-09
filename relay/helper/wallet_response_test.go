package helper

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestWalletResponseDelaysCompletionUntilRecorded(t *testing.T) {
	for _, tc := range []struct{ name, ordinary, end string }{
		{"chat", "data: {\"choices\":[{\"delta\":{\"content\":\"stop [DONE]\"},\"finish_reason\":null}]}\n\n", "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"},
		{"messages", "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3}}}\n\n", "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"},
		{"responses", "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"end\"}\n\n", "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"},
		{"gemini", "data: {\"candidates\":[{\"content\":{}}]}\r\n\r\n", "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\r\n\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			w := &WalletResponse{ResponseWriter: c.Writer}
			w.Header().Set("Content-Type", "text/event-stream")
			begin := ": ping\n\n" + tc.ordinary
			for _, ch := range []byte(begin + tc.end) {
				if _, err := w.Write([]byte{ch}); err != nil {
					t.Fatal(err)
				}
			}
			w.Flush()
			if rec.Body.String() != begin {
				t.Fatalf("before receipt got %q", rec.Body.String())
			}
			w.Deliver()
			if err := w.Finish(true); err != nil {
				t.Fatal(err)
			}
			if rec.Body.String() != begin+tc.end {
				t.Fatalf("after receipt got %q", rec.Body.String())
			}
		})
	}
}

func TestWalletResponseBufferAndFailure(t *testing.T) {
	for _, deliver := range []bool{false, true} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		w := &WalletResponse{ResponseWriter: c.Writer}
		data := []byte(strings.Repeat("x", 1<<20+1))
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
		w.Flush()
		if rec.Body.Len() != 0 || w.file == nil {
			t.Fatal("large response was not withheld")
		}
		if err := w.Finish(deliver); err != nil {
			t.Fatal(err)
		}
		if deliver && !bytes.Equal(rec.Body.Bytes(), data) || !deliver && rec.Body.Len() != 0 {
			t.Fatalf("unexpected bytes delivered: %d", rec.Body.Len())
		}
	}
}
