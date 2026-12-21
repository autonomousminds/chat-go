package gmail

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestReplyAllSkipsTheMailboxAndHiddenRecipients(t *testing.T) {
	source := mustParse(t, "From: sender@example.com",
		"Reply-To: replies@example.com",
		"To: Agent@example.com, visible@example.com, replies@example.com, CaseSensitive@example.com, casesensitive@example.com",
		"Cc: visible@example.com, colleague@example.com",
		"Bcc: hidden@example.com",
		"Subject: review",
		"Message-ID: <original@example.com>",
		"", "review")
	c, err := ExtractContinuation(source, "agent@example.com", true)
	if err != nil {
		t.Fatal(err)
	}
	out := mustCompose(t, Outgoing{From: "agent@example.com", Continuation: c, Text: "reviewed"})
	if got := addresses(out.To); !reflect.DeepEqual(got, []string{"replies@example.com", "visible@example.com", "CaseSensitive@example.com", "casesensitive@example.com"}) {
		t.Errorf("To %v", got)
	}
	if got := addresses(out.Cc); !reflect.DeepEqual(got, []string{"colleague@example.com"}) {
		t.Errorf("Cc %v", got)
	}
	if out.MessageID != "" || !strings.Contains(out.References, "<original@example.com>") {
		t.Errorf("headers %+v", out)
	}

	private := mustCompose(t, Outgoing{From: "agent@example.com", Continuation: c, To: []Address{{Address: "selected@example.com"}}, Cc: []Address{}, Text: "(private only) Please sign in"})
	if got := addresses(private.To); !reflect.DeepEqual(got, []string{"selected@example.com"}) || private.Cc != nil || private.Subject != "review" {
		t.Errorf("private reply %+v", private)
	}
}

func TestReplyGoesToReplyToAndKeepsThreading(t *testing.T) {
	source := mustParse(t, "From: Sender <sender@example.com>",
		"Reply-To: replies@example.com",
		"To: agent@example.com",
		"Cc: other@example.com",
		"Subject: =?UTF-8?B?UmV2aWV3IOKckw==?=",
		"Message-ID: <original@example.com>",
		"References: <parent@example.com>",
		"Content-Type: text/plain; charset=utf-8",
		"", "please review", "")
	if source.Subject != "Review ✓" || source.From.Name != "Sender" {
		t.Errorf("source %+v", source)
	}
	c, err := ExtractContinuation(source, "agent@example.com", false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.To, []Address{{Address: "replies@example.com"}}) || c.ThreadID != "def456" || c.Cc != nil ||
		!reflect.DeepEqual(c.References, []string{"<parent@example.com>", "<original@example.com>"}) {
		t.Errorf("continuation %+v", c)
	}
	reply := mustCompose(t, Outgoing{From: "agent@example.com", Continuation: c, Text: "reviewed ✓",
		Attachments: []File{{Filename: "result.txt", MIMEType: "text/plain", Data: []byte("result")}}})
	if strings.TrimSpace(reply.Text) != "reviewed ✓" || reply.Subject != "Review ✓" || reply.Cc != nil {
		t.Errorf("reply %+v", reply)
	}
	if len(reply.Attachments) != 1 || string(reply.Attachments[0].Data) != "result" || reply.Attachments[0].Filename != "result.txt" {
		t.Errorf("attachments %+v", reply.Attachments)
	}
	// The continuation's JSON matches the TypeScript SDK's.
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(c); err != nil {
		t.Fatal(err)
	}
	data := strings.TrimSpace(buf.String())
	want := `{"mailbox":"agent@example.com","threadId":"def456","messageId":"abc123","subject":"Review ✓","inReplyTo":"<original@example.com>","references":["<parent@example.com>","<original@example.com>"],"to":[{"address":"replies@example.com"}]}`
	if data != want {
		t.Errorf("JSON %s", data)
	}
}

func TestComposeKeepsAddressCase(t *testing.T) {
	out := mustCompose(t, Outgoing{From: "agent@example.com", To: []Address{{Address: "CaseSensitive@example.com", Name: "Zoë"}}, Subject: "Grüße", Text: "hello"})
	if out.To[0].Address != "CaseSensitive@example.com" || out.To[0].Name != "Zoë" || out.Subject != "Grüße" || out.Text != "hello" {
		t.Errorf("parsed %+v", out)
	}
}

