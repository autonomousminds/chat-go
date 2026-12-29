package outlook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/lease"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestEmailIsAnsweredToEveryone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{ReplyAll: true})
		b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
			_, err := th.Post(ctx, chat.Markdown("**42** orders"))
			return err
		})
		b.sync()
		b.graph.receive(email("m1", "c1", "Ann@Example.com", "How many orders, @Nova?", func(e *Email) {
			e.To = people("bob@partner.test", mailbox)
			e.Cc = people("cy@example.com", "ann@example.com")
		}))
		b.sync()

		sent := b.graph.sent()
		if len(sent) != 1 {
			t.Fatalf("%d emails sent, want 1", len(sent))
		}
		if got := addresses(sent[0].To); got != "Ann@Example.com bob@partner.test" {
			t.Errorf("to %s", got)
		}
		if got := addresses(sent[0].Cc); got != "cy@example.com" {
			t.Errorf("cc %s", got)
		}
		body := sent[0].Body.Content
		if answer, quote := strings.Index(body, "<strong>42</strong> orders"), strings.Index(body, "quoted m1"); answer < 0 || quote < answer || !strings.HasPrefix(body, `<html><body lang="en"><div`) {
			t.Errorf("body %s", body)
		}
		if sent[0].ConversationID != "c1" {
			t.Errorf("conversation %s", sent[0].ConversationID)
		}
	})
}

func TestWhichEmailsAreMentions(t *testing.T) {
	tests := map[string]struct {
		text   string
		to, cc []string
		want   bool
	}{
		"to the bot alone":           {"hello", []string{"Nova@Example.com"}, nil, true},
		"on copy":                    {"hello Bob", []string{"bob@example.com"}, []string{mailbox}, false},
		"named on copy":              {"hello @nova", []string{"bob@example.com"}, []string{mailbox}, true},
		"named by address":           {"hello @nova@example.com", []string{"bob@example.com"}, []string{mailbox}, true},
		"address without an at sign": {"write to nova@example.com", []string{"bob@example.com"}, []string{mailbox}, false},
		"on blind copy":              {"hello", []string{"bob@example.com"}, nil, false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newTestBot(t, Config{})
				var got []bool
				b.chat.OnMessage(regexp.MustCompile(""), func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
					got = append(got, m.IsMention)
					return nil
				})
				b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
					got = append(got, m.IsMention)
					return nil
				})
				b.sync()
				b.graph.receive(email("m1", "c1", "ann@example.com", tt.text, func(e *Email) { e.To, e.Cc = people(tt.to...), people(tt.cc...) }))
				b.sync()
				if !slices.Equal(got, []bool{tt.want}) {
					t.Errorf("mentions %v, want %v", got, tt.want)
				}
			})
		})
	}
}

func TestSyncHandsEachEmailOffOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		got := b.collect()
		b.graph.receive(email("old", "c0", "ann@example.com", "from before", at(-10)))
		b.sync()
		b.graph.receive(
			email("m2", "c1", "ann@example.com", "second", at(2)),
			email("m1", "c1", "ann@example.com", "first", at(1)),
			email("own", "c1", mailbox, "from the bot", at(3)),
			email("draft", "c1", "ann@example.com", "draft", at(4), func(e *Email) { e.IsDraft = true }),
		)
		b.sync()
		b.graph.replay = true // Graph may report changes again
		b.sync()
		if want := []string{"first", "second"}; !slices.Equal(*got, want) {
			t.Errorf("handed off %q, want %q", *got, want)
		}
	})
}

// Graph forgets a place after a while. Mail that arrived since is still found.
func TestForgottenPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, status := range []int{http.StatusGone, http.StatusBadRequest} {
			b := newTestBot(t, Config{})
			got := b.collect()
			b.sync()
			b.graph.receive(email("m1", "c1", "ann@example.com", "one"))
			b.sync()
			b.graph.receive(email("m2", "c1", "ann@example.com", "two"))
			b.graph.fail = func(r *http.Request) (int, string) {
				if r.URL.Query().Has("$deltatoken") {
					return status, "SyncStateNotFound"
				}
				return 0, ""
			}
			b.sync()
			if want := []string{"one", "two"}; !slices.Equal(*got, want) {
				t.Errorf("%d: handed off %q, want %q", status, *got, want)
			}
		}
	})
}

// Asked for the mail since a time, Graph gives 5,000 emails at most.
func TestForgottenPlaceWithManyEmails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		st := syncState{Link: b.adapter.client.base + "/old?$deltatoken=x", Since: time.Now()}
		all := make([]map[string]any, maxFiltered+2)
		for i := range all {
			all[i] = map[string]any{"id": fmt.Sprint(i), "receivedDateTime": time.Now()}
		}
		all[0]["receivedDateTime"] = time.Now().Add(-48 * time.Hour)
		b.graph.replace = func(r *http.Request) *http.Response {
			switch q := r.URL.Query(); {
			case q.Has("$deltatoken"):
				return reply(http.StatusGone, map[string]any{})
			case q.Has("$filter"):
				return reply(200, map[string]any{"value": all[1 : 1+maxFiltered], "@odata.deltaLink": "short"})
			}
			return reply(200, map[string]any{"value": all, "@odata.deltaLink": "whole"})
		}
		refs, link, err := b.adapter.changes(t.Context(), st)
		if err != nil || len(refs) != maxFiltered+1 || link != "whole" {
			t.Errorf("%d emails and the link %q, %v", len(refs), link, err)
		}
	})
}

// One email that Graph cannot give does not hold up the others, and is given
// up after a day.
func TestBrokenEmailDoesNotBlockOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		got := b.collect()
		now := time.Now()
		b.adapter.now = func() time.Time { return now }
		b.sync()
		b.graph.receive(email("bad", "c1", "ann@example.com", "bad"), email("good", "c2", "ann@example.com", "good"))
		loads := 0
		b.graph.fail = func(r *http.Request) (int, string) {
			if strings.HasSuffix(r.URL.Path, "/messages/bad") {
				loads++
				return http.StatusInternalServerError, "ErrorInternalServerError"
			}
			return 0, ""
		}
		b.sync()
		b.sync()
		if loads != 2 {
			t.Errorf("loaded %d times, want a try in each run", loads)
		}
		now = now.Add(giveUpAfter + time.Minute)
		b.sync()
		b.sync()
		if loads != 3 {
			t.Errorf("loaded %d times, want it given up", loads)
		}
		if want := []string{"good"}; !slices.Equal(*got, want) {
			t.Errorf("handed off %q, want %q", *got, want)
		}
	})
}

func TestOutageKeepsThePlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		got := b.collect()
		b.sync()
		b.graph.receive(email("m1", "c1", "ann@example.com", "one"))
		b.graph.fail = func(r *http.Request) (int, string) {
			if strings.HasSuffix(r.URL.Path, "/messages/m1") {
				return http.StatusServiceUnavailable, "serviceNotAvailable"
			}
			return 0, ""
		}
		if err := b.adapter.Sync(t.Context()); err == nil {
			t.Error("Sync hid the outage")
		}
		b.graph.fail = nil
		b.sync()
		if want := []string{"one"}; !slices.Equal(*got, want) {
			t.Errorf("handed off %q, want %q", *got, want)
		}
	})
}

func TestDeletedEmailIsSkipped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		got := b.collect()
		b.sync()
		b.graph.receive(email("m1", "c1", "ann@example.com", "one"))
		b.graph.fail = func(r *http.Request) (int, string) {
			if strings.HasSuffix(r.URL.Path, "/messages/m1") {
				return http.StatusNotFound, "ErrorItemNotFound"
			}
			return 0, ""
		}
		b.sync()
		if len(*got) != 0 {
			t.Errorf("handed off %q", *got)
		}
	})
}

func TestSyncRunsAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		if lock, err := b.state.AcquireLock(t.Context(), b.adapter.channel()+":sync", lease.TTL); err != nil || lock == nil {
			t.Fatal(lock, err)
		}
		if err := b.adapter.Sync(t.Context()); !errors.Is(err, ErrSyncRunning) {
			t.Errorf("err = %v", err)
		}
	})
}

// The token must not follow a saved link to another host.
func TestForeignLinkIsRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		state := jsonOf(syncState{Link: "https://evil.test/v1.0/delta", Since: time.Now()})
		if err := b.state.Set(t.Context(), b.adapter.syncKey("cursor"), state, 0); err != nil {
			t.Fatal(err)
		}
		if err := b.adapter.Sync(t.Context()); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("err = %v", err)
		}
	})
}

func TestMessageText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		e := email("m1", "c1", "Ann@Example.com", "Hi\r\n\r\n\r\n\u00a0See [cid:image001.png@01DA] this\r\n")
		e.From.EmailAddress.Name = "Ann"
		m := b.adapter.parse(e)
		if m.Text != "Hi\n\n See  this" {
			t.Errorf("text %q", m.Text)
		}
		if want := (chat.Author{UserID: "ann@example.com", UserName: "ann@example.com", Email: "ann@example.com", FullName: "Ann"}); m.Author != want {
			t.Errorf("author %+v", m.Author)
		}
		e.UniqueBody.Content = "\r\n"
		e.Body.Content = "From: Bob\r\nthe forwarded email"
		if m := b.adapter.parse(e); m.Text != "From: Bob\nthe forwarded email" {
			t.Errorf("a bare forward has the text %q", m.Text)
		}
		e.From = nil
		if m := b.adapter.parse(e); m.Author.UserID != "unknown" {
			t.Errorf("author %+v", m.Author)
		}
	})
}

func TestIsSenderVerified(t *testing.T) {
	const exchange = "spf=pass (sender IP is 1.2.3.4) smtp.mailfrom=example.com; "
	tests := map[string]struct {
		headers []Header
		want    bool
	}{
		"nothing":          {nil, false},
		"internal":         {[]Header{{"X-MS-Exchange-Organization-AuthAs", "Internal"}}, true},
		"anonymous":        {[]Header{{"X-MS-Exchange-Organization-AuthAs", "Anonymous"}}, false},
		"other tenant":     {[]Header{{"X-MS-Exchange-CrossTenant-AuthAs", "Internal"}}, false},
		"dmarc":            {results(exchange + "dkim=none (message not signed) header.d=none;dmarc=pass action=none header.from=example.com;compauth=pass reason=100"), true},
		"best guess":       {results("dmarc=bestguesspass action=none header.from=EXAMPLE.com"), true},
		"dmarc of another": {results("dmarc=pass action=none header.from=evil.test"), false},
		"dmarc failed":     {results(exchange + "dkim=pass (signature was verified) header.d=evil.test;dmarc=fail action=none header.from=example.com;compauth=pass"), false},
		"dkim":             {results("dkim=pass (signature was verified) header.d=example.com;dmarc=none"), true},
		"dkim lookalike":   {results("dkim=pass header.d=ample.com"), false},
		"spf alone":        {results(exchange), false},
		"in a comment":     {results("spf=fail (dmarc=pass header.from=example.com) smtp.mailfrom=x"), false},
		"added by the sender": {[]Header{
			{"Authentication-Results", "dmarc=fail header.from=example.com"}, {"Authentication-Results", "dmarc=pass header.from=example.com"},
		}, false},
	}
	for name, tt := range tests {
		e := email("m1", "c1", "ann@Example.com", "hi")
		e.Headers = tt.headers
		if got := e.IsSenderVerified(); got != tt.want {
			t.Errorf("%s: %v, want %v", name, got, tt.want)
		}
	}
}

func TestAutomaticEmailIsFromABot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		for header, want := range map[Header]chat.BotStatus{
			{"Auto-Submitted", "auto-replied"}:     chat.Bot,
			{"auto-submitted", "Auto-Generated"}:   chat.Bot,
			{"Auto-Submitted", "no"}:               chat.NotBot,
			{"Precedence", "bulk"}:                 chat.Bot,
			{"Precedence", "first-class"}:          chat.NotBot,
			{"X-Autoreply", "yes"}:                 chat.Bot,
			{"X-Auto-Response-Suppress", "DR, RN"}: chat.NotBot,
		} {
			e := email("m1", "c1", "ann@example.com", "hi")
			e.Headers = []Header{header}
			if got := b.adapter.parse(e).Author.IsBot; got != want {
				t.Errorf("%v: %v, want %v", header, got, want)
			}
		}
	})
}

