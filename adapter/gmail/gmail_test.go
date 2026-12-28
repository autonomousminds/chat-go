package gmail

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/cutcall"
	"github.com/autonomousminds/chat-go/internal/jwt"
	"github.com/autonomousminds/chat-go/internal/lease"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDs(t *testing.T) {
	b := newTestBot(t, nil)
	a := b.adapter
	id := a.ThreadIDString(ThreadID{ThreadID: "t1"})
	if id != "gmail:YWdlbnRAZXhhbXBsZS5jb20:t1" {
		t.Fatalf("thread ID %q", id)
	}
	dm, err := a.OpenDM(t.Context(), "Person@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a.DecodeThreadID(dm); err != nil || got.Recipient != "Person@example.com" || !a.IsDM(dm) || a.IsDM(id) {
		t.Errorf("route %q decodes to %+v, %v", dm, got, err)
	}
	route := func(to string) string { return a.channel() + ":dm:" + base64.RawURLEncoding.EncodeToString([]byte(to)) }
	other := "gmail:" + base64.RawURLEncoding.EncodeToString([]byte("other@example.com")) + ":t1"
	if _, err := a.DecodeThreadID(other); !errors.Is(err, ErrOtherMailbox) {
		t.Errorf("other mailbox: %v", err)
	}
	for _, bad := range []string{"slack:C1", id + "/x", a.channel() + ":dm:!!", route("ann"), route("ann@example.com") + "="} {
		if _, err := a.DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) = %v", bad, err)
		}
	}
	if _, err := a.OpenDM(t.Context(), "Two <a@example.com>, b@example.com"); !errors.Is(err, chat.ErrInvalidThreadID) {
		t.Errorf("OpenDM of a list: %v", err)
	}
}

func TestConfigIsChecked(t *testing.T) {
	ok := testConfig("")
	for name, change := range map[string]func(*Config){
		"me":              func(c *Config) { c.Mailbox = "me" },
		"label":           func(c *Config) { c.LabelID = "" },
		"subscription":    func(c *Config) { c.Subscription = "gmail-webhook" },
		"credentials":     func(c *Config) { c.Token = nil },
		"audience":        func(c *Config) { c.PubSubAudience = "" },
		"service account": func(c *Config) { c.PubSubServiceAccountEmail = "" },
		"client ID":       func(c *Config) { c.Token, c.OAuth = nil, OAuthConfig{ClientSecret: "s", RefreshToken: "r"} },
		"client secret":   func(c *Config) { c.Token, c.OAuth = nil, OAuthConfig{ClientID: "c", RefreshToken: "r"} },
		"refresh token":   func(c *Config) { c.Token, c.OAuth = nil, OAuthConfig{ClientID: "c", ClientSecret: "s"} },
	} {
		cfg := ok
		change(&cfg)
		if err := New(cfg).Initialize(t.Context(), nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	custom := ok
	custom.PubSubAudience, custom.PubSubServiceAccountEmail = "", ""
	custom.VerifyRequest = func(*http.Request, []byte) error { return nil }
	if err := New(custom).Initialize(t.Context(), nil); err != nil {
		t.Errorf("custom verifier: %v", err)
	}
	owner := ok
	owner.Token, owner.OAuth = nil, OAuthConfig{ClientID: "c", ClientSecret: "s", RefreshToken: "r"}
	if err := New(owner).Initialize(t.Context(), nil); err != nil {
		t.Errorf("the owner's refresh token: %v", err)
	}
}

func TestWatchSeedsTheCursorOnce(t *testing.T) {
	b := newTestBot(t, nil)
	b.api.profile = Profile{EmailAddress: "Agent@example.com", HistoryID: "50"}
	b.api.watch = Watch{HistoryID: "100", Expiration: "1788481753000"}
	if _, err := b.adapter.Watch(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.api.watch.HistoryID = "200"
	w, err := b.adapter.Watch(t.Context())
	if err != nil || w.HistoryID != "200" {
		t.Fatal(w, err)
	}
	if got := b.state(t, "cursor"); got != `"100"` {
		t.Errorf("cursor %s, want the first watch's", got)
	}
	if body := b.api.bodiesTo("POST watch"); len(body) != 2 || body[0] != `{"labelFilterBehavior":"include","labelIds":["Label_1"],"topicName":"projects/acme/topics/gmail"}` {
		t.Errorf("watch bodies %v", body)
	}
	b.api.profile.EmailAddress = "someone@example.com"
	if _, err := b.adapter.Watch(t.Context()); err == nil || !strings.Contains(err.Error(), "not the configured mailbox") {
		t.Errorf("other account: %v", err)
	}
}

func TestSyncHandsOffTheNewestEmailOfAConversation(t *testing.T) {
	b := newTestBot(t, nil)
	var got []*chat.Message
	var replies []string
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = append(got, m)
		sent, err := th.Post(ctx, chat.Markdown("Thanks, **on it**."))
		if err == nil {
			replies = append(replies, sent.ID)
		}
		return err
	})
	b.api.addEmail("m1", "t1", []string{"INBOX", "Label_1"}, "Message-ID: <m1@example.com>", "From: Ann <ann@example.com>", "Subject: help", "", "first")
	b.api.addEmail("m2", "t1", []string{"INBOX", "Label_1"}, "Message-ID: <m2@example.com>", "From: Ann <ann@example.com>", "Subject: help", "References: <m1@example.com>", "", "second")
	b.api.addEmail("m3", "t2", []string{"INBOX", "Label_1", "SPAM"}, "Message-ID: <m3@example.com>", "From: spam@example.com", "", "buy")
	b.api.addEmail("m4", "t3", []string{"INBOX"}, "Message-ID: <m4@example.com>", "From: other@example.com", "", "unlabelled")
	// Gmail lists the label on the newer message first, over two pages.
	b.api.history = []History{
		{History: []HistoryRecord{{ID: "101", LabelsAdded: []LabelsChange{{Message: Reference{ID: "m2", ThreadID: "t1"}, LabelIDs: []string{"Label_1"}}}}}, HistoryID: "102", NextPageToken: "p2"},
		{History: []HistoryRecord{{ID: "102", MessagesAdded: []MessageChange{{Message: Reference{ID: "m1", ThreadID: "t1"}}, {Message: Reference{ID: "m3", ThreadID: "t2"}}, {Message: Reference{ID: "m4", ThreadID: "t3"}}}}}, HistoryID: "110"},
	}
	b.seedCursor(t, "100")
	if err := b.adapter.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Text != "second" || got[0].Author.FullName != "Ann" || got[0].ID != b.adapter.encodeMessageID("m2") {
		t.Fatalf("handed off %+v", got)
	}
	if b.state(t, "cursor") != `"110"` || b.state(t, "delivered:m1") != "true" || b.state(t, "delivered:m2") != "true" {
		t.Errorf("state: cursor %s, m1 %s, m2 %s", b.state(t, "cursor"), b.state(t, "delivered:m1"), b.state(t, "delivered:m2"))
	}
	for _, id := range []string{"m3", "m4"} {
		if b.api.fetched(id) {
			t.Errorf("the body of %s was fetched", id)
		}
	}
	// The reply continues the email being handled, without reading it again.
	sent := b.api.sent()
	if len(sent) != 1 || sent[0].ThreadID != "t1" {
		t.Fatalf("sent %+v", sent)
	}
	reply := sent[0].Email
	if addresses(reply.To)[0] != "ann@example.com" || reply.Subject != "help" || reply.References != "<m1@example.com> <m2@example.com>" || strings.TrimSpace(reply.Text) != "Thanks, **on it**." {
		t.Errorf("reply %+v", reply)
	}
	if len(replies) != 1 || replies[0] != b.adapter.encodeMessageID("sent1") {
		t.Errorf("replies %v", replies)
	}

	// The same changes again hand off nothing.
	b.api.history = []History{{History: []HistoryRecord{{ID: "111", MessagesAdded: []MessageChange{{Message: Reference{ID: "m2", ThreadID: "t1"}}}}}, HistoryID: "112"}}
	if err := b.adapter.Sync(t.Context()); err != nil || len(got) != 1 {
		t.Errorf("redelivery: %d handed off, %v", len(got), err)
	}
}

// Ann's email is being answered when Bob's, in the same conversation, is
// queued behind it.
func TestQueuedEmailIsAnsweredToItsSender(t *testing.T) {
	for _, tt := range []struct {
		name string
		raw  bool // whether the queued message kept its Raw
	}{{"in memory", true}, {"from the state store", false}} {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, nil, func(c *chat.Config) { c.Concurrency.Strategy = chat.Queue })
			b.api.addEmail("m1", "t1", []string{"Label_1"}, "Message-ID: <m1@example.com>", "From: ann@example.com", "", "first")
			b.api.addEmail("m2", "t1", []string{"Label_1"}, "Message-ID: <m2@example.com>", "From: bob@example.com", "", "second")
			deliver := func(id string, raw bool) {
				m, err := b.adapter.loadMessage(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				m.IsMention, m.MentionChecked = true, true
				if !raw {
					m.Raw = nil
				}
				b.adapter.host.ProcessMessage(t.Context(), b.adapter, m.ThreadID, m)
			}
			b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
				if m.Text == "first" {
					deliver("m2", tt.raw)
				}
				_, err := th.Post(ctx, chat.Text("Re "+m.Text))
				return err
			})
			deliver("m1", true)
			var got []string
			for _, s := range b.api.sent() {
				got = append(got, s.Email.To[0].Address+" "+strings.TrimSpace(s.Email.Text))
			}
			if want := []string{"ann@example.com Re first", "bob@example.com Re second"}; !slices.Equal(got, want) {
				t.Errorf("sent %q, want %q", got, want)
			}
		})
	}
}

