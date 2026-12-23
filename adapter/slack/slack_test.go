package slack

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestWebhookRejectsBadSignatures(t *testing.T) {
	b := newTestBot(t, Config{})
	tests := []struct {
		name   string
		mutate func(r *http.Request)
	}{
		{"wrong signature", func(r *http.Request) { r.Header.Set("X-Slack-Signature", "v0=00") }},
		{"no signature", func(r *http.Request) { r.Header.Del("X-Slack-Signature") }},
		{"stale timestamp", func(r *http.Request) {
			ts := strconv.FormatInt(time.Now().Add(-10*time.Minute).Unix(), 10)
			r.Header.Set("X-Slack-Request-Timestamp", ts)
			r.Header.Set("X-Slack-Signature", sign(testSigningSecret, ts, `{"type":"url_verification","challenge":"c"}`))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := b.signedJSON(`{"type":"url_verification","challenge":"c"}`)
			tt.mutate(r)
			if got := b.serve(r).Code; got != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", got)
			}
		})
	}
}

func TestWebhookAnswersURLVerification(t *testing.T) {
	b := newTestBot(t, Config{})
	w := b.serve(b.signedJSON(`{"type":"url_verification","challenge":"abc123"}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "abc123") {
		t.Errorf("got %d %q, want the challenge", w.Code, w.Body.String())
	}
}

func TestMentionRepliesInThread(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	var team string
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		team, _ = TeamFrom(ctx)
		_, err := th.Post(ctx, chat.PostableMessage{Body: chat.MarkdownBody("Hi **there**")})
		return err
	})
	event := mentionEvent("Ev1", "<@UBOT> hello")
	b.mustServe(b.signedJSON(event))
	// Slack retries a delivery it thinks failed; the retry is dropped.
	retry := b.signedJSON(event)
	retry.Header.Set("X-Slack-Retry-Num", "1")
	b.mustServe(retry)

	if got == nil {
		t.Fatal("mention handler did not run")
	}
	if team != "T0" {
		t.Errorf("TeamFrom = %q, want T0", team)
	}
	if got.Text != "@alice hello" {
		t.Errorf("message text = %q", got.Text)
	}
	if got.Author.UserName != "alice" {
		t.Errorf("author = %+v, want the users.info display name", got.Author)
	}
	posts := b.api.callsTo("chat.postMessage")
	if len(posts) != 1 {
		t.Fatalf("chat.postMessage called %d times, want 1", len(posts))
	}
	p := posts[0]
	if p.Args.Get("channel") != "C1" || p.Args.Get("thread_ts") != "1700000000.000100" {
		t.Errorf("posted to %s/%s", p.Args.Get("channel"), p.Args.Get("thread_ts"))
	}
	if p.Args.Get("markdown_text") != "Hi **there**" {
		t.Errorf("markdown_text = %q", p.Args.Get("markdown_text"))
	}
	if p.Auth != "Bearer xoxb-test" {
		t.Errorf("Authorization = %q", p.Auth)
	}
}

func TestBlockActionReachesHandler(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.ActionEvent
	b.chat.OnAction("approve", func(ctx context.Context, e *chat.ActionEvent) error {
		got = e
		return nil
	})
	payload := `{"type":"block_actions","trigger_id":"T1",
		"user":{"id":"U1","username":"alice","name":"alice"},
		"team":{"id":"T0"},
		"channel":{"id":"C1"},
		"container":{"type":"message","message_ts":"1700000000.000200","channel_id":"C1"},
		"message":{"ts":"1700000000.000200","thread_ts":"1700000000.000100"},
		"actions":[{"type":"button","action_id":"approve","block_id":"b","value":"yes"}]}`
	b.mustServe(b.signedForm(url.Values{"payload": {payload}}))
	if got == nil {
		t.Fatal("action handler did not run")
	}
	if got.Value != "yes" || got.TriggerID != "T1" || got.User.UserID != "U1" {
		t.Errorf("action = %+v", got)
	}
	if got.ThreadID != "slack:C1:1700000000.000100" {
		t.Errorf("ThreadID = %q", got.ThreadID)
	}
}

func TestViewSubmissionReturnsErrors(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnModalSubmit("feedback", func(ctx context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		if e.Values["message"] != "too short" {
			t.Errorf("values = %v", e.Values)
		}
		return chat.ModalResponse{Action: chat.ModalErrors, Errors: map[string]string{"message": "Say more"}}, nil
	})
	payload := `{"type":"view_submission","user":{"id":"U1","name":"alice"},"team":{"id":"T0"},
		"view":{"id":"V1","callback_id":"feedback","private_metadata":"",
		"state":{"values":{"message":{"message":{"type":"plain_text_input","value":"too short"}}}}}}`
	w := b.mustServe(b.signedForm(url.Values{"payload": {payload}}))
	var res map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("response %q: %v", w.Body.String(), err)
	}
	if res["response_action"] != "errors" {
		t.Errorf("response = %v, want response_action errors", res)
	}
}

func TestStreamAppendsToANativeStream(t *testing.T) {
	b := newTestBot(t, Config{})
	text := strings.Repeat("Streaming words go here. ", 30) + "\n\nThe end."
	sent, err := b.adapter.Stream(t.Context(), "slack:C1:1700000000.000100", words(text), chat.StreamOptions{
		FeedbackButtons: true,
		Platform: StreamOptions{
			RecipientUserID: "U1", RecipientTeamID: "T0",
			EndWith: []Block{{"type": "context", "elements": []any{map[string]any{"type": "mrkdwn", "text": "AI answer"}}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sent == nil || sent.ID != "1700000000.000900" {
		t.Fatalf("sent = %+v, want the stream's message", sent)
	}
	starts := b.api.callsTo("chat.startStream")
	if len(starts) != 1 {
		t.Fatalf("chat.startStream called %d times, want 1", len(starts))
	}
	if s := starts[0].Args; s.Get("recipient_user_id") != "U1" || s.Get("recipient_team_id") != "T0" || s.Get("thread_ts") != "1700000000.000100" {
		t.Errorf("startStream args = %v", s)
	}
	stops := b.api.callsTo("chat.stopStream")
	if len(stops) != 1 || !regexp.MustCompile(`"AI answer".*feedback_buttons`).MatchString(stops[0].Args.Get("blocks")) {
		t.Fatalf("stopStream calls = %v, want one with the end blocks, then feedback buttons", stops)
	}
	if got := b.api.streamedText(); got != text {
		t.Errorf("streamed text = %q, want %q", got, text)
	}
}

// A stream in a channel is for the author of the message it answers, whatever
// context the handler streams under and whatever other platforms are told.
func TestStreamIsForTheAuthorOfTheMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnMention(func(_ context.Context, th *chat.Thread, _ *chat.Message) error {
		_, err := th.Stream(context.Background(), words("hi"), chat.StreamOptions{Platform: otherOptions{}})
		return err
	})
	b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"app_mention","user":"U1","team":"T0","channel":"C1","ts":"1.1","text":"<@UBOT> hi"}`)))
	starts := b.api.callsTo("chat.startStream")
	if len(starts) != 1 || starts[0].Args.Get("recipient_user_id") != "U1" {
		t.Errorf("startStream calls = %v, want one for U1", starts)
	}
}

