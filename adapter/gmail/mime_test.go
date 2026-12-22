package gmail

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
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

// Leaving the mailbox out must not leave the reply without a recipient.
func TestReplyAllToTheMailboxItself(t *testing.T) {
	source := mustParse(t, "From: agent@example.com", "To: agent@example.com", "Cc: ann@example.com", "Message-ID: <a@example.com>", "", "note to self")
	c, err := ExtractContinuation(source, "agent@example.com", true)
	if err != nil {
		t.Fatal(err)
	}
	if to, cc := addresses(c.To), addresses(c.Cc); !reflect.DeepEqual(to, []string{"agent@example.com"}) || !reflect.DeepEqual(cc, []string{"ann@example.com"}) {
		t.Errorf("To %v, Cc %v", to, cc)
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
		{"blocks and links", `<div>Hi</div><p>See <a href="https://x.dev">the docs</a></p><ul><li>one</li><li>two</li></ul><script>alert(1)</script>`, "Hi\n\nSee the docs [https://x.dev]\n\n * one\n * two"},
		{"blocks after text", "Hello<div>World</div><div><br></div><div>Bye</div>", "Hello\nWorld\n\nBye"},
		{"end tags left out", "<head><title>t</title><p>One<p>Two<ul><li>a<li>b</ul><table><tr><td>c<td>d<tr><td>e</table>", "One\n\nTwo\n\n * a\n * b\n\nc\td\ne"},
		{"many unclosed paragraphs", strings.Repeat("<p>a", 300), strings.TrimSpace(strings.Repeat("a\n\n", 300))},
		{"escaped markup", "<p>&amp;lt;b&amp;gt; &lt;i&gt; a?b=1&amp;copy=2</p>", "&lt;b&gt; <i> a?b=1&copy=2"},
		{"quotes and numbers", "<ol><li>a</li><li>b</li></ol><blockquote>old<div>text</div></blockquote>new", " 1. a\n 2. b\n\n> old\n> text\n\nnew"},
		{"nested lists", "<ol><li>a<ul><li>b<br>c</li></ul></li><li>d</li></ol>e", " 1. a\n     * b\n       c\n 2. d\n\ne"},
		{"paragraphs in a list", "<ul><li><p>a</p><p>b</p></li><li><p>c</p></li></ul>", " * a\n\n   b\n\n * c"},
		{"empty list item", "<ul><li></li><li>b</li></ul>", " *\n * b"},
		{"list numbers", `<ol start="3"><li>a<li value=7>b<li>c</ol><ol type=a start=26><li>d<li>e</ol><ol type=I start=4><li>f</ol><ol type=i start=0><li>g</ol>`,
			" 3. a\n 7. b\n 8. c\n\n z. d\n aa. e\n\n IV. f\n\n 0. g"},
		{"preformatted", "<pre>a\n  b</pre>  c  <b> d</b>", "a\n  b\n\nc d"},
		{"mail link", `<a href="mailto:a@example.com">a@example.com</a>`, "a@example.com"},
		{"spaces in a link", "<a href='https://x.dev'>\n <b>docs</b>\n</a>, <a href='https://x.dev'> https://x.dev </a>.", "docs [https://x.dev], https://x.dev ."},
		{"link around a block or an image", "<a href=https://x.dev><div>Go</div></a><p><a href=https://y.dev><img src=a></a></p><ul><li><a href=https://z.dev></a></ul>", "Go\n[https://x.dev]\n\n[https://y.dev]\n\n * [https://z.dev]"},
		{"line break written as an end tag", "a</br>b", "a\nb"},
		{"unmatched end tags", strings.Repeat("<b>", 10) + "a</i></p>b", "ab"},
		{"self-closing tags", `one<p/>two<script/>alert(1)</script><br/><a href=https://x.dev/>docs</a>` + strings.Repeat("<o:p/>", 300) + ".", "one\n\ntwo\ndocs [https://x.dev/]."},
		{"centred blocks", "<center>a</center><center>b</center><main>c</main>d", "a\nb\nc\nd"},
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

func TestUnusualCharsets(t *testing.T) {
	tests := []struct{ name, contentType, body, want string }{
		{"no longer decoded", "text/plain; charset=iso-2022-kr", "hello", "hello"},
		{"undefined", "text/plain; charset=x-user-defined", "caf\xe9", "café"},
		{"big-endian byte order mark", "text/plain; charset=utf-16", "\xfe\xff\x00h\x00i", "hi"},
		{"named in the HTML", "text/html", "<meta charset=windows-1251><p>\xcf\xf0\xe8</p>", "При"},
		{"seven-bit Japanese named in the HTML", "text/html", "<meta charset=iso-2022-jp><p>\x1b$BF|K\\\x1b(B</p>", "日本"},
		{"UTF-8 under another name", "text/html", "<meta charset=windows-1251><p>é</p>", "é"},
		{"UTF-8 with an escape under another name", "text/html", "<meta charset=windows-1251><p>é \x1b[1m</p>", "é \x1b[1m"},
		{"named nowhere", "text/html", "<p>caf\xe9</p>", "café"},
	}
	for _, tt := range tests {
		if e := mustParse(t, "Content-Type: "+tt.contentType, "", tt.body); strings.TrimSpace(e.Text) != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, e.Text, tt.want)
		}
	}
}

