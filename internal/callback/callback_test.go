package callback

import "testing"

func TestRoundTrip(t *testing.T) {
	tests := []struct{ id, value, data string }{
		{"approve", "", `chat:{"a":"approve"}`},
		{"pick", "42", `chat:{"a":"pick","v":"42"}`},
		{"q", `say "hi"`, `chat:{"a":"q","v":"say \"hi\""}`},
		{"a&b", "x<y>", `chat:{"a":"a&b","v":"x<y>"}`},
	}
	for _, tt := range tests {
		if got := Encode(tt.id, tt.value); got != tt.data {
			t.Errorf("Encode(%q, %q) = %s, want %s", tt.id, tt.value, got, tt.data)
		}
		id, value, ok := Decode(tt.data, "fallback")
		if id != tt.id || value != tt.value || ok != (tt.value != "") {
			t.Errorf("Decode(%s) = %q, %q, %v", tt.data, id, value, ok)
		}
	}
}

func TestDecodePassesThroughForeignData(t *testing.T) {
	tests := []struct {
		data, id, value string
		ok              bool
	}{
		{"", "fallback", "", false},
		{"legacy_payload", "legacy_payload", "legacy_payload", true},
		{"chat:{broken", "chat:{broken", "chat:{broken", true},
		{`chat:{"a":""}`, `chat:{"a":""}`, `chat:{"a":""}`, true},
		{`chat:{"a":"x","v":""}`, "x", "", true},
		{`chat:{"a":"x"}`, "x", "", false},
	}
	for _, tt := range tests {
		id, value, ok := Decode(tt.data, "fallback")
		if id != tt.id || value != tt.value || ok != tt.ok {
			t.Errorf("Decode(%q) = %q, %q, %t; want %q, %q, %t", tt.data, id, value, ok, tt.id, tt.value, tt.ok)
		}
	}
}
