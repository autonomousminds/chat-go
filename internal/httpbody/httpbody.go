// Package httpbody reads the bodies of webhook requests.
package httpbody

import (
	"errors"
	"io"
	"net/http"
)

// Read reads a request's body of at most limit bytes. When it cannot, it
// answers the request, with 413 for a body that is too large and 400 for one
// that did not arrive, and reports false.
func Read(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if errors.As(err, new(*http.MaxBytesError)) {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return nil, false
	}
	if err != nil {
		http.Error(w, "cannot read body", http.StatusBadRequest)
		return nil, false
	}
	return body, true
}
