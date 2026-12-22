// Package callback encodes a button's action ID and value into the one
// string that platforms such as WhatsApp, Telegram and Twilio send back
// when the button is pressed.
//
// The format is the TypeScript SDK's: "chat:" followed by the JSON object
// {"a": actionID, "v": value}, with "v" left out when there is no value.
package callback

import (
	"encoding/json"
	"strings"
)

const prefix = "chat:"

// Encode returns the callback data for a button. An empty value is left
// out.
func Encode(actionID, value string) string {
	payload := struct {
		A string `json:"a"`
		V string `json:"v,omitempty"`
	}{actionID, value}
	// "&", "<" and ">" stay as they are, as in JSON.stringify: escaped, each
	// takes six bytes of the platform's limit.
	var b strings.Builder
	b.WriteString(prefix)
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload) // two strings always encode
	return strings.TrimSuffix(b.String(), "\n")
}

// IsChat reports whether data was made by Encode.
func IsChat(data string) bool { return strings.HasPrefix(data, prefix) }

// Decode returns the action ID and value encoded in data.
//
// Empty data decodes to fallbackActionID and no value. Data that Encode did
// not make, or whose JSON is malformed, is passed through as both the action
// ID and the value, so payloads from older bots and other tools still route.
// ok reports whether data held a value.
func Decode(data, fallbackActionID string) (actionID, value string, ok bool) {
	if data == "" {
		return fallbackActionID, "", false
	}
	rest, found := strings.CutPrefix(data, prefix)
	if !found {
		return data, data, true
	}
	var payload struct {
		A *string `json:"a"`
		V *string `json:"v"`
	}
	if err := json.Unmarshal([]byte(rest), &payload); err != nil || payload.A == nil || *payload.A == "" {
		return data, data, true
	}
	if payload.V == nil {
		return *payload.A, "", false
	}
	return *payload.A, *payload.V, true
}