func TestSyncRechecksTheLabel(t *testing.T) {
	b := newTestBot(t, nil)
	var got int
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { got++; return nil })
	b.api.addEmail("m1", "t1", []string{"INBOX"}, "Message-ID: <m1@example.com>", "From: a@example.com", "", "hi")
	b.api.history = []History{{History: []HistoryRecord{{ID: "101", MessagesAdded: []MessageChange{{Message: Reference{ID: "m1", ThreadID: "t1"}}}}}, HistoryID: "101"}}
	b.seedCursor(t, "100")
	if err := b.adapter.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got != 0 || b.api.fetched("m1") {
		t.Errorf("an email without the label was handed off or fetched")
	}
}

// An email found while the Chat shuts down is left for the next run.
func TestSyncAfterShutdownKeepsTheEmail(t *testing.T) {
	b := newTestBot(t, nil)
	b.api.addEmail("m1", "t1", []string{"INBOX", "Label_1"}, "Message-ID: <m1@example.com>", "From: a@example.com", "", "hi")
	b.api.history = []History{{History: []HistoryRecord{{ID: "101", MessagesAdded: []MessageChange{{Message: Reference{ID: "m1", ThreadID: "t1"}}}}}, HistoryID: "101"}}
	b.seedCursor(t, "100")
	if err := b.chat.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := b.adapter.Sync(t.Context()); !errors.Is(err, chat.ErrShutdown) {
		t.Errorf("Sync = %v, want ErrShutdown", err)
	}
	if cursor, delivered := b.state(t, "cursor"), b.state(t, "delivered:m1"); cursor != `"100"` || delivered != "" {
		t.Errorf("cursor %s, delivered %q", cursor, delivered)
	}
}

// An email the Chat could not record is not marked as delivered.
func TestSyncRepeatsAnEmailTheChatRefused(t *testing.T) {
	store := &refusingStore{Store: memory.New()}
	store.refuse.Store(true)
	b := newTestBot(t, nil, func(c *chat.Config) {
		c.State = store
		c.OnError = func(context.Context, error) {}
	})
	b.store = store.Store
	b.api.addEmail("m1", "t1", []string{"INBOX", "Label_1"}, "Message-ID: <m1@example.com>", "From: a@example.com", "", "hi")
	b.api.history = []History{{History: []HistoryRecord{{ID: "101", MessagesAdded: []MessageChange{{Message: Reference{ID: "m1", ThreadID: "t1"}}}}}, HistoryID: "101"}}
	b.seedCursor(t, "100")
	handled := 0
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error { handled++; return nil })
	if err := b.adapter.Sync(t.Context()); !errors.Is(err, errRefused) {
		t.Errorf("Sync = %v, want the store's error", err)
	}
	store.refuse.Store(false)
	if err := b.adapter.Sync(t.Context()); err != nil {
		t.Error(err)
	}
	if handled != 1 {
		t.Errorf("email handled %d times", handled)
	}
}

// Whatever goes wrong while a run records what it handed off, the next one
// neither repeats the email nor answers the older one that it stands for.
func TestSyncHandsOffOnceWhenTheReceiptFails(t *testing.T) {
	for _, tt := range []struct {
		id       string
		failures int
		next     time.Duration // from one run to the next
	}{
		{id: "m1", failures: 1, next: time.Hour}, // when the Chat has forgotten the email
		{id: "m1", failures: 3, next: time.Hour},
		{id: "m2", failures: 1, next: time.Hour},
		{id: "m2", failures: 3, next: time.Second},
	} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s fails %d times, answer lost %t", tt.id, tt.failures, lost), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					api := fakeGmailWithoutServer(t)
					for _, id := range []string{"m1", "m2"} {
						api.addEmail(id, "t1", []string{"Label_1"}, "Message-ID: <"+id+"@example.com>", "From: a@example.com", "", id)
					}
					api.history = []History{{History: []HistoryRecord{{ID: "101", MessagesAdded: []MessageChange{{Message: Reference{ID: "m1", ThreadID: "t1"}}, {Message: Reference{ID: "m2", ThreadID: "t1"}}}}}, HistoryID: "105"}}
					cfg := testConfig("https://gmail.example.com/gmail/v1")
					cfg.HTTPClient = &http.Client{Transport: api}
					a := New(cfg)
					store := &receiptStore{Store: memory.New(), key: a.syncKey("delivered:" + tt.id), failures: tt.failures, lost: lost}
					bot, err := chat.New(t.Context(), chat.Config{UserName: "agent", Adapters: []chat.Adapter{a}, State: store, Logger: slog.New(slog.DiscardHandler)})
					if err != nil {
						t.Fatal(err)
					}
					var got []string
					bot.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
						got = append(got, strings.TrimSpace(m.Text))
						return nil
					})
					if err := store.Set(t.Context(), a.syncKey("cursor"), jsonString("100"), 0); err != nil {
						t.Fatal(err)
					}
					for a.Sync(t.Context()) != nil {
						time.Sleep(tt.next)
					}
					if err := bot.Shutdown(t.Context()); err != nil {
						t.Error(err)
					}
					if store.failures != 0 || !slices.Equal(got, []string{"m2"}) {
						t.Errorf("handed off %q, want m2 once; %d failures left", got, store.failures)
					}
				})
			})
		}
	}
}

func TestSyncRecordsEmailThatCannotBeParsed(t *testing.T) {
	b := newTestBot(t, nil)
	var got []string
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error { got = append(got, m.Text); return nil })
	b.api.addEmail("m1", "t1", []string{"Label_1"}, "Message-ID: <m1@example.com>", "From: a@example.com", "", "older")
	b.api.addRaw("m2", "t1", []string{"Label_1"}, base64.RawURLEncoding.EncodeToString([]byte("X-Big: "+strings.Repeat("a", maxHeaderSize)+"\r\n\r\nx")))
	b.api.history = []History{{History: []HistoryRecord{{ID: "101", MessagesAdded: []MessageChange{{Message: Reference{ID: "m1", ThreadID: "t1"}}, {Message: Reference{ID: "m2", ThreadID: "t1"}}}}}, HistoryID: "105"}}
	b.seedCursor(t, "100")
	if err := b.adapter.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The newer email failed, so the older one is not handed off instead.
	if len(got) != 0 || b.state(t, "failed:m2") != `"format"` || b.state(t, "delivered:m1") != "true" || b.state(t, "cursor") != `"105"` {
		t.Errorf("handed off %v; failed %s; m1 %s", got, b.state(t, "failed:m2"), b.state(t, "delivered:m1"))
	}
	if !strings.Contains(b.logs.String(), "messageId=m2") || strings.Contains(b.logs.String(), "older") {
		t.Errorf("log %q", b.logs.String())
	}
}

func TestSyncRescansAnExpiredCursor(t *testing.T) {
	b := newTestBot(t, nil)
	var got []string
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error { got = append(got, m.Text); return nil })
	b.api.addEmail("m1", "t1", []string{"Label_1"}, "Message-ID: <m1@example.com>", "From: a@example.com", "", "labelled")
	b.api.historyStatus = http.StatusNotFound
	b.api.profile = Profile{EmailAddress: "agent@example.com", HistoryID: "900"}
	b.api.listing = Listing{Messages: []Reference{{ID: "m1", ThreadID: "t1"}}}
	b.seedCursor(t, "1")
	if err := b.adapter.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || b.state(t, "cursor") != `"900"` {
		t.Errorf("handed off %v; cursor %s", got, b.state(t, "cursor"))
	}
}

