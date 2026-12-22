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
	tests := []struct{ data, id, value string }{
		{"", "fallback", ""},
		{"legacy_payload", "legacy_payload", "legacy_payload"},
		{"chat:{broken", "chat:{broken", "chat:{broken"},
		{`chat:{"a":""}`, `chat:{"a":""}`, `chat:{"a":""}`},
		{`chat:{"a":"x","v":""}`, "x", ""},
	}
	for _, tt := range tests {
		id, value, _ := Decode(tt.data, "fallback")
		if id != tt.id || value != tt.value {
			t.Errorf("Decode(%q) = %q, %q; want %q, %q", tt.data, id, value, tt.id, tt.value)
		}
	}
}
