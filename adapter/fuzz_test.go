package adapter_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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
	"github.com/autonomousminds/chat-go/state/memory"
)

// FuzzWebhook sends each adapter webhooks that carry a valid signature. No
// body, however odd, may make the adapter or the Chat panic, and an event is
// always for a thread of its own adapter.
func FuzzWebhook(f *testing.F) {
	receivers := map[string]*receiver{}
	for name, r := range signedReceivers() {
		r.start(f)
		receivers[name] = r
		for event, bodies := range r.seeds {
			for _, body := range append(bodies, "null") {
				f.Add(name, event, body)
			}
		}
	}
	f.Fuzz(func(t *testing.T, name, event, body string) {
		r := receivers[name]
		if r == nil {
			t.Skip("not an adapter")
		}
		r.t = t
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		if r.sign != nil {
			r.sign(req.Header, event, []byte(body))
		}
		r.adapter.ServeHTTP(httptest.NewRecorder(), req)
	})
}

// FuzzThreadID checks that no thread ID makes an adapter panic, and that one
// thread's channel is a channel of its own.
func FuzzThreadID(f *testing.F) {
	receivers := signedReceivers()
	for name, r := range receivers {
		for _, id := range append(r.threads, name+":", name+":a:b:c", "other:1") {
			f.Add(name, id)
		}
	}
	f.Fuzz(func(t *testing.T, name, id string) {
		r := receivers[name]
		if r == nil {
			t.Skip("not an adapter")
		}
		channel, err := r.adapter.ChannelID(id)
		if err != nil {
			return
		}
		if channel == "" {
			t.Errorf("ChannelID(%q) = \"\"", id)
		}
		if again, _ := r.adapter.ChannelID(id); again != channel {
			t.Errorf("ChannelID(%q) = %q, then %q", id, channel, again)
		}
		if dm, ok := r.adapter.(chat.DMChecker); ok {
			dm.IsDM(id)
		}
	})
}

// BenchmarkWebhook is a signed webhook with a new message, up to the end of
// a handler that does nothing.
func BenchmarkWebhook(b *testing.B) {
	receivers := signedReceivers()
	for _, name := range []string{"discord", "gchat", "github", "slack", "teams", "telegram", "whatsapp"} {
		r := receivers[name]
		r.t = b
		r.start(b)
		event := slices.Sorted(maps.Keys(r.seeds))[0]
		body := []byte(r.seeds[event][0])
		if name == "discord" {
			body = []byte(r.seeds[event][1]) // the first is a ping
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				if r.sign != nil {
					r.sign(req.Header, event, body)
				}
				w := httptest.NewRecorder()
				r.adapter.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					b.Fatalf("status %d: %s", w.Code, w.Body)
				}
			}
		})
	}
}

// receiver is a bot on one adapter whose webhooks a test can sign.
type receiver struct {
	adapter chat.Adapter
	sign    func(h http.Header, event string, body []byte) // nil when verification is off
	seeds   map[string][]string                            // webhook bodies, by event header
	threads []string

	t testing.TB // the running test
}

// start connects r's adapter to a Chat that runs its handlers before the
// webhook returns.
func (r *receiver) start(f testing.TB) {
	check := func(threadID string) {
		if !strings.HasPrefix(threadID, r.adapter.Name()+":") {
			r.t.Errorf("an event for the thread %q", threadID)
		}
	}
	c, err := chat.New(f.Context(), chat.Config{
		UserName: "bot",
		Adapters: []chat.Adapter{r.adapter},
		State:    memory.New(),
		Logger:   slog.New(slog.DiscardHandler),
		Go:       func(task func()) { task() },
		OnError: func(_ context.Context, err error) {
			if p, ok := errors.AsType[*chat.PanicError](err); ok {
				r.t.Errorf("%v\n%s", p, p.Stack)
			}
		},
	})
	if err != nil {
		f.Fatal(err)
	}
	onMessage := func(_ context.Context, th *chat.Thread, m *chat.Message) error {
		check(th.ID())
		_ = m.Markdown()
		return nil
	}
	c.OnMessage(nil, onMessage)
	c.OnMention(onMessage)
	c.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error { check(e.ThreadID); return nil })
	c.OnAction("", func(_ context.Context, e *chat.ActionEvent) error { check(e.ThreadID); return nil })
	c.OnMessageUpdated(func(_ context.Context, th *chat.Thread, _, _ *chat.Message) error { check(th.ID()); return nil })
	c.OnSlashCommand("", func(_ context.Context, e *chat.SlashCommandEvent) error { check(e.Channel.ID()); return nil })
	c.OnMessageDeleted(func(_ context.Context, e *chat.MessageDeletedEvent) error { check(e.ThreadID); return nil })
}