func TestSyncNeedsACursorAndTheLock(t *testing.T) {
	b := newTestBot(t, nil)
	if err := b.adapter.Sync(t.Context()); !errors.Is(err, ErrNotWatched) {
		t.Errorf("without a cursor: %v", err)
	}
	b.seedCursor(t, "100")
	lock, err := b.store.AcquireLock(t.Context(), b.adapter.syncKey(""), time.Minute)
	if err != nil || lock == nil {
		t.Fatal(lock, err)
	}
	if err := b.adapter.Sync(t.Context()); !errors.Is(err, ErrSyncRunning) {
		t.Errorf("while locked: %v", err)
	}
	if n := len(b.api.calls()); n != 0 {
		t.Errorf("%d API calls", n)
	}
	_ = b.store.ReleaseLock(t.Context(), lock)
	b.api.historyStatus = http.StatusInternalServerError
	if err := b.adapter.Sync(t.Context()); err == nil {
		t.Error("a failed history read was not returned")
	}
	if got := b.state(t, "cursor"); got != `"100"` {
		t.Errorf("cursor moved to %s after a failure", got)
	}
	if lock, _ := b.store.AcquireLock(t.Context(), b.adapter.syncKey(""), time.Minute); lock == nil {
		t.Error("the lock was not released")
	}
}