type otherOptions struct{}

func (otherOptions) PlatformOptions() {}

func TestStreamSendsTasksAsChunks(t *testing.T) {
	b := newTestBot(t, Config{})
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.StreamChunk{PlanTitle: "Plan"}, nil) &&
			yield(chat.StreamChunk{Task: &chat.TaskUpdate{ID: "t1", Title: "Query", Status: chat.TaskInProgress}}, nil) &&
			yield(chat.StreamChunk{Reasoning: "thinking"}, nil) &&
			yield(chat.TextChunk("Done."), nil)
	}
	if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{TaskDisplay: chat.TaskPlan}); err != nil {
		t.Fatal(err)
	}
	start := b.api.callsTo("chat.startStream")[0].Args
	if start.Get("task_display_mode") != "plan" || !strings.Contains(start.Get("chunks"), `"plan_update"`) {
		t.Errorf("startStream args = %v", start)
	}
	appends := b.api.callsTo("chat.appendStream")
	if len(appends) != 1 || !strings.Contains(appends[0].Args.Get("chunks"), `"task_update"`) {
		t.Errorf("appendStream calls = %v, want the task", appends)
	}
	if got := b.api.streamedText(); got != "Done." {
		t.Errorf("streamed text = %q; reasoning must not be sent", got)
	}
}

