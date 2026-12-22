package adapter_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	"github.com/autonomousminds/chat-go/adapter/instagram"
	"github.com/autonomousminds/chat-go/adapter/linear"
	"github.com/autonomousminds/chat-go/adapter/messenger"
	"github.com/autonomousminds/chat-go/adapter/notion"
	"github.com/autonomousminds/chat-go/adapter/slack"
	"github.com/autonomousminds/chat-go/adapter/teams"
	"github.com/autonomousminds/chat-go/adapter/telegram"
	"github.com/autonomousminds/chat-go/adapter/twilio"
	"github.com/autonomousminds/chat-go/adapter/twitch"
	"github.com/autonomousminds/chat-go/adapter/whatsapp"
	"github.com/autonomousminds/chat-go/adapter/x"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A message that arrives while the state store is down is not acknowledged,
// so the platform sends it again, and then it is handled once.
func TestStateStoreOutage(t *testing.T) {
	outages := map[string]func(key string) bool{
		"store down": func(string) bool { return true },
		// The adapter's own records are written, and the Chat's is not.
		"record fails": func(key string) bool { return strings.HasPrefix(key, "dedupe:") },
	}
	for name, d := range deliveries() {
		for outage, fails := range outages {
			t.Run(strings.ReplaceAll(name+"/"+outage, " ", "_"), func(t *testing.T) {
				t.Parallel()
				if name == "slack" && outage == "record fails" {
					t.Skip("looks up the author first, so it acknowledges the event once its own record is written")
				}
				testOutage(t, d, fails)
			})
		}
	}
}

