package adapter_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/discord"
	"github.com/autonomousminds/chat-go/adapter/gchat"
	"github.com/autonomousminds/chat-go/adapter/github"
	"github.com/autonomousminds/chat-go/adapter/gitlab"
	"github.com/autonomousminds/chat-go/adapter/gmail"
	"github.com/autonomousminds/chat-go/adapter/linear"
	"github.com/autonomousminds/chat-go/adapter/notion"
	"github.com/autonomousminds/chat-go/adapter/outlook"
	"github.com/autonomousminds/chat-go/adapter/slack"
	"github.com/autonomousminds/chat-go/adapter/telegram"
	"github.com/autonomousminds/chat-go/adapter/twilio"
	"github.com/autonomousminds/chat-go/adapter/x"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A long history is read to its end and in order, on every platform that has
// an API for it.
func TestLongHistories(t *testing.T) {
	const page = "11111111-1111-1111-1111-111111111111"
	newGitHub := func(c *http.Client) chat.Adapter {
		return github.New(github.Config{Token: "t", WebhookSecret: "s", UserName: "bot", BotUserID: 1, HTTPClient: c})
	}
	newGitLab := func(c *http.Client) chat.Adapter {
		return gitlab.New(gitlab.Config{Token: "t", SecretToken: "s", UserName: "bot", BotUserID: 1, HTTPClient: c})
	}
	newLinear := func(c *http.Client) chat.Adapter {
		return linear.New(linear.Config{APIKey: "k", WebhookSecret: "s", HTTPClient: c})
	}
	newSlack := func(c *http.Client) chat.Adapter {
		return slack.New(slack.Config{BotToken: "xoxb", SigningSecret: "s", BotUserID: "U1", HTTPClient: c})
	}
	for name, tt := range map[string]struct {
		thread string
		new    func(*http.Client) chat.Adapter
		// list is the platform's answer to r when the thread has so many
		// messages.
		list func(messages int, r *http.Request) any
		id   func(n int) string
	}{
		"discord": {"discord:1:2:3", func(c *http.Client) chat.Adapter {
			return discord.New(discord.Config{BotToken: "t", ApplicationID: "1", PublicKey: strings.Repeat("ab", 32), HTTPClient: c})
		}, discordMessages, numericID},
		"gchat": {"gchat:spaces/A:" + base64.RawURLEncoding.EncodeToString([]byte("spaces/A/threads/T")), func(c *http.Client) chat.Adapter {
			return gchat.New(gchat.Config{Token: scopedToken, ProjectNumber: "1", HTTPClient: c})
		}, gchatMessages, func(n int) string { return "spaces/A/messages/" + messageID(n) }},
		"github":            {"github:o/r:1", newGitHub, githubComments, numericID},
		"github review":     {"github:o/r:1:rc:" + numericID(0), newGitHub, githubComments, numericID},
		"gitlab":            {"gitlab:1:issue:2", newGitLab, gitlabNotes, numericID},
		"gitlab discussion": {"gitlab:1:issue:2:d1", newGitLab, gitlabNotes, numericID},
		"gmail": {"gmail:Ym90QGV4YW1wbGUuY29t:18c", func(c *http.Client) chat.Adapter {
			return gmail.New(gmail.Config{Mailbox: "bot@example.com", LabelID: "L", Token: gmail.StaticToken("t"), PubSubAudience: "a", PubSubServiceAccountEmail: "s@example.com", Subscription: "projects/p/subscriptions/s", HTTPClient: c})
		}, gmailThread, func(n int) string { return "gmail:Ym90QGV4YW1wbGUuY29t:" + messageID(n) }},
		"outlook": {"outlook:Ym90QGV4YW1wbGUuY29t:c1", func(c *http.Client) chat.Adapter {
			return outlook.New(outlook.Config{Mailbox: "bot@example.com", Token: func(context.Context) (string, error) { return "t", nil }, HTTPClient: c})
		}, outlookMessages, messageID},
		"linear issue":   {"linear:issue-1", newLinear, linearComments, messageID},
		"linear comment": {"linear:issue-1:c:" + messageID(0), newLinear, linearComments, messageID},
		"notion": {"notion:" + page, func(c *http.Client) chat.Adapter {
			return notion.New(notion.Config{Token: "t", VerificationToken: "v", UserName: "bot", HTTPClient: c, RequestsPerSecond: 1e6})
		}, notionComments, notionID},
		"slack":                {"slack:C1:" + slackTS(0), newSlack, slackMessages, slackTS},
		"slack direct message": {"slack:D1:", newSlack, slackMessages, slackTS},
		"twilio": {"twilio:%2B15550001:%2B15550002", func(c *http.Client) chat.Adapter {
			return twilio.New(twilio.Config{AccountSID: "AC1", AuthToken: "s", PhoneNumber: "+15550001", HTTPClient: c})
		}, twilioMessages, messageID},
		"twilio messaging service": {"twilio:MG1:%2B15550002", func(c *http.Client) chat.Adapter {
			return twilio.New(twilio.Config{AccountSID: "AC1", AuthToken: "s", MessagingServiceSID: "MG1", HTTPClient: c})
		}, twilioMessages, messageID},
		"x": {"x:dm:111", func(c *http.Client) chat.Adapter {
			return x.New(x.Config{ConsumerSecret: "s", AccessToken: "t", UserID: "999", UserName: "bot", HTTPClient: c})
		}, xEvents, messageID},
	} {
		for _, messages := range []int{0, 1, 50, 100, 101, 2345} {
			t.Run(fmt.Sprint(name, " ", messages), func(t *testing.T) {
				t.Parallel()
				a := tt.new(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
					answer := tt.list(messages, r)
					var header http.Header
					if h, ok := answer.(headed); ok {
						header, answer = h.header, h.body
					}
					body, err := json.Marshal(answer)
					if err != nil {
						return nil, err
					}
					resp := response(http.StatusOK, "application/json", string(body), header)
					resp.Request = r
					return resp, nil
				})})
				c, err := chat.New(t.Context(), chat.Config{UserName: "bot", Adapters: []chat.Adapter{a}, State: memory.New()})
				if err != nil {
					t.Fatal(err)
				}
				th, err := c.Thread(tt.thread)
				if err != nil {
					t.Fatal(err)
				}
				var want []string
				for n := range messages {
					want = append(want, tt.id(n))
				}
				if got := allIDs(t, th.AllMessages(t.Context())); !slices.Equal(got, want) {
					t.Errorf("AllMessages: %s, want all %d, oldest first", summary(got), messages)
				}
				slices.Reverse(want)
				if got := allIDs(t, th.Messages(t.Context())); !slices.Equal(got, want) {
					t.Errorf("Messages: %s, want all %d, newest first", summary(got), messages)
				}
			})
		}
	}
}