// Some mailers cut a long header between the bytes of a character.
func TestCharactersSplitOverEncodedWords(t *testing.T) {
	for _, words := range []string{
		"=?gb2312?B?ysC9?= =?GB2312?B?57rD?=",
		"=?gb2312?B?ysC9?=\r\n =?gb2312?Q?=E7=BA=C3?=",
		"=?utf-8?B?5LiW55U=?= =?utf-8?B?jOWlvQ==?=",
	} {
		e := mustParse(t, "From: "+words+" <a@example.com>", "To: "+words+" <b@example.com", "Subject: Re: "+words+" =?utf-8?Q?=C3=A9?= x", "", "hi")
		if e.From.Name != "世界好" || e.To[0].Name != "世界好" || e.Subject != "Re: 世界好é x" {
			t.Errorf("%q: from %q, to %q, subject %q", words, e.From.Name, e.To[0].Name, e.Subject)
		}
	}
	for _, address := range []string{"=?UTF-8?Q?tag?=@example.org", "=?UTF-8?Q?tag?=x@example.org"} {
		for _, from := range []string{address, "Ann <" + address + ">", "Smith, Ann <" + address + ">"} {
			if e := mustParse(t, "From: "+from, "", "hi"); e.From == nil || e.From.Address != address {
				t.Errorf("From %q: %+v", from, e.From)
			}
		}
	}
	for in, want := range map[string]string{
		"=?utf-8?B?SGVsbG8?=":                "Hello", // no padding
		"Re: =?utf-8?Q?50%=?= off":           "Re: 50%= off",
		"=?gb2312?B?!!?= =?gb2312?B?57rD?=":  "=?gb2312?B?!!?= 绾\uFFFD",
		"=?utf-8?Q?a?= b =?utf-8?Q?c?=":      "a b c",
		"=?utf-8?Q?a\u00a0b?= =?utf-8?Q?c?=": "a\u00a0bc",
	} {
		if got := decodeWords(in); got != want {
			t.Errorf("decodeWords(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAddressesMailClientsAccept(t *testing.T) {
	tests := []struct {
		name, header string
		want         []Address
	}{
		{"address as name", "ann@example.com <ann@example.com>", []Address{{"ann@example.com", "ann@example.com"}}},
		{"brackets in name", "Ann Lee [Acme] <ann@example.com>", []Address{{"ann@example.com", "Ann Lee [Acme]"}}},
		{"comma in name", "Acme, Inc. <a@example.com>, b@example.com", []Address{{"a@example.com", "Acme, Inc."}, {Address: "b@example.com"}}},
		{"entry without an address", "undisclosed, b@example.com, <c@example.com>", []Address{{Address: "b@example.com"}, {Address: "c@example.com"}}},
		{"group", "Team: a@example.com, b@example.com;, c@example.com", []Address{{Address: "a@example.com"}, {Address: "b@example.com"}, {Address: "c@example.com"}}},
		{"group with a malformed entry", "Team: a@example.com, oops;, c@example.com", []Address{{Address: "a@example.com"}, {Address: "c@example.com"}}},
		{"empty group", "undisclosed-recipients:;", nil},
		{"unknown charset", "=?x-none?Q?Bob?= <b@example.com>", []Address{{"b@example.com", "Bob"}}},
		{"comma in an encoded word", "=?utf-8?Q?Lee,_Ann?= <a@example.com>", []Address{{"a@example.com", "Lee, Ann"}}},
		{"encoded word in quotes", `"=?utf-8?Q?Lee,_J=C3=B6rg?=" <a@example.com>`, []Address{{"a@example.com", "Lee, Jörg"}}},
		{"separators in quotes", `"Lee, <x@example.com>" <a@example.com>, oops`, []Address{{"a@example.com", "Lee, <x@example.com>"}}},
		{"unclosed quote", `"Bob <b@example.com>`, []Address{{"b@example.com", "Bob"}}},
		{"at sign in a name", "Ann @ Acme ann@example.com", []Address{{"ann@example.com", "Ann @ Acme"}}},
		{"comment as name", "b@example.com (Bob Lee), oops", []Address{{"b@example.com", "Bob Lee"}}},
		{"parenthesis in quotes", `"Ops (On-call" ops@example.com`, []Address{{"ops@example.com", "Ops (On-call"}}},
		{"dots phones allow", "a..b.@example.com", []Address{{Address: "a..b.@example.com"}}},
		{"line break in a name", "=?utf-8?Q?a=0D=0ABcc:_x?= <a@example.com>", []Address{{"a@example.com", "a Bcc: x"}}},
		{"no address", "<>", nil},
	}
	for _, tt := range tests {
		if got := mustParse(t, "To: "+tt.header, "", "x").To; !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: %+v, want %+v", tt.name, got, tt.want)
		}
	}
	two := mustParse(t, "To: a@example.com", "To: b@example.com", "", "x")
	if got := addresses(two.To); !reflect.DeepEqual(got, []string{"a@example.com", "b@example.com"}) {
		t.Errorf("two To headers: %v", got)
	}
}

func TestSenderIsNotGuessed(t *testing.T) {
	tests := []struct {
		name, header string
		want         string // the sender's address, or "" for none
	}{
		{"address as name", "From: ceo@example.com <ann@example.org>", "ann@example.org"},
		{"address in a comment", "From: (ceo@example.com) ann@example.org", "ann@example.org"},
		{"address in an encoded word", "From: =?utf-8?Q?ceo=40example.com?= ann@example.org", "ann@example.org"},
		{"address in quotes", `From: "ceo@example.com"@example.org`, `"ceo@example.com"@example.org`},
		{"the same address twice", "From: ann@example.org, Ann <Ann@example.org>", "ann@example.org"},
		{"two addresses", "From: ceo@example.com, Ann <ann@example.org>", ""},
		{"no separator", "From: ceo@example.com ann@example.org", ""},
		{"two in brackets", "From: <ceo@example.com> <ann@example.org>", ""},
		{"text after brackets", "From: <ceo@example.com>ann@example.org", ""},
		{"two at signs", "From: ceo@example.com@example.org", ""},
		{"two fields", "From: ceo@example.com\r\nFrom: ann@example.org", ""},
		{"space before the colon", "From : ceo@example.com\r\nFrom: ann@example.org", ""},
		{"byte order mark before the name", "X: y\r\n\uFEFFFrom: ceo@example.com\r\nFrom: ann@example.org", "ann@example.org"},
	}
	for _, tt := range tests {
		var got string
		if from := mustParse(t, tt.header, "", "x").From; from != nil {
			got = from.Address
		}
		if got != tt.want {
			t.Errorf("%s: sender %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestReplyToMalformedMail(t *testing.T) {
	source := mustParse(t, "From: ann@example.com <ann@example.com>",
		"Reply-To: a..b.@example.com",
		"To: agent@example.com, a..b.@example.com, bob@example.com",
		"Subject: =?utf-8?Q?plan=0D=0ABcc:_evil@example.com?=",
		"Message-ID: <m1@example.com> (added by relay)",
		"References: <"+strings.Repeat("a", maxHeaderLen)+"> <m0@example.com>",
		"", "hi")
	c, err := ExtractContinuation(source, "agent@example.com", true)
	if err != nil {
		t.Fatal(err)
	}
	reply := mustCompose(t, Outgoing{From: "agent@example.com", Continuation: c, Text: "x"})
	if got := addresses(reply.To); !reflect.DeepEqual(got, []string{"ann@example.com", "bob@example.com"}) {
		t.Errorf("To %v", got)
	}
	if reply.Subject != "plan Bcc: evil@example.com" || reply.References != "<m0@example.com> <m1@example.com>" {
		t.Errorf("subject %q, references %q", reply.Subject, reply.References)
	}
}

func TestMalformedHeaders(t *testing.T) {
	for name, src := range map[string]string{
		"mbox line":      "From a@example.com Mon Jan  1\nFrom: a@example.com\nSubject: hi\n\nbody",
		"junk line":      "From: a@example.com\njunk\n more junk\nSubject: hi\n\nbody",
		"space in name":  "From: a@example.com\nX Foo: bar\nSubject : hi\n\nbody",
		"folded subject": "From: a@example.com\nSubject:\n hi\n\nbody",
	} {
		if e := mustParse(t, src); e.From == nil || e.Subject != "hi" || e.Text != "body" {
			t.Errorf("%s: %+v", name, e)
		}
	}
	if e := mustParse(t, "From: a@example.com", "Subject: caf\xe9"); e.Subject != "café" || e.Text != "" {
		t.Errorf("no body: subject %q, text %q", e.Subject, e.Text)
	}
}

func TestBodies(t *testing.T) {
	multi := func(subtype string, parts ...string) string {
		return "Content-Type: multipart/" + subtype + "; boundary=\"b\"\n\n--b\n" + strings.Join(parts, "\n--b\n") + "\n--b--\n"
	}
	tests := []struct{ name, src, want string }{
		{"unquoted boundary", "Content-Type: multipart/mixed; boundary=----=_Part_1\n\n------=_Part_1\nContent-Type: text/plain\n\nhello\n------=_Part_1--\n", "hello"},
		{"cut off", "Content-Type: multipart/mixed; boundary=b\n\n--b\n\nhello", "hello"},
		{"no boundary", "Content-Type: multipart/mixed\n\nhello", "hello"},
		{"longer boundary line", multi("mixed", "\none\n--bc\ntwo"), "one\n--bc\ntwo"},
		{"nested", multi("mixed", "Content-Type: multipart/alternative; boundary=bb\n\n--bb\n\nplain\n--bb\nContent-Type: text/html\n\n<p>html</p>", "\nafter"), "plain\nafter"},
		{"malformed part header", multi("mixed", "Content-Type: text/plain\njunk\n\nhello"), "hello"},
		{"part without a header", multi("mixed", "hello"), "hello"},
		{"blank plain text", multi("alternative", "Content-Type: text/plain\n\n \n", "Content-Type: text/html\n\n<p>full</p>"), "full"},
		{"alternative of an attachment", multi("alternative", "Content-Type: text/calendar\n\nBEGIN"), ""},
		{"plain then HTML", multi("mixed", "\nplain", "Content-Type: text/html\n\n<p>footer</p>"), "plain\nfooter"},
		{"named text", multi("mixed", "\none", "Content-Type: text/plain; name=notes.txt\n\ntwo"), "one\ntwo"},
		{"stray parameter", "Content-Type: text/html; charset=utf-8; foo\n\n<p>hi</p>", "hi"},
		{"no subtype", "Content-Type: text\n\nhello", "hello"},
		{"comment", "Content-Type: text/plain; charset=iso-8859-2 (Latin 2)\n\n\xb1", "ą"},
		{"CRLF", "Content-Transfer-Encoding: base64\n\nYQ0KYg==", "a\nb"},
		{"byte order mark", "Content-Type: text/plain; charset=utf-8\n\n\uFEFFhi", "hi"},
		{"base64 without padding", "Content-Transfer-Encoding: base64\n\naGVsbG8", "hello"},
		{"base64 with junk and joined blocks", "Content-Transfer-Encoding: base64\n\naGV*sbG8=\n aGVsbG8=", "hellohello"},
		{"quoted-printable errors", "Content-Transfer-Encoding: quoted-printable\n\na =ZZ \x01 =c3=a9 \n100% =  \ndone=", "a =ZZ \x01 é\n100% done"},
		{"undeclared Latin 1", "Content-Type: text/plain; charset=us-ascii\n\ncaf\xe9", "café"},
		{"flowed", "Content-Type: text/plain; format=flowed\n\nA long \nline.\n> quoted \n> more \n-- \nsig\n from", "A long line.\n> quoted more \n-- \nsig\nfrom"},
		{"flowed DelSp", "Content-Type: text/plain; format=flowed; delsp=yes\n\n日本 \n語", "日本語"},
	}
	for _, tt := range tests {
		if got := mustParse(t, tt.src).Text; got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestAttachmentHeaders(t *testing.T) {
	tests := []struct{ name, header, wantName, wantType string }{
		{"unquoted spaces", "Content-Type: application/pdf; name=my file.pdf\nContent-Disposition: attachment; filename=my file.pdf", "my file.pdf", "application/pdf"},
		{"RFC 2231 charset", "Content-Type: application/pdf\nContent-Disposition: attachment; filename*=iso-8859-1'en'caf%E9.pdf", "café.pdf", "application/pdf"},
		{"RFC 2231 sections", "Content-Type: application/pdf\nContent-Disposition: attachment; filename*1=\".pdf\";\n filename*0*=utf-8''caf%C3%A9", "café.pdf", "application/pdf"},
		{"encoded word", "Content-Type: application/pdf; name=\"=?utf-8?B?Y2Fmw6kucGRm?=\"", "café.pdf", "application/pdf"},
		{"semicolon in quotes", "Content-Type: image/png; name=\"a;b \\\"c\\\".png\"", `a;b "c".png`, "image/png"},
		{"Windows path", "Content-Type: image/png; name=\"C:\\tmp\\a.png\"", `C:\tmp\a.png`, "image/png"},
		{"no name", "Content-Type: image/png", "attachment", "image/png"},
		{"text file", "Content-Type: text/plain\nContent-Disposition: ATTACHMENT; filename=\"a.txt\"", "a.txt", "text/plain"},
	}
	for _, tt := range tests {
		e := mustParse(t, "Content-Type: multipart/mixed; boundary=b\n\n--b\n\nhello\n--b\n"+tt.header+"\nContent-Transfer-Encoding: quoted-printable\n\na\r\nb\n--b--\n")
		if e.Text != "hello" || len(e.Attachments) != 1 {
			t.Errorf("%s: text %q, %d attachments", tt.name, e.Text, len(e.Attachments))
			continue
		}
		if f := e.Attachments[0]; f.Filename != tt.wantName || f.MIMEType != tt.wantType || string(f.Data) != "a\r\nb" {
			t.Errorf("%s: %q %s %q", tt.name, f.Filename, f.MIMEType, f.Data)
		}
	}
}

func TestComposeKeepsLinesShort(t *testing.T) {
	c := &Continuation{Mailbox: "agent@example.com", ThreadID: "t", MessageID: "m", Subject: strings.Repeat("ж", maxHeaderLen), InReplyTo: "<m@example.com>"}
	for range maxRecipients {
		c.To = append(c.To, Address{Address: "someone@example.com", Name: "Zoë Someone"})
		c.References = append(c.References, "<"+strings.Repeat("r", 60)+"@example.com>")
	}
	raw, err := Compose(Outgoing{From: "agent@example.com", Continuation: c, Text: "x"})
	if err != nil {
		t.Fatal(err)
	}
	src, err := decodeRaw(raw)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(src), "\r\n") {
		if len(line) > maxHeaderLen {
			t.Errorf("a line of %d bytes: %.40s…", len(line), line)
		}
	}
	e := mustCompose(t, Outgoing{From: "agent@example.com", Continuation: c, Text: "x"})
	if e.Subject != c.Subject || len(e.To) != maxRecipients || e.To[99].Name != "Zoë Someone" || e.References != strings.Join(c.References, " ") {
		t.Errorf("the folded headers read back as %.80q, %d recipients", e.Subject, len(e.To))
	}
}

func TestComposeKeepsAttachmentParameters(t *testing.T) {
	raw, err := Compose(Outgoing{From: "agent@example.com", To: []Address{{Address: "a@example.com"}}, Text: "x",
		Attachments: []File{{Filename: "a.csv", MIMEType: "text/csv; charset=utf-16", Data: []byte("x")}}})
	if err != nil {
		t.Fatal(err)
	}
	if src, _ := decodeRaw(raw); !strings.Contains(string(src), "Content-Type: text/csv; charset=utf-16; name=a.csv\r\n") {
		t.Errorf("composed %s", src)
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
	parts := "Content-Type: multipart/mixed; boundary=b\n\n" + strings.Repeat("--b\n\n", maxParts+1)
	if _, err := ParseMessage(&Message{Raw: base64.RawURLEncoding.EncodeToString([]byte(parts))}); !errors.Is(err, ErrFormat) {
		t.Errorf("too many parts: %v", err)
	}
	bigHeader := base64.RawURLEncoding.EncodeToString([]byte("X-Big: " + strings.Repeat("a", maxHeaderSize) + "\r\n\r\nbody"))
	if _, err := ParseMessage(&Message{Raw: bigHeader}); !errors.Is(err, ErrFormat) {
		t.Errorf("big header: %v", err)
	}
	// Reading a folded header takes memory in proportion to its size.
	folded := []byte("X-Folded: a\n" + strings.Repeat(" a\n", maxHeaderSize/3-10) + "\n")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, _, err := readHeader(folded); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated > 100*maxHeaderSize {
		t.Errorf("a folded header of 64 KiB allocated %d MiB", allocated>>20)
	}
}

func TestParsingAtTheLimits(t *testing.T) {
	parse := func(src string) error {
		_, err := ParseMessage(&Message{Raw: base64.RawURLEncoding.EncodeToString([]byte(src))})
		return err
	}
	nested := func(depth int) string {
		var b strings.Builder
		for i := range depth {
			fmt.Fprintf(&b, "Content-Type: multipart/mixed; boundary=b%d\n\n--b%d\n", i, i)
		}
		return b.String() + "\nhi"
	}
	header := func(size int) string { return "X: " + strings.Repeat("a", size-len("X: ")) }
	tests := []struct {
		name       string
		fits, over string
	}{
		{"header", header(maxHeaderSize) + "\n\nhi", header(maxHeaderSize+1) + "\n\nhi"},
		{"header without a body", header(maxHeaderSize), header(maxHeaderSize + 1)},
		// The email itself is the first part.
		{"parts", "Content-Type: multipart/mixed; boundary=b\n\n" + strings.Repeat("--b\n\n", maxParts-1), "Content-Type: multipart/mixed; boundary=b\n\n" + strings.Repeat("--b\n\n", maxParts)},
		{"nesting", nested(maxNesting), nested(maxNesting + 1)},
	}
	for _, tt := range tests {
		if err := parse(tt.fits); err != nil {
			t.Errorf("%s at the limit: %v", tt.name, err)
		}
		if err := parse(tt.over); !errors.Is(err, ErrFormat) {
			t.Errorf("%s over the limit: %v", tt.name, err)
		}
	}
	largest := strings.Repeat("A", base64.RawURLEncoding.EncodedLen(MaxMessageSize))
	if src, err := decodeRaw(largest); err != nil || len(src) != MaxMessageSize {
		t.Errorf("a message of 25 MiB: %d bytes, %v", len(src), err)
	}
}

func TestContinuationIsChecked(t *testing.T) {
	people := func(n int) []Address { return slices.Repeat([]Address{{Address: "a@example.com"}}, n) }
	references := func(n int) []string { return slices.Repeat([]string{"<r@example.com>"}, n) }
	long := func(size int) string { return "<" + strings.Repeat("a", size-2) + ">" }
	tests := []struct {
		name   string
		change func(*Continuation)
		ok     bool
	}{
		{"as it is", func(*Continuation) {}, true},
		{"most recipients", func(c *Continuation) { c.To, c.Cc = people(maxRecipients), people(maxRecipients) }, true},
		{"most references", func(c *Continuation) { c.References = references(maxReferences) }, true},
		{"longest IDs", func(c *Continuation) { c.InReplyTo, c.References = long(maxHeaderLen), []string{long(maxHeaderLen)} }, true},
		{"longest subject", func(c *Continuation) { c.Subject = strings.Repeat("é", maxHeaderLen) }, true},
		{"mailbox", func(c *Continuation) { c.Mailbox = "me" }, false},
		{"no thread", func(c *Continuation) { c.ThreadID = "" }, false},
		{"no message", func(c *Continuation) { c.MessageID = "" }, false},
		{"no recipient", func(c *Continuation) { c.To = nil }, false},
		{"too many recipients", func(c *Continuation) { c.To = people(maxRecipients + 1) }, false},
		{"too many copies", func(c *Continuation) { c.Cc = people(maxRecipients + 1) }, false},
		{"invalid recipient", func(c *Continuation) { c.Cc = []Address{{Address: "ann"}} }, false},
		{"line break in a name", func(c *Continuation) { c.To[0].Name = "Ann\nBcc: b@example.com" }, false},
		{"too many references", func(c *Continuation) { c.References = references(maxReferences + 1) }, false},
		{"invalid reference", func(c *Continuation) { c.References = []string{"r@example.com"} }, false},
		{"long reference", func(c *Continuation) { c.References = []string{long(maxHeaderLen + 1)} }, false},
		{"no Message-ID", func(c *Continuation) { c.InReplyTo = "" }, false},
		{"long Message-ID", func(c *Continuation) { c.InReplyTo = long(maxHeaderLen + 1) }, false},
		{"line break in the subject", func(c *Continuation) { c.Subject = "a\rb" }, false},
		{"long subject", func(c *Continuation) { c.Subject = strings.Repeat("a", maxHeaderLen+1) }, false},
	}
	for _, tt := range tests {
		c := &Continuation{Mailbox: "agent@example.com", ThreadID: "t", MessageID: "m", InReplyTo: "<m@example.com>", To: people(1)}
		tt.change(c)
		if _, err := Compose(Outgoing{From: "agent@example.com", Continuation: c, Text: "x"}); (err == nil) != tt.ok {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
	for _, out := range []Outgoing{{To: people(maxRecipients + 1)}, {To: people(1), Cc: people(maxRecipients + 1)}} {
		out.From = "agent@example.com"
		if _, err := Compose(out); err == nil {
			t.Errorf("an email to %d and %d people was composed", len(out.To), len(out.Cc))
		}
	}
}

// A long conversation keeps its newest references, up to the email answered.
func TestReplyKeepsTheNewestReferences(t *testing.T) {
	for _, n := range []int{maxReferences - 1, maxReferences, 3 * maxReferences} {
		var ids []string
		for i := range n {
			ids = append(ids, fmt.Sprintf("<%d@example.com>", i))
		}
		source := mustParse(t, "From: ann@example.com", "Message-ID: <last@example.com>", "References: "+strings.Join(ids, "\r\n "), "", "hi")
		c, err := ExtractContinuation(source, "agent@example.com", false)
		if err != nil {
			t.Fatal(err)
		}
		if want := slices.Concat(ids[n-(maxReferences-1):], []string{"<last@example.com>"}); !slices.Equal(c.References, want) {
			t.Errorf("of %d references, the reply has %d: %.80v…", n, len(c.References), c.References)
		}
	}
}

func TestComposedHeaders(t *testing.T) {
	c := &Continuation{Mailbox: "agent@example.com", ThreadID: "t", MessageID: "m", Subject: "Hi", InReplyTo: "<m@example.com>",
		References: []string{"<l@example.com>", "<m@example.com>"}, To: []Address{{Address: "ann@example.com"}}}
	raw, err := Compose(Outgoing{From: "Agent@example.com", Continuation: c, Text: strings.Repeat("a", 57) + strings.Repeat("b", 57)})
	if err != nil {
		t.Fatal(err)
	}
	src, err := decodeRaw(raw)
	if err != nil {
		t.Fatal(err)
	}
	got := regexp.MustCompile(`(?m)^Date: .*\r$`).ReplaceAllString(string(src), "Date: *\r")
	want := strings.Join([]string{
		"From: agent@example.com", "To: <ann@example.com>", "Subject: Hi", "In-Reply-To: <m@example.com>",
		"References: <l@example.com>", " <m@example.com>", "Date: *", "MIME-Version: 1.0",
		"Content-Transfer-Encoding: base64", "Content-Type: text/plain; charset=UTF-8", "",
		// 57 bytes fill a line of 76 characters, the most RFC 2045 allows.
		strings.Repeat("YWFh", 19), strings.Repeat("YmJi", 19), "",
	}, "\r\n")
	if got != want {
		t.Errorf("composed\n%s\nwant\n%s", got, want)
	}
	if e := mustCompose(t, Outgoing{From: "agent@example.com", Continuation: c, Text: "x"}); time.Since(e.Date).Abs() > time.Minute {
		t.Errorf("dated %v", e.Date)
	}
}

func TestDecodeBase64WithJunk(t *testing.T) {
	// Every character of the alphabet, with one between them that is not.
	var data []byte
	for i := range 48 {
		data = append(data, byte(i*4), byte(i*7), byte(255-i))
	}
	data = append(data, 0x00, 0x10, 0x83, 0x10, 0x51, 0x87, 0x20, 0x92, 0x8b, 0x30, 0xd3, 0x8f, 0x41, 0x14, 0x93, 0x51, 0x55, 0x97, 0x61, 0x96, 0x9b, 0x71, 0xd7, 0x9f,
		0x82, 0x18, 0xa3, 0x92, 0x59, 0xa7, 0xa2, 0x9a, 0xab, 0xb2, 0xdb, 0xaf, 0xc3, 0x1c, 0xb3, 0xd3, 0x5d, 0xb7, 0xe3, 0x9e, 0xbb, 0xf3, 0xdf, 0xbf)
	encoded := base64.StdEncoding.EncodeToString(data)
	for _, junk := range "*@[`{:,-_ " {
		if got := decodeBase64([]byte(strings.Join(strings.Split(encoded, ""), string(junk)))); !bytes.Equal(got, data) {
			t.Errorf("with %q between the characters: %d bytes, want %d", junk, len(got), len(data))
		}
	}
	if got := decodeBase64([]byte("*aGk")); string(got) != "hi" {
		t.Errorf("unpadded: %q", got)
	}
	if got := decodeBase64([]byte("aGVsbG8hY")); string(got) != "hello!" {
		t.Errorf("with a character left over: %q", got)
	}
}

func TestDecodeEscapes(t *testing.T) {
	for in, want := range map[string]string{"=41": "A", "a=41b": "aAb", "=4": "=4", "=": "=", "=4x": "=4x", "==41": "=A"} {
		if got := string(decodeEscapes(in, '=')); got != want {
			t.Errorf("decodeEscapes(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReadHeader(t *testing.T) {
	tests := []struct{ name, src, subject, body string }{
		{"LF", "Subject: a\n\nb\r\n\r\nc", "a", "b\r\n\r\nc"},
		{"CRLF", "Subject: a\r\n\r\nb\n\nc", "a", "b\n\nc"},
		{"no header", "\nSubject: a\n\nb", "", "Subject: a\n\nb"},
		{"no header, CRLF", "\r\nSubject: a\r\n\r\nb", "", "Subject: a\r\n\r\nb"},
		{"no body", "Subject: a", "a", ""},
		{"tab before a folded line", "Subject: a\n\tb\n\nc", "a b", "c"},
		{"nothing", "", "", ""},
	}
	for _, tt := range tests {
		h, body, err := readHeader([]byte(tt.src))
		if err != nil || h.Get("Subject") != tt.subject || string(body) != tt.body {
			t.Errorf("%s: subject %q, body %q, %v", tt.name, h.Get("Subject"), body, err)
		}
	}
}

// scanAddresses reads the lists that net/mail refuses.
func TestScanAddresses(t *testing.T) {
	ann, bob := Address{Address: "ann@example.com"}, Address{Address: "bob@example.com"}
	tests := []struct {
		in   string
		want []Address
	}{
		{"<ann@example.com>", []Address{ann}},
		{"<ann@example.com>, <bob@example.com>", []Address{ann, bob}},
		{"<ann@example.com> <bob@example.com>", []Address{ann, bob}},
		{"<ann@example.com", []Address{ann}},
		{"Ann <ann@example.com", []Address{{ann.Address, "Ann"}}},
		{"ann@example.com;bob@example.com", []Address{ann, bob}},
		{"ann@example.com,", []Address{ann}},
		{",ann@example.com", []Address{ann}},
		{">ann@example.com", nil},
		{"Team:ann@example.com;", []Address{ann}},
		{"Lee, Ann <ann@example.com>, bob@example.com", []Address{{ann.Address, "Lee, Ann"}, bob}},
		{"ann@example.com, Bob <bob@example.com>", []Address{ann, {bob.Address, "Bob"}}},
		{`"Ann \"A\" Lee\\" <ann@example.com>`, []Address{{ann.Address, `Ann "A" Lee\`}}},
		{"ann@example.com (Ann (Lee) x", []Address{{ann.Address, "x Ann (Lee"}}},
		{"ann@example.com (Ann", []Address{{ann.Address, "Ann"}}},
		{"(Ann) ann@example.com (Lee)", []Address{{ann.Address, "Ann Lee"}}},
		{"@example.com, ann@, a@b@c", nil},
	}
	for _, tt := range tests {
		if got := scanAddresses(tt.in); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %+v, want %+v", tt.in, got, tt.want)
		}
	}
}

func TestInvalidTextIsReplaced(t *testing.T) {
	for _, charset := range []string{"utf-8", "UTF8", " utf-8 ", "utf-8*en"} {
		if got := toUTF8([]byte("a\xffb"), charset); got != "a\uFFFDb" {
			t.Errorf("%q: %q", charset, got)
		}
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