func TestStreamLeavesUnaddressedStreamsToTheChat(t *testing.T) {
	b := newTestBot(t, Config{})
	for _, threadID := range []string{"slack:C1:1700000000.000100", "slack:D1:"} {
		sent, err := b.adapter.Stream(t.Context(), threadID, words("hi"), chat.StreamOptions{})
		if sent != nil || err != nil {
			t.Errorf("Stream(%s) = %v, %v; want nil, nil", threadID, sent, err)
		}
	}
	if n := len(b.api.callsTo("chat.startStream")); n != 0 {
		t.Errorf("chat.startStream called %d times", n)
	}
}

func TestStreamFallsBackWhenStreamingIsUnavailable(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("chat.startStream", func(url.Values) any { return map[string]any{"ok": false, "error": "feature_not_enabled"} })
	sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words("Hello there"), chat.StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if sent == nil || sent.ID != "1700000000.000500" {
		t.Fatalf("sent = %+v, want the posted message", sent)
	}
	posts := b.api.callsTo("chat.postMessage")
	if len(posts) != 1 || posts[0].Args.Get("markdown_text") != "Hello there" {
		t.Errorf("postMessage calls = %v", posts)
	}
	if _, ok := b.adapter.noNativeStreaming.Load(""); !ok {
		t.Error("native streaming not marked broken")
	}
	if sent, _ := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words("again"), chat.StreamOptions{}); sent != nil {
		t.Error("a later stream still used native streaming")
	}
}

func TestStreamContinuesALongReplyInANewMessage(t *testing.T) {
	b := newTestBot(t, Config{StreamSegmentMaxAge: time.Minute})
	clock := time.Unix(1_700_000_000, 0)
	b.adapter.now = func() time.Time { return clock }
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		first := "```go\n" + strings.Repeat("x := 1\n", 50)
		if !yield(chat.TextChunk(first), nil) {
			return
		}
		// Past the max age and the grace period, inside the code block:
		// the segment is cut at a line break and the fence reopened.
		clock = clock.Add(2 * time.Minute)
		if !yield(chat.TextChunk(strings.Repeat("y := 2\n", 50)+"z :="), nil) {
			return
		}
		yield(chat.TextChunk(" 3\n```\n\nAfter."), nil)
	}
	sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	res := sent.Raw.(*StreamResult)
	if len(res.MessageIDs) != 2 {
		t.Fatalf("MessageIDs = %v, want two messages", res.MessageIDs)
	}
	if n := len(b.api.callsTo("chat.startStream")); n != 2 {
		t.Errorf("chat.startStream called %d times, want 2", n)
	}
	segments := b.api.streamedSegments()
	if len(segments) != 2 {
		t.Fatalf("segments = %q", segments)
	}
	if !strings.HasSuffix(segments[0], "```") || strings.Count(segments[0], "```")%2 != 0 {
		t.Errorf("first message does not close its code fence: %q", segments[0])
	}
	if segments[1] != "```go\nz := 3\n```\n\nAfter." || !strings.HasSuffix(segments[1], "```\n\nAfter.") {
		t.Errorf("second message does not reopen the code fence: %q", segments[1])
	}
}