func TestSyncKeepsItsLockSafe(t *testing.T) {
	// A sync whose first API call takes as long as call does.
	run := func(t *testing.T, store *lockStore, call func(ctx context.Context) error) error {
		cfg := testConfig("https://gmail.test")
		cfg.HTTPClient = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			if err := call(r.Context()); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"historyId":"200"}`)), Header: http.Header{}, Request: r}, nil
		})}
		a := New(cfg)
		if err := a.Initialize(t.Context(), stubHost{store: store}); err != nil {
			t.Fatal(err)
		}
		if err := store.Set(t.Context(), a.syncKey("cursor"), jsonString("100"), 0); err != nil {
			t.Fatal(err)
		}
		return a.Sync(t.Context())
	}
	slow := func(ctx context.Context) error {
		select {
		case <-time.After(2 * time.Minute):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for name, extend := range map[string]func(ctx context.Context) (bool, error){
		"lost":       func(context.Context) (bool, error) { return false, nil },
		"store down": func(context.Context) (bool, error) { return false, errors.New("store down") },
		"store hangs": func(ctx context.Context) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				if err := run(t, &lockStore{Store: memory.New(), extend: extend}, slow); !errors.Is(err, ErrLeaseLost) {
					t.Errorf("Sync = %v, want ErrLeaseLost", err)
				}
				if d := time.Since(start); d >= lease.TTL {
					t.Errorf("stopped after %v, when the lock had lapsed", d)
				}
			})
		})
	}
	t.Run("kept", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			if err := run(t, &lockStore{Store: memory.New()}, slow); err != nil {
				t.Errorf("Sync = %v", err)
			}
		})
	})
	t.Run("panic", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store := &lockStore{Store: memory.New()}
			func() {
				defer func() {
					if recover() == nil {
						t.Error("the panic was swallowed")
					}
				}()
				cfg := testConfig("")
				cfg.Token = TokenFunc(func(context.Context) (string, error) { panic("bug") })
				a := New(cfg)
				if err := a.Initialize(t.Context(), stubHost{store: store}); err != nil {
					t.Fatal(err)
				}
				_ = store.Set(t.Context(), a.syncKey("cursor"), jsonString("100"), 0)
				_ = a.Sync(t.Context())
			}()
			if lock, err := store.AcquireLock(t.Context(), New(testConfig("")).syncKey(""), time.Minute); err != nil || lock == nil {
				t.Errorf("the lock is still held after a panic: %v", err)
			}
		})
	})
}

func TestSyncRefusesAMissingCursor(t *testing.T) {
	b := newTestBot(t, nil)
	b.seedCursor(t, "100")
	b.api.history = []History{{HistoryID: ""}}
	if err := b.adapter.Sync(t.Context()); err == nil {
		t.Error("a history page without an ID was accepted")
	}
	b.api.historyStatus = http.StatusNotFound
	b.api.profile.HistoryID = ""
	if err := b.adapter.Sync(t.Context()); err == nil {
		t.Error("a profile without a history ID was accepted")
	}
	b.api.watch.HistoryID = ""
	b.api.profile.HistoryID = "1"
	if _, err := b.adapter.Watch(t.Context()); err == nil {
		t.Error("a watch without a history ID was accepted")
	}
	if got := b.state(t, "cursor"); got != `"100"` {
		t.Errorf("cursor %s, want the saved one", got)
	}
}

func TestWebhookFinishesWithoutTheClient(t *testing.T) {
	// Pub/Sub hangs up at its deadline, 10 seconds by default. A sync that
	// takes longer must still end, or each retry would start it over.
	b := newTestBot(t, func(c *Config) { c.VerifyRequest = func(*http.Request, []byte) error { return nil } })
	b.seedCursor(t, "100")
	b.api.history = []History{{HistoryID: "101"}}
	ctx, hangUp := context.WithCancel(t.Context())
	hangUp()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/webhooks/gmail", strings.NewReader(pushBody("projects/acme/subscriptions/gmail", "agent@example.com", 101)))
	b.adapter.ServeHTTP(httptest.NewRecorder(), r)
	if got := b.state(t, "cursor"); got != `"101"` {
		t.Errorf("cursor %s, want 101", got)
	}
}

func TestWebhook(t *testing.T) {
	b := newTestBot(t, nil)
	b.seedCursor(t, "100")
	b.api.history = []History{{HistoryID: "101"}}
	push := pushBody("projects/acme/subscriptions/gmail", "agent@example.com", 101)
	tests := []struct {
		name  string
		token string
		body  string
		want  int
	}{
		{"valid", b.idToken(t, nil), push, http.StatusNoContent},
		{"no token", "", push, http.StatusUnauthorized},
		{"other key", b.idTokenWith(t, otherKey(t), nil), push, http.StatusUnauthorized},
		{"other audience", b.idToken(t, map[string]any{"aud": "https://evil.example"}), push, http.StatusUnauthorized},
		{"other account", b.idToken(t, map[string]any{"email": "someone@acme.iam.gserviceaccount.com"}), push, http.StatusUnauthorized},
		{"unverified email", b.idToken(t, map[string]any{"email_verified": false}), push, http.StatusUnauthorized},
		{"expired", b.idToken(t, map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}), push, http.StatusUnauthorized},
		{"other subscription", b.idToken(t, nil), pushBody("projects/acme/subscriptions/other", "agent@example.com", 101), http.StatusForbidden},
		{"other mailbox", b.idToken(t, nil), pushBody("projects/acme/subscriptions/gmail", "other@example.com", 101), http.StatusForbidden},
		{"not a push", b.idToken(t, nil), `{"subscription":"projects/acme/subscriptions/gmail"}`, http.StatusBadRequest},
	}
	for _, tt := range tests {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/gmail", strings.NewReader(tt.body))
		if tt.token != "" {
			r.Header.Set("Authorization", "Bearer "+tt.token)
		}
		w := httptest.NewRecorder()
		b.chat.Webhook("gmail").ServeHTTP(w, r)
		if w.Code != tt.want {
			t.Errorf("%s: status %d, want %d", tt.name, w.Code, tt.want)
		}
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("gmail").ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/webhooks/gmail", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", w.Code)
	}
	// Authorization schemes match in any case.
	r := httptest.NewRequest(http.MethodPost, "/webhooks/gmail", strings.NewReader(push))
	r.Header.Set("Authorization", "bearer "+b.idToken(t, nil))
	w = httptest.NewRecorder()
	b.chat.Webhook("gmail").ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Errorf("lower-case scheme: %d", w.Code)
	}
	// A failed synchronization asks Pub/Sub to retry.
	b.api.historyStatus = http.StatusInternalServerError
	r = httptest.NewRequest(http.MethodPost, "/webhooks/gmail", strings.NewReader(push))
	r.Header.Set("Authorization", "Bearer "+b.idToken(t, nil))
	w = httptest.NewRecorder()
	b.chat.Webhook("gmail").ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("failed sync: %d", w.Code)
	}
}

func TestWebhookChecksTheTokensClaims(t *testing.T) {
	b := newTestBot(t, nil)
	b.seedCursor(t, "100")
	push := pushBody("projects/acme/subscriptions/gmail", "agent@example.com", 101)
	tests := []struct {
		name   string
		claims map[string]any
		want   int
	}{
		{"Google's other issuer", map[string]any{"iss": "accounts.google.com"}, http.StatusNoContent},
		{"email in another case", map[string]any{"email": "Gmail-Push@acme.iam.gserviceaccount.com"}, http.StatusNoContent},
		{"other issuer", map[string]any{"iss": "https://accounts.example.com"}, http.StatusUnauthorized},
		{"no subject", map[string]any{"sub": ""}, http.StatusUnauthorized},
		{"no issue time", map[string]any{"iat": 0}, http.StatusUnauthorized},
		{"no expiry", map[string]any{"exp": 0}, http.StatusUnauthorized},
		{"not valid yet", map[string]any{"nbf": time.Now().Add(time.Hour).Unix()}, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/gmail", strings.NewReader(push))
		r.Header.Set("Authorization", "Bearer "+b.idToken(t, tt.claims))
		w := httptest.NewRecorder()
		b.adapter.ServeHTTP(w, r)
		if w.Code != tt.want {
			t.Errorf("%s: status %d, want %d", tt.name, w.Code, tt.want)
		}
	}
	for _, header := range []string{"Bearer", "Bearer ", "Basic " + b.idToken(t, nil)} {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/gmail", strings.NewReader(push))
		r.Header.Set("Authorization", header)
		w := httptest.NewRecorder()
		b.adapter.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("Authorization %.10q: status %d", header, w.Code)
		}
	}
}

func TestWebhookLimits(t *testing.T) {
	b := newTestBot(t, func(c *Config) { c.VerifyRequest = func(*http.Request, []byte) error { return nil } })
	b.seedCursor(t, "100")
	push := pushBody("projects/acme/subscriptions/gmail", "agent@example.com", 101)
	for size, want := range map[int]int{maxNotificationSize: http.StatusNoContent, maxNotificationSize + 1: http.StatusBadRequest} {
		w := httptest.NewRecorder()
		b.adapter.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(push+strings.Repeat(" ", size-len(push)))))
		if w.Code != want {
			t.Errorf("a push of %d bytes: status %d, want %d", size, w.Code, want)
		}
	}
	w := httptest.NewRecorder()
	b.adapter.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/", nil))
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodPost {
		t.Errorf("PUT: status %d, Allow %q", w.Code, w.Header().Get("Allow"))
	}
	w = httptest.NewRecorder()
	New(testConfig("")).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(push)))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("before Initialize: status %d", w.Code)
	}
}

func TestCustomVerifier(t *testing.T) {
	var seen []byte
	b := newTestBot(t, func(c *Config) {
		c.PubSubAudience, c.PubSubServiceAccountEmail = "", ""
		c.VerifyRequest = func(r *http.Request, body []byte) error {
			seen = body
			if r.Header.Get("X-Forwarder-Key") != "secret" {
				return errors.New("unknown forwarder")
			}
			return nil
		}
	})
	b.seedCursor(t, "100")
	b.api.history = []History{{HistoryID: "101"}}
	push := pushBody("projects/acme/subscriptions/gmail", "agent@example.com", 101)
	for key, want := range map[string]int{"secret": http.StatusNoContent, "wrong": http.StatusUnauthorized} {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/gmail", strings.NewReader(push))
		r.Header.Set("X-Forwarder-Key", key)
		w := httptest.NewRecorder()
		b.chat.Webhook("gmail").ServeHTTP(w, r)
		if w.Code != want || string(seen) != push {
			t.Errorf("key %s: status %d, want %d", key, w.Code, want)
		}
	}
}

func TestParseNotification(t *testing.T) {
	for _, id := range []string{`"101"`, `101`} {
		data := base64.StdEncoding.EncodeToString([]byte(`{"emailAddress":"Agent@Example.com","historyId":` + id + `}`))
		n, err := ParseNotification([]byte(`{"subscription":"projects/a/subscriptions/b","message":{"messageId":"9","data":"` + data + `","publishTime":"2026-12-21T10:00:00Z","attributes":{"k":"v"}}}`))
		if err != nil || n.EmailAddress != "agent@example.com" || n.HistoryID != "101" || n.MessageID != "9" || n.Attributes["k"] != "v" {
			t.Errorf("historyId %s: %+v, %v", id, n, err)
		}
	}
	for _, bad := range []string{`{}`, `{"subscription":"x","message":{"messageId":"1","data":"e30="}}`, `{"subscription":"projects/a/subscriptions/b","message":{"messageId":"1","data":"e30="}}`} {
		if _, err := ParseNotification([]byte(bad)); err == nil {
			t.Errorf("ParseNotification(%s) accepted it", bad)
		}
	}
}

func TestParseNotificationLimits(t *testing.T) {
	envelope := func(messageID, payload string) []byte {
		return fmt.Appendf(nil, `{"subscription":"projects/a/subscriptions/b","message":{"messageId":%q,"data":%q}}`,
			messageID, base64.RawURLEncoding.EncodeToString([]byte(payload)))
	}
	payload := func(historyID string) string {
		return `{"emailAddress":"agent@example.com","historyId":` + historyID + `}`
	}
	// padded is a payload that takes size characters of base64.
	padded := func(size int) string {
		p := payload("1")
		return p + strings.Repeat(" ", base64.RawURLEncoding.DecodedLen(size)-len(p))
	}
	tests := []struct {
		name string
		body []byte
		ok   bool
	}{
		{"longest message ID", envelope(strings.Repeat("9", 256), payload("1")), true},
		{"long message ID", envelope(strings.Repeat("9", 257), payload("1")), false},
		{"no message ID", envelope("", payload("1")), false},
		{"most data", envelope("9", padded(16384)), true},
		{"too much data", envelope("9", padded(16386)), false},
		{"largest history ID", envelope("9", payload("9223372036854775807")), true},
		{"history ID out of range", envelope("9", payload("9223372036854775808")), false},
		{"negative history ID", envelope("9", payload("-1")), false},
		{"signed history ID", envelope("9", payload(`"+1"`)), false},
		{"no history ID", envelope("9", `{"emailAddress":"agent@example.com"}`), false},
		{"no mailbox", envelope("9", `{"historyId":1}`), false},
		{"no JSON", envelope("9", "hello"), false},
	}
	for _, tt := range tests {
		if n, err := ParseNotification(tt.body); (err == nil) != tt.ok {
			t.Errorf("%s: %+v, %v", tt.name, n, err)
		}
	}
	for _, id := range []string{"1", "1?"} {
		body := fmt.Sprintf(`{"subscription":"projects/a/subscriptions/b","message":{"messageId":"9","data":%q}}`, id)
		if _, err := ParseNotification([]byte(body)); err == nil {
			t.Errorf("the data %q was accepted", id)
		}
	}
}

func TestPostingOutsideAHandler(t *testing.T) {
	b := newTestBot(t, func(c *Config) { c.ReplyAll = true })
	b.api.addEmail("m1", "t1", []string{"INBOX"}, "Message-ID: <m1@example.com>", "From: ann@example.com", "To: agent@example.com, bob@example.com", "Subject: plan", "", "first")
	b.api.addEmail("m2", "t1", []string{"SENT"}, "Message-ID: <m2@example.com>", "From: agent@example.com", "To: ann@example.com", "Subject: plan", "", "our reply")
	th := b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"})
	if _, err := b.adapter.PostMessage(t.Context(), th, chat.PostableMessage{Body: chat.TextBody("update"), Files: []chat.FileUpload{{Filename: "a.csv", MIMEType: "text/csv", Data: []byte("x,y")}}}); err != nil {
		t.Fatal(err)
	}
	sent := b.api.sent()[0]
	if sent.ThreadID != "t1" || !slices.Equal(addresses(sent.Email.To), []string{"ann@example.com", "bob@example.com"}) || sent.Email.References != "<m1@example.com>" ||
		len(sent.Email.Attachments) != 1 || string(sent.Email.Attachments[0].Data) != "x,y" {
		t.Errorf("sent %+v", sent.Email)
	}

	// A private email keeps the thread but goes to one person only.
	if _, err := b.adapter.PostPrivate(t.Context(), th, "bob@example.com", chat.Text("Your code is 1234")); err != nil {
		t.Fatal(err)
	}
	private := b.api.sent()[1]
	if private.ThreadID != "t1" || !slices.Equal(addresses(private.Email.To), []string{"bob@example.com"}) || private.Email.Cc != nil ||
		!strings.HasPrefix(private.Email.Text, "(private only)\n\nYour code") || private.Email.Subject != "plan" {
		t.Errorf("private %+v", private.Email)
	}

	// A route starts a new email.
	dm, _ := b.adapter.OpenDM(t.Context(), "carol@example.com")
	sentDM, err := b.adapter.PostMessage(t.Context(), dm, chat.Text("hello"))
	if err != nil {
		t.Fatal(err)
	}
	newEmail := b.api.sent()[2]
	if newEmail.ThreadID != "" || newEmail.Email.Subject != "Private message" || sentDM.ThreadID != b.adapter.ThreadIDString(ThreadID{ThreadID: "new-thread"}) {
		t.Errorf("new email %+v, sent %+v", newEmail, sentDM)
	}

	if _, err := b.adapter.PostMessage(t.Context(), th, chat.PostableMessage{Body: chat.TextBody("x"), Attachments: []chat.Attachment{{URL: "https://x.dev/a.png"}}}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("attachment by URL: %v", err)
	}
	b.api.addEmail("m9", "t9", []string{"SENT"}, "Message-ID: <m9@example.com>", "From: agent@example.com", "To: ann@example.com", "", "only ours")
	if _, err := b.adapter.PostMessage(t.Context(), b.adapter.ThreadIDString(ThreadID{ThreadID: "t9"}), chat.Text("x")); !errors.Is(err, ErrNoIncomingMessage) {
		t.Errorf("no incoming message: %v", err)
	}
}

func TestStreamSendsOnce(t *testing.T) {
	b := newTestBot(t, nil)
	b.api.addEmail("m1", "t1", []string{"INBOX"}, "Message-ID: <m1@example.com>", "From: ann@example.com", "", "hi")
	th := b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"})
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"Part one, ", "part two."} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
		}
	}
	if _, err := b.adapter.Stream(t.Context(), th, chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	failing := func(yield func(chat.StreamChunk, error) bool) {
		if yield(chat.TextChunk("partial"), nil) {
			yield(chat.StreamChunk{}, errors.New("model failed"))
		}
	}
	if _, err := b.adapter.Stream(t.Context(), th, failing, chat.StreamOptions{}); err == nil {
		t.Error("a failed stream was sent")
	}
	// A stream without text, such as one of tool calls only, is not an email.
	blank := func(yield func(chat.StreamChunk, error) bool) { yield(chat.TextChunk(" \n"), nil) }
	if _, err := b.adapter.Stream(t.Context(), th, blank, chat.StreamOptions{}); err != nil {
		t.Errorf("blank stream: %v", err)
	}
	if sent := b.api.sent(); len(sent) != 1 || strings.TrimSpace(sent[0].Email.Text) != "Part one, part two." {
		t.Errorf("sent %+v", sent)
	}
}

// Stop can come while Gmail answers the post.
func TestStreamStoppedWhileItIsPostedIsReturned(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cut := &cutcall.Transport{Match: func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/messages/send") }, Cut: stop}
	b := newTestBot(t, func(cfg *Config) { cfg.HTTPClient = cut.Client() })
	b.api.addEmail("m1", "t1", []string{"INBOX"}, "Message-ID: <m1@example.com>", "From: ann@example.com", "", "hi")
	chunks := func(yield func(chat.StreamChunk, error) bool) { yield(chat.TextChunk("Hello"), nil) }
	sent, err := b.adapter.Stream(ctx, b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"}), chunks, chat.StreamOptions{})
	if n := len(b.api.sent()); n != 1 || err != nil || sent == nil {
		t.Errorf("%d posts, returned %+v, %v; want one, and that it is returned", n, sent, err)
	}
}

func TestStreamLimit(t *testing.T) {
	b := newTestBot(t, nil)
	dm, err := b.adapter.OpenDM(t.Context(), "ann@example.com")
	if err != nil {
		t.Fatal(err)
	}
	for size, ok := range map[int]bool{maxStreamText: true, maxStreamText + 1: false} {
		text := func(yield func(chat.StreamChunk, error) bool) { yield(chat.TextChunk(strings.Repeat("a", size)), nil) }
		if _, err := b.adapter.Stream(t.Context(), dm, text, chat.StreamOptions{}); ok != (err == nil) || !ok && !errors.Is(err, ErrTooLarge) {
			t.Errorf("a stream of %d bytes: %v", size, err)
		}
	}
	if n := len(b.api.sent()); n != 1 {
		t.Errorf("sent %d emails, want 1", n)
	}
}

// Mail in the trash or spam folder stays in Gmail's thread, and so does an
// unsent draft.
func TestHiddenMail(t *testing.T) {
	b := newTestBot(t, nil)
	b.api.addEmail("m1", "t1", []string{"INBOX"}, "Message-ID: <m1@example.com>", "From: ann@example.com", "Subject: plan", "", "hi")
	b.api.addEmail("m2", "t1", []string{"SPAM"}, "Message-ID: <m2@example.com>", "From: spammer@example.org", "Subject: plan", "", "buy")
	b.api.addEmail("m3", "t1", []string{"TRASH"}, "Message-ID: <m3@example.com>", "From: gone@example.com", "Subject: plan", "", "deleted")
	b.api.addEmail("m4", "t1", []string{"DRAFT"}, "Message-ID: <m4@example.com>", "From: agent@example.com", "Subject: plan", "", "not sent")
	th := b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"})
	page, err := b.adapter.FetchMessages(t.Context(), th, chat.FetchOptions{Limit: 1})
	if err != nil || texts(page) != "hi" || page.NextCursor != "" {
		t.Errorf("history %+v, %v", page, err)
	}
	// A cursor whose message was deleted meanwhile still marks its place.
	page, err = b.adapter.FetchMessages(t.Context(), th, chat.FetchOptions{Cursor: b.adapter.encodeMessageID("m3")})
	if err != nil || texts(page) != "hi" {
		t.Errorf("before a deleted cursor %+v, %v", page, err)
	}
	if _, err := b.adapter.PostMessage(t.Context(), th, chat.Text("update")); err != nil {
		t.Fatal(err)
	}
	if to := addresses(b.api.sent()[0].Email.To); !slices.Equal(to, []string{"ann@example.com"}) {
		t.Errorf("the update went to %v", to)
	}
}

// A reply to the bot's own email goes to the person that email went to.
func TestReplyToOwnEmail(t *testing.T) {
	b := newTestBot(t, nil)
	b.api.addEmail("m1", "t1", []string{"SENT"}, "Message-ID: <m1@example.com>", "From: agent@example.com", "Reply-To: agent@example.com", "To: ann@example.com", "Subject: plan", "", "ours")
	if _, err := b.adapter.Reply(t.Context(), b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"}), b.adapter.encodeMessageID("m1"), chat.Text("one more thing")); err != nil {
		t.Fatal(err)
	}
	if to := addresses(b.api.sent()[0].Email.To); !slices.Equal(to, []string{"ann@example.com"}) {
		t.Errorf("the reply went to %v", to)
	}
}

func TestEmojiPlaceholders(t *testing.T) {
	b := newTestBot(t, nil)
	b.api.addEmail("m1", "t1", []string{"INBOX"}, "Message-ID: <m1@example.com>", "From: ann@example.com", "", "hi")
	th := b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"})
	const text = "Hi {{emoji:wave}}"
	for _, m := range []chat.PostableMessage{
		chat.Text(text), chat.Markdown(text), chat.CardMessage(&card.Card{Children: []card.Child{card.Text{Content: text}}}),
		{Body: chat.CardBody{Card: &card.Card{Title: "x"}, FallbackText: text}},
	} {
		if _, err := b.adapter.PostMessage(t.Context(), th, m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.adapter.Stream(t.Context(), th, func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("Hi {{emoji:"), nil) && yield(chat.TextChunk("wave}}"), nil)
	}, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	for i, s := range b.api.sent() {
		if got := strings.TrimSpace(s.Email.Text); got != "Hi 👋" {
			t.Errorf("email %d: %q", i, got)
		}
	}
}

// A reader of an email can't press a button, but can follow a link.
func TestACardKeepsItsLinks(t *testing.T) {
	b := newTestBot(t, nil)
	b.api.addEmail("m1", "t1", []string{"INBOX"}, "Message-ID: <m1@example.com>", "From: ann@example.com", "", "hi")
	c := &card.Card{Title: "Report", Children: []card.Child{
		card.Actions{card.Button{ID: "ok", Label: "OK"}, card.LinkButton{Label: "Open", URL: "https://x.dev/r"}},
	}}
	if _, err := b.adapter.PostMessage(t.Context(), b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"}), chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(b.api.sent()[0].Email.Text), "**Report**\nOpen (https://x.dev/r)"; got != want {
		t.Errorf("sent %q, want %q", got, want)
	}
}

// Email is plain text, so Markdown goes out without the escapes that only a
// renderer removes.
func TestMarkdownIsSentAsWritten(t *testing.T) {
	b := newTestBot(t, nil)
	b.api.addEmail("m1", "t1", []string{"INBOX"}, "Message-ID: <m1@example.com>", "From: ann@example.com", "", "hi")
	const text = "5 * 3 = 15 [ok]  \nnext\n\n- one\n- two"
	if _, err := b.adapter.PostMessage(t.Context(), b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"}), chat.Markdown(text+"\n")); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(b.api.sent()[0].Email.Text); got != text {
		t.Errorf("sent %q", got)
	}
}

func TestTextOfATreeIsSentWithoutEscapes(t *testing.T) {
	b := newTestBot(t, nil)
	b.api.addEmail("m1", "t1", []string{"INBOX"}, "Message-ID: <m1@example.com>", "From: ann@example.com", "", "hi")
	th := b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"})
	tree := markdown.Doc(markdown.P(markdown.T("Read *.go [all]"), &markdown.Break{}, markdown.B(markdown.T("now"))))
	if _, err := b.adapter.PostMessage(t.Context(), th, chat.FromAST(tree)); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(b.api.sent()[0].Email.Text); got != "Read *.go [all]\n**now**" {
		t.Errorf("sent %q", got)
	}

	table := markdown.Parse("| Doc | Files |\n| --- | --- |\n| [Runbook](https://example.com/runbook) | \\*.go a\\|b |")
	cell := table.Children[0].(*markdown.Table).Children[1].(*markdown.TableRow).Children[1].(*markdown.TableCell)
	cell.Children = append(cell.Children, &markdown.Break{}, markdown.T("c"))
	if _, err := b.adapter.PostMessage(t.Context(), th, chat.FromAST(table)); err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(b.api.sent()[1].Email.Text)
	if lines := strings.Split(got, "\n"); len(lines) != 3 || !strings.Contains(got, "[Runbook](https://example.com/runbook)") || !strings.Contains(got, "*.go a") || strings.Contains(got, `\*`) {
		t.Errorf("table sent as\n%s", got)
	}
}

func TestHistoryPages(t *testing.T) {
	b := newTestBot(t, nil)
	for i := 1; i <= 5; i++ {
		id := fmt.Sprintf("m%d", i)
		b.api.addEmail(id, "t1", []string{"INBOX"}, "Message-ID: <"+id+"@example.com>", "From: ann@example.com", "", "text "+id)
	}
	th := b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"})
	page, err := b.adapter.FetchMessages(t.Context(), th, chat.FetchOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if texts(page) != "text m4,text m5" || page.NextCursor != b.adapter.encodeMessageID("m4") {
		t.Fatalf("newest page %q, cursor %q", texts(page), page.NextCursor)
	}
	page, err = b.adapter.FetchMessages(t.Context(), th, chat.FetchOptions{Limit: 2, Cursor: page.NextCursor})
	if err != nil || texts(page) != "text m2,text m3" {
		t.Errorf("older page %q, %v", texts(page), err)
	}
	page, err = b.adapter.FetchMessages(t.Context(), th, chat.FetchOptions{Limit: 3, Direction: chat.Forward})
	if err != nil || texts(page) != "text m1,text m2,text m3" || page.NextCursor != b.adapter.encodeMessageID("m3") {
		t.Errorf("forward page %q, %v", texts(page), err)
	}
	if _, err := b.adapter.FetchMessages(t.Context(), th, chat.FetchOptions{Cursor: b.adapter.encodeMessageID("gone")}); err == nil {
		t.Error("a deleted cursor was accepted")
	}
	b.api.addEmail("x1", "t2", []string{"INBOX"}, "Message-ID: <x1@example.com>", "", "elsewhere")
	if _, err := b.adapter.FetchMessage(t.Context(), th, b.adapter.encodeMessageID("x1")); err == nil {
		t.Error("a message of another thread was returned")
	}
	dm, _ := b.adapter.OpenDM(t.Context(), "ann@example.com")
	if page, err := b.adapter.FetchMessages(t.Context(), dm, chat.FetchOptions{}); err != nil || len(page.Messages) != 0 {
		t.Errorf("route history %+v, %v", page, err)
	}
}

func TestHistoryLimits(t *testing.T) {
	b := newTestBot(t, nil)
	for i := 1; i <= 101; i++ {
		id := fmt.Sprintf("m%d", i)
		b.api.addEmail(id, "t1", []string{"INBOX"}, "Message-ID: <"+id+"@example.com>", "From: ann@example.com", "", id)
	}
	th := b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"})
	tests := []struct {
		opts        chat.FetchOptions
		n           int // the page's size
		first, last string
		next        string // the cursor's message, or "" when nothing is left
	}{
		{chat.FetchOptions{}, 50, "m52", "m101", "m52"},
		{chat.FetchOptions{Limit: 1}, 1, "m101", "m101", "m101"},
		{chat.FetchOptions{Limit: 100}, 100, "m2", "m101", "m2"},
		{chat.FetchOptions{Limit: 100, Cursor: "m101"}, 100, "m1", "m100", ""},
		{chat.FetchOptions{Limit: 10, Cursor: "m3"}, 2, "m1", "m2", ""},
		{chat.FetchOptions{Limit: 10, Direction: chat.Forward, Cursor: "m90"}, 10, "m91", "m100", "m100"},
		{chat.FetchOptions{Limit: 11, Direction: chat.Forward, Cursor: "m90"}, 11, "m91", "m101", ""},
	}
	for _, tt := range tests {
		opts := tt.opts
		if opts.Cursor != "" {
			opts.Cursor = b.adapter.encodeMessageID(opts.Cursor)
		}
		page, err := b.adapter.FetchMessages(t.Context(), th, opts)
		if err != nil || len(page.Messages) != tt.n {
			t.Errorf("%+v: %+v, %v", tt.opts, page, err)
			continue
		}
		next := ""
		if tt.next != "" {
			next = b.adapter.encodeMessageID(tt.next)
		}
		if first, last := page.Messages[0].Text, page.Messages[tt.n-1].Text; first != tt.first || last != tt.last || page.NextCursor != next {
			t.Errorf("%+v: %s to %s, cursor %q, want %s to %s, then %q", tt.opts, first, last, page.NextCursor, tt.first, tt.last, tt.next)
		}
	}
	for _, limit := range []int{-1, 101} {
		if _, err := b.adapter.FetchMessages(t.Context(), th, chat.FetchOptions{Limit: limit}); err == nil {
			t.Errorf("the limit %d was accepted", limit)
		}
	}
	dm, _ := b.adapter.OpenDM(t.Context(), "ann@example.com")
	if _, err := b.adapter.FetchMessages(t.Context(), th, chat.FetchOptions{Cursor: dm}); err == nil {
		t.Error("a recipient was accepted as a cursor")
	}
}

func TestMessageDates(t *testing.T) {
	a := New(testConfig(""))
	for in, want := range map[string]time.Time{"1788481753000": time.UnixMilli(1788481753000), "": {}, "soon": {}} {
		m := a.parseMessage(&Email{Message: &Message{InternalDate: in}})
		if !m.Metadata.DateSent.Equal(want) {
			t.Errorf("%q: sent %v, want %v", in, m.Metadata.DateSent, want)
		}
	}
}

func TestRefreshTokenUsesTheAdaptersClient(t *testing.T) {
	var asked []string
	cfg := testConfig("https://gmail.test")
	cfg.Token, cfg.OAuth = nil, OAuthConfig{ClientID: "c", ClientSecret: "s", RefreshToken: "r"}
	cfg.HTTPClient = answer(func(r *http.Request) (int, string) {
		asked = append(asked, r.URL.Host)
		return http.StatusOK, `{"access_token":"at","expires_in":3600,"historyId":"7"}`
	})
	if _, err := New(cfg).Client().Profile(t.Context()); err != nil || !slices.Equal(asked, []string{"oauth2.googleapis.com", "gmail.test"}) {
		t.Errorf("asked %v, %v", asked, err)
	}
}

func TestFetchThread(t *testing.T) {
	b := newTestBot(t, nil)
	b.api.addEmail("m1", "t1", []string{"INBOX"}, "Message-ID: <m1@example.com>", "From: ann@example.com", "", "hi")
	info, err := b.adapter.FetchThread(t.Context(), b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"}))
	if err != nil || info.IsDM || info.Metadata["threadId"] != "t1" || info.Metadata["mailbox"] != "agent@example.com" {
		t.Errorf("thread %+v, %v", info, err)
	}
	dm, _ := b.adapter.OpenDM(t.Context(), "ann@example.com")
	info, err = b.adapter.FetchThread(t.Context(), dm)
	if err != nil || !info.IsDM || info.Metadata["recipient"] != "ann@example.com" {
		t.Errorf("route %+v, %v", info, err)
	}
	if _, err := b.adapter.FetchThread(t.Context(), b.adapter.ThreadIDString(ThreadID{ThreadID: "gone"})); err == nil {
		t.Error("a deleted thread was found")
	}
}

func TestClientCallsBeyondTheAdapter(t *testing.T) {
	b := newTestBot(t, nil)
	c := b.adapter.client
	labels, err := c.Labels(t.Context())
	if err != nil || len(labels) != 1 || labels[0].ID != "Label_1" || labels[0].Name != "Support" {
		t.Errorf("Labels = %+v, %v", labels, err)
	}
	draft, err := c.CreateDraft(t.Context(), Outgoing{To: []Address{{Address: "ann@example.com"}}, Subject: "Hello", Text: "Later"})
	if err != nil || draft.ID != "draft1" {
		t.Fatalf("CreateDraft = %+v, %v", draft, err)
	}
	var body struct{ Message struct{ Raw string } }
	if err := json.Unmarshal([]byte(b.api.bodiesTo("POST drafts")[0]), &body); err != nil {
		t.Fatal(err)
	}
	e, err := ParseMessage(&Message{Reference: Reference{ID: "d", ThreadID: "t"}, Raw: body.Message.Raw})
	if err != nil || e.Subject != "Hello" || !slices.Equal(addresses(e.To), []string{"ann@example.com"}) {
		t.Errorf("draft %+v, %v", e, err)
	}
	if n := len(b.api.sent()); n != 0 {
		t.Errorf("creating a draft sent %d emails", n)
	}
	if err := c.Stop(t.Context()); err != nil || len(b.api.bodiesTo("POST stop")) != 1 {
		t.Errorf("Stop = %v after %v", err, b.api.calls())
	}
}

func TestAttachmentsAreRestoredFromGmail(t *testing.T) {
	b := newTestBot(t, nil)
	raw, err := Compose(Outgoing{From: "ann@example.com", To: []Address{{Address: "agent@example.com"}}, Text: "see file",
		Attachments: []File{{Filename: "r.pdf", MIMEType: "application/pdf", Data: []byte("%PDF")}}})
	if err != nil {
		t.Fatal(err)
	}
	b.api.addRaw("m1", "t1", []string{"INBOX"}, raw)
	m, err := b.adapter.FetchMessage(t.Context(), b.adapter.ThreadIDString(ThreadID{ThreadID: "t1"}), b.adapter.encodeMessageID("m1"))
	if err != nil {
		t.Fatal(err)
	}
	att := m.Attachments[0]
	if att.Type != chat.AttachmentFile || att.Name != "r.pdf" || att.Size != 4 || att.FetchMetadata["messageId"] != "m1" {
		t.Fatalf("attachment %+v", att)
	}
	att.Fetch = nil
	restored := b.adapter.RehydrateAttachment(att)
	if data := readAll(t, restored); data != "%PDF" {
		t.Errorf("restored %q", data)
	}
	// An index saved when another part counted as an attachment too.
	old := att
	old.FetchMetadata = map[string]string{"mailbox": "agent@example.com", "messageId": "m1", "index": "1"}
	if data := readAll(t, b.adapter.RehydrateAttachment(old)); data != "%PDF" {
		t.Errorf("restored %q by name", data)
	}
	old.Name, old.FetchMetadata["index"] = "notes.txt", "0"
	if _, err := b.adapter.RehydrateAttachment(old).Fetch(t.Context()); err == nil {
		t.Error("another file was returned as notes.txt")
	}
	for _, index := range []string{"", "-1", "first"} {
		old.Name, old.FetchMetadata["index"] = "r.pdf", index
		if _, err := b.adapter.RehydrateAttachment(old).Fetch(t.Context()); err == nil {
			t.Errorf("the index %q was accepted", index)
		}
	}
	att.FetchMetadata = map[string]string{"mailbox": "other@example.com", "messageId": "m1", "index": "0"}
	if _, err := b.adapter.RehydrateAttachment(att).Fetch(t.Context()); !errors.Is(err, ErrOtherMailbox) {
		t.Errorf("other mailbox: %v", err)
	}
}

func TestErrors(t *testing.T) {
	b := newTestBot(t, nil)
	b.api.historyStatus = http.StatusTooManyRequests
	b.api.retryAfter = "9"
	_, err := b.adapter.Client().History(oneshot.Context(t.Context()), HistoryOptions{StartHistoryID: "1"})
	var rl *chat.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 9*time.Second {
		t.Errorf("rate limit: %v", err)
	}

	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("refresh_token") == "revoked" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"at-`+r.Form.Get("refresh_token")+`","expires_in":3600}`)
	}))
	t.Cleanup(tokens.Close)
	src := RefreshTokenSource(OAuthConfig{ClientID: "c", ClientSecret: "s", RefreshToken: "good", TokenURL: tokens.URL})
	for range 2 {
		if tok, err := src.Token(t.Context()); err != nil || tok != "at-good" {
			t.Errorf("token %q, %v", tok, err)
		}
	}
	_, err = RefreshTokenSource(OAuthConfig{ClientID: "c", ClientSecret: "s", RefreshToken: "revoked", TokenURL: tokens.URL}).Token(t.Context())
	if apiErr, ok := errors.AsType[*APIError](err); !ok || !apiErr.AuthFailed() {
		t.Errorf("revoked: %v", err)
	}
}

