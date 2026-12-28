// Package adapter_test holds the promises of chat.Adapter that every adapter
// keeps, whatever its platform.
package adapter_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/discord"
	"github.com/autonomousminds/chat-go/adapter/gchat"
	"github.com/autonomousminds/chat-go/adapter/github"
	"github.com/autonomousminds/chat-go/adapter/gitlab"
	"github.com/autonomousminds/chat-go/adapter/gmail"
	"github.com/autonomousminds/chat-go/adapter/instagram"
	"github.com/autonomousminds/chat-go/adapter/linear"
	"github.com/autonomousminds/chat-go/adapter/messenger"
	"github.com/autonomousminds/chat-go/adapter/notion"
	"github.com/autonomousminds/chat-go/adapter/outlook"
	"github.com/autonomousminds/chat-go/adapter/slack"
	"github.com/autonomousminds/chat-go/adapter/teams"
	"github.com/autonomousminds/chat-go/adapter/telegram"
	"github.com/autonomousminds/chat-go/adapter/twilio"
	"github.com/autonomousminds/chat-go/adapter/twitch"
	"github.com/autonomousminds/chat-go/adapter/web"
	"github.com/autonomousminds/chat-go/adapter/whatsapp"
	"github.com/autonomousminds/chat-go/adapter/x"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

// Every adapter turns down a webhook it cannot authenticate, and survives
// one that makes no sense.
func TestWebhooksAreAuthenticated(t *testing.T) {
	bodies := []string{
		"", "{", "null", "[]", "{}", "[null]", `"text"`, "payload=%7B%7D", "\x00\xff",
		`{"type":"message","event":null,"message":null,"entry":[null],"events":[null],"update_id":1}`,
		`{"object":"page","entry":[{"messaging":[{"sender":{"id":"1"},"message":{"mid":"m","text":"hi"}}]}]}`,
		strings.Repeat("[", 10_000),
	}
	forEach(t, func(t *testing.T, b *bot) {
		for _, body := range bodies {
			for _, contentType := range []string{"application/json", "application/x-www-form-urlencoded"} {
				r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
				r.Header.Set("Content-Type", contentType)
				w := httptest.NewRecorder()
				b.adapter.ServeHTTP(w, r)
				if w.Code < 400 || w.Code >= 500 {
					t.Errorf("body %.40q: status %d", body, w.Code)
				}
			}
		}
		if n := b.events.Load(); n != 0 {
			t.Errorf("%d events delivered", n)
		}
	})
}

// A thread ID that is not one of the adapter's is an error, never a panic
// or a call to the platform.
func TestMalformedThreadIDs(t *testing.T) {
	forEach(t, func(t *testing.T, b *bot) {
		name := b.adapter.Name()
		for _, id := range []string{"", ":", name, name + ":", "other:C1:T1", name + "x:C1:T1"} {
			calls := b.platform.calls.Load()
			for method, call := range threadCalls(b.adapter, id) {
				if err := call(t.Context()); err == nil {
					t.Errorf("%s(%q) succeeded", method, id)
				}
			}
			if n := b.platform.calls.Load() - calls; n != 0 {
				t.Errorf("thread ID %q: %d calls to the platform", id, n)
			}
		}
	})
}