func TestAttachmentsAreDownloaded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		b.graph.receive(email("m1", "c1", "ann@example.com", "files", func(e *Email) {
			e.Attachments = []File{
				{Kind: fileAttachment, ID: "a1", Name: "sales.csv", MIMEType: "text/csv", Size: 3},
				{Kind: fileAttachment, ID: "a2", Name: "shot.png", MIMEType: "image/png", IsInline: true},
				{Kind: itemAttachment, ID: "a3", Name: "Re: offer", Item: &Item{"#microsoft.graph.message"}},
				{Kind: itemAttachment, ID: "a5", Name: "Ann", Item: &Item{"#microsoft.graph.contact"}},
				{Kind: itemAttachment, ID: "a6", Name: "Thing"},
				{Kind: referenceAttachment, ID: "a4", Name: "plan.docx"},
			}
		}))
		m, err := b.adapter.FetchMessage(t.Context(), b.thread("c1"), "m1")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, att := range m.Attachments {
			att.Fetch = nil // as after a stay in the state store
			content := "none"
			if att = b.adapter.RehydrateAttachment(att); att.Fetch != nil {
				r, err := att.Fetch(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				data, _ := io.ReadAll(r)
				r.Close()
				content = string(data)
			}
			got = append(got, fmt.Sprintf("%s %s %s %s", att.Type, att.Name, att.FetchMetadata["inline"], content))
		}
		want := []string{"file sales.csv  content of a1", "image shot.png true content of a2", "file Re: offer.eml  content of a3", "file Ann.vcf  content of a5", "file Thing  content of a6", "file plan.docx  none"}
		if !slices.Equal(got, want) {
			t.Errorf("got %q\nwant %q", got, want)
		}
	})
}

func TestHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		b.graph.receive(
			email("m3", "c1", "ann@example.com", "three", at(3)),
			email("m1", "c1", "ann@example.com", "one", at(1)),
			email("m2", "c1", mailbox, "two", at(2)),
			email("d", "c1", mailbox, "draft", at(4), func(e *Email) { e.IsDraft = true }),
			email("other", "c2", "ann@example.com", "other", at(1)),
		)
		b.graph.folders["junk"] = "junkemail-id"
		b.graph.receive(email("junk", "c1", "spam@example.com", "junk", at(5)))
		for direction, want := range map[chat.FetchDirection]string{chat.Backward: "two three|one", chat.Forward: "one two|three"} {
			var pages []string
			for opts := (chat.FetchOptions{Limit: 2, Direction: direction}); ; {
				page, err := b.adapter.FetchMessages(t.Context(), b.thread("c1"), opts)
				if err != nil {
					t.Fatal(err)
				}
				var texts []string
				for _, m := range page.Messages {
					texts = append(texts, m.Text)
				}
				pages = append(pages, strings.Join(texts, " "))
				if opts.Cursor = page.NextCursor; opts.Cursor == "" {
					break
				}
			}
			if got := strings.Join(pages, "|"); got != want {
				t.Errorf("direction %d: %s, want %s", direction, got, want)
			}
		}
	})
}

func TestPostAnswersTheNewestEmailFromSomeoneElse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		b.graph.receive(
			email("m1", "c1", "ann@example.com", "one", at(1)),
			email("m2", "c1", "bob@example.com", "two", at(2), func(e *Email) { e.ReplyTo = people("desk@example.com"); e.Cc = people("cy@example.com") }),
			email("m3", "c1", mailbox, "answer", at(3), func(e *Email) { e.To = people("bob@example.com") }),
		)
		b.post("c1", chat.Text("hi"))
		if got := b.graph.sent()[0]; addresses(got.To) != "desk@example.com" || len(got.Cc) != 0 || !strings.Contains(got.Body.Content, "quoted m2") {
			t.Errorf("sent %+v", got)
		}
		// A reply to its own email goes on to the people that one went to.
		if _, err := b.adapter.Reply(t.Context(), b.thread("c1"), "m3", chat.Text("one more thing")); err != nil {
			t.Fatal(err)
		}
		if got := b.graph.sent()[1]; addresses(got.To) != "bob@example.com" {
			t.Errorf("sent %+v", got)
		}
		if _, err := b.adapter.PostMessage(t.Context(), b.thread("empty"), chat.Text("hi")); !errors.Is(err, ErrNoIncomingMessage) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestPostEphemeralGoesToOnePerson(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{ReplyAll: true})
		b.graph.receive(email("m1", "c1", "ann@example.com", "hi", func(e *Email) { e.To = people(mailbox, "bob@partner.test"); e.Cc = people("cy@example.com") }))
		if _, err := b.adapter.PostEphemeral(t.Context(), b.thread("c1"), "ann@example.com", chat.Text("that failed")); err != nil {
			t.Fatal(err)
		}
		if got := b.graph.sent()[0]; addresses(got.To) != "ann@example.com" || len(got.Cc) != 0 {
			t.Errorf("sent to %s, cc %s", addresses(got.To), addresses(got.Cc))
		}
		// A later email that Ann is not on is not quoted to her.
		b.graph.receive(email("m2", "c1", "bob@partner.test", "just us", at(1)))
		if _, err := b.adapter.PostEphemeral(t.Context(), b.thread("c1"), "Ann@example.com", chat.Text("again")); err != nil {
			t.Fatal(err)
		}
		if got := b.graph.sent()[1]; !strings.Contains(got.Body.Content, "quoted m1") {
			t.Errorf("sent %s", got.Body.Content)
		}
		if _, err := b.adapter.PostEphemeral(t.Context(), b.thread("c1"), "eve@example.com", chat.Text("hi")); !errors.Is(err, ErrNoIncomingMessage) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestReplyToChosenPeople(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{ReplyAll: true})
		b.graph.receive(email("m1", "c1", "ann@example.com", "hi", func(e *Email) { e.To = people(mailbox, "bob@partner.test"); e.Cc = people("cy@example.com") }))
		_, err := b.adapter.ReplyTo(t.Context(), b.thread("c1"), "m1", Recipients{
			To: []Address{{Name: "Dee", Address: "dee@example.com"}, {Address: mailbox}},
			Cc: []Address{{Address: "ann@example.com"}, {Address: "Dee@example.com"}},
		}, chat.Text("hello"))
		if err != nil {
			t.Fatal(err)
		}
		got := b.graph.sent()[0]
		if addresses(got.To) != "dee@example.com" || got.To[0].EmailAddress.Name != "Dee" || addresses(got.Cc) != "ann@example.com" || !strings.Contains(got.Body.Content, "quoted m1") {
			t.Errorf("sent to %v, cc %v: %s", got.To, got.Cc, got.Body.Content)
		}
		for name, to := range map[string]Recipients{
			"nobody":           {},
			"the mailbox only": {To: []Address{{Address: mailbox}}},
			"two in one":       {To: []Address{{Address: "a@example.com, b@example.com"}}},
		} {
			if _, err := b.adapter.ReplyTo(t.Context(), b.thread("c1"), "m1", to, chat.Text("hello")); err == nil {
				t.Errorf("%s: no error", name)
			}
		}
		if n := len(b.graph.sent()); n != 1 {
			t.Errorf("%d emails sent, want 1", n)
		}
	})
}