func TestStreamWaitsOutARateLimit(t *testing.T) {
	b := newTestBot(t, Config{})
	refused := false
	b.api.respond("chat.appendStream", func(url.Values) any {
		if !refused {
			refused = true
			return tooManyRequests{}
		}
		return map[string]any{"ok": true}
	})
	text := strings.Repeat("One line of a long reply.\n", 40)
	if _, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words(text), chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	if !refused {
		t.Fatal("chat.appendStream was not called")
	}
	stops := b.api.callsTo("chat.stopStream")
	if len(stops) != 1 {
		t.Fatalf("chat.stopStream called %d times, want 1", len(stops))
	}
	// The refused call is recorded too, so count the reply's last line.
	if got := b.api.streamedText(); !strings.HasSuffix(got, "One line of a long reply.\n") {
		t.Errorf("streamed text ends in %q", got[max(0, len(got)-40):])
	}
}

// The reply is in the thread although Slack failed to end it.
func TestStreamThatCannotBeStoppedReturnsItsMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("chat.stopStream", func(url.Values) any { return map[string]any{"ok": false, "error": "internal_error"} })
	text := strings.Repeat("One line of a long reply.\n", 40)
	sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", words(text), chat.StreamOptions{})
	if platformCode(err) != "internal_error" || sent == nil || sent.ID == "" {
		t.Errorf("Stream = %+v, %v; want the message and Slack's error", sent, err)
	}
}

func TestStreamThatFailsKeepsWhatArrived(t *testing.T) {
	errModel := errors.New("model overloaded")
	text := strings.Repeat("One line of a long reply.\n", 40) + "and half a"
	tests := []struct {
		name    string
		text    string
		respond map[string]string // Slack's error for a method
		posted  bool              // by post-and-edit
		none    bool              // nothing is left in the thread
	}{
		{name: "long", text: text},
		{name: "still in the buffer", text: "Half a sen"},
		{name: "nothing arrived", none: true},
		{name: "fallen back", text: text, respond: map[string]string{"chat.startStream": "feature_not_enabled"}, posted: true},
		{name: "stopped by the user", text: text, respond: map[string]string{"chat.stopStream": "stopped_by_user"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			for method, code := range tt.respond {
				b.api.respond(method, func(url.Values) any { return map[string]any{"ok": false, "error": code} })
			}
			chunks := func(yield func(chat.StreamChunk, error) bool) {
				stopped := false
				words(tt.text)(func(c chat.StreamChunk, err error) bool {
					stopped = !yield(c, err)
					return !stopped
				})
				if !stopped {
					yield(chat.StreamChunk{}, errModel)
				}
			}
			sent, err := b.adapter.Stream(t.Context(), "slack:D1:1700000000.000100", chunks, chat.StreamOptions{FeedbackButtons: true})
			if !errors.Is(err, errModel) {
				t.Errorf("error = %v, want the model's", err)
			}
			if tt.none {
				if sent != nil || len(b.api.callsTo("chat.startStream")) != 0 {
					t.Errorf("sent = %+v, want nothing", sent)
				}
				return
			}
			if sent == nil {
				t.Fatal("no message returned with the error")
			}
			if tt.posted {
				edits := b.api.callsTo("chat.update")
				if len(edits) == 0 || edits[len(edits)-1].Args.Get("markdown_text") != tt.text {
					t.Errorf("edits = %v, want the last one to hold the whole text", edits)
				}
				return
			}
			if got := b.api.streamedText(); got != tt.text {
				t.Errorf("streamed %d bytes, want all %d that arrived", len(got), len(tt.text))
			}
			stops := b.api.callsTo("chat.stopStream")
			if len(stops) != 1 || stops[0].Args.Has("blocks") {
				t.Errorf("stopStream calls = %v, want one without feedback buttons", stops)
			}
		})
	}
}