func TestTokenRefreshWaitsNoLongerThanTheCaller(t *testing.T) {
	started, finish := make(chan struct{}), make(chan struct{})
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-finish
		_, _ = io.WriteString(w, `{"access_token":"at","expires_in":3600}`)
	}))
	t.Cleanup(tokens.Close)
	src := RefreshTokenSource(OAuthConfig{ClientID: "c", ClientSecret: "s", RefreshToken: "r", TokenURL: tokens.URL})
	first := make(chan error, 1)
	go func() {
		_, err := src.Token(context.Background())
		first <- err
	}()
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	second := make(chan error, 1)
	go func() {
		_, err := src.Token(ctx)
		second <- err
	}()
	select {
	case err := <-second:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("canceled caller: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("a canceled caller waited for another caller's refresh")
	}
	close(finish)
	if err := <-first; err != nil {
		t.Error(err)
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var followed bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed = true
		_, _ = io.WriteString(w, `{"id":"x","threadId":"y","access_token":"at","expires_in":3600}`)
	}))
	t.Cleanup(other.Close)
	api := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	t.Cleanup(api.Close)
	c := &Client{Mailbox: "agent@example.com", Token: StaticToken("t"), BaseURL: api.URL}
	if _, err := c.Send(t.Context(), Outgoing{To: []Address{{Address: "a@example.com"}}, Text: "secret"}); err == nil || followed {
		t.Errorf("an email followed a redirect: %v", err)
	}
	src := RefreshTokenSource(OAuthConfig{ClientID: "c", ClientSecret: "s", RefreshToken: "r", TokenURL: api.URL})
	if _, err := src.Token(oneshot.Context(t.Context())); err == nil || followed {
		t.Errorf("the client secret followed a redirect: %v", err)
	}
}