// What the platform refuses is an error to the caller, and a rate limit is
// ErrRateLimited.
func TestPlatformFailures(t *testing.T) {
	answers := map[string]func() *http.Response{
		"HTTP 500":      func() *http.Response { return response(500, "text/html", "<html>oops</html>", nil) },
		"HTTP 401":      func() *http.Response { return response(401, "application/json", "{}", nil) },
		"HTML with 200": func() *http.Response { return response(200, "text/html", "<html>captive portal</html>", nil) },
		"rate limit": func() *http.Response {
			return response(429, "application/json", "{}", http.Header{"Retry-After": {"86400"}})
		},
		"no connection": func() *http.Response { return nil },
	}
	for name, answer := range answers {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			forEach(t, func(t *testing.T, b *bot) {
				if b.thread == "" {
					t.Skip("the platform is a browser")
				}
				b.platform.answer.Store(&answer)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				m, err := b.adapter.PostMessage(ctx, b.thread, chat.Text("hello"))
				switch {
				case err == nil:
					t.Errorf("PostMessage = %+v, nil", m)
				case m != nil:
					t.Errorf("PostMessage returned a message that was not sent: %+v", m)
				case errors.Is(err, context.DeadlineExceeded):
					t.Errorf("PostMessage did not give up: %v", err)
				case name == "rate limit" && !errors.Is(err, chat.ErrRateLimited):
					t.Errorf("not ErrRateLimited: %v", err)
				}
				platformErr, ok := errors.AsType[*chat.PlatformError](err)
				if !ok {
					t.Fatalf("not a PlatformError: %#v", err)
				}
				if platformErr.Adapter != b.adapter.Name() || platformErr.Op == "" {
					t.Errorf("PlatformError = %+v", platformErr)
				}
				if status, ok := strings.CutPrefix(name, "HTTP "); ok && strconv.Itoa(platformErr.StatusCode) != status {
					t.Errorf("status %d in %v, want %s", platformErr.StatusCode, err, status)
				}
			})
		})
	}
}

// A link in a table can be followed, also where the table is drawn in
// monospace.
func TestLinksInTables(t *testing.T) {
	root := markdown.Parse("| Report | Owner |\n|---|---|\n| [Sales](https://example.com/sales) | Ann |\n| [Costs](https://example.com/costs) | Bob |")
	forEach(t, func(t *testing.T, b *bot) {
		// Telegram's MarkdownV2 escapes the dots.
		got := strings.ReplaceAll(b.adapter.RenderMarkdown(root), `\.`, ".")
		for _, want := range []string{"Sales", "https://example.com/sales", "Costs", "https://example.com/costs"} {
			if !strings.Contains(got, want) {
				t.Errorf("%q is missing in\n%s", want, got)
			}
		}
	})
}