func TestAliases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{ReplyAll: true, Aliases: []string{"help@example.com"}})
		b.graph.receive(
			email("m1", "c1", "ann@example.com", "hi", func(e *Email) { e.To = people("Help@example.com") }),
			email("m2", "c2", "ann@example.com", "hi", func(e *Email) { e.To, e.Cc = people("bob@example.com"), people("help@example.com") }),
		)
		if m, err := b.adapter.FetchMessage(t.Context(), b.thread("c1"), "m1"); err != nil || !m.IsMention {
			t.Errorf("an email to the alias alone is no mention: %v", err)
		}
		b.post("c2", chat.Text("hello"))
		if got := b.graph.sent()[0]; addresses(got.To) != "ann@example.com bob@example.com" || len(got.Cc) != 0 {
			t.Errorf("sent to %s, cc %s", addresses(got.To), addresses(got.Cc))
		}
	})
}

func TestNewConversation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		route, err := b.adapter.OpenDM(t.Context(), "ann@example.com")
		if err != nil {
			t.Fatal(err)
		}
		if !b.adapter.IsDM(route) || b.adapter.IsDM(b.thread("c1")) {
			t.Error("IsDM is wrong")
		}
		m, err := b.adapter.PostMessage(t.Context(), route, chat.Text("hello"))
		if err != nil {
			t.Fatal(err)
		}
		got := b.graph.sent()[0]
		if addresses(got.To) != "ann@example.com" || got.Subject == "" || m.ThreadID != b.thread(got.ConversationID) {
			t.Errorf("sent %+v as %+v", got, m)
		}
		if _, err := b.adapter.OpenDM(t.Context(), "ann@example.com, bob@example.com"); err == nil {
			t.Error("opened a route to two addresses")
		}
	})
}

func TestFilesAreAttached(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		b.graph.receive(email("m1", "c1", "ann@example.com", "hi"))
		big := strings.Repeat("0123456789", 700_000)
		m := chat.Text("see")
		m.Files = []chat.FileUpload{
			{Filename: "chart.png", MIMEType: "image/png", Data: []byte("png")},
			{Filename: "a.csv", MIMEType: "text/csv", Data: []byte("csv")},
			{Filename: "big.pdf", MIMEType: "application/pdf", Data: []byte(big)},
		}
		b.post("c1", m)
		sent := b.graph.sent()[0]
		if !strings.Contains(sent.Body.Content, `<img src="cid:image1@chat-go"`) || strings.Count(sent.Body.Content, "<img") != 1 {
			t.Errorf("body %s", sent.Body.Content)
		}
		want := map[string]string{"chart.png image1@chat-go": "png", "a.csv ": "csv", "big.pdf ": big}
		if got := b.graph.files[sent.ID]; len(got) != len(want) {
			t.Errorf("%d files", len(got))
		}
		for name, content := range want {
			if b.graph.files[sent.ID][name] != content {
				t.Errorf("%s did not arrive whole", name)
			}
		}
	})
}

// An answer that could not be sent leaves no draft, unless it may have been
// sent after all.
func TestFailedSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tt := range []struct {
			path   string
			status int
			drafts int
		}{
			{"/attachments", 400, 0}, {"/send", 403, 0}, {"/send", 500, 1},
		} {
			b := newTestBot(t, Config{})
			b.graph.receive(email("m1", "c1", "ann@example.com", "hi"))
			b.graph.fail = func(r *http.Request) (int, string) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, tt.path) {
					return tt.status, "ErrorSomething"
				}
				return 0, ""
			}
			m := chat.Text("see")
			m.Files = []chat.FileUpload{{Filename: "a.csv", Data: []byte("csv")}}
			_, err := b.adapter.PostMessage(t.Context(), b.thread("c1"), m)
			if e, ok := errors.AsType[*APIError](err); !ok || e.StatusCode != tt.status || e.Code != "ErrorSomething" {
				t.Errorf("%s: err = %v", tt.path, err)
			}
			if got := b.graph.drafts(); got != tt.drafts {
				t.Errorf("%s with %d: %d drafts left, want %d", tt.path, tt.status, got, tt.drafts)
			}
		}
	})
}

// A send that is cut off may have gone through, so its email is left alone.
func TestSendCutOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		b.graph.receive(email("m1", "c1", "ann@example.com", "hi"))
		ctx, cancel := context.WithCancel(t.Context())
		b.graph.lose = func(r *http.Request) error {
			if strings.HasSuffix(r.URL.Path, "/send") {
				cancel()
				return context.Canceled
			}
			return nil
		}
		if _, err := b.adapter.PostMessage(ctx, b.thread("c1"), chat.Text("hello")); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
		if sent := b.graph.sent(); len(sent) != 1 || sent[0] == nil {
			t.Errorf("the sent email was deleted: %v", sent)
		}
	})
}

// The address of an upload is all it takes to upload.
func TestUploadAddressStaysSecret(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		b.graph.receive(email("m1", "c1", "ann@example.com", "hi"))
		b.graph.lose = func(r *http.Request) error {
			if r.URL.Host == "upload.test" {
				return errors.New("connection reset")
			}
			return nil
		}
		m := chat.Text("see")
		m.Files = []chat.FileUpload{{Filename: "big.pdf", Data: make([]byte, maxDirectFile)}}
		_, err := b.adapter.PostMessage(t.Context(), b.thread("c1"), m)
		if err == nil || strings.Contains(err.Error(), "upload.test") || !strings.Contains(err.Error(), "connection reset") {
			t.Errorf("err = %v", err)
		}
	})
}

func TestUnsupportedMessagesSendNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		b.graph.receive(email("m1", "c1", "ann@example.com", "hi"))
		for _, m := range []chat.PostableMessage{
			chat.NativeMessage(1, "x"),
			{Attachments: []chat.Attachment{{URL: "https://example.com/a.png"}}},
		} {
			if _, err := b.adapter.PostMessage(t.Context(), b.thread("c1"), m); !errors.Is(err, chat.ErrNotSupported) {
				t.Errorf("err = %v", err)
			}
		}
		if len(b.graph.sent())+b.graph.drafts() != 0 {
			t.Error("something was written")
		}
	})
}

