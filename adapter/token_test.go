package adapter_test

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/gchat"
	"github.com/autonomousminds/chat-go/adapter/github"
	"github.com/autonomousminds/chat-go/adapter/gmail"
	"github.com/autonomousminds/chat-go/adapter/linear"
	"github.com/autonomousminds/chat-go/adapter/outlook"
	"github.com/autonomousminds/chat-go/adapter/teams"
	"github.com/autonomousminds/chat-go/adapter/twitch"
	"github.com/autonomousminds/chat-go/adapter/x"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A message is not lost because the request for the access token that sending it
// needs failed once.
func TestOneFailedTokenRequestLosesNoMessage(t *testing.T) {
	key := privateKey(t)
	account, err := json.Marshal(map[string]string{
		"type": "service_account", "client_email": "bot@p.iam.gserviceaccount.com", "private_key": key, "private_key_id": "k",
	})
	if err != nil {
		t.Fatal(err)
	}
	teamsThread := teams.ThreadID{ConversationID: "19:a@thread.v2", ServiceURL: "https://smba.trafficmanager.net/teams/"}.String()
	senders := map[string]struct {
		thread string
		new    func(c *http.Client) chat.Adapter
	}{
		"gchat": {"gchat:spaces/A", func(c *http.Client) chat.Adapter {
			return gchat.New(gchat.Config{Credentials: account, ProjectNumber: "1", HTTPClient: c})
		}},
		"github": {"github:o/r:1", func(c *http.Client) chat.Adapter {
			return github.New(github.Config{AppID: "1", PrivateKey: key, InstallationID: 1, WebhookSecret: "s", UserName: "bot", BotUserID: 1, HTTPClient: c})
		}},
		"gmail": {"gmail:Ym90QGV4YW1wbGUuY29t:18c", func(c *http.Client) chat.Adapter {
			token := gmail.RefreshTokenSource(gmail.OAuthConfig{ClientID: "c", ClientSecret: "s", RefreshToken: "r", HTTP: c})
			return gmail.New(gmail.Config{Mailbox: "bot@example.com", LabelID: "L", Token: token, PubSubAudience: "a", PubSubServiceAccountEmail: "s@example.com", Subscription: "projects/p/subscriptions/s", HTTPClient: c})
		}},
		"linear": {"linear:issue-1", func(c *http.Client) chat.Adapter {
			return linear.New(linear.Config{ClientCredentials: &linear.ClientCredentials{ClientID: "c", ClientSecret: "s"}, WebhookSecret: "s", HTTPClient: c})
		}},
		"outlook": {"outlook:Ym90QGV4YW1wbGUuY29t:c1", func(c *http.Client) chat.Adapter {
			return outlook.New(outlook.Config{Mailbox: "bot@example.com", TenantID: "t", ClientID: "c", ClientSecret: "s", HTTPClient: c})
		}},
		"teams": {teamsThread, func(c *http.Client) chat.Adapter {
			return teams.New(teams.Config{AppID: "1", AppPassword: "s", HTTPClient: c})
		}},
		"twitch": {"twitch:999", func(c *http.Client) chat.Adapter {
			return twitch.New(twitch.Config{ClientID: "c", ClientSecret: "s", WebhookSecret: "long enough", UserID: "999", UserName: "bot", HTTPClient: c})
		}},
		"x": {"x:dm:111", func(c *http.Client) chat.Adapter {
			return x.New(x.Config{ConsumerSecret: "s", ClientID: "c", ClientSecret: "s", RefreshToken: "r", UserID: "999", UserName: "bot", HTTPClient: c})
		}},
	}
	for name, s := range senders {
		for how, status := range map[string]int{"no connection": 0, "unavailable": http.StatusServiceUnavailable, "too many requests": http.StatusTooManyRequests} {
			t.Run(name+"/"+how, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tokens := &firstTokenFails{status: status, next: &platform{}}
					adapter := s.new(&http.Client{Transport: tokens})
					bot, err := chat.New(t.Context(), chat.Config{UserName: "bot", Adapters: []chat.Adapter{adapter}, State: memory.New(), Logger: slog.New(slog.DiscardHandler)})
					if err != nil {
						t.Fatal(err)
					}
					// The fake's answers are not each platform's own, so only what
					// is asked of it counts.
					_, err = adapter.PostMessage(t.Context(), s.thread, chat.Text("hi"))
					if tokens.requests < 2 || tokens.calls == 0 {
						t.Errorf("%d token requests and %d calls with a token: %v", tokens.requests, tokens.calls, err)
					}
					if err := bot.Shutdown(t.Context()); err != nil {
						t.Error(err)
					}
				})
			})
		}
	}
}

// firstTokenFails fails the first request for an access token, with a status or
// without an answer, and leaves the others to next.
type firstTokenFails struct {
	status   int
	next     http.RoundTripper
	requests int // for a token
	calls    int // that need one
}

func (f *firstTokenFails) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "token") && !strings.HasSuffix(r.URL.Path, "access_tokens") {
		f.calls++
		return f.next.RoundTrip(r)
	}
	if f.requests++; f.requests > 1 {
		return f.next.RoundTrip(r)
	}
	if f.status == 0 {
		return nil, errors.New("connection refused")
	}
	return &http.Response{StatusCode: f.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("busy")), Request: r}, nil
}