func TestHTMLBodies(t *testing.T) {
	tests := []struct {
		name, html, want string
	}{
		{"formatting", "<p>Hello <strong>world</strong></p>", "Hello world"},
		{"blocks and links", `<div>Hi</div><p>See <a href="https://x.dev">the docs</a></p><ul><li>one</li><li>two</li></ul><script>alert(1)</script>`, "Hi\nSee the docs [https://x.dev]\n\n * one\n * two"},
		{"below the depth limit", strings.Repeat("<span>", 64) + "nested" + strings.Repeat("</span>", 64), "nested"},
	}
	for _, tt := range tests {
		e := mustParse(t, "From: a@example.com", "Content-Type: text/html; charset=utf-8", "", tt.html)
		if e.Text != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, e.Text, tt.want)
		}
	}
	deep := "<p>before</p>" + strings.Repeat("<span>", 20_000) + "nested" + strings.Repeat("</span>", 20_000) + "<p>after</p>"
	e := mustParse(t, "Content-Type: text/html; charset=utf-8", "", deep)
	if !strings.Contains(e.Text, "before") || !strings.Contains(e.Text, "...") || !strings.Contains(e.Text, "after") || strings.Contains(e.Text, "nested") {
		t.Errorf("deep HTML %q", e.Text)
	}
	if strings.TrimRight(e.HTML, "\r\n") != deep {
		t.Error("the HTML body was not kept")
	}
	preferred := mustCompose(t, Outgoing{From: "sender@example.com", To: []Address{{Address: "agent@example.com"}}, Text: "preferred", HTML: deep})
	if strings.TrimSpace(preferred.Text) != "preferred" {
		t.Errorf("plain text not preferred: %q", preferred.Text)
	}
}

func TestCharsetsAndEncodings(t *testing.T) {
	e := mustParse(t, "From: =?ISO-8859-1?Q?Andr=E9?= <andre@example.com>",
		"Subject: =?windows-1252?Q?caf=E9?=",
		"Content-Type: text/plain; charset=iso-8859-1",
		"Content-Transfer-Encoding: quoted-printable",
		"", "D=E9j=E0 vu, soft=", "break")
	if e.From.Name != "André" || e.Subject != "café" || e.Text != "Déjà vu, softbreak" {
		t.Errorf("parsed %q %q %q", e.From.Name, e.Subject, e.Text)
	}
}

func TestForwardedMessageIsAnAttachment(t *testing.T) {
	parsed := mustCompose(t, Outgoing{From: "employee@example.com", To: []Address{{Address: "agent@example.com"}}, Subject: "handoff", Text: "please review",
		Attachments: []File{{Filename: "forwarded.eml", MIMEType: "message/rfc822", Data: []byte("From: outsider@example.com\r\n\r\nexternal request")}}})
	if parsed.From.Address != "employee@example.com" || len(parsed.Attachments) != 1 || parsed.Attachments[0].MIMEType != "message/rfc822" || strings.TrimSpace(parsed.Text) != "please review" {
		t.Errorf("parsed %+v", parsed)
	}
}

func TestComposeAndExtractRefuseUnsafeInput(t *testing.T) {
	if _, err := Compose(Outgoing{From: "agent@example.com", To: []Address{{Address: "a@example.com"}}, Subject: "hello\r\nBcc: evil@example.com", Text: "x"}); err == nil {
		t.Error("header injection in the subject was composed")
	}
	if _, err := Compose(Outgoing{From: "agent@example.com", To: []Address{{Address: "a@example.com\r\nBcc: evil@example.com"}}, Text: "x"}); err == nil {
		t.Error("header injection in an address was composed")
	}
	if _, err := Compose(Outgoing{From: "agent@example.com", Text: "x"}); err == nil {
		t.Error("an email without recipients was composed")
	}
	noID := mustParse(t, "From: a@example.com", "", "hello")
	if _, err := ExtractContinuation(noID, "agent@example.com", false); err == nil {
		t.Error("a continuation without a Message-ID was extracted")
	}
}

func TestParseLimits(t *testing.T) {
	if _, err := ParseMessage(&Message{Raw: "!!"}); !errors.Is(err, ErrFormat) {
		t.Errorf("bad base64: %v", err)
	}
	huge := strings.Repeat("A", base64.RawURLEncoding.EncodedLen(MaxMessageSize+1))
	if _, err := ParseMessage(&Message{Raw: huge}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("huge message: %v", err)
	}
	bigHeader := base64.RawURLEncoding.EncodeToString([]byte("X-Big: " + strings.Repeat("a", maxHeaderSize) + "\r\n\r\nbody"))
	if _, err := ParseMessage(&Message{Raw: bigHeader}); !errors.Is(err, ErrFormat) {
		t.Errorf("big header: %v", err)
	}
}

// mustParse parses an email made of lines joined with CRLF, as the
// message abc123 in thread def456.
func mustParse(t *testing.T, lines ...string) *Email {
	t.Helper()
	e, err := ParseMessage(&Message{Reference: Reference{ID: "abc123", ThreadID: "def456", LabelIDs: []string{"INBOX"}},
		InternalDate: "1788481753000", Raw: base64.RawURLEncoding.EncodeToString([]byte(strings.Join(lines, "\r\n")))})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// mustCompose composes out and parses the result.
func mustCompose(t *testing.T, out Outgoing) *Email {
	t.Helper()
	raw, err := Compose(out)
	if err != nil {
		t.Fatal(err)
	}
	e, err := ParseMessage(&Message{Reference: Reference{ID: "sent1", ThreadID: "def456"}, Raw: raw})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func addresses(list []Address) []string {
	var out []string
	for _, a := range list {
		out = append(out, a.Address)
	}
	return out
}
