package meta

import (
	"net/url"
	"testing"
)

func TestChallenge(t *testing.T) {
	q := url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {"tok"}, "hub.challenge": {"42"}}
	if c, ok := Challenge(q, "tok"); !ok || c != "42" {
		t.Errorf("Challenge = %q, %v", c, ok)
	}
	if _, ok := Challenge(q, "other"); ok {
		t.Error("accepted a wrong token")
	}
	if _, ok := Challenge(q, ""); ok {
		t.Error("accepted an empty token")
	}
	q.Set("hub.mode", "unsubscribe")
	if _, ok := Challenge(q, "tok"); ok {
		t.Error("accepted another mode")
	}
}

func TestVerifySignature(t *testing.T) {
	body := []byte(`{"object":"page"}`)
	sig := Sign(body, "secret")
	if !VerifySignature(body, sig, "secret") {
		t.Error("rejected a valid signature")
	}
	for _, bad := range []string{"", sig[7:], "sha1=" + sig[7:], sig[:len(sig)-1] + "0", "sha256=zz"} {
		if bad != sig && VerifySignature(body, bad, "secret") {
			t.Errorf("accepted %q", bad)
		}
	}
	if VerifySignature([]byte("changed"), sig, "secret") {
		t.Error("accepted a signature of another body")
	}
}
