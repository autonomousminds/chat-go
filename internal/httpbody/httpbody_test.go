package httpbody_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/autonomousminds/chat-go/internal/httpbody"
)

func TestRead(t *testing.T) {
	tests := []struct {
		name   string
		body   io.Reader
		want   string
		ok     bool
		status int
	}{
		{"empty", strings.NewReader(""), "", true, http.StatusOK},
		{"at the limit", strings.NewReader("12345"), "12345", true, http.StatusOK},
		{"over the limit", strings.NewReader("123456"), "", false, http.StatusRequestEntityTooLarge},
		{"cut off", io.MultiReader(strings.NewReader("12"), iotest.ErrReader(io.ErrUnexpectedEOF)), "", false, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			got, ok := httpbody.Read(w, httptest.NewRequest(http.MethodPost, "/", tt.body), 5)
			if string(got) != tt.want || ok != tt.ok || w.Code != tt.status {
				t.Errorf("Read = %q, %t with status %d, want %q, %t with status %d", got, ok, w.Code, tt.want, tt.ok, tt.status)
			}
		})
	}
}