func TestHTML(t *testing.T) {
	a := New(Config{Mailbox: mailbox})
	tests := map[string]struct {
		m    chat.PostableMessage
		want []string
	}{
		"text":       {chat.Text("a < b\n*c*"), []string{"a &lt; b<br>*c*"}},
		"inline":     {chat.Markdown("**a** *b* ~~c~~ `<d>`"), []string{"<strong>a</strong> <em>b</em> <s>c</s> <code", "&lt;d&gt;</code>"}},
		"link":       {chat.Markdown(`[a](https://x.test/?a=1&b=2)`), []string{`<a href="https://x.test/?a=1&amp;b=2">a</a>`}},
		"bad link":   {chat.Markdown(`[a](javascript:alert)`), []string{">a</p>"}},
		"image":      {chat.Markdown(`![pic](https://x.test/a.png)`), []string{`<a href="https://x.test/a.png">pic</a>`}},
		"image link": {chat.Markdown(`[![pic](https://x.test/a.png)](https://x.test/b)`), []string{`<a href="https://x.test/b">pic</a>`}},
		"raw HTML":   {chat.Markdown("<script>x</script>"), []string{"&lt;script&gt;"}},
		"heading":    {chat.Markdown("## Sales"), []string{"<h2 ", ">Sales</h2>"}},
		"list":       {chat.Markdown("3. a\n4. b\n   - c"), []string{`<ol start="3"`, "<li>a</li><li>b<ul", "<li>c</li></ul></li></ol>"}},
		"tasks":      {chat.Markdown("- [x] a\n- [ ] b"), []string{"<li>☑ a</li><li>☐ b</li>"}},
		"code":       {chat.Markdown("```sql\nselect 1 < 2\n```"), []string{"<pre ", "select 1 &lt; 2</pre>"}},
		"quote":      {chat.Markdown("> a"), []string{"<blockquote ", ">a</p></blockquote>"}},
		"table":      {chat.Markdown("| A | B |\n|---|--:|\n| 1 | **2** |"), []string{"<table ", "<th ", ">A</th>", `text-align:right"><strong>2</strong></td>`}},
		"card":       {chat.CardMessage(&card.Card{Title: "Order 7", Children: []card.Child{card.Text{Content: "Shipped"}}}), []string{"Order 7", "Shipped"}},
		"emoji":      {chat.Text("done " + chat.EmojiThumbsUp.String()), []string{"done 👍"}},
		"file alone": {chat.PostableMessage{Files: []chat.FileUpload{{Filename: `a".png`, MIMEType: "image/png"}}}, []string{`alt="a&#34;.png"`}},
	}
	for name, tt := range tests {
		got := a.render(tt.m).html
		for _, want := range tt.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: %q is missing in\n%s", name, want, got)
			}
		}
		if strings.Contains(got, "javascript") || strings.Contains(got, "<script") {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestHTMLInMarkdown(t *testing.T) {
	a := New(Config{Mailbox: mailbox, HTML: true})
	const logo = `<img src="cid:image1@chat-go"`
	for name, tt := range map[string]struct {
		text string
		want []string
		not  string
	}{
		"block":           {"<table><tr><td style=\"background:#0a0;color:white\">Up **7**</td></tr></table>\n\n**Next**", []string{`<td style="background:#0a0;color:white">Up **7**</td>`, "<strong>Next</strong>"}, "&lt;"},
		"inline":          {`Sales are <span style="color:red">down</span>.`, []string{`<span style="color:red">down</span>.`}, "&lt;"},
		"Markdown inside": {"<div align=\"center\">\n\n**a**\n\n</div>\n\nb", []string{`<div align="center">`, "<strong>a</strong>", "</div>"}, "&lt;"},
		"text":            {"1 < 2 & `<b>`", []string{"1 &lt; 2 &amp; <code", "&lt;b&gt;</code>"}, "<b>"},
		"script":          {"a <b onclick=\"x()\">b</b>\n\n<script>alert(1)</script>\n\n<style>p{}</style>", []string{"a <b>b</b>"}, "alert"},
		"tags left open":  {"<div><b>a\n\nb", []string{"<b>"}, "&lt;"},
		"tags to close":   {"</div></body>\n\na", []string{">a</p>"}, "body"},
		"unknown tag":     {"<article>a</article>", []string{"a"}, "article"},
		"bad link":        {`<a href="javascript:x">a</a>`, []string{"<a>a</a>"}, "javascript"},
		"styles":          {`<p style="COLOR: red; position:fixed; background:url(https://x.test/a); width:9px/**/">a</p>`, []string{`<p style="color:red">a</p>`}, "url"},
		"web picture":     {`<img src="https://x.test/a.png" alt="pic">`, []string{`<a href="https://x.test/a.png">pic</a>`}, "<img src=\"https"},
		"linked picture":  {`<a href="https://x.test/b"><b><img src="https://x.test/a.png" alt="pic"></b></a>`, []string{`<a href="https://x.test/b"><b>pic</b></a>`}, "a.png"},
		"own picture":     {`<img src="logo.png" width="90" onerror="x">`, []string{`<img width="90" src="cid:image1@chat-go"`}, "onerror"},
		"Markdown one":    {"![Our logo](/out/logo.png)\n\nend", []string{`<img alt="Our logo"`, `src="cid:image1@chat-go"`, ">end</p></div>"}, "https"},
		"no picture":      {"end", []string{">end</p><p ", logo}, "https"},
	} {
		m := chat.Markdown(tt.text)
		m.Files = []chat.FileUpload{{Filename: "logo.png", MIMEType: "image/png"}}
		got := a.render(m).html
		for _, want := range tt.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: %q is missing in\n%s", name, want, got)
			}
		}
		if strings.Contains(got, tt.not) || strings.Count(got, "cid:image1@") != 1 {
			t.Errorf("%s: %s", name, got)
		}
	}
	deep := strings.Repeat("<div>", 5000) + "a"
	if got := a.render(chat.Markdown(deep)).html; !strings.Contains(got, "a") {
		t.Error("deeply nested HTML lost its text")
	}
}