// Platforms without an API for history are asked for nothing: what was written
// before the bot started, or handled by another server, is in the state store.
func TestHistoryIsSharedByServers(t *testing.T) {
	for name, tt := range recordedPlatforms() {
		t.Run(name, func(t *testing.T) {
			state := memory.New()
			sent := 0
			texts := func(msgs iter.Seq2[*chat.Message, error]) (texts, ids []string) {
				for m, err := range msgs {
					if err != nil {
						t.Fatal(err)
					}
					texts, ids = append(texts, m.Text), append(ids, m.ID)
				}
				return texts, ids
			}
			var want []string
			for server := range 3 {
				a := tt.new(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
					resp := response(http.StatusOK, "application/json", fmt.Sprintf(tt.posted, sent, fmt.Sprint("answer ", server)), nil)
					resp.Request = r
					return resp, nil
				})})
				bot, err := chat.New(t.Context(), chat.Config{UserName: "bot", Adapters: []chat.Adapter{a}, State: state, Go: func(task func()) { task() }})
				if err != nil {
					t.Fatal(err)
				}
				question := fmt.Sprint("@bot question ", server)
				want = append(want, question)
				bot.OnMention(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
					if got, _ := texts(th.AllMessages(ctx)); !slices.Equal(got, want) {
						t.Errorf("server %d reads %q, want %q", server, got, want)
					}
					sent++
					_, err := th.Post(ctx, chat.Text(fmt.Sprint("answer ", server)))
					return err
				})
				sent++
				body := fmt.Sprintf(tt.update, sent, question)
				r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
				signedReceivers()[name].sign(r.Header, "", []byte(body))
				bot.Webhook(name).ServeHTTP(httptest.NewRecorder(), r)
				want = append(want, fmt.Sprint("answer ", server))

				th, err := bot.Thread(tt.thread)
				if err != nil {
					t.Fatal(err)
				}
				newest := slices.Clone(want)
				slices.Reverse(newest)
				got, ids := texts(th.Messages(t.Context()))
				if !slices.Equal(got, newest) {
					t.Fatalf("Messages on server %d: %q, want %q", server, got, newest)
				}
				if server == 2 {
					if err := th.Posted(&chat.Message{ID: ids[0]}).Delete(t.Context()); err != nil {
						t.Fatal(err)
					}
					if got, _ := texts(th.Messages(t.Context())); !slices.Equal(got, newest[1:]) {
						t.Errorf("after the last was deleted: %q, want %q", got, newest[1:])
					}
				}
				if err := bot.Shutdown(t.Context()); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

// A server keeps in memory what it has received and sent. It must not show
// what another server has deleted since, or replaced as an edit on X does.
func TestHistoryLeavesOutWhatAnotherServerChanged(t *testing.T) {
	for name, tt := range recordedPlatforms() {
		t.Run(name, func(t *testing.T) {
			state := memory.New()
			first, second := tt.server(t, state), tt.server(t, state)
			first.receive(1, "@bot first")
			posted := first.post(2, "Meeting at 3")
			first.receive(3, "@bot thanks")

			// The second server knows them from the store only.
			if err := second.thread().Posted(&posted.Message).Delete(t.Context()); err != nil {
				t.Fatal(err)
			}
			for name, s := range map[string]*historyServer{"first": first, "second": second} {
				if got, want := s.texts(), []string{"@bot first", "@bot thanks"}; !slices.Equal(got, want) {
					t.Errorf("the %s server reads %q, want %q", name, got, want)
				}
				m, err := s.adapter.(chat.MessageFetcher).FetchMessage(t.Context(), tt.thread, posted.ID)
				if err != nil || m != nil {
					t.Errorf("the %s server still has the deleted message: %v, %v", name, m, err)
				}
			}
		})
	}
}

// A handler may delete messages while it goes through them, also the last one of
// a page.
func TestMessagesDeletedOnTheWayDoNotEndTheLoop(t *testing.T) {
	const posts = 120
	for name, tt := range recordedPlatforms() {
		for direction, messages := range map[string]func(*chat.Thread, context.Context) iter.Seq2[*chat.Message, error]{
			"newest first": (*chat.Thread).Messages, "oldest first": (*chat.Thread).AllMessages,
		} {
			t.Run(name+" "+direction, func(t *testing.T) {
				s := tt.server(t, memory.New())
				for n := range posts {
					s.post(n+1, "hi")
				}
				th := s.thread()
				seen := map[string]bool{}
				for m, err := range messages(th, t.Context()) {
					if err != nil {
						t.Fatal(err)
					}
					if seen[m.ID] {
						t.Fatalf("message %s comes twice", m.ID)
					}
					seen[m.ID] = true
					if err := th.Posted(m).Delete(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				if len(seen) != 100 { // as many as are kept
					t.Errorf("the loop saw %d messages, want 100", len(seen))
				}
			})
		}
	}
}

// X can still know the version of a post from before an edit.
func TestReplacedPostIsNotFoundOnAnyServer(t *testing.T) {
	state := memory.New()
	tt := recordedPlatforms()["x"]
	tt.found = `{"data":{"id":"1","text":"Meeting at 3","author_id":"999","conversation_id":"500"}}`
	first := tt.server(t, state)
	posted := first.post(1, "Meeting at 3")
	first.sent = 2
	if _, err := posted.Edit(t.Context(), chat.Text("Meeting at 4")); err != nil {
		t.Fatal(err)
	}
	m, err := tt.server(t, state).adapter.(chat.MessageFetcher).FetchMessage(t.Context(), tt.thread, "1")
	if err != nil || m != nil {
		t.Errorf("another server finds %v, %v", m, err)
	}
}

// On X an edit is a new post. It takes the place of the old one on every
// server, also when another one than the sender made it.
func TestEditByAnotherServerKeepsItsPlace(t *testing.T) {
	state := memory.New()
	x := recordedPlatforms()["x"]
	first, second := x.server(t, state), x.server(t, state)
	posted := first.post(1, "Meeting at 3")
	first.receive(2, "@bot thanks")
	second.sent = 3
	if _, err := second.thread().Posted(&posted.Message).Edit(t.Context(), chat.Text("Meeting at 4")); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]*historyServer{"first": first, "second": second, "third": x.server(t, state)} {
		if got, want := s.texts(), []string{"Meeting at 4", "@bot thanks"}; !slices.Equal(got, want) {
			t.Errorf("the %s server reads %q, want %q", name, got, want)
		}
	}
}

// A reply on X answers the latest mention or the bot's reply after it. That
// must be a post that still exists, whichever server has changed it, as X
// refuses a reply to a deleted one.
func TestReplyAnswersAPostThatStillExists(t *testing.T) {
	tests := map[string]struct {
		change func(first, second *historyServer, posted *chat.PostedMessage) error
		want   string
	}{
		"deleted": {func(_, _ *historyServer, posted *chat.PostedMessage) error {
			return posted.Delete(t.Context())
		}, "1"},
		"deleted by another server": {func(_, second *historyServer, posted *chat.PostedMessage) error {
			return second.thread().Posted(&posted.Message).Delete(t.Context())
		}, "1"},
		"edited by another server": {func(_, second *historyServer, posted *chat.PostedMessage) error {
			second.sent = 3
			_, err := second.thread().Posted(&posted.Message).Edit(t.Context(), chat.Text("Meeting at 4"))
			return err
		}, "3"},
		"unchanged": {func(_, _ *historyServer, _ *chat.PostedMessage) error { return nil }, "2"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			state := memory.New()
			x := recordedPlatforms()["x"]
			x.found = `{"data":{"id":"1"}}`
			first, second := x.server(t, state), x.server(t, state)
			first.receive(1, "@bot when do we meet?")
			posted := first.post(2, "Meeting at 3")
			if err := tt.change(first, second, posted); err != nil {
				t.Fatal(err)
			}
			want := `"in_reply_to_tweet_id":"` + tt.want + `"`
			reply := first.post(4, "Bring a pen")
			if !strings.Contains(first.request, want) {
				t.Errorf("the server sends %s, want %s", first.request, want)
			}
			if err := reply.Delete(t.Context()); err != nil {
				t.Fatal(err)
			}
			restarted := x.server(t, state)
			restarted.post(5, "Bring a pen")
			if !strings.Contains(restarted.request, want) {
				t.Errorf("after a restart it sends %s, want %s", restarted.request, want)
			}
		})
	}
}

// X does not tell the bot when someone deletes the post that mentioned it.
func TestReplyDoesNotAnswerAMentionThatItsAuthorDeleted(t *testing.T) {
	state := memory.New()
	x := recordedPlatforms()["x"]
	x.server(t, state).receive(1, "@bot remind me")
	restarted := x.server(t, state) // on which X finds no post
	restarted.post(2, "A reminder")
	if !strings.Contains(restarted.request, `"in_reply_to_tweet_id":"500"`) {
		t.Errorf("the server sends %s", restarted.request)
	}
}

// A command is a message of the conversation like any other.
func TestTelegramCommandsAreInTheHistoryAfterARestart(t *testing.T) {
	state := memory.New()
	tt := recordedPlatforms()["telegram"]
	tt.update = strings.Replace(tt.update, `"text"`, `"entities":[{"type":"bot_command","offset":0,"length":4}],"text"`, 1)
	before := tt.server(t, state)
	before.receive(1, "/ask what is new?")
	before.post(2, "Nothing")
	want := []string{"/ask what is new?", "Nothing"}
	if got := before.texts(); !slices.Equal(got, want) {
		t.Errorf("before: %q, want %q", got, want)
	}
	if got := tt.server(t, state).texts(); !slices.Equal(got, want) {
		t.Errorf("after: %q, want %q", got, want)
	}
}

// An ephemeral message that falls back to a direct message is one of that
// conversation.
func TestEphemeralInDirectMessagesIsInTheHistoryAfterARestart(t *testing.T) {
	state := memory.New()
	tt := recordedPlatforms()["telegram"]
	before := tt.server(t, state)
	group, err := before.bot.Thread("telegram:-9")
	if err != nil {
		t.Fatal(err)
	}
	before.sent, before.text = 1, "only for you"
	if _, err := group.PostEphemeral(t.Context(), "5", chat.Text("only for you"), chat.EphemeralOptions{FallbackToDM: true}); err != nil {
		t.Fatal(err)
	}
	want := []string{"only for you"}
	if got := before.texts(); !slices.Equal(got, want) {
		t.Errorf("before: %q, want %q", got, want)
	}
	if got := tt.server(t, state).texts(); !slices.Equal(got, want) {
		t.Errorf("after: %q, want %q", got, want)
	}
}

// The ID of a Telegram forum is also that of its General topic. When nobody
// has written there, it has no messages, although the forum has.
func TestTelegramGeneralTopicLeavesOutTheOthers(t *testing.T) {
	tt := recordedPlatforms()["telegram"]
	tt.thread = "telegram:-5"
	tt.update = `{"update_id":%[1]d,"message":{"message_id":%[1]d,"date":%[1]d,"message_thread_id":7,"is_topic_message":true,"chat":{"id":-5,"type":"supergroup","is_forum":true},"from":{"id":5,"first_name":"Al"},"text":%[2]q}}`
	s := tt.server(t, memory.New())
	s.receive(1, "in another topic")
	if got := s.texts(); len(got) > 0 {
		t.Errorf("the General topic has %q", got)
	}
	general := s.thread()
	if err := general.Refresh(t.Context()); err != nil || len(general.RecentMessages()) > 0 {
		t.Errorf("Refresh finds %d messages, %v", len(general.RecentMessages()), err)
	}
	if got := len(allIDs(t, general.Channel().Messages(t.Context()))); got != 1 {
		t.Errorf("the forum has %d messages, want 1", got)
	}
}

// recordedPlatform is a platform whose adapter reads history from its memory
// and the state store.
type recordedPlatform struct {
	thread string
	new    func(*http.Client) chat.Adapter
	// update is the webhook of the nth message, sent the text.
	update string
	// posted is the platform's answer to a post of the text.
	posted string
	// found is X's answer when asked for a post. It has none when empty.
	found string
}

func recordedPlatforms() map[string]recordedPlatform {
	return map[string]recordedPlatform{
		"telegram": {"telegram:5", func(c *http.Client) chat.Adapter {
			return telegram.New(telegram.Config{BotToken: "1:t", SecretToken: "s", UserName: "bot", HTTPClient: c})
		},
			`{"update_id":%[1]d,"message":{"message_id":%[1]d,"date":%[1]d,"chat":{"id":5,"type":"private"},"from":{"id":5,"first_name":"Al"},"text":%[2]q}}`,
			`{"ok":true,"result":{"message_id":%[1]d,"date":%[1]d,"chat":{"id":5,"type":"private"},"from":{"id":1,"is_bot":true,"first_name":"bot"},"text":%[2]q}}`, ""},
		"x": {"x:post:500", func(c *http.Client) chat.Adapter {
			return x.New(x.Config{ConsumerSecret: "s", AccessToken: "t", UserID: "999", UserName: "bot", HTTPClient: c})
		},
			`{"data":{"event_type":"post.mention.create","payload":{"id":"%[1]d","text":%[2]q,"author_id":"5","conversation_id":"500"}}}`,
			`{"data":{"id":"%[1]d","deleted":true}}`, ""},
	}
}

// historyServer is one of the servers of a bot, on a fake platform.
type historyServer struct {
	t        *testing.T
	platform recordedPlatform
	adapter  chat.Adapter
	bot      *chat.Chat
	// sent is the number of the message that the platform sends next.
	sent int
	text string
	// request is the body of the last request to the platform.
	request string
}

func (p recordedPlatform) server(t *testing.T, state chat.StateStore) *historyServer {
	t.Helper()
	s := &historyServer{t: t, platform: p}
	s.adapter = p.new(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		s.request = ""
		if r.Body != nil {
			sent, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			s.request = string(sent)
		}
		status, body := http.StatusOK, fmt.Sprintf(p.posted, s.sent, s.text)
		if r.Method == http.MethodGet {
			body = p.found
			if body == "" {
				status = http.StatusNotFound
			}
		}
		resp := response(status, "application/json", body, nil)
		resp.Request = r
		return resp, nil
	})})
	bot, err := chat.New(t.Context(), chat.Config{UserName: "bot", Adapters: []chat.Adapter{s.adapter}, State: state, Go: func(task func()) { task() }})
	if err != nil {
		t.Fatal(err)
	}
	s.bot = bot
	t.Cleanup(func() {
		if err := bot.Shutdown(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	})
	return s
}