func TestStreamResolvesAMentionSplitAcrossChunks(t *testing.T) {
	b := newTestBot(t, Config{})
	b.mustServe(b.signedJSON(mentionEvent("Ev1", "hi")))
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("Thanks @al"), nil) && yield(chat.TextChunk("ice for this"), nil)
	}
	if _, err := b.adapter.Stream(t.Context(), "slack:C1:1700000000.000100", chunks, chat.StreamOptions{Platform: StreamOptions{RecipientUserID: "U1", RecipientTeamID: "T0"}}); err != nil {
		t.Fatal(err)
	}
	if got := b.api.streamedText(); got != "Thanks <@U1> for this" {
		t.Errorf("streamed %q, want a mention of Alice", got)
	}
}

const testSigningSecret = "test-signing-secret"

// testBot is a Chat with a Slack adapter that talks to a fake Slack API.
type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeSlack
}

func TestStreamWithoutTextPostsNothing(t *testing.T) {
	for _, text := range []string{"", " \n\n"} {
		b := newTestBot(t, Config{})
		sent, err := b.adapter.Stream(t.Context(), "slack:D1:1.1", words(text), chat.StreamOptions{FeedbackButtons: true})
		if err != nil || sent == nil || sent.ID != "" || sent.ThreadID != "slack:D1:1.1" {
			t.Errorf("%q: sent %+v, %v; want a message without an ID", text, sent, err)
		}
		if n := len(b.api.messages); n != 0 {
			t.Errorf("%q: %d messages, want none", text, n)
		}
	}
}

func newTestBot(t *testing.T, cfg Config) *testBot { return newTestBotWith(t, cfg, nil) }

// newTestBotWith is newTestBot with changes to the Chat's configuration.
func newTestBotWith(t *testing.T, cfg Config, change func(*chat.Config)) *testBot {
	t.Helper()
	api := newFakeSlack(t)
	cfg.BotToken = "xoxb-test"
	cfg.SigningSecret = testSigningSecret
	cfg.BotUserID = "UBOT"
	cfg.APIURL = api.srv.URL + "/api/"
	a := New(cfg)
	a.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	config := chat.Config{
		UserName: "bot",
		Adapters: []chat.Adapter{a},
		State:    memory.New(),
		Go:       func(task func()) { task() },
		Logger:   slog.New(slog.DiscardHandler),
		OnError:  func(_ context.Context, err error) { t.Errorf("chat error: %v", err) },
	}
	if change != nil {
		change(&config)
	}
	c, err := chat.New(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return &testBot{t: t, chat: c, adapter: a, api: api}
}

func (b *testBot) serve(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	b.chat.Webhook("slack").ServeHTTP(w, r)
	return w
}

func (b *testBot) mustServe(r *http.Request) *httptest.ResponseRecorder {
	b.t.Helper()
	w := b.serve(r)
	if w.Code != http.StatusOK {
		b.t.Fatalf("webhook status %d: %s", w.Code, w.Body.String())
	}
	return w
}

func (b *testBot) signedJSON(body string) *http.Request {
	return signedRequest(body, "application/json")
}

func (b *testBot) signedForm(form url.Values) *http.Request {
	return signedRequest(form.Encode(), "application/x-www-form-urlencoded")
}

// mentionEvent is an app_mention event in thread 1700000000.000100 of C1.
func mentionEvent(eventID, text string) string {
	ev, _ := json.Marshal(map[string]any{
		"type": "event_callback", "team_id": "T0", "event_id": eventID,
		"event": map[string]any{
			"type": "app_mention", "user": "U1", "text": text, "channel": "C1",
			"ts": "1700000000.000200", "thread_ts": "1700000000.000100",
		},
	})
	return string(ev)
}

// words streams text a few characters at a time.
func words(text string) func(yield func(chat.StreamChunk, error) bool) {
	return func(yield func(chat.StreamChunk, error) bool) {
		for len(text) > 0 {
			n := min(7, len(text))
			if !yield(chat.TextChunk(text[:n]), nil) {
				return
			}
			text = text[n:]
		}
	}
}

func signedRequest(body, contentType string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/slack/events", strings.NewReader(body))
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("X-Slack-Request-Timestamp", ts)
	r.Header.Set("X-Slack-Signature", sign(testSigningSecret, ts, body))
	return r
}

func sign(secret, ts, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + ts + ":" + body))
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