type testBot struct {
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeGmail
	store   *memory.Store
	key     *rsa.PrivateKey
	logs    *strings.Builder
}

func testConfig(apiURL string) Config {
	return Config{
		Mailbox:                   "Agent@example.com",
		LabelID:                   "Label_1",
		Token:                     StaticToken("gmail-token"),
		Subscription:              "projects/acme/subscriptions/gmail",
		TopicName:                 "projects/acme/topics/gmail",
		PubSubAudience:            "https://bot.example.com/webhooks/gmail",
		PubSubServiceAccountEmail: "gmail-push@acme.iam.gserviceaccount.com",
		APIURL:                    apiURL,
	}
}

func newTestBot(t *testing.T, configure func(*Config), opts ...func(*chat.Config)) *testBot {
	t.Helper()
	api := newFakeGmail(t)
	cfg := testConfig(api.srv.URL + "/gmail/v1")
	if configure != nil {
		configure(&cfg)
	}
	a := New(cfg)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	a.keys = staticKeys{"k1": &key.PublicKey}
	store := memory.New()
	logs := &strings.Builder{}
	var logMu sync.Mutex
	chatCfg := chat.Config{
		UserName: "agent",
		Adapters: []chat.Adapter{a},
		State:    store,
		Go:       func(task func()) { task() },
		Logger:   slog.New(slog.NewTextHandler(lockedWriter{logs, &logMu}, nil)),
		OnError:  func(_ context.Context, err error) { t.Errorf("chat error: %v", err) },
	}
	for _, opt := range opts {
		opt(&chatCfg)
	}
	c, err := chat.New(t.Context(), chatCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return &testBot{chat: c, adapter: a, api: api, store: store, key: key, logs: logs}
}

func (b *testBot) seedCursor(t *testing.T, cursor string) {
	t.Helper()
	if err := b.store.Set(t.Context(), b.adapter.syncKey("cursor"), jsonString(cursor), 0); err != nil {
		t.Fatal(err)
	}
}

func (b *testBot) state(t *testing.T, suffix string) string {
	t.Helper()
	v, err := b.store.Get(t.Context(), b.adapter.syncKey(suffix))
	if err != nil {
		t.Fatal(err)
	}
	return string(v)
}

// idToken is a Pub/Sub push token, with claims changed by changes.
func (b *testBot) idToken(t *testing.T, changes map[string]any) string {
	return b.idTokenWith(t, b.key, changes)
}

func (b *testBot) idTokenWith(t *testing.T, key *rsa.PrivateKey, changes map[string]any) string {
	t.Helper()
	claims := map[string]any{
		"iss": "https://accounts.google.com", "aud": "https://bot.example.com/webhooks/gmail", "sub": "1234",
		"email": "gmail-push@acme.iam.gserviceaccount.com", "email_verified": true,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	for k, v := range changes {
		claims[k] = v
	}
	tok, err := jwt.Sign(key, "k1", claims)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func otherKey(t *testing.T) *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func pushBody(subscription, mailbox string, historyID int) string {
	data := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, `{"emailAddress":%q,"historyId":%d}`, mailbox, historyID))
	return fmt.Sprintf(`{"subscription":%q,"message":{"messageId":"m-1","data":%q,"publishTime":"2026-12-21T10:00:00Z"}}`, subscription, data)
}

// stubHost is a Host for tests that need only its state store.
type stubHost struct {
	chat.Host
	store chat.StateStore
}

func (h stubHost) State() chat.StateStore { return h.store }

func (h stubHost) Do(ctx context.Context, task func(context.Context) error) error { return task(ctx) }

// lockStore is a store whose ExtendLock is extend, when set.
type lockStore struct {
	*memory.Store
	extend func(ctx context.Context) (bool, error)
}

func (s *lockStore) ExtendLock(ctx context.Context, lock *chat.Lock, ttl time.Duration) (bool, error) {
	if s.extend != nil {
		return s.extend(ctx)
	}
	return s.Store.ExtendLock(ctx, lock, ttl)
}

var errRefused = errors.New("store refused the record")

// refusingStore is a store that can refuse the Chat's record of a message.
type refusingStore struct {
	*memory.Store
	refuse atomic.Bool
}

func (s *refusingStore) SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	if s.refuse.Load() && strings.HasPrefix(key, "dedupe:") {
		return false, errRefused
	}
	return s.Store.SetIfNotExists(ctx, key, value, ttl)
}