func (s *historyServer) thread() *chat.Thread {
	s.t.Helper()
	th, err := s.bot.Thread(s.platform.thread)
	if err != nil {
		s.t.Fatal(err)
	}
	return th
}

// receive delivers the nth message of the conversation.
func (s *historyServer) receive(n int, text string) {
	s.t.Helper()
	body := fmt.Sprintf(s.platform.update, n, text)
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	signedReceivers()[s.adapter.Name()].sign(r.Header, "", []byte(body))
	w := httptest.NewRecorder()
	s.bot.Webhook(s.adapter.Name()).ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		s.t.Fatalf("the webhook answers %d", w.Code)
	}
}

// post posts the nth message of the conversation.
func (s *historyServer) post(n int, text string) *chat.PostedMessage {
	s.t.Helper()
	s.sent, s.text = n, text
	posted, err := s.thread().Post(s.t.Context(), chat.Text(text))
	if err != nil {
		s.t.Fatal(err)
	}
	return posted
}

func (s *historyServer) texts() []string {
	s.t.Helper()
	var texts []string
	for m, err := range s.thread().AllMessages(s.t.Context()) {
		if err != nil {
			s.t.Fatal(err)
		}
		texts = append(texts, m.Text)
	}
	return texts
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// headed is an answer with headers of its own.
type headed struct {
	header http.Header
	body   any
}

func allIDs(t *testing.T, msgs iter.Seq2[*chat.Message, error]) []string {
	t.Helper()
	var ids []string
	for m, err := range msgs {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}
	return ids
}

func summary(ids []string) string {
	if len(ids) == 0 {
		return "none"
	}
	return fmt.Sprintf("%d from %s to %s", len(ids), ids[0], ids[len(ids)-1])
}

// messageID is the ID of the nth message of a history, counted from the
// oldest.
func messageID(n int) string { return fmt.Sprintf("SM%06d", n) }

func numericID(n int) string { return strconv.Itoa(1_000_000 + n) }

func slackTS(n int) string { return fmt.Sprintf("17000%05d.000100", n) }

func notionID(n int) string { return fmt.Sprintf("22222222-2222-2222-2222-%012d", n) }

// discordMessages answers like Discord: the newest first, the ones closest to
// before or after.
func discordMessages(messages int, r *http.Request) any {
	q := r.URL.Query()
	if path.Base(r.URL.Path) != "messages" {
		return map[string]any{"id": "3", "type": 11, "parent_id": "2"}
	}
	size, _ := strconv.Atoi(q.Get("limit"))
	var start, end int
	if after := q.Get("after"); after != "" {
		start = clampIndex(after, messages, 1)
		end = min(start+size, messages)
	} else {
		end = messages
		if before := q.Get("before"); before != "" {
			end = clampIndex(before, messages, 0)
		}
		start = max(end-size, 0)
	}
	list := []any{}
	for n := end - 1; n >= start; n-- {
		list = append(list, map[string]any{
			"id": numericID(n), "channel_id": "3", "type": 0, "content": "hi",
			"author": map[string]any{"id": "7", "username": "al"}, "timestamp": sentAt(n).Format(time.RFC3339),
		})
	}
	return list
}

// clampIndex is the number of the message with a numeric ID, plus add, within
// a history of so many messages.
func clampIndex(id string, messages, add int) int {
	n, _ := strconv.Atoi(id)
	return min(max(n-1_000_000+add, 0), messages)
}

// gchatMessages answers like Google Chat, in either order.
func gchatMessages(messages int, r *http.Request) any {
	q := r.URL.Query()
	if path.Base(r.URL.Path) != "messages" {
		return map[string]any{"name": "spaces/A", "spaceType": "SPACE"}
	}
	size, _ := strconv.Atoi(q.Get("pageSize"))
	start, _ := strconv.Atoi(q.Get("pageToken"))
	end := min(start+size, messages)
	list := []any{}
	for i := start; i < end; i++ {
		n := i
		if q.Get("orderBy") == "createTime desc" {
			n = messages - 1 - i
		}
		list = append(list, map[string]any{
			"name": "spaces/A/messages/" + messageID(n), "text": "hi", "createTime": sentAt(n).Format(time.RFC3339),
			"sender": map[string]any{"name": "users/7", "type": "HUMAN"},
			"thread": map[string]any{"name": "spaces/A/threads/T"}, "space": map[string]any{"name": "spaces/A"},
		})
	}
	page := map[string]any{"messages": list}
	if end < messages {
		page["nextPageToken"] = strconv.Itoa(end)
	}
	return page
}

// githubComments answers like GitHub: the oldest first, by page number, with
// links to the other pages. A pull request's review comments are those of all
// its review threads.
func githubComments(messages int, r *http.Request) any {
	q := r.URL.Query()
	size, _ := strconv.Atoi(q.Get("per_page"))
	page, _ := strconv.Atoi(q.Get("page"))
	page = max(page, 1)
	total, review := messages, strings.Contains(r.URL.Path, "/pulls/")
	if review {
		total *= 2 // every second one is of another thread
	}
	comments := []any{}
	for i := (page - 1) * size; i < min(page*size, total); i++ {
		n, root := i, 1_000_000
		if review {
			n = i / 2
			if i%2 == 1 {
				root = 5_000_000
			}
		}
		c := map[string]any{
			"id": root + n, "body": "hi", "created_at": sentAt(n), "updated_at": sentAt(n),
			"user": map[string]any{"id": 7, "login": "al", "type": "User"},
		}
		if review && n > 0 {
			c["in_reply_to_id"] = root
		}
		comments = append(comments, c)
	}
	last := (total + size - 1) / size
	link := func(page int, rel string) string {
		to := url.URL{Scheme: "https", Host: r.URL.Host, Path: r.URL.Path}
		to.RawQuery = url.Values{"per_page": {strconv.Itoa(size)}, "page": {strconv.Itoa(page)}}.Encode()
		return fmt.Sprintf("<%s>; rel=%q", to.String(), rel)
	}
	var links []string
	if page > 1 {
		links = append(links, link(page-1, "prev"))
	}
	if page < last {
		links = append(links, link(page+1, "next"), link(last, "last"))
	}
	if page > 1 {
		links = append(links, link(1, "first"))
	}
	return headed{http.Header{"Link": {strings.Join(links, ", ")}}, comments}
}

// gitlabNotes answers like GitLab: by page number, in either order, or a whole
// discussion. After the 120 newest messages come 300 of GitLab's own notes.
func gitlabNotes(messages int, r *http.Request) any {
	q := r.URL.Query()
	var all []any
	note := func(id, n int, system bool) {
		all = append(all, map[string]any{
			"id": id, "body": "hi", "system": system, "created_at": sentAt(n), "updated_at": sentAt(n),
			"author": map[string]any{"id": 7, "username": "al"},
		})
	}
	for n := range messages {
		if n == messages-120 {
			for i := range 300 {
				note(5_000_000+i, n, true)
			}
		}
		note(1_000_000+n, n, false)
	}
	if path.Base(r.URL.Path) != "notes" {
		return map[string]any{"id": "d1", "notes": all}
	}
	if q.Get("sort") == "desc" {
		slices.Reverse(all)
	}
	size, _ := strconv.Atoi(q.Get("per_page"))
	page, _ := strconv.Atoi(q.Get("page"))
	page = max(page, 1)
	start := min((page-1)*size, len(all))
	end := min(start+size, len(all))
	next := ""
	if end < len(all) {
		next = strconv.Itoa(page + 1)
	}
	return headed{http.Header{"X-Next-Page": {next}}, append([]any{}, all[start:end]...)}
}

// gmailThread answers like Gmail: a thread's messages without their content,
// or one message with it. Every fifth is followed by a draft.
func gmailThread(messages int, r *http.Request) any {
	id := path.Base(r.URL.Path)
	if path.Base(path.Dir(r.URL.Path)) == "messages" {
		n, _ := strconv.Atoi(strings.TrimPrefix(id, "SM"))
		mail := "From: al@example.com\r\nTo: bot@example.com\r\nSubject: s\r\nMessage-ID: <" + id + "@example.com>\r\n\r\nhi\r\n"
		return map[string]any{
			"id": id, "threadId": "18c", "internalDate": strconv.FormatInt(sentAt(n).UnixMilli(), 10),
			"raw": base64.URLEncoding.EncodeToString([]byte(mail)),
		}
	}
	list := []any{}
	for n := range messages {
		list = append(list, map[string]any{"id": messageID(n), "threadId": "18c", "labelIds": []string{"INBOX"}})
		if n%5 == 0 {
			list = append(list, map[string]any{"id": "D" + messageID(n), "threadId": "18c", "labelIds": []string{"DRAFT"}})
		}
	}
	return map[string]any{"id": "18c", "messages": list}
}

// outlookMessages answers like Microsoft Graph: a conversation's messages in no
// order, 100 a page and every fifth followed by a draft, or one message.
func outlookMessages(messages int, r *http.Request) any {
	const root = "/v1.0/users/bot@example.com/"
	switch path := strings.TrimPrefix(r.URL.Path, root); {
	case strings.HasPrefix(path, "mailFolders/"):
		return map[string]any{"id": path}
	case strings.HasSuffix(path, "/attachments"):
		return map[string]any{"value": []any{}}
	case path != "messages":
		id := strings.TrimPrefix(path, "messages/")
		n, _ := strconv.Atoi(strings.TrimPrefix(id, "SM"))
		return map[string]any{
			"id": id, "conversationId": "c1", "receivedDateTime": sentAt(n),
			"from": map[string]any{"emailAddress": map[string]any{"address": "al@example.com"}}, "uniqueBody": map[string]any{"content": "hi"},
		}
	}
	list := []any{}
	for n := range messages {
		list = append(list, map[string]any{"id": messageID(n), "receivedDateTime": sentAt(n)})
		if n%5 == 0 {
			list = append(list, map[string]any{"id": "D" + messageID(n), "receivedDateTime": sentAt(n), "isDraft": true})
		}
	}
	slices.Reverse(list)
	start, _ := strconv.Atoi(r.URL.Query().Get("$skip"))
	end := min(start+100, len(list))
	answer := map[string]any{"value": list[start:end]}
	if end < len(list) {
		answer["@odata.nextLink"] = "https://graph.microsoft.com" + root + "messages?$skip=" + strconv.Itoa(end)
	}
	return answer
}

// linearComments answers like Linear: the newest first with first and after,
// the oldest first with last and before.
func linearComments(messages int, r *http.Request) any {
	var req struct {
		Query     string
		Variables struct {
			First, Last   int
			After, Before string
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil
	}
	comment := func(n int) map[string]any {
		return map[string]any{
			"id": messageID(n), "body": "hi", "createdAt": sentAt(n), "updatedAt": sentAt(n), "issue": map[string]any{"id": "issue-1"},
			"user": map[string]any{"id": "7", "name": "Al", "displayName": "al"},
		}
	}
	v := req.Variables
	start, _ := strconv.Atoi(v.After + v.Before)
	end := min(start+v.First+v.Last, messages)
	nodes := []any{}
	for i := start; i < end; i++ {
		if v.Last > 0 {
			nodes = append(nodes, comment(i))
		} else {
			nodes = append(nodes, comment(messages-1-i))
		}
	}
	info := map[string]any{"hasNextPage": v.First > 0 && end < messages, "hasPreviousPage": v.Last > 0 && end < messages, "endCursor": strconv.Itoa(end)}
	comments := map[string]any{"nodes": nodes, "pageInfo": info}
	return map[string]any{"data": map[string]any{
		"issue":    map[string]any{"id": "issue-1", "comments": comments},
		"comment":  comment(0),
		"comments": comments,
		"viewer":   map[string]any{"id": "9", "displayName": "bot", "organization": map[string]any{"id": "org"}},
	}}
}

// slackMessages answers like Slack: a thread's replies the oldest first, with
// its parent on every page, a channel's messages the newest first.
func slackMessages(messages int, r *http.Request) any {
	if err := r.ParseForm(); err != nil {
		return nil
	}
	size, _ := strconv.Atoi(r.Form.Get("limit"))
	message := func(n int) any {
		return map[string]any{"type": "message", "ts": slackTS(n), "user": "U7", "text": "hi"}
	}
	var in []int // within latest and oldest
	for n := range messages {
		if latest := r.Form.Get("latest"); latest != "" && slackTS(n) >= latest {
			continue
		}
		if oldest := r.Form.Get("oldest"); oldest != "" && oldest != "1" && slackTS(n) <= oldest {
			continue
		}
		in = append(in, n)
	}
	list := []any{}
	switch path.Base(r.URL.Path) {
	case "conversations.replies":
		start, _ := strconv.Atoi(r.Form.Get("cursor"))
		if start > 0 {
			list = append(list, message(0))
		}
		end := min(start+size, len(in))
		for _, n := range in[start:end] {
			list = append(list, message(n))
		}
		next := ""
		if end < len(in) {
			next = strconv.Itoa(end)
		}
		return map[string]any{"ok": true, "messages": list, "has_more": next != "", "response_metadata": map[string]any{"next_cursor": next}}
	case "conversations.history":
		for _, n := range slices.Backward(in) {
			if len(list) == size {
				break
			}
			list = append(list, message(n))
		}
		return map[string]any{"ok": true, "messages": list, "has_more": len(list) < len(in)}
	}
	return map[string]any{"ok": true, "user": map[string]any{"id": "U7", "name": "al"}, "user_id": "U1", "bot_id": "B1", "team_id": "T1"}
}

// notionComments answers like Notion: the oldest first, and only forward.
func notionComments(messages int, r *http.Request) any {
	q := r.URL.Query()
	size, _ := strconv.Atoi(q.Get("page_size"))
	start, _ := strconv.Atoi(q.Get("start_cursor"))
	end := min(start+size, messages)
	results := []any{}
	for n := start; n < end; n++ {
		results = append(results, map[string]any{
			"object": "comment", "id": notionID(n), "discussion_id": "33333333-3333-3333-3333-333333333333",
			"parent":       map[string]any{"type": "page_id", "page_id": q.Get("block_id")},
			"created_time": sentAt(n).Format(time.RFC3339),
			"rich_text":    []any{map[string]any{"type": "text", "plain_text": "hi", "text": map[string]any{"content": "hi"}}},
		})
	}
	list := map[string]any{"object": "list", "results": results, "has_more": end < messages}
	if end < messages {
		list["next_cursor"] = strconv.Itoa(end)
	}
	return list
}

// twilioMessages answers like Twilio: the newest first, one direction of the
// conversation at a time. Every third message is the bot's. The user also
// writes with another Messaging Service.
func twilioMessages(messages int, r *http.Request) any {
	q := r.URL.Query()
	size, _ := strconv.Atoi(q.Get("PageSize"))
	skip, _ := strconv.Atoi(q.Get("PageToken"))
	list, seen := []any{}, 0
	add := func(sid, direction, service string, n int) bool {
		if seen++; seen <= skip {
			return true
		}
		if len(list) == size {
			return false
		}
		list = append(list, map[string]any{
			"sid": sid, "direction": direction, "messaging_service_sid": service, "body": "hi",
			"from": q.Get("From"), "to": q.Get("To"), "num_media": "0", "date_sent": sentAt(n).Format(time.RFC1123Z),
		})
		return true
	}
	more := false
	for n := messages - 1; n >= 0 && !more; n-- {
		outbound := n%3 == 2
		if outbound != (q.Get("To") == "+15550002") {
			continue
		}
		direction := "inbound"
		if outbound {
			direction = "outbound-api"
		}
		more = !add(messageID(n), direction, "MG1", n)
		if !more && (q.Get("From") == "" || q.Get("To") == "") {
			more = !add("other"+messageID(n), direction, "MG2", n)
		}
	}
	page := map[string]any{"messages": list, "next_page_uri": nil}
	if more {
		q.Set("PageToken", strconv.Itoa(skip+len(list)))
		page["next_page_uri"] = r.URL.Path + "?" + q.Encode()
	}
	return page
}

// xEvents answers like X: the newest first, with tokens for the page before
// and the page after. The newest page has one too: it leads to an empty page.
func xEvents(messages int, r *http.Request) any {
	q := r.URL.Query()
	size, _ := strconv.Atoi(q.Get("max_results"))
	skip, _ := strconv.Atoi(strings.TrimPrefix(q.Get("pagination_token"), "t"))
	events := []any{}
	for i := max(skip, 0); i < min(skip+size, messages); i++ {
		n := messages - 1 - i
		events = append(events, map[string]any{
			"id": messageID(n), "event_type": "MessageCreate", "text": "hi", "sender_id": "111",
			"created_at": sentAt(n).Format(time.RFC3339),
		})
	}
	meta := map[string]any{"result_count": len(events), "previous_token": "t" + strconv.Itoa(skip-size)}
	if skip+size < messages {
		meta["next_token"] = "t" + strconv.Itoa(skip+size)
	}
	if len(events) == 0 {
		return map[string]any{"meta": meta}
	}
	return map[string]any{"data": events, "meta": meta}
}

// sentAt is when the nth message was sent.
func sentAt(n int) time.Time {
	return time.Date(2026, 1, 1, 0, 0, n, 0, time.UTC)
}