// A canceled context ends a call.
func TestCanceledContext(t *testing.T) {
	forEach(t, func(t *testing.T, b *bot) {
		if b.thread == "" {
			t.Skip("the platform is a browser")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := b.adapter.PostMessage(ctx, b.thread, chat.Text("hello")); !errors.Is(err, context.Canceled) {
			t.Errorf("PostMessage = %v", err)
		}
	})
}

// The README says what each platform can do, as its adapter's interfaces do.
func TestFeatureTable(t *testing.T) {
	readme, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	forEach(t, func(t *testing.T, b *bot) {
		row := "| `" + b.adapter.Name() + "` |"
		for _, ok := range []bool{
			is[chat.MessageEditor](b), is[chat.MessageDeleter](b), is[chat.Reactor](b), is[chat.TypingStarter](b), is[chat.Replier](b),
			is[chat.DMOpener](b), is[chat.EphemeralPoster](b), is[chat.Scheduler](b), is[chat.ModalOpener](b),
		} {
			if ok {
				row += " ✓ |"
			} else {
				row += " |"
			}
		}
		if !strings.Contains(string(readme), "\n"+row+"\n") {
			t.Errorf("README.md lacks this row:\n%s", row)
		}
	})
}

func is[T any](b *bot) bool {
	_, ok := b.adapter.(T)
	return ok
}

// threadCalls returns the Adapter methods that take a thread ID.
func threadCalls(a chat.Adapter, id string) map[string]func(context.Context) error {
	calls := map[string]func(context.Context) error{
		"ChannelID":     func(context.Context) error { _, err := a.ChannelID(id); return err },
		"PostMessage":   func(ctx context.Context) error { _, err := a.PostMessage(ctx, id, chat.Text("hi")); return err },
		"FetchMessages": func(ctx context.Context) error { _, err := a.FetchMessages(ctx, id, chat.FetchOptions{}); return err },
		"FetchThread":   func(ctx context.Context) error { _, err := a.FetchThread(ctx, id); return err },
	}
	if e, ok := a.(chat.MessageEditor); ok {
		calls["EditMessage"] = func(ctx context.Context) error { _, err := e.EditMessage(ctx, id, "1", chat.Text("hi")); return err }
	}
	if d, ok := a.(chat.MessageDeleter); ok {
		calls["DeleteMessage"] = func(ctx context.Context) error { return d.DeleteMessage(ctx, id, "1") }
	}
	if r, ok := a.(chat.Reactor); ok {
		calls["AddReaction"] = func(ctx context.Context) error { return r.AddReaction(ctx, id, "1", chat.EmojiThumbsUp) }
		calls["RemoveReaction"] = func(ctx context.Context) error { return r.RemoveReaction(ctx, id, "1", chat.EmojiThumbsUp) }
	}
	return calls
}

// bot is a Chat with one adapter on a fake platform.
type bot struct {
	adapter  chat.Adapter
	thread   string // a well-formed thread ID
	platform *platform
	events   atomic.Int32
}

// forEach runs f for a bot on every adapter.
func forEach(t *testing.T, f func(*testing.T, *bot)) {
	key := privateKey(t)
	for name, tt := range map[string]struct {
		thread string
		new    func(c *http.Client) chat.Adapter
	}{
		"discord": {"discord:1:2", func(c *http.Client) chat.Adapter {
			return discord.New(discord.Config{BotToken: "t", ApplicationID: "1", PublicKey: strings.Repeat("ab", 32), HTTPClient: c})
		}},
		"gchat": {"gchat:spaces/A", func(c *http.Client) chat.Adapter {
			return gchat.New(gchat.Config{Token: scopedToken, ProjectNumber: "1", HTTPClient: c})
		}},
		"github": {"github:o/r:1", func(c *http.Client) chat.Adapter {
			return github.New(github.Config{Token: "t", WebhookSecret: "s", UserName: "bot", BotUserID: 1, HTTPClient: c})
		}},
		"github app": {"github:o/r:1", func(c *http.Client) chat.Adapter {
			return github.New(github.Config{AppID: "1", PrivateKey: key, InstallationID: 1, WebhookSecret: "s", UserName: "bot", BotUserID: 1, HTTPClient: c})
		}},
		"gitlab": {"gitlab:1:issue:2", func(c *http.Client) chat.Adapter {
			return gitlab.New(gitlab.Config{Token: "t", SecretToken: "s", UserName: "bot", BotUserID: 1, HTTPClient: c})
		}},
		"gmail": {"gmail:" + "Ym90QGV4YW1wbGUuY29t" + ":18c", func(c *http.Client) chat.Adapter {
			return gmail.New(gmail.Config{Mailbox: "bot@example.com", LabelID: "L", Token: gmail.StaticToken("t"), PubSubAudience: "a", PubSubServiceAccountEmail: "s@example.com", Subscription: "projects/p/subscriptions/s", HTTPClient: c})
		}},
		"outlook": {"outlook:Ym90QGV4YW1wbGUuY29t:c1", func(c *http.Client) chat.Adapter {
			return outlook.New(outlook.Config{Mailbox: "bot@example.com", Token: func(context.Context) (string, error) { return "t", nil }, HTTPClient: c})
		}},
		"instagram": {"instagram:1:2", func(c *http.Client) chat.Adapter {
			return instagram.New(instagram.Config{AccessToken: "t", AccountID: "1", AppSecret: "s", VerifyToken: "v", HTTPClient: c})
		}},
		"linear": {"linear:issue-1", func(c *http.Client) chat.Adapter {
			return linear.New(linear.Config{APIKey: "k", WebhookSecret: "s", HTTPClient: c})
		}},
		"messenger": {"messenger:1", func(c *http.Client) chat.Adapter {
			return messenger.New(messenger.Config{PageAccessToken: "t", AppSecret: "s", VerifyToken: "v", PageID: "1", HTTPClient: c})
		}},
		"notion": {"notion:11111111-1111-1111-1111-111111111111:22222222-2222-2222-2222-222222222222", func(c *http.Client) chat.Adapter {
			return notion.New(notion.Config{Token: "t", VerificationToken: "v", UserName: "bot", HTTPClient: c})
		}},
		"slack": {"slack:C1:1.2", func(c *http.Client) chat.Adapter {
			return slack.New(slack.Config{BotToken: "xoxb", SigningSecret: "s", BotUserID: "U1", HTTPClient: c})
		}},
		"teams": {teams.ThreadID{ConversationID: "19:a@thread.v2", ServiceURL: "https://smba.trafficmanager.net/teams/"}.String(), func(c *http.Client) chat.Adapter {
			return teams.New(teams.Config{AppID: "1", Token: tenantToken, HTTPClient: c})
		}},
		"telegram": {"telegram:1", func(c *http.Client) chat.Adapter {
			return telegram.New(telegram.Config{BotToken: "1:t", SecretToken: "s", UserName: "bot", HTTPClient: c})
		}},
		"twilio": {"twilio:+15550001:+15550002", func(c *http.Client) chat.Adapter {
			return twilio.New(twilio.Config{AccountSID: "AC1", AuthToken: "s", PhoneNumber: "+15550001", HTTPClient: c})
		}},
		"twitch": {"twitch:999", func(c *http.Client) chat.Adapter {
			return twitch.New(twitch.Config{ClientID: "c", ClientSecret: "s", WebhookSecret: "0123456789", UserID: "999", UserName: "bot", HTTPClient: c})
		}},
		"web": {"", func(*http.Client) chat.Adapter {
			return web.New(web.Config{UserName: "bot", User: func(*http.Request) (*web.User, error) { return nil, nil }})
		}},
		"whatsapp": {"whatsapp:1:2", func(c *http.Client) chat.Adapter {
			return whatsapp.New(whatsapp.Config{AccessToken: "t", AppSecret: "s", PhoneNumberID: "1", VerifyToken: "v", HTTPClient: c})
		}},
		"x": {"x:dm:111", func(c *http.Client) chat.Adapter {
			return x.New(x.Config{ConsumerSecret: "s", AccessToken: "t", UserID: "999", UserName: "bot", HTTPClient: c})
		}},
	} {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			t.Parallel()
			b := &bot{thread: tt.thread, platform: &platform{}}
			b.adapter = tt.new(&http.Client{Transport: b.platform})
			c, err := chat.New(t.Context(), chat.Config{
				UserName: "bot",
				Adapters: []chat.Adapter{b.adapter},
				State:    memory.New(),
				Logger:   slog.New(slog.DiscardHandler),
			})
			if err != nil {
				t.Fatal(err)
			}
			c.OnMessage(nil, func(context.Context, *chat.Thread, *chat.Message) error { b.events.Add(1); return nil })
			f(t, b)
			if err := c.Shutdown(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
}

// platform is an API that answers every request in the same way.
type platform struct {
	calls  atomic.Int32
	answer atomic.Pointer[func() *http.Response]
}

func (p *platform) RoundTrip(r *http.Request) (*http.Response, error) {
	p.calls.Add(1)
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	resp := response(200, "application/json", everything, nil)
	if answer := p.answer.Load(); answer != nil {
		resp = (*answer)()
	}
	if resp == nil {
		return nil, errors.New("connection refused")
	}
	resp.Request = r
	return resp, nil
}

func response(status int, contentType, body string, h http.Header) *http.Response {
	if h == nil {
		h = http.Header{}
	}
	h.Set("Content-Type", contentType)
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: h, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)),
	}
}

// everything is an answer in which each adapter finds what it asks for when
// it starts.
const everything = `{
	"ok": true, "id": "1", "user_id": "U1", "bot_id": "B1", "team_id": "T1", "username": "bot", "access_token": "t", "token": "t",
	"expires_in": 3600, "login": "bot", "name": "bot", "client_id": "c", "scopes": [], "emailAddress": "bot@example.com", "historyId": "1",
	"result": {"id": 1, "is_bot": true, "username": "bot"},
	"discussion_id": "22222222-2222-2222-2222-222222222222", "created_by": {"id": "u"}, "rich_text": [{"plain_text": "hi @bot"}],
	"data": {"viewer": {"id": "1", "displayName": "bot", "organization": {"id": "o"}}}
}`

func scopedToken(context.Context, []string, string) (string, error) { return "t", nil }

func tenantToken(context.Context, string, string) (string, error) { return "t", nil }

func privateKey(t *testing.T) string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}