func TestWebhook(t *testing.T) {
	const state = "secret"
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{ClientState: state})
		got := b.collect()
		b.sync()
		b.graph.receive(email("m1", "c1", "ann@example.com", "one"))

		w := b.serve("/?validationToken=a%20%3Cb%3E", "")
		if w.Code != http.StatusOK || w.Body.String() != "a <b>" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
			t.Errorf("validation: %d %q %v", w.Code, w.Body, w.Header())
		}
		for body, want := range map[string]int{
			`{"value":[{"clientState":"wrong"}]}`:     http.StatusUnauthorized,
			`{"value":[{"clientState":"secret"},{}]}`: http.StatusUnauthorized,
			`{"value":[]}`: http.StatusBadRequest,
			`{"value":[{"clientState":"secret","subscriptionId":"s1"}]}`: http.StatusAccepted,
		} {
			if w := b.serve("/", body); w.Code != want {
				t.Errorf("%s: %d, want %d", body, w.Code, want)
			}
		}
		b.wait()
		if want := []string{"one"}; !slices.Equal(*got, want) {
			t.Errorf("handed off %q, want %q", *got, want)
		}
	})
}

// A notification that comes while a Sync runs is about mail that one may have
// missed.
func TestNotificationWaitsForARunningSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{ClientState: "s"})
		got := b.collect()
		b.sync()
		b.graph.receive(email("m1", "c1", "ann@example.com", "one"))
		lock, err := b.state.AcquireLock(t.Context(), b.adapter.channel()+":sync", lease.TTL)
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			b.serve("/", `{"value":[{"clientState":"s"}]}`)
		}
		time.Sleep(busyWait / 2)
		if err := b.state.ReleaseLock(t.Context(), lock); err != nil {
			t.Fatal(err)
		}
		time.Sleep(busyWait)
		b.wait()
		if want := []string{"one"}; !slices.Equal(*got, want) {
			t.Errorf("handed off %q, want %q", *got, want)
		}
	})
}

func TestWebhookWithoutClientStateRefusesAll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		if w := b.serve("/", `{"value":[{"clientState":""}]}`); w.Code != http.StatusUnauthorized {
			t.Errorf("status %d", w.Code)
		}
	})
}

func TestSubscribe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{ClientState: "s", NotificationURL: "https://bot.example.com/outlook"})
		subscribe := func() *Subscription {
			t.Helper()
			sub, err := b.adapter.Subscribe(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if left := time.Until(sub.Expires); left < 6*24*time.Hour || left > 7*24*time.Hour {
				t.Errorf("expires in %v", left)
			}
			return sub
		}
		first, renewed := subscribe(), subscribe()
		if first.ID != "s1" || renewed.ID != "s1" {
			t.Errorf("subscriptions %s and %s, want one", first.ID, renewed.ID)
		}
		b.graph.fail = func(r *http.Request) (int, string) {
			if r.Method == http.MethodPatch {
				return http.StatusNotFound, "ResourceNotFound"
			}
			return 0, ""
		}
		if sub := subscribe(); sub.ID != "s2" {
			t.Errorf("subscription %s, want a new one in place of the one that ended", sub.ID)
		}
		// Graph has no second subscription for the inbox, and cannot give one
		// another client state.
		var deleted []string
		b.graph.fail = func(r *http.Request) (int, string) {
			if r.Method == http.MethodDelete {
				deleted = append(deleted, path.Base(r.URL.Path))
			}
			return 0, ""
		}
		b.adapter.cfg.ClientState = "rotated"
		b.adapter.cfg.NotificationURL = "https://new.example.com/outlook"
		if sub := subscribe(); sub.ID != "s3" || sub.URL != "https://new.example.com/outlook" || !slices.Equal(deleted, []string{"s2"}) {
			t.Errorf("subscription %+v after deleting %q", sub, deleted)
		}
		if _, err := newTestBot(t, Config{}).adapter.Subscribe(t.Context()); err == nil {
			t.Error("subscribed without an address")
		}
	})
}

// The first notification can come some seconds after its email.
func TestFirstEmailAfterSubscribing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{ClientState: "s", NotificationURL: "https://bot.example.com/outlook"})
		got := b.collect()
		if _, err := b.adapter.Subscribe(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		b.graph.receive(email("m1", "c1", "ann@example.com", "one"))
		time.Sleep(5 * time.Second)
		b.sync()
		if !slices.Equal(*got, []string{"one"}) {
			t.Errorf("handed off %q", *got)
		}
	})
}

func TestMailboxID(t *testing.T) {
	a := New(Config{Mailbox: mailbox, MailboxID: "bot@tenant.example"})
	if got, err := a.client.url("/messages"); err != nil || got != DefaultAPIURL+"/users/bot@tenant.example/messages" {
		t.Errorf("%s, %v", got, err)
	}
	if a.BotUserID() != mailbox {
		t.Errorf("the bot is %s", a.BotUserID())
	}
}

func TestConfigIsChecked(t *testing.T) {
	valid := Config{Mailbox: mailbox, TenantID: "t", ClientID: "c", ClientSecret: "s"}
	for name, change := range map[string]func(*Config){
		"":                func(*Config) {},
		"Mailbox":         func(c *Config) { c.Mailbox = "Nova <nova@example.com>" },
		"ClientSecret":    func(c *Config) { c.ClientSecret = "" },
		"128 characters":  func(c *Config) { c.ClientState = strings.Repeat("s", 129) },
		"NotificationURL": func(c *Config) { c.NotificationURL = "http://example.com" },
	} {
		cfg := valid
		change(&cfg)
		err := New(cfg).Initialize(t.Context(), nil)
		if (err == nil) != (name == "") || err != nil && !strings.Contains(err.Error(), name) {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func TestThreadIDs(t *testing.T) {
	a := New(Config{Mailbox: mailbox})
	for _, want := range []ThreadID{{ConversationID: "AAQk_x-1="}, {Recipient: "ann@example.com"}} {
		if got, err := a.DecodeThreadID(a.encode(want)); err != nil || got != want {
			t.Errorf("%+v became %+v, %v", want, got, err)
		}
	}
	other := New(Config{Mailbox: "other@example.com"})
	if _, err := a.DecodeThreadID(other.encode(ThreadID{ConversationID: "c"})); !errors.Is(err, ErrOtherMailbox) {
		t.Errorf("err = %v", err)
	}
	if _, err := a.DecodeThreadID(a.channel() + ":dm:!"); !errors.Is(err, chat.ErrInvalidThreadID) {
		t.Errorf("err = %v", err)
	}
}

func TestFetchThread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBot(t, Config{})
		b.graph.receive(email("m1", "c'1", "ann@example.com", "hi"))
		info, err := b.adapter.FetchThread(t.Context(), b.thread("c'1"))
		if err != nil || info.Metadata["subject"] != "Orders" || info.ChannelID != b.adapter.channel() {
			t.Errorf("%+v, %v", info, err)
		}
		if _, err := b.adapter.FetchThread(t.Context(), b.thread("gone")); err == nil {
			t.Error("described a conversation that does not exist")
		}
	})
}