// fakeSlack is a Slack Web API that records calls. It answers with canned
// responses, but for posting and streaming it keeps the messages and refuses
// what the real one does, unless a test sets a response of its own.
type fakeSlack struct {
	srv *httptest.Server
	now func() time.Time

	mu        sync.Mutex
	calls     []apiCall
	responses map[string]func(url.Values) any
	messages  []*fakeMessage
}

type apiCall struct {
	Method string
	Args   url.Values
	Auth   string
}

// fakeMessage is a message the fake Slack has.
type fakeMessage struct {
	ts, text  string
	streaming bool
	startedAt time.Time
	size      int               // of the text streamed so far
	tasks     map[string]string // the status of each task shown
}

func newFakeSlack(t *testing.T) *fakeSlack {
	f := &fakeSlack{now: time.Now, responses: map[string]func(url.Values) any{
		"auth.test": func(url.Values) any {
			return map[string]any{"ok": true, "user_id": "UBOT", "bot_id": "B1", "user": "bot"}
		},
		"users.info": func(v url.Values) any {
			return map[string]any{"ok": true, "user": map[string]any{
				"id": v.Get("user"), "name": "alice", "real_name": "Alice A", "tz": "Europe/Berlin",
				"profile": map[string]any{"display_name": "alice", "real_name": "Alice A"},
			}}
		},
	}}
	f.responses["chat.postMessage"] = f.post
	f.responses["chat.update"] = f.update
	f.responses["chat.delete"] = f.delete
	f.responses["chat.startStream"] = f.startStream
	f.responses["chat.appendStream"] = f.appendStream
	f.responses["chat.stopStream"] = f.stopStream
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		args, _ := url.ParseQuery(string(body))
		method := strings.TrimPrefix(r.URL.Path, "/api/")
		f.mu.Lock()
		f.calls = append(f.calls, apiCall{Method: method, Args: args, Auth: r.Header.Get("Authorization")})
		respond := f.responses[method]
		f.mu.Unlock()
		var res any = map[string]any{"ok": true}
		if respond != nil {
			res = respond(args)
		}
		if _, ok := res.(tooManyRequests); ok {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSlack) post(v url.Values) any {
	if code := contentError(v); code != "" {
		return slackError(code)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.add("5")
	m.text = v.Get("markdown_text")
	return map[string]any{"ok": true, "channel": v.Get("channel"), "ts": m.ts}
}

func (f *fakeSlack) update(v url.Values) any {
	if code := contentError(v); code != "" {
		return slackError(code)
	}
	if utf16.Len(v.Get("text")) > 4000 {
		return slackError("msg_too_long")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if m := f.message(v.Get("ts")); m != nil {
		m.text = v.Get("markdown_text")
	}
	return map[string]any{"ok": true, "channel": v.Get("channel"), "ts": v.Get("ts")}
}

func (f *fakeSlack) delete(v url.Values) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = slices.DeleteFunc(f.messages, func(m *fakeMessage) bool { return m.ts == v.Get("ts") })
	return map[string]any{"ok": true}
}

func (f *fakeSlack) startStream(v url.Values) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case v.Get("thread_ts") == "":
		return slackError("invalid_thread_ts")
	case !strings.HasPrefix(v.Get("channel"), "D") && v.Get("recipient_user_id") == "":
		return slackError("missing_recipient_user_id")
	case !strings.HasPrefix(v.Get("channel"), "D") && v.Get("recipient_team_id") == "":
		return slackError("missing_recipient_team_id")
	}
	m := &fakeMessage{streaming: true, startedAt: f.now(), tasks: map[string]string{}}
	if code := m.stream(v); code != "" {
		return slackError(code)
	}
	added := f.add("9")
	m.ts = added.ts
	*added = *m
	return map[string]any{"ok": true, "channel": v.Get("channel"), "ts": m.ts}
}

func (f *fakeSlack) appendStream(v url.Values) any {
	if !v.Has("chunks") {
		return slackError("markdown_text_or_chunks_required")
	}
	return f.toStream(v, false)
}

