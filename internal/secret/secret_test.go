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

func TestDamagedSecrets(t *testing.T) {
	key, _ := DecodeKey(strings.Repeat("ab", 32))
	good, err := Seal("token", key)
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]Sealed{
		"data is not base64": {Data: "!", IV: good.IV, Tag: good.Tag},
		"short nonce":        {Data: good.Data, IV: "AAEC", Tag: good.Tag},
		"wrong tag":          {Data: good.Data, IV: good.IV, Tag: good.IV},
	} {
		if got, err := Open(s, key); err == nil {
			t.Errorf("%s: opened as %q", name, got)
		}
	}
	short := []byte("short")
	if _, err := Seal("token", short); err == nil {
		t.Error("sealed with a key of the wrong size")
	}
	if _, err := Open(good, short); err == nil {
		t.Error("opened with a key of the wrong size")
	}
	for _, raw := range []string{`"token"`, `{"data":"a","iv":"b"}`, `{"data":"a","iv":"b","tag":1}`} {
		if IsSealed([]byte(raw)) {
			t.Errorf("IsSealed(%s) = true", raw)
		}
	}
	if _, err := DecodeKey("not base64!"); err == nil {
		t.Error("decoded a key that is not base64")
	}
}