const mailbox = "nova@example.com"

// testBot is a Chat with an Outlook adapter on a fake Graph.
type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	graph   *fakeGraph
	state   chat.StateStore
}

func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	g := &fakeGraph{t: t, folders: map[string]string{}, files: map[string]map[string]string{}}
	cfg.Mailbox = mailbox
	cfg.TenantID, cfg.ClientID, cfg.ClientSecret = "tenant", "client", "secret"
	cfg.HTTPClient = &http.Client{Transport: g}
	b := &testBot{t: t, adapter: New(cfg), graph: g, state: memory.New()}
	var err error
	b.chat, err = chat.New(t.Context(), chat.Config{
		UserName: "nova", Adapters: []chat.Adapter{b.adapter}, State: b.state, Concurrency: chat.Concurrency{Strategy: chat.Concurrent}, Logger: slog.New(slog.DiscardHandler),
		OnError: func(_ context.Context, err error) { t.Error(err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *testBot) sync() {
	b.t.Helper()
	if err := b.adapter.Sync(b.t.Context()); err != nil {
		b.t.Fatal(err)
	}
	b.wait()
}

// wait returns when the Chat has nothing left to do.
func (b *testBot) wait() { synctest.Wait() }

// collect returns the sorted texts of the emails that are handed off.
func (b *testBot) collect() *[]string {
	var mu sync.Mutex
	got := &[]string{}
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		mu.Lock()
		defer mu.Unlock()
		*got = append(*got, m.Text)
		slices.Sort(*got)
		return nil
	})
	return got
}

func (b *testBot) thread(conversation string) string {
	return b.adapter.encode(ThreadID{ConversationID: conversation})
}

func (b *testBot) post(conversation string, m chat.PostableMessage) {
	b.t.Helper()
	if _, err := b.adapter.PostMessage(b.t.Context(), b.thread(conversation), m); err != nil {
		b.t.Fatal(err)
	}
}

func (b *testBot) serve(target, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	b.adapter.ServeHTTP(w, httptest.NewRequest(http.MethodPost, target, strings.NewReader(body)))
	return w
}

// email returns an email to the bot, received now.
func email(id, conversation, from, text string, changes ...func(*Email)) *Email {
	e := &Email{
		ID: id, ConversationID: conversation, Subject: "Orders", Received: time.Now().UTC().Truncate(time.Second).Add(time.Second),
		From: &people(from)[0], To: people(mailbox),
		UniqueBody: Body{"text", text}, Body: Body{"text", text},
	}
	for _, change := range changes {
		change(e)
	}
	return e
}

// at dates an email n seconds from now.
func at(n int) func(*Email) {
	return func(e *Email) { e.Received = e.Received.Add(time.Duration(n) * time.Second) }
}

func people(addresses ...string) []Recipient {
	var out []Recipient
	for _, a := range addresses {
		out = append(out, Recipient{Address{Address: a}})
	}
	return out
}

func addresses(list []Recipient) string {
	var out []string
	for _, r := range list {
		out = append(out, r.EmailAddress.Address)
	}
	return strings.Join(out, " ")
}

func results(value string) []Header { return []Header{{"Authentication-Results", value}} }

// fakeGraph is an http.RoundTripper that answers like Microsoft Graph and
// Entra ID for one mailbox.
type fakeGraph struct {
	t *testing.T

	// fail returns the status and code to refuse a request with, or 0.
	fail func(r *http.Request) (int, string)
	// replace answers requests to Graph in place of the mailbox, when set.
	replace func(r *http.Request) *http.Response
	// lose returns the error that the bot gets in place of the answer, or nil.
	lose func(r *http.Request) error
	// replay makes every delta start from the beginning.
	replay bool
	// folders has the folders of messages that are not in the inbox.
	folders map[string]string
	// files has the contents of a draft's files, by name and content ID.
	files map[string]map[string]string

	mu      sync.Mutex
	mail    []*Email
	sentIDs []string
	uploads map[string]string
	made    int
	subs    int
}

func (g *fakeGraph) receive(list ...*Email) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mail = append(g.mail, list...)
}

func (g *fakeGraph) sent() []*Email {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []*Email
	for _, id := range g.sentIDs {
		out = append(out, g.find(id))
	}
	return out
}

func (g *fakeGraph) drafts() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, e := range g.mail {
		if e.IsDraft {
			n++
		}
	}
	return n
}

func (g *fakeGraph) RoundTrip(r *http.Request) (*http.Response, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	res, err := g.roundTrip(r)
	if g.lose != nil && err == nil {
		if lost := g.lose(r); lost != nil {
			return nil, lost
		}
	}
	return res, err
}

func (g *fakeGraph) roundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	if r.URL.Host == "login.microsoftonline.com" {
		return reply(200, map[string]any{"access_token": "token", "expires_in": 3600}), nil
	}
	if r.URL.Host == "upload.test" {
		if r.Header.Get("Authorization") != "" {
			g.t.Error("the token was sent to the upload address")
		}
		g.uploads[r.URL.Path] += string(body)
		if r.Header.Get("Content-Range") == "" {
			g.t.Error("no Content-Range")
		}
		id, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		g.addFile(id, name+" ", g.uploads[r.URL.Path])
		return reply(200, map[string]any{}), nil
	}
	if r.URL.Host != "graph.microsoft.com" || r.Header.Get("Authorization") != "Bearer token" {
		g.t.Errorf("request to %s with %q", r.URL, r.Header.Get("Authorization"))
	}
	if !slices.Contains(r.Header["Prefer"], `IdType="ImmutableId"`) {
		g.t.Error("request without immutable IDs")
	}
	if g.replace != nil {
		return g.replace(r), nil
	}
	if g.fail != nil {
		if status, code := g.fail(r); status != 0 {
			return reply(status, map[string]any{"error": map[string]any{"code": code, "message": "no"}}), nil
		}
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1.0")
	if strings.HasPrefix(path, "/subscriptions") {
		if r.Method == http.MethodPost {
			g.subs++
			var sub map[string]any
			_ = json.Unmarshal(body, &sub)
			sub["id"] = fmt.Sprintf("s%d", g.subs)
			return reply(201, sub), nil
		}
		return reply(200, map[string]any{}), nil
	}
	rest, ok := strings.CutPrefix(path, "/users/"+mailbox)
	if !ok {
		return reply(404, map[string]any{}), nil
	}
	return g.answer(r, rest, body), nil
}