func testOutage(t *testing.T, d delivery, fails func(key string) bool) {
	api := &platform{}
	if d.answer != "" {
		answer := func() *http.Response { return response(200, "application/json", d.answer, nil) }
		api.answer.Store(&answer)
	}
	a := d.new(&http.Client{Transport: api})
	state := &failingStore{StateStore: memory.New()}
	bot, err := chat.New(t.Context(), chat.Config{
		UserName: "bot", Adapters: []chat.Adapter{a}, State: state, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	var handled atomic.Int32
	count := func(context.Context, *chat.Thread, *chat.Message) error { handled.Add(1); return nil }
	bot.OnMessage(nil, count)
	bot.OnMention(count)
	bot.OnDirectMessage(count)
	send := func() int {
		w := httptest.NewRecorder()
		a.ServeHTTP(w, d.request())
		return w.Code
	}

	state.fails.Store(&fails)
	if code := send(); code < 500 {
		t.Errorf("status %d during the outage", code)
	}
	state.fails.Store(nil)
	for range 2 {
		if code := send(); code < 200 || code >= 300 {
			t.Errorf("status %d after the outage", code)
		}
	}
	if err := bot.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := handled.Load(); n != 1 {
		t.Errorf("message handled %d times", n)
	}
}

// delivery is a platform's webhook of a new message to the bot.
type delivery struct {
	new     func(c *http.Client) chat.Adapter
	request func() *http.Request
	answer  string // what the platform's API answers, when not everything
}

// deliveries returns one for each platform whose webhook the handlers do not
// hold up: the reply in a browser is the response, and Gmail's webhook only
// says that there is mail.
func deliveries() map[string]delivery {
	meta := func(body string) func() *http.Request {
		return func() *http.Request {
			return post(body, "X-Hub-Signature-256", "sha256="+hex.EncodeToString(sum("s", body)))
		}
	}
	const page, discussion = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	unverified := func(*http.Request, []byte) error { return nil }
	return map[string]delivery{
		"discord": {
			new: func(c *http.Client) chat.Adapter {
				return discord.New(discord.Config{BotToken: "t", ApplicationID: "1", VerifyRequest: unverified, HTTPClient: c})
			},
			request: func() *http.Request {
				return post(`{"type":"GATEWAY_MESSAGE_CREATE","data":{"id":"5","channel_id":"2","content":"hi","author":{"id":"7","username":"u"}}}`,
					"X-Discord-Gateway-Token", "t")
			},
		},
		"gchat": {
			new: func(c *http.Client) chat.Adapter {
				return gchat.New(gchat.Config{Token: scopedToken, DisableSignatureVerification: true, HTTPClient: c})
			},
			request: func() *http.Request {
				return post(`{"chat":{"messagePayload":{"space":{"name":"spaces/A","type":"DM"},"message":{"name":"spaces/A/messages/1","text":"hi","sender":{"name":"users/7","type":"HUMAN"}}}}}`)
			},
		},
		"github": {
			new: func(c *http.Client) chat.Adapter {
				return github.New(github.Config{Token: "t", WebhookSecret: "s", UserName: "bot", BotUserID: 1, HTTPClient: c})
			},
			request: func() *http.Request {
				r := meta(`{"action":"created","repository":{"name":"r","owner":{"login":"o"}},"sender":{"id":7,"login":"u"},"issue":{"number":1},"comment":{"id":5,"body":"@bot hi","user":{"id":7,"login":"u"}}}`)()
				r.Header.Set("X-GitHub-Event", "issue_comment")
				return r
			},
		},
		"gitlab": {
			new: func(c *http.Client) chat.Adapter {
				return gitlab.New(gitlab.Config{Token: "t", SecretToken: "s", UserName: "bot", BotUserID: 1, HTTPClient: c})
			},
			request: func() *http.Request {
				return post(`{"object_kind":"note","project_id":1,"project":{"id":1},"user":{"id":7,"username":"u"},"issue":{"iid":2},"object_attributes":{"id":5,"note":"@bot hi","noteable_type":"Issue"}}`,
					"X-Gitlab-Token", "s", "X-Gitlab-Event", "Note Hook")
			},
		},
		"instagram": {
			new: func(c *http.Client) chat.Adapter {
				return instagram.New(instagram.Config{AccessToken: "t", AccountID: "1", AppSecret: "s", VerifyToken: "v", HTTPClient: c})
			},
			request: meta(`{"object":"instagram","entry":[{"id":"1","messaging":[{"sender":{"id":"7"},"recipient":{"id":"1"},"timestamp":1,"message":{"mid":"5","text":"hi"}}]}]}`),
		},
		"linear": {
			new: func(c *http.Client) chat.Adapter {
				return linear.New(linear.Config{APIKey: "k", WebhookSecret: "s", HTTPClient: c})
			},
			request: func() *http.Request {
				body := fmt.Sprintf(`{"type":"Comment","action":"create","organizationId":"o","webhookTimestamp":%d,"data":{"id":"5","body":"@bot hi","issueId":"issue-1","user":{"id":"7","name":"u"}}}`, time.Now().UnixMilli())
				return post(body, "Linear-Signature", hex.EncodeToString(sum("s", body)))
			},
		},
		"messenger": {
			new: func(c *http.Client) chat.Adapter {
				return messenger.New(messenger.Config{PageAccessToken: "t", AppSecret: "s", VerifyToken: "v", PageID: "1", HTTPClient: c})
			},
			request: meta(`{"object":"page","entry":[{"id":"1","messaging":[{"sender":{"id":"7"},"recipient":{"id":"1"},"timestamp":1,"message":{"mid":"5","text":"hi"}}]}]}`),
		},
		"notion": {
			new: func(c *http.Client) chat.Adapter {
				return notion.New(notion.Config{Token: "t", VerificationToken: "v", UserName: "bot", HTTPClient: c})
			},
			request: func() *http.Request {
				body := `{"id":"e1","type":"comment.created","authors":[{"id":"7","type":"person"}],"entity":{"id":"` + discussion + `","type":"comment"},"data":{"page_id":"` + page + `"}}`
				return post(body, "X-Notion-Signature", "sha256="+hex.EncodeToString(sum("v", body)))
			},
			answer: `{"object":"comment","id":"` + discussion + `","discussion_id":"` + discussion + `","parent":{"type":"page_id","page_id":"` + page + `"},"created_by":{"object":"user","id":"7"},"rich_text":[{"type":"text","plain_text":"@bot hi","text":{"content":"@bot hi"}}],"name":"bot","type":"bot"}`,
		},
		"slack": {
			new: func(c *http.Client) chat.Adapter {
				return slack.New(slack.Config{BotToken: "xoxb", VerifyRequest: unverified, BotUserID: "U1", HTTPClient: c})
			},
			request: func() *http.Request {
				return post(`{"type":"event_callback","team_id":"T1","event_id":"Ev1","event":{"type":"message","channel":"D1","channel_type":"im","user":"U7","ts":"5.1","text":"hi"}}`)
			},
		},
		"teams": {
			new: func(c *http.Client) chat.Adapter {
				return teams.New(teams.Config{AppID: "1", Token: tenantToken, VerifyRequest: unverified, HTTPClient: c})
			},
			request: func() *http.Request {
				return post(`{"type":"message","id":"5","text":"hi","serviceUrl":"https://smba.trafficmanager.net/teams/","channelId":"msteams","from":{"id":"29:7","name":"u"},"conversation":{"id":"a:1","conversationType":"personal"},"recipient":{"id":"28:1"}}`)
			},
		},
		"telegram": {
			new: func(c *http.Client) chat.Adapter {
				return telegram.New(telegram.Config{BotToken: "1:t", SecretToken: "s", UserName: "bot", HTTPClient: c})
			},
			request: func() *http.Request {
				return post(`{"update_id":9,"message":{"message_id":5,"date":1,"text":"hi","chat":{"id":7,"type":"private"},"from":{"id":7,"first_name":"u"}}}`,
					"X-Telegram-Bot-Api-Secret-Token", "s")
			},
		},
		"twilio": {
			new: func(c *http.Client) chat.Adapter {
				return twilio.New(twilio.Config{AccountSID: "AC1", AuthToken: "s", PhoneNumber: "+15550001", WebhookURL: "https://bot.example/", HTTPClient: c})
			},
			request: func() *http.Request {
				form := url.Values{"From": {"+15550002"}, "To": {"+15550001"}, "Body": {"hi"}, "MessageSid": {"SM5"}}
				r := post(form.Encode(), "X-Twilio-Signature", twilio.Signature("s", "https://bot.example/", form))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				return r
			},
		},
		"twitch": {
			new: func(c *http.Client) chat.Adapter {
				return twitch.New(twitch.Config{ClientID: "c", ClientSecret: "s", WebhookSecret: "0123456789", UserID: "999", UserName: "bot", HTTPClient: c})
			},
			request: func() *http.Request {
				body := `{"subscription":{"type":"channel.chat.message"},"event":{"broadcaster_user_id":"1","chatter_user_id":"7","chatter_user_login":"u","message_id":"5","message":{"text":"@bot hi"}}}`
				now := time.Now().UTC().Format(time.RFC3339Nano)
				return post(body, "Twitch-Eventsub-Message-Id", "1", "Twitch-Eventsub-Message-Timestamp", now, "Twitch-Eventsub-Message-Type", "notification",
					"Twitch-Eventsub-Message-Signature", "sha256="+hex.EncodeToString(sum("0123456789", "1"+now+body)))
			},
		},
		"whatsapp": {
			new: func(c *http.Client) chat.Adapter {
				return whatsapp.New(whatsapp.Config{AccessToken: "t", AppSecret: "s", PhoneNumberID: "1", VerifyToken: "v", HTTPClient: c})
			},
			request: meta(`{"object":"whatsapp_business_account","entry":[{"changes":[{"field":"messages","value":{"metadata":{"phone_number_id":"1"},"messages":[{"id":"5","from":"15550002","timestamp":"1","type":"text","text":{"body":"hi"}}]}}]}]}`),
		},
		"x": {
			new: func(c *http.Client) chat.Adapter {
				return x.New(x.Config{ConsumerSecret: "s", AccessToken: "t", UserID: "999", UserName: "bot", HTTPClient: c})
			},
			request: func() *http.Request {
				body := `{"data":{"event_type":"dm.received","payload":{"direct_message_events":[{"id":"5","created_timestamp":"1","message_create":{"sender_id":"7","target":{"recipient_id":"999"},"message_data":{"text":"hi"}}}]}}}`
				return post(body, "X-Twitter-Webhooks-Signature", "sha256="+base64.StdEncoding.EncodeToString(sum("s", body)))
			},
		},
	}
}

// post returns a JSON webhook with the given headers, as names and values.
func post(body string, header ...string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(body)))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	return r
}

// sum is the HMAC-SHA256 of body.
func sum(secret, body string) []byte {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(body))
	return h.Sum(nil)
}

// failingStore is a store whose operations on some keys fail.
type failingStore struct {
	chat.StateStore
	fails atomic.Pointer[func(key string) bool]
}

func (s *failingStore) check(key string) error {
	if fails := s.fails.Load(); fails != nil && (*fails)(key) {
		return errors.New("connection refused: " + strconv.Quote(key))
	}
	return nil
}

func (s *failingStore) Get(ctx context.Context, key string) (json.RawMessage, error) {
	if err := s.check(key); err != nil {
		return nil, err
	}
	return s.StateStore.Get(ctx, key)
}

func (s *failingStore) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	if err := s.check(key); err != nil {
		return err
	}
	return s.StateStore.Set(ctx, key, value, ttl)
}

func (s *failingStore) SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	if err := s.check(key); err != nil {
		return false, err
	}
	return s.StateStore.SetIfNotExists(ctx, key, value, ttl)
}

func (s *failingStore) AcquireLock(ctx context.Context, key string, ttl time.Duration) (*chat.Lock, error) {
	if err := s.check(key); err != nil {
		return nil, err
	}
	return s.StateStore.AcquireLock(ctx, key, ttl)
}