// receiptStore is a store that fails the first writes of key. If lost is set,
// it has made them, but its answer gets lost.
type receiptStore struct {
	*memory.Store
	key      string
	failures int
	lost     bool
}

func (s *receiptStore) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	if key != s.key || s.failures == 0 {
		return s.Store.Set(ctx, key, value, ttl)
	}
	s.failures--
	if s.lost {
		_ = s.Store.Set(ctx, key, value, ttl)
	}
	return errRefused
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type staticKeys map[string]*rsa.PublicKey

func (k staticKeys) Key(_ context.Context, kid string) (*jwt.Key, error) {
	if pub, ok := k[kid]; ok {
		return &jwt.Key{Public: pub}, nil
	}
	return nil, errors.New("unknown key")
}

type lockedWriter struct {
	b  *strings.Builder
	mu *sync.Mutex
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func texts(p *chat.MessagePage) string {
	var out []string
	for _, m := range p.Messages {
		out = append(out, m.Text)
	}
	return strings.Join(out, ",")
}

func readAll(t *testing.T, att chat.Attachment) string {
	t.Helper()
	r, err := att.Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// fakeGmail is the Gmail API for the mailbox agent@example.com.
type fakeGmail struct {
	t   *testing.T
	srv *httptest.Server

	mu            sync.Mutex
	messages      map[string]*Message
	threads       map[string][]string
	profile       Profile
	watch         Watch
	history       []History // pages, in order
	historyStatus int
	retryAfter    string
	listing       Listing
	log           []string
	bodies        map[string][]string
	sends         []sentEmail
}

type sentEmail struct {
	ThreadID string
	Email    *Email
}

func newFakeGmail(t *testing.T) *fakeGmail {
	f := fakeGmailWithoutServer(t)
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// fakeGmailWithoutServer is reached as an http.RoundTripper only, so that it
// works in a synctest bubble.
func fakeGmailWithoutServer(t *testing.T) *fakeGmail {
	return &fakeGmail{t: t, messages: map[string]*Message{}, threads: map[string][]string{}, bodies: map[string][]string{},
		profile: Profile{EmailAddress: "agent@example.com", HistoryID: "1"}, watch: Watch{HistoryID: "1", Expiration: "1"}}
}

func (f *fakeGmail) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body == nil {
		r.Body = http.NoBody
	}
	w := httptest.NewRecorder()
	f.serve(w, r)
	return w.Result(), nil
}

func (f *fakeGmail) addEmail(id, threadID string, labels []string, lines ...string) {
	f.addRaw(id, threadID, labels, base64.RawURLEncoding.EncodeToString([]byte(strings.Join(lines, "\r\n"))))
}

func (f *fakeGmail) addRaw(id, threadID string, labels []string, raw string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages[id] = &Message{Reference: Reference{ID: id, ThreadID: threadID, LabelIDs: labels}, InternalDate: "1788481753000", Raw: raw}
	f.threads[threadID] = append(f.threads[threadID], id)
}

func (f *fakeGmail) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer gmail-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	path, uploaded := strings.CutPrefix(r.URL.Path, "/upload")
	path, ok := strings.CutPrefix(path, "/gmail/v1/users/agent@example.com/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	call := r.Method + " " + path
	f.log = append(f.log, call+"?"+r.URL.RawQuery)
	var body []byte
	if uploaded {
		body = inlined(f.t, r)
	} else if body, _ = io.ReadAll(r.Body); len(body) > 1<<20 {
		http.Error(w, "Request payload size exceeds the limit: 1048576 bytes.", http.StatusBadRequest)
		return
	}
	f.bodies[call] = append(f.bodies[call], string(body))
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	q := r.URL.Query()
	switch {
	case call == "GET profile":
		reply(f.profile)
	case call == "POST watch":
		reply(f.watch)
	case call == "POST stop":
		w.WriteHeader(http.StatusNoContent)
	case call == "GET labels":
		reply(map[string]any{"labels": []Label{{ID: "Label_1", Name: "Support"}}})
	case call == "POST drafts":
		reply(map[string]any{"id": "draft1", "message": Reference{ID: "m", ThreadID: "t"}})
	case call == "GET history":
		if f.historyStatus != 0 {
			w.Header().Set("Retry-After", f.retryAfter)
			w.WriteHeader(f.historyStatus)
			return
		}
		if q.Get("labelId") != "Label_1" && q.Get("labelId") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		i := 0
		if tok := q.Get("pageToken"); tok != "" {
			fmt.Sscanf(tok, "p%d", &i)
			i--
		}
		if i >= len(f.history) {
			reply(History{HistoryID: q.Get("startHistoryId")})
			return
		}
		reply(f.history[i])
	case call == "GET messages":
		reply(f.listing)
	case call == "POST messages/send":
		var req struct{ Raw, ThreadID string }
		_ = json.Unmarshal(body, &req)
		e, err := ParseMessage(&Message{Reference: Reference{ID: "sent", ThreadID: req.ThreadID}, Raw: req.Raw})
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.sends = append(f.sends, sentEmail{ThreadID: req.ThreadID, Email: e})
		threadID := req.ThreadID
		if threadID == "" {
			threadID = "new-thread"
		} else {
			f.checkThreading(threadID, e)
		}
		sent := &Message{Reference: Reference{ID: fmt.Sprintf("sent%d", len(f.sends)), ThreadID: threadID, LabelIDs: []string{"SENT"}}, Raw: req.Raw}
		f.messages[sent.ID] = sent
		f.threads[threadID] = append(f.threads[threadID], sent.ID)
		reply(sent.Reference)
	case strings.HasPrefix(path, "messages/") && r.Method == http.MethodGet:
		m, ok := f.messages[strings.TrimPrefix(path, "messages/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if q.Get("format") == "minimal" {
			reply(m.Reference)
			return
		}
		reply(m)
	case strings.HasPrefix(path, "threads/"):
		id := strings.TrimPrefix(path, "threads/")
		ids, ok := f.threads[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		th := Thread{ID: id}
		for _, m := range ids {
			r := Reference{ID: m, ThreadID: id}
			if fields := q.Get("fields"); fields == "" || strings.Contains(fields, "labelIds") {
				r.LabelIDs = f.messages[m].LabelIDs
			}
			th.Messages = append(th.Messages, r)
		}
		reply(th)
	default:
		http.NotFound(w, r)
	}
}

// inlined returns the uploaded email of r as the JSON body of a request that
// sends one inside it.
func inlined(t *testing.T, r *http.Request) []byte {
	metadata, email := readUpload(t, r)
	body := map[string]any{}
	if err := json.Unmarshal([]byte(metadata), &body); err != nil {
		t.Error(err)
	}
	body["raw"] = base64.RawURLEncoding.EncodeToString([]byte(email))
	out, _ := json.Marshal(body)
	return out
}

// checkThreading fails the test for a reply that Gmail would not put in the
// thread: its subject and references must be those of an email there.
func (f *fakeGmail) checkThreading(threadID string, e *Email) {
	for _, id := range f.threads[threadID] {
		in, err := ParseMessage(f.messages[id])
		if err == nil && in.MessageID != "" && strings.Contains(e.References, in.MessageID) && in.Subject == e.Subject {
			return
		}
	}
	f.t.Errorf("an email %q with references %q does not belong in thread %s", e.Subject, e.References, threadID)
}

func (f *fakeGmail) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

func (f *fakeGmail) bodiesTo(call string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.bodies[call])
}

func (f *fakeGmail) sent() []sentEmail {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sends)
}

// fetched reports whether a message's MIME source was read.
func (f *fakeGmail) fetched(id string) bool {
	want := "GET messages/" + id + "?" + url.Values{"format": {"raw"}}.Encode()
	return slices.Contains(f.calls(), want)
}