func signedReceivers() map[string]*receiver {
	c := &http.Client{Transport: &platform{}}
	accept := func(*http.Request, []byte) error { return nil }
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		panic(err)
	}
	return map[string]*receiver{
		"discord": {
			adapter: discord.New(discord.Config{BotToken: "t", ApplicationID: "1", PublicKey: hex.EncodeToString(public), HTTPClient: c}),
			sign: func(h http.Header, event string, body []byte) {
				if event == "forwarded" { // by a process that holds the Gateway connection
					h.Set("X-Discord-Gateway-Token", "t")
					return
				}
				h.Set("X-Signature-Timestamp", "1")
				h.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(private, append([]byte("1"), body...))))
			},
			seeds: map[string][]string{"": {
				`{"type":1}`,
				`{"type":2,"id":"1","token":"t","application_id":"1","channel_id":"2","guild_id":"3","member":{"user":{"id":"4","username":"ann"}},"data":{"name":"ask","options":[{"name":"q","type":3,"value":"hi"}]}}`,
				`{"type":3,"id":"1","token":"t","channel_id":"2","message":{"id":"5"},"user":{"id":"4"},"data":{"component_type":3,"custom_id":"pick\nv","values":["a"]}}`,
			}, "forwarded": {
				`{"type":"GATEWAY_MESSAGE_CREATE","data":{"id":"5","channel_id":"2","content":"hi","author":{"id":"4","username":"ann"}}}`,
			}},
			threads: []string{"discord:1:2", "discord:1:2:3", "discord:@me:2"},
		},
		"gchat": {
			adapter: gchat.New(gchat.Config{Token: scopedToken, DisableSignatureVerification: true, HTTPClient: c}),
			seeds: map[string][]string{"": {
				`{"chat":{"user":{"name":"users/1"},"messagePayload":{"space":{"name":"spaces/A","type":"ROOM"},"message":{"name":"spaces/A/messages/B","text":"hi","sender":{"name":"users/1","displayName":"Ann"},"thread":{"name":"spaces/A/threads/C"},"createTime":"2026-01-02T03:04:05Z"}}}}`,
				`{"type":"CARD_CLICKED","space":{"name":"spaces/A"},"message":{"name":"spaces/A/messages/B"},"user":{"name":"users/1"},"action":{"actionMethodName":"ok","parameters":[{"key":"actionId","value":"ok"}]}}`,
				`{"message":{"data":"eyJtZXNzYWdlIjp7Im5hbWUiOiJzcGFjZXMvQS9tZXNzYWdlcy9CIiwidGV4dCI6ImhpIiwic2VuZGVyIjp7Im5hbWUiOiJ1c2Vycy8xIiwidHlwZSI6IkhVTUFOIn0sInNwYWNlIjp7Im5hbWUiOiJzcGFjZXMvQSJ9LCJ0aHJlYWQiOnsibmFtZSI6InNwYWNlcy9BL3RocmVhZHMvQyJ9LCJjcmVhdGVUaW1lIjoiMjAyNi0wMS0wMlQwMzowNDowNVoifX0=","messageId":"1","attributes":{"ce-type":"google.workspace.chat.message.v1.created"}},"subscription":"projects/p/subscriptions/s"}`,
			}},
			threads: []string{"gchat:spaces/A", "gchat:spaces/A:c3BhY2VzL0EvdGhyZWFkcy9D"},
		},
		"github": {
			adapter: github.New(github.Config{Token: "t", WebhookSecret: "s", UserName: "bot", BotUserID: 1, HTTPClient: c}),
			sign: func(h http.Header, event string, body []byte) {
				h.Set("X-GitHub-Event", event)
				h.Set("X-Hub-Signature-256", "sha256="+hexMAC("s", body))
			},
			seeds: map[string][]string{"issue_comment": {
				`{"action":"created","issue":{"number":1,"title":"Bug"},"comment":{"id":2,"body":"hi @bot","user":{"id":3,"login":"ann","type":"User"},"created_at":"2026-01-02T03:04:05Z"},"repository":{"name":"r","full_name":"o/r","owner":{"login":"o"}},"sender":{"id":3,"login":"ann"}}`,
			}, "pull_request_review_comment": {
				`{"action":"created","pull_request":{"number":1},"comment":{"id":2,"in_reply_to_id":1,"body":"hi","path":"a.go","user":{"id":3,"login":"ann"}},"repository":{"name":"r","owner":{"login":"o"}}}`,
			}},
			threads: []string{"github:o/r:1", "github:o/r:1:rc:2", "github:o/r:issue:1"},
		},
		"gitlab": {
			adapter: gitlab.New(gitlab.Config{Token: "t", SecretToken: "s", UserName: "bot", BotUserID: 1, HTTPClient: c}),
			sign: func(h http.Header, event string, _ []byte) {
				h.Set("X-Gitlab-Event", event)
				h.Set("X-Gitlab-Token", "s")
			},
			seeds: map[string][]string{"Note Hook": {
				`{"object_kind":"note","user":{"id":3,"username":"ann"},"project_id":42,"project":{"id":42,"path_with_namespace":"o/r"},"object_attributes":{"id":2,"note":"hi @bot","noteable_type":"Issue","discussion_id":"d","action":"create","created_at":"2026-01-02 03:04:05 UTC"},"issue":{"iid":1}}`,
			}},
			threads: []string{"gitlab:1:issue:2", "gitlab:1:merge_request:2:d"},
		},
		"gmail": {
			adapter: gmail.New(gmail.Config{Mailbox: "bot@example.com", LabelID: "L", Token: gmail.StaticToken("t"), VerifyRequest: accept, Subscription: "projects/proj/subscriptions/sub", HTTPClient: c}),
			seeds: map[string][]string{"": {
				`{"subscription":"projects/proj/subscriptions/sub","message":{"messageId":"9","data":"` + base64.StdEncoding.EncodeToString([]byte(`{"emailAddress":"bot@example.com","historyId":2}`)) + `"}}`,
			}},
			threads: []string{"gmail:Ym90QGV4YW1wbGUuY29t:18c"},
		},
		"outlook": {
			adapter: outlook.New(outlook.Config{Mailbox: "bot@example.com", ClientState: "s", Token: func(context.Context) (string, error) { return "t", nil }, HTTPClient: c}),
			seeds: map[string][]string{"": {
				`{"value":[{"subscriptionId":"1","clientState":"s","changeType":"created","resource":"Users/1/Messages/2","resourceData":{"id":"2"}}]}`,
			}},
			threads: []string{"outlook:Ym90QGV4YW1wbGUuY29t:c1", "outlook:Ym90QGV4YW1wbGUuY29t:dm:YW5uQGV4YW1wbGUuY29t"},
		},
		"instagram": {
			adapter: instagram.New(instagram.Config{AccessToken: "t", AccountID: "1", AppSecret: "s", VerifyToken: "v", HTTPClient: c}),
			sign:    signMeta,
			seeds: map[string][]string{"": {
				`{"object":"instagram","entry":[{"id":"1","time":1,"messaging":[{"sender":{"id":"2"},"recipient":{"id":"1"},"timestamp":1,"message":{"mid":"m","text":"hi","attachments":[{"type":"image","payload":{"url":"https://example.com/a.png"}}]}}]}]}`,
				`{"object":"instagram","entry":[{"id":"1","messaging":[{"sender":{"id":"2"},"recipient":{"id":"1"},"reaction":{"mid":"m","action":"react","emoji":"❤"}}]}]}`,
			}},
			threads: []string{"instagram:1:2"},
		},
		"linear": {
			adapter: linear.New(linear.Config{APIKey: "k", VerifyWebhook: accept, HTTPClient: c}),
			seeds: map[string][]string{"": {
				`{"type":"Comment","action":"create","organizationId":"o","webhookTimestamp":1,"actor":{"id":"u","name":"Ann","type":"user"},"data":{"id":"c","body":"hi","issueId":"i","userId":"u","user":{"id":"u","name":"Ann","url":"https://linear.app/o/profiles/ann"},"createdAt":"2026-01-02T03:04:05Z"}}`,
				`{"type":"Reaction","action":"create","organizationId":"o","actor":{"id":"u"},"data":{"id":"r","emoji":"thumbsup","commentId":"c","comment":{"id":"c","issueId":"i"},"userId":"u"}}`,
				`{"type":"AgentSessionEvent","action":"created","organizationId":"o","agentSession":{"id":"s","issueId":"i","comment":{"id":"c","body":"hi"}}}`,
			}},
			threads: []string{"linear:i", "linear:i:c:c1", "linear:i:s:s1", "linear:i:c:c1:s:s1"},
		},
		"messenger": {
			adapter: messenger.New(messenger.Config{PageAccessToken: "t", AppSecret: "s", VerifyToken: "v", PageID: "1", HTTPClient: c}),
			sign:    signMeta,
			seeds: map[string][]string{"": {
				`{"object":"page","entry":[{"id":"1","time":1,"messaging":[{"sender":{"id":"2"},"recipient":{"id":"1"},"timestamp":1,"message":{"mid":"m","text":"hi","quick_reply":{"payload":"p"}}}]}]}`,
				`{"object":"page","entry":[{"id":"1","messaging":[{"sender":{"id":"2"},"recipient":{"id":"1"},"postback":{"mid":"m","title":"Go","payload":"chat:{\"a\":\"go\"}"}}]}]}`,
			}},
			threads: []string{"messenger:1"},
		},
		"notion": {
			adapter: notion.New(notion.Config{Token: "t", VerificationToken: "v", UserName: "bot", HTTPClient: c}),
			sign: func(h http.Header, _ string, body []byte) {
				h.Set("X-Notion-Signature", "sha256="+hexMAC("v", body))
			},
			seeds: map[string][]string{"": {
				`{"id":"e","type":"comment.created","timestamp":"2026-01-02T03:04:05Z","workspace_id":"w","authors":[{"id":"u","type":"person"}],"entity":{"id":"22222222-2222-2222-2222-222222222222","type":"comment"},"data":{"page_id":"11111111-1111-1111-1111-111111111111","parent":{"id":"11111111-1111-1111-1111-111111111111","type":"page"}}}`,
			}},
			threads: []string{"notion:11111111-1111-1111-1111-111111111111:22222222-2222-2222-2222-222222222222"},
		},
		"slack": {
			adapter: slack.New(slack.Config{BotToken: "xoxb", VerifyRequest: accept, BotUserID: "U1", HTTPClient: c}),
			seeds: map[string][]string{"": {
				`{"type":"event_callback","team_id":"T1","event_id":"E1","event":{"type":"message","user":"U2","text":"hi <@U1>","channel":"C1","ts":"1.2","blocks":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"hi","style":{"bold":true}}]}]}]}}`,
				`{"type":"event_callback","team_id":"T1","event":{"type":"reaction_added","user":"U2","reaction":"tada","item":{"type":"message","channel":"C1","ts":"1.2"},"event_ts":"1.3"}}`,
				`{"type":"event_callback","team_id":"T1","event":{"type":"message","subtype":"message_changed","channel":"C1","message":{"user":"U2","text":"new","ts":"1.2"},"previous_message":{"user":"U2","text":"old","ts":"1.2"}}}`,
				`{"type":"event_callback","team_id":"T1","event":{"type":"message","subtype":"message_deleted","channel":"C1","deleted_ts":"1.2","previous_message":{"user":"U2","ts":"1.2"}}}`,
			}},
			threads: []string{"slack:C1:1.2", "slack:C1:", "slack:C1"},
		},
		"teams": {
			adapter: teams.New(teams.Config{AppID: "1", Token: tenantToken, VerifyRequest: accept, HTTPClient: c}),
			seeds: map[string][]string{"": {
				`{"type":"message","id":"1","timestamp":"2026-01-02T03:04:05Z","serviceUrl":"https://smba.trafficmanager.net/teams/","channelId":"msteams","from":{"id":"29:u","name":"Ann"},"recipient":{"id":"28:1","name":"bot"},"conversation":{"id":"19:a@thread.v2","conversationType":"groupChat","tenantId":"t"},"text":"<at>bot</at> hi","entities":[{"type":"mention","text":"<at>bot</at>","mentioned":{"id":"28:1"}}]}`,
				`{"type":"messageReaction","serviceUrl":"https://smba.trafficmanager.net/teams/","from":{"id":"29:u"},"conversation":{"id":"19:a@thread.v2"},"replyToId":"1","reactionsAdded":[{"type":"like"}]}`,
				`{"type":"invoke","name":"adaptiveCard/action","serviceUrl":"https://smba.trafficmanager.net/teams/","from":{"id":"29:u"},"conversation":{"id":"a:1"},"value":{"action":{"type":"Action.Execute","data":{"actionId":"ok"}}}}`,
			}},
			threads: []string{teams.ThreadID{ConversationID: "19:a@thread.v2", ServiceURL: "https://smba.trafficmanager.net/teams/"}.String()},
		},
		"telegram": {
			adapter: telegram.New(telegram.Config{BotToken: "1:t", SecretToken: "s", UserName: "bot", HTTPClient: c}),
			sign: func(h http.Header, _ string, _ []byte) {
				h.Set("X-Telegram-Bot-Api-Secret-Token", "s")
			},
			seeds: map[string][]string{"": {
				`{"update_id":1,"message":{"message_id":2,"date":1,"chat":{"id":-100,"type":"supergroup","title":"Ops"},"from":{"id":5,"first_name":"Ann"},"text":"hi 👋 @bot","entities":[{"type":"mention","offset":6,"length":4},{"type":"bold","offset":0,"length":2}]}}`,
				`{"update_id":2,"message_reaction":{"chat":{"id":1,"type":"private"},"message_id":2,"user":{"id":5,"first_name":"Ann"},"date":1,"old_reaction":[],"new_reaction":[{"type":"emoji","emoji":"👍"}]}}`,
				`{"update_id":3,"callback_query":{"id":"q","from":{"id":5,"first_name":"Ann"},"message":{"message_id":2,"date":1,"chat":{"id":1,"type":"private"}},"data":"chat:{\"a\":\"ok\"}"}}`,
			}},
			threads: []string{"telegram:1", "telegram:-100:7"},
		},
		"twilio": {
			adapter: twilio.New(twilio.Config{AccountSID: "AC1", AuthToken: "s", PhoneNumber: "+15550001", VerifyRequest: accept, HTTPClient: c}),
			seeds: map[string][]string{"": {
				"MessageSid=SM1&From=%2B15550002&To=%2B15550001&Body=hi+there&NumMedia=1&MediaUrl0=https%3A%2F%2Fapi.twilio.com%2Fm&MediaContentType0=image%2Fpng",
				"MessageSid=SM2&From=whatsapp%3A%2B15550002&To=whatsapp%3A%2B15550001&ButtonPayload=ok&ButtonText=OK",
			}},
			threads: []string{"twilio:+15550001:+15550002", "twilio:whatsapp:+15550001:whatsapp:+15550002"},
		},
		"twitch": {
			adapter: twitch.New(twitch.Config{ClientID: "c", ClientSecret: "s", WebhookSecret: "0123456789", UserID: "999", UserName: "bot", HTTPClient: c}),
			sign: func(h http.Header, event string, body []byte) {
				now := time.Now().UTC().Format(time.RFC3339Nano)
				h.Set("Twitch-Eventsub-Message-Id", "m")
				h.Set("Twitch-Eventsub-Message-Timestamp", now)
				h.Set("Twitch-Eventsub-Message-Type", event)
				h.Set("Twitch-Eventsub-Message-Signature", "sha256="+hexMAC("0123456789", append([]byte("m"+now), body...)))
			},
			seeds: map[string][]string{"notification": {
				`{"subscription":{"type":"channel.chat.message","version":"1"},"event":{"broadcaster_user_id":"999","broadcaster_user_login":"b","chatter_user_id":"5","chatter_user_login":"ann","message_id":"m1","message":{"text":"hi @bot","fragments":[{"type":"text","text":"hi "},{"type":"mention","text":"@bot","mention":{"user_id":"999"}}]}}}`,
				`{"subscription":{"type":"user.whisper.message"},"event":{"from_user_id":"5","from_user_login":"ann","to_user_id":"999","whisper_id":"w","whisper":{"text":"hi"}}}`,
			}},
			threads: []string{"twitch:999", "twitch:dm:5"},
		},
		"web": {
			adapter: web.New(web.Config{UserName: "bot", User: func(*http.Request) (*web.User, error) { return &web.User{ID: "u"}, nil }}),
			seeds: map[string][]string{"": {
				`{"id":"c","trigger":"submit-message","messages":[{"id":"m","role":"user","parts":[{"type":"text","text":"hi"},{"type":"file","mediaType":"image/png","url":"data:image/png;base64,AAAA"}]}]}`,
				`{"type":"action","conversationId":"c","messageId":"m","actionId":"ok","value":"1"}`,
			}},
			threads: []string{"web:u:c"},
		},
		"whatsapp": {
			adapter: whatsapp.New(whatsapp.Config{AccessToken: "t", AppSecret: "s", PhoneNumberID: "1", VerifyToken: "v", HTTPClient: c}),
			sign:    signMeta,
			seeds: map[string][]string{"": {
				`{"object":"whatsapp_business_account","entry":[{"id":"e","changes":[{"field":"messages","value":{"messaging_product":"whatsapp","metadata":{"phone_number_id":"1"},"contacts":[{"wa_id":"2","profile":{"name":"Ann"}}],"messages":[{"id":"w","from":"2","timestamp":"1","type":"text","text":{"body":"hi"}}]}}]}]}`,
				`{"object":"whatsapp_business_account","entry":[{"changes":[{"field":"messages","value":{"metadata":{"phone_number_id":"1"},"messages":[{"id":"w","from":"2","timestamp":"1","type":"reaction","reaction":{"message_id":"x","emoji":"👍"}}]}}]}]}`,
			}},
			threads: []string{"whatsapp:1:2"},
		},
		"x": {
			adapter: x.New(x.Config{ConsumerSecret: "s", AccessToken: "t", UserID: "999", UserName: "bot", HTTPClient: c}),
			sign: func(h http.Header, _ string, body []byte) {
				mac := hmac.New(sha256.New, []byte("s"))
				mac.Write(body)
				h.Set("X-Twitter-Webhooks-Signature", "sha256="+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
			},
			seeds: map[string][]string{"": {
				`{"data":{"event_type":"dm.received","payload":{"direct_message_events":[{"type":"message_create","id":"1","created_timestamp":"1783430823813","message_create":{"sender_id":"5","target":{"recipient_id":"999"},"message_data":{"text":"hi"}}}],"users":{"5":{"data":{"id":"5","name":"Ann","username":"ann"}}}}}}`,
				`{"data":[{"event_type":"post.mention.create","filter":{"user_id":"999"},"payload":{"id":"501","text":"@bot hi","author_id":"5","conversation_id":"500","created_at":"2026-01-02T03:04:05Z"},"includes":{"users":[{"id":"5","name":"Ann","username":"ann"}]}}]}`,
			}},
			threads: []string{"x:dm:111", "x:post:500"},
		},
	}
}

// signMeta signs as WhatsApp, Messenger and Instagram do.
func signMeta(h http.Header, _ string, body []byte) {
	h.Set("X-Hub-Signature-256", "sha256="+hexMAC("s", body))
}

func hexMAC(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
