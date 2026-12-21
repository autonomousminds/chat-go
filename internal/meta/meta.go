// Package meta holds what the adapters for Meta's platforms (WhatsApp,
// Messenger and Instagram) share: the webhook subscription handshake and the
// signature Meta puts on every webhook.
package meta

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strings"
)

// Challenge answers a webhook subscription request, a GET whose query holds
// hub.mode, hub.verify_token and hub.challenge. It returns the challenge to
// echo back and true when the mode is "subscribe" and the token matches
// verifyToken.
func Challenge(query url.Values, verifyToken string) (string, bool) {
	if query.Get("hub.mode") != "subscribe" || verifyToken == "" ||
		!hmac.Equal([]byte(query.Get("hub.verify_token")), []byte(verifyToken)) {
		return "", false
	}
	return query.Get("hub.challenge"), true
}

// VerifySignature reports whether signature, the X-Hub-Signature-256 header,
// is "sha256=" and the hex HMAC-SHA256 of body keyed with appSecret. It
// compares in constant time.
func VerifySignature(body []byte, signature, appSecret string) bool {
	hexSum, ok := strings.CutPrefix(signature, "sha256=")
	if !ok || len(hexSum) != 2*sha256.Size {
		return false
	}
	got, err := hex.DecodeString(hexSum)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(appSecret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// Sign returns the X-Hub-Signature-256 header for body, for tests.
func Sign(body []byte, appSecret string) string {
	mac := hmac.New(sha256.New, []byte(appSecret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}
