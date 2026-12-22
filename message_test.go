package chat_test

import (
	"bytes"
	"encoding/json"
	"testing"

	chat "github.com/autonomousminds/chat-go"
)

// FuzzMessageJSON checks that a stored message, which another version or the
// TypeScript SDK may have written, never panics, and that writing it again
// loses nothing.
func FuzzMessageJSON(f *testing.F) {
	f.Add([]byte(`{"_type":"chat:Message","id":"1","threadId":"slack:C1:1.2","text":"hi","formatted":{"type":"root","children":[{"type":"paragraph","children":[{"type":"strong","children":[{"type":"text","value":"hi"}]}]}]},` +
		`"raw":{"a":1},"author":{"userId":"U1","userName":"ann","fullName":"Ann","isBot":"unknown","isMe":false},"metadata":{"dateSent":"2026-01-02T03:04:05.000Z","edited":true,"editedAt":"2026-01-02T03:04:06.000Z"},` +
		`"attachments":[{"type":"image","url":"https://example.com/a.png","width":1,"fetchMetadata":{"k":"v"}}],"isMention":true,"links":[{"url":"https://example.com","title":"T"}]}`))
	f.Add([]byte(`{"id":"1","replyTo":{"id":"0","formatted":null},"author":null,"metadata":{"dateSent":"0001-01-01T00:00:00Z"},"attachments":[null],"formatted":{"type":"root","children":[null,{"type":"new"}]}}`))
	f.Add([]byte(`null`))
	f.Fuzz(func(t *testing.T, data []byte) {
		var m chat.Message
		if err := json.Unmarshal(data, &m); err != nil {
			return
		}
		_ = m.Markdown()
		once, err := json.Marshal(&m)
		if err != nil {
			t.Fatalf("a message that was read cannot be written: %v", err)
		}
		var again chat.Message
		if err := json.Unmarshal(once, &again); err != nil {
			t.Fatalf("reading %s: %v", once, err)
		}
		twice, err := json.Marshal(&again)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(once, twice) {
			t.Errorf("written once:  %s\nwritten twice: %s", once, twice)
		}
	})
}
