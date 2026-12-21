package secret

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSealOpen(t *testing.T) {
	key, err := DecodeKey(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Seal("xoxb-secret", key)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(s)
	if !IsSealed(raw) {
		t.Errorf("IsSealed(%s) = false", raw)
	}
	got, err := Open(s, key)
	if err != nil || got != "xoxb-secret" {
		t.Fatalf("Open = %q, %v", got, err)
	}
	other, _ := DecodeKey(strings.Repeat("cd", 32))
	if _, err := Open(s, other); err == nil {
		t.Error("Open with the wrong key succeeded")
	}
}

// TestOpenTypeScriptToken opens a token sealed by the TypeScript SDK's
// encryptToken with the key "ab" * 32.
func TestOpenTypeScriptToken(t *testing.T) {
	key, _ := DecodeKey(strings.Repeat("ab", 32))
	s := Sealed{Data: "WDR+PGNkADs2Si0=", IV: "AAECAwQFBgcICQoL", Tag: "wDPSdytKFomVLZaVnpNOVQ=="}
	if got, err := Open(s, key); err != nil || got != "xoxb-secret" {
		t.Errorf("Open = %q, %v", got, err)
	}
}

func TestDecodeKey(t *testing.T) {
	if _, err := DecodeKey("too-short"); err == nil {
		t.Error("no error for a short key")
	}
	if k, err := DecodeKey("q83vEjRWeJCrze8SNFZ4kKvN7xI0VniQq83vEjRWeJA="); err != nil || len(k) != 32 {
		t.Errorf("base64 key: %v", err)
	}
}