func (f *fakeSlack) stopStream(v url.Values) any { return f.toStream(v, true) }

func (f *fakeSlack) toStream(v url.Values, stop bool) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.message(v.Get("ts"))
	if m == nil {
		return slackError("message_not_found")
	}
	if f.now().Sub(m.startedAt) >= 10*time.Minute {
		m.streaming = false
	}
	if !m.streaming {
		return slackError("message_not_in_streaming_state")
	}
	if code := m.stream(v); code != "" {
		return slackError(code)
	}
	m.streaming = !stop
	return map[string]any{"ok": true, "channel": v.Get("channel"), "ts": m.ts}
}

// add adds a message whose ts ends in kind and its number.
func (f *fakeSlack) add(kind string) *fakeMessage {
	m := &fakeMessage{ts: fmt.Sprintf("1700000000.000%s%02d", kind, len(f.messages))}
	f.messages = append(f.messages, m)
	return m
}

func (f *fakeSlack) message(ts string) *fakeMessage {
	for _, m := range f.messages {
		if m.ts == ts {
			return m
		}
	}
	return nil
}

// stream adds the chunks of a streaming call to m, or returns the error of a
// call Slack refuses as a whole.
func (m *fakeMessage) stream(v url.Values) (code string) {
	if v.Has("markdown_text") {
		return "streaming_mode_mismatch" // the adapter always uses chunks
	}
	if !v.Has("chunks") {
		return ""
	}
	var chunks []struct{ Type, Text, ID, Title, Status string }
	if json.Unmarshal([]byte(v.Get("chunks")), &chunks) != nil || len(chunks) == 0 {
		return "invalid_chunks"
	}
	text, tasks := "", maps.Clone(m.tasks)
	for _, c := range chunks {
		switch {
		case c.Type == "markdown_text" && c.Text != "":
			text += c.Text
		case c.Type == "task_update" && c.ID != "" && c.Title != "" && c.Status != "":
			tasks[c.ID] = c.Status
		case c.Type == "plan_update" && c.Title != "":
		default:
			return "invalid_chunks"
		}
	}
	size := m.size + utf16.Len(text)
	if size > maxMarkdownText {
		return "msg_too_long"
	}
	if len(tasks) > 50 {
		return "invalid_chunks"
	}
	m.text, m.size, m.tasks = m.text+text, size, tasks
	return ""
}

// contentError returns Slack's error for a message without content or with
// more than it takes, or "".
func contentError(v url.Values) string {
	switch {
	case v.Get("channel") == "":
		return "channel_not_found"
	case utf16.Len(v.Get("markdown_text")) > maxMarkdownText:
		return "msg_too_long"
	case strings.TrimSpace(v.Get("markdown_text")+v.Get("text")+v.Get("blocks")) == "":
		return "no_text"
	}
	return ""
}

func slackError(code string) map[string]any { return map[string]any{"ok": false, "error": code} }

// tooManyRequests is a response that refuses the call with HTTP 429.
type tooManyRequests struct{}

func (f *fakeSlack) respond(method string, h func(url.Values) any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses[method] = h
}

func (f *fakeSlack) callsTo(method string) []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []apiCall
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// streamedText joins the text of every streaming call.
func (f *fakeSlack) streamedText() string {
	return strings.Join(f.streamedSegments(), "")
}

// streamedSegments returns the text streamed into each message.
func (f *fakeSlack) streamedSegments() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var segments []string
	for _, c := range f.calls {
		switch c.Method {
		case "chat.startStream":
			segments = append(segments, "")
		case "chat.appendStream", "chat.stopStream":
		default:
			continue
		}
		var chunks []map[string]any
		_ = json.Unmarshal([]byte(c.Args.Get("chunks")), &chunks)
		for _, ch := range chunks {
			if ch["type"] == "markdown_text" {
				segments[len(segments)-1] += ch["text"].(string)
			}
		}
	}
	return segments
}