// answer handles a request for something in the mailbox.
func (g *fakeGraph) answer(r *http.Request, path string, body []byte) *http.Response {
	if folder, ok := strings.CutPrefix(path, "/mailFolders/"); ok && !strings.Contains(folder, "/") {
		return reply(200, map[string]any{"id": folder + "-id"})
	}
	switch {
	case path == "/mailFolders/inbox/messages/delta":
		return g.delta(r)
	case path == "/messages" && r.Method == http.MethodGet:
		conversation := strings.TrimSuffix(strings.TrimPrefix(r.URL.Query().Get("$filter"), "conversationId eq '"), "'")
		list := []any{}
		for _, e := range g.mail {
			if e.ConversationID == strings.ReplaceAll(conversation, "''", "'") {
				list = append(list, map[string]any{"id": e.ID, "receivedDateTime": e.Received, "isDraft": e.IsDraft, "parentFolderId": g.folders[e.ID], "subject": e.Subject})
			}
		}
		return reply(200, map[string]any{"value": list})
	case path == "/messages":
		return reply(201, g.draft(&Email{ConversationID: "new"}, body))
	}
	parts := strings.Split(strings.TrimPrefix(path, "/messages/"), "/")
	e := g.find(parts[0])
	if e == nil {
		return reply(404, map[string]any{"error": map[string]any{"code": "ErrorItemNotFound"}})
	}
	switch action := strings.Join(parts[1:], "/"); {
	case action == "" && r.Method == http.MethodGet:
		m := *e
		m.Attachments = nil // Graph lists them only when asked
		return reply(200, m)
	case action == "" && r.Method == http.MethodPatch:
		if err := json.Unmarshal(body, e); err != nil {
			g.t.Error(err)
		}
		return reply(200, e)
	case action == "" && r.Method == http.MethodDelete:
		g.mail = slices.DeleteFunc(g.mail, func(x *Email) bool { return x == e })
		return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody}
	case action == "createReply":
		quote := `<html><body lang="en">quoted ` + e.ID + `</body></html>`
		return reply(201, g.draft(&Email{ConversationID: e.ConversationID, Subject: "Re: " + e.Subject, To: people(e.From.EmailAddress.Address), Body: Body{"html", quote}}, nil))
	case action == "send":
		e.IsDraft = false
		g.sentIDs = append(g.sentIDs, e.ID)
		return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{}, Body: http.NoBody}
	case action == "attachments" && r.Method == http.MethodGet:
		list := slices.Clone(e.Attachments)
		for i := range list {
			list[i].Item = nil // Graph gives it only when asked to expand it
		}
		return reply(200, map[string]any{"value": list})
	case len(parts) == 3 && parts[1] == "attachments" && r.URL.Query().Has("$expand"):
		i := slices.IndexFunc(e.Attachments, func(f File) bool { return f.ID == parts[2] })
		if e.Attachments[i].Item == nil {
			return reply(400, map[string]any{})
		}
		return reply(200, e.Attachments[i])
	case action == "attachments":
		var f struct {
			Name, ContentID string
			ContentBytes    []byte
			IsInline        bool
		}
		if err := json.Unmarshal(body, &f); err != nil || f.IsInline != (f.ContentID != "") {
			g.t.Errorf("attachment %s: %v", body, err)
		}
		g.addFile(e.ID, f.Name+" "+f.ContentID, string(f.ContentBytes))
		return reply(201, map[string]any{})
	case action == "attachments/createUploadSession":
		var req struct{ AttachmentItem struct{ Name string } }
		_ = json.Unmarshal(body, &req)
		g.uploads = map[string]string{}
		return reply(201, map[string]any{"uploadUrl": "https://upload.test/" + e.ID + "/" + req.AttachmentItem.Name})
	case parts[1] == "attachments" && parts[3] == "$value":
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("content of " + parts[2]))}
	}
	return reply(400, map[string]any{})
}

// delta answers with one email per page. The token of a link is the number of
// emails before it.
func (g *fakeGraph) delta(r *http.Request) *http.Response {
	q := r.URL.Query()
	pos := 0
	since, _ := time.Parse(time.RFC3339, strings.TrimPrefix(q.Get("$filter"), "receivedDateTime ge "))
	if token := q.Get("$skiptoken") + q.Get("$deltatoken"); token != "" {
		var unix int64
		if _, err := fmt.Sscanf(token, "%d.%d", &pos, &unix); err != nil {
			g.t.Error(err)
		}
		since = time.Unix(unix, 0)
		if g.replay && q.Has("$deltatoken") {
			pos = 0
		}
	} else if since.IsZero() {
		g.t.Errorf("delta without a start: %s", r.URL)
	}
	link := func(kind string, pos int) string {
		return "https://graph.microsoft.com/v1.0/users/" + mailbox + "/mailFolders/inbox/messages/delta?" + kind + "=" + url.QueryEscape(fmt.Sprintf("%d.%d", pos, since.Unix()))
	}
	if pos >= len(g.mail) {
		return reply(200, map[string]any{"value": []any{map[string]any{"id": "gone", "@removed": map[string]any{"reason": "deleted"}}}, "@odata.deltaLink": link("$deltatoken", pos)})
	}
	list := []any{}
	if e := g.mail[pos]; !e.Received.Before(since) {
		list = append(list, map[string]any{"id": e.ID, "receivedDateTime": e.Received, "isDraft": e.IsDraft})
	}
	return reply(200, map[string]any{"value": list, "@odata.nextLink": link("$skiptoken", pos+1)})
}

// draft saves a new draft made of e and the changes in body.
func (g *fakeGraph) draft(e *Email, body []byte) *Email {
	if body != nil {
		if err := json.Unmarshal(body, e); err != nil {
			g.t.Error(err)
		}
	}
	g.made++
	e.ID, e.IsDraft, e.From = fmt.Sprintf("draft%d", g.made), true, &people(mailbox)[0]
	g.mail = append(g.mail, e)
	return e
}

func (g *fakeGraph) addFile(id, name, content string) {
	if g.files[id] == nil {
		g.files[id] = map[string]string{}
	}
	g.files[id][name] = content
}

func (g *fakeGraph) find(id string) *Email {
	i := slices.IndexFunc(g.mail, func(e *Email) bool { return e.ID == id })
	if i < 0 {
		return nil
	}
	return g.mail[i]
}

func reply(status int, v any) *http.Response {
	data, _ := json.Marshal(v)
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(data)))}
}
