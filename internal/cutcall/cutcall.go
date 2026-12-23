// Package cutcall is for tests of what happens when the context of a platform
// call ends while the call is under way.
package cutcall

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// Transport is an http.RoundTripper that sends its requests to a fake platform.
// During the first request that Match accepts it calls Cut, which is to end the
// caller's context. The platform receives that request all the same, but the
// caller gets the answer only if the request's own context is still going.
type Transport struct {
	Match func(*http.Request) bool
	Cut   context.CancelFunc

	once sync.Once
}

// Client returns an http.Client that uses t.
func (t *Transport) Client() *http.Client { return &http.Client{Transport: t} }

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.Match(r) {
		t.once.Do(t.Cut)
	}
	resp, err := http.DefaultTransport.RoundTrip(r.WithContext(context.WithoutCancel(r.Context())))
	if err != nil {
		return nil, err
	}
	select {
	case <-r.Context().Done():
		resp.Body.Close()
		return nil, r.Context().Err()
	case <-time.After(20 * time.Millisecond): // for a context that Cut ends
		return resp, nil
	}
}
