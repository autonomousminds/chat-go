package teams

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"iter"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/cutcall"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDRoundTrip(t *testing.T) {
	tests := []struct {
		id       ThreadID
		wantType bool // whether the encoded ID keeps the type
		dm       bool
	}{
		{ThreadID{ConversationID: "a:1xyz", ServiceURL: "https://smba.trafficmanager.net/teams/", ConversationType: Personal}, false, true},
		{ThreadID{ConversationID: "19:abc@thread.tacv2;messageid=123", ServiceURL: "https://s", ConversationType: Channel}, false, false},
		{ThreadID{ConversationID: "19:abc@thread.v2", ServiceURL: "https://s", ConversationType: GroupChat}, false, false},
		{ThreadID{ConversationID: "19:abc@thread.v2", ServiceURL: "https://s", ConversationType: Personal}, true, true},
		{ThreadID{ConversationID: "19:abc@thread.v2", ServiceURL: "https://s"}, false, false},
	}
	for _, tt := range tests {
		s := tt.id.String()
		if got := strings.Count(s, ":") == 3; got != tt.wantType {
			t.Errorf("%+v encodes as %q; type kept = %v, want %v", tt.id, s, got, tt.wantType)
		}
		back, err := DecodeThreadID(s)
		if err != nil {
			t.Fatalf("DecodeThreadID(%q): %v", s, err)
		}
		if back.ConversationID != tt.id.ConversationID || back.ServiceURL != tt.id.ServiceURL {
			t.Errorf("round trip of %+v = %+v", tt.id, back)
		}
		if back.isPersonal() != tt.dm {
			t.Errorf("%+v: isPersonal = %v, want %v", tt.id, back.isPersonal(), tt.dm)
		}
	}
	for _, bad := range []string{"slack:a:b", "teams:a", "teams:YQ:Yg:weird", "teams:!!:Yg"} {
		if _, err := DecodeThreadID(bad); err == nil {
			t.Errorf("DecodeThreadID(%q) succeeded", bad)
		}
	}
}

func TestWebhookRejectsBadTokens(t *testing.T) {
	b := newTestBot(t, Config{})
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	tests := []struct {
		name    string
		token   string
		channel string
	}{
		{"no token", "", ""},
		{"wrong audience", b.token(claims{"aud": "someone-else"}), ""},
		{"wrong issuer", b.token(claims{"iss": "https://evil.example"}), ""},
		{"expired", b.token(claims{"exp": time.Now().Add(-time.Hour).Unix()}), ""},
		{"other service URL", b.token(claims{"serviceurl": "https://elsewhere.example"}), ""},
		{"unknown signer", signToken(other, "other-key", b.claims(nil)), ""},
		{"key not endorsed for the channel", b.token(nil), "skype"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			act := b.activity(messageActivity("hi"))
			if tt.channel != "" {
				act["channelId"] = tt.channel
			}
			w := b.serve(act, tt.token)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", w.Code)
			}
		})
	}
}

func TestMessageRepliesInConversation(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		_, err := th.Post(ctx, chat.PostableMessage{Body: chat.MarkdownBody("Hi **there** {{emoji:wave}}"), AIGenerated: true})
		return err
	})
	b.mustServe(b.activity(messageActivity("<at>Bot</at> hello <b>world</b>")))
	if got == nil {
		t.Fatal("mention handler did not run")
	}
	if got.Text != "@Bot hello world" || got.Author.UserName != "Alice" || got.Author.IsMe {
		t.Errorf("message = %q by %+v", got.Text, got.Author)
	}
	sends := b.api.callsTo("POST", "/v3/conversations/19:chat@thread.v2/activities")
	if len(sends) != 1 {
		t.Fatalf("sent %d activities, want 1: %v", len(sends), b.api.all())
	}
	s := sends[0]
	if s.Body["text"] != "Hi **there** 👋" || s.Body["textFormat"] != "markdown" {
		t.Errorf("activity = %v", s.Body)
	}
	if !strings.Contains(mustJSON(t, s.Body["entities"]), "AIGeneratedContent") {
		t.Errorf("entities = %v, want the AI label", s.Body["entities"])
	}
	if s.Auth != "Bearer bot-token" {
		t.Errorf("Authorization = %q", s.Auth)
	}
}

func TestOpenDMWithAnUnknownUser(t *testing.T) {
	b := newTestBot(t, Config{})
	if _, err := b.adapter.OpenDM(t.Context(), "29:new-user"); err == nil {
		t.Fatal("OpenDM of a user the bot has not met in a multi-tenant app: want an error")
	}
	threadID, err := b.adapter.OpenDMWith(t.Context(), "aad-object-id", DMOptions{TenantID: "tenant-1", ServiceURL: b.api.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	creates := b.api.callsTo("POST", "/v3/conversations")
	if len(creates) != 1 {
		t.Fatalf("created %d conversations, want 1", len(creates))
	}
	if c := creates[0].Body; c["tenantId"] != "tenant-1" || !strings.Contains(mustJSON(t, c["members"]), "aad-object-id") {
		t.Errorf("conversation = %v", c)
	}
	th, err := DecodeThreadID(threadID)
	if err != nil || th.ConversationID != "act-1" || th.ServiceURL != b.api.srv.URL {
		t.Errorf("thread = %+v, %v", th, err)
	}
}

func TestOpenDMFallsBackToTheCloudsConnector(t *testing.T) {
	b := newTestBot(t, Config{AppTenantID: "tenant-1"})
	b.adapter.cloud.ServiceURL = USGovCloud.ServiceURL
	b.adapter.cfg.APIURL = b.api.srv.URL // the fake stands in for the connector
	threadID, err := b.adapter.OpenDMWith(t.Context(), "aad-object-id", DMOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if th, _ := DecodeThreadID(threadID); th.ServiceURL != "https://smba.infra.gov.teams.microsoft.us/teams" {
		t.Errorf("service URL %q, want GCC High's", th.ServiceURL)
	}
}

func TestCardActionInvoke(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []chat.ActionEvent
	var mu sync.Mutex
	record := func(_ context.Context, e *chat.ActionEvent) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, *e)
		return nil
	}
	b.chat.OnAction("approve", record)
	b.chat.OnAction("status", record)
	b.chat.OnAction("note", record)

	act := invokeActivity("adaptiveCard/action", map[string]any{"action": map[string]any{"type": "Action.Submit",
		"data": map[string]any{"actionId": "approve", "value": "v1", "note": "ok", "count": 3}}})
	w := b.mustServe(b.activity(act))
	if !strings.Contains(w.Body.String(), `"value":"OK"`) {
		t.Errorf("invoke response = %s, want the OK acknowledgement", w.Body.String())
	}
	if len(got) != 1 || got[0].Value != "v1" || got[0].Values["note"] != "ok" || got[0].Values["count"] != "3" {
		t.Fatalf("actions = %+v", got)
	}

	got = nil
	act = invokeActivity("adaptiveCard/action", map[string]any{"action": map[string]any{
		"data": map[string]any{"actionId": AutoSubmitActionID, "status": "on", "note": "x"}}})
	b.mustServe(b.activity(act))
	if len(got) != 2 {
		t.Fatalf("auto-submit delivered %d actions, want one per input", len(got))
	}
}

func TestQuestionCardWithCheckboxes(t *testing.T) {
	c := &card.Card{Title: "Which regions?", Children: []card.Child{
		card.Actions{card.Checkboxes{ID: "regions", Label: "Regions", Options: []card.Option{{Label: "EU", Value: "eu"}, {Label: "US", Value: "us"}, {Label: "Paris", Value: "Paris, France"}}, InitialOptions: []string{"eu"}}},
		card.TextInput{ID: "notes", Label: "Anything else?", Optional: true},
		card.Actions{card.Button{ID: "submit", Label: "Submit"}},
	}}
	ac, err := CardToAdaptiveCard(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := mustJSON(t, ac)
	for _, want := range []string{`"isMultiSelect":true`, `"value":"eu"`, `"value":"Paris%2C France"`, `"type":"Input.Text"`, `"chatMultiInputs":["regions"]`} {
		if !strings.Contains(got, want) {
			t.Errorf("card lacks %s: %s", want, got)
		}
	}

	b := newTestBot(t, Config{})
	var e *chat.ActionEvent
	b.chat.OnAction("submit", func(_ context.Context, got *chat.ActionEvent) error { e = got; return nil })
	act := invokeActivity("adaptiveCard/action", map[string]any{"action": map[string]any{"type": "Action.Submit",
		"data": map[string]any{"actionId": "submit", "regions": "eu,Paris%2C France", "notes": "soon", multiInputsKey: []any{"regions"}}}})
	b.mustServe(b.activity(act))
	if e == nil {
		t.Fatal("submit handler did not run")
	}
	if e.Values["notes"] != "soon" || strings.Join(e.MultiValues["regions"], "|") != "eu|Paris, France" {
		t.Errorf("values = %v, multi = %v", e.Values, e.MultiValues)
	}
	if _, ok := e.Values["regions"]; ok {
		t.Errorf("values carry the multi-choice input as well: %v", e.Values)
	}
	if _, ok := e.Values[multiInputsKey]; ok {
		t.Errorf("values carry the reserved key: %v", e.Values)
	}
}

func TestNativeAdaptiveCard(t *testing.T) {
	b := newTestBot(t, Config{})
	ac := Object{"type": "AdaptiveCard", "version": "1.5", "body": []Object{{"type": "TextBlock", "text": "raw card"}}}
	if _, err := b.adapter.PostMessage(t.Context(), ThreadID{ConversationID: "a:1xyz", ServiceURL: b.api.srv.URL, ConversationType: Personal}.String(), chat.PostableMessage{Body: chat.NativeBody{Message: ac, FallbackText: "raw"}, Attachments: []chat.Attachment{{URL: "https://example.com/report.pdf", Name: "report.pdf"}}}); err != nil {
		t.Fatal(err)
	}
	all := b.api.all()
	last := all[len(all)-1]
	if got := mustJSON(t, last.Body["attachments"]); !strings.Contains(got, "raw card") || !strings.Contains(got, adaptiveCardType) || !strings.Contains(got, "report.pdf") {
		t.Errorf("attachments = %s", got)
	}
}

func TestDialogOpensAndValidates(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnAction("feedback", func(ctx context.Context, e *chat.ActionEvent) error {
		_, err := e.OpenModal(&card.Modal{CallbackID: "fb", Title: "Feedback", Children: []card.ModalChild{
			card.TextInput{ID: "message", Label: "Message"},
		}})
		return err
	})
	b.chat.OnModalSubmit("fb", func(ctx context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		if e.Values["message"] != "short" {
			t.Errorf("values = %v", e.Values)
		}
		return chat.ModalResponse{Action: chat.ModalErrors, Errors: map[string]string{"message": "Say more"}}, nil
	})
	w := b.mustServe(b.activity(invokeActivity("task/fetch", map[string]any{"data": map[string]any{"actionId": "feedback", "msteams": map[string]any{"type": "task/fetch"}}})))
	var opened struct {
		Task struct {
			Type  string
			Value struct {
				Title string
				Card  struct{ Content map[string]any }
			}
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &opened); err != nil || opened.Task.Type != "continue" || opened.Task.Value.Title != "Feedback" {
		t.Fatalf("task/fetch response = %s", w.Body.String())
	}
	actions := opened.Task.Value.Card.Content["actions"].([]any)
	data := actions[0].(map[string]any)["data"].(map[string]any)
	if data["__callbackId"] != "fb" || data["__contextId"] == "" {
		t.Fatalf("submit data = %v", data)
	}

	data["message"] = "short"
	w = b.mustServe(b.activity(invokeActivity("task/submit", map[string]any{"data": data})))
	if !strings.Contains(w.Body.String(), "Say more") {
		t.Errorf("task/submit response = %s, want the error", w.Body.String())
	}
}

func TestDialogWithMultiChoiceInputs(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnAction("plan", func(_ context.Context, e *chat.ActionEvent) error {
		_, err := e.OpenModal(&card.Modal{CallbackID: "plan", Children: []card.ModalChild{
			card.Checkboxes{ID: "days", Label: "Days", Options: []card.Option{{Label: "Mon", Value: "mon"}, {Label: "Tue, late", Value: "tue,late"}}, InitialOptions: []string{"tue,late"}},
			card.MultiSelect{ID: "teams", Label: "Teams", Options: []card.Option{{Label: "A", Value: "a"}}, Optional: true},
		}})
		return err
	})
	var got *chat.ModalSubmitEvent
	b.chat.OnModalSubmit("plan", func(_ context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		got = e
		return chat.ModalResponse{Action: chat.ModalUpdate, Modal: &card.Modal{CallbackID: "done"}}, nil
	})
	type dialog struct {
		Task struct {
			Value struct {
				Title string
				Card  struct {
					Content struct {
						Body    []map[string]any
						Actions []struct{ Data map[string]any }
					}
				}
			}
		}
	}
	var opened dialog
	w := b.mustServe(b.activity(invokeActivity("task/fetch", map[string]any{"data": map[string]any{"actionId": "plan"}})))
	if err := json.Unmarshal(w.Body.Bytes(), &opened); err != nil {
		t.Fatal(err)
	}
	content := opened.Task.Value.Card.Content
	if len(content.Body) != 2 || content.Body[0]["isMultiSelect"] != true || content.Body[0]["value"] != "tue%2Clate" {
		t.Fatalf("dialog inputs = %v", content.Body)
	}

	data := content.Actions[0].Data
	data["days"], data["teams"] = "mon,tue%2Clate", ""
	w = b.mustServe(b.activity(invokeActivity("task/submit", map[string]any{"data": data})))
	if got == nil || !slices.Equal(got.MultiValues["days"], []string{"mon", "tue,late"}) || len(got.Values) != 0 {
		t.Errorf("submission = %+v", got)
	}
	var updated dialog
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil || updated.Task.Value.Title == "" {
		t.Errorf("an update without a title = %s, %v", w.Body.String(), err)
	}
}

func TestReactionEmojiReversesReactionType(t *testing.T) {
	a := New(Config{})
	for name := range teamsReactions {
		if got := a.reactionEmoji(a.reactionType(name)); got != name {
			t.Errorf("%s comes back as %s", name, got)
		}
	}
	for reaction, want := range map[string]chat.Emoji{
		"like":                           chat.EmojiThumbsUp,
		"like-tone2":                     chat.EmojiThumbsUp,
		"yes":                            chat.EmojiThumbsUp,
		"no":                             chat.EmojiThumbsDown,
		"praying":                        chat.EmojiPray,
		"clappinghands":                  chat.EmojiClap,
		"heart":                          chat.EmojiHeart,
		"1f525_fire":                     chat.EmojiFire,
		"1f44b_wavinghand-tone3":         chat.EmojiWave,
		"smileeyes":                      chat.EmojiSmile,
		"26a0_warning":                   chat.EmojiWarning,
		"1f468_200d_1f9b0_maleredhaired": "1f468_200d_1f9b0_maleredhaired",
		"stareyes":                       "stareyes",
	} {
		if got := a.reactionEmoji(reaction); got != want {
			t.Errorf("%s = %s, want %s", reaction, got, want)
		}
	}
}

func TestReactionsAndFeedback(t *testing.T) {
	b := newTestBot(t, Config{})
	var reactions []chat.ReactionEvent
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		reactions = append(reactions, *e)
		return nil
	})
	var feedback *chat.ActionEvent
	b.chat.OnAction(FeedbackActionID, func(_ context.Context, e *chat.ActionEvent) error {
		feedback = e
		return nil
	})
	act := messageActivity("")
	act["type"] = "messageReaction"
	act["replyToId"] = "m1"
	act["reactionsAdded"] = []any{map[string]any{"type": "like"}}
	b.mustServe(b.activity(act))
	if len(reactions) != 1 || reactions[0].Emoji != chat.EmojiThumbsUp || !reactions[0].Added || reactions[0].MessageID != "m1" {
		t.Errorf("reactions = %+v", reactions)
	}

	fb := invokeActivity("message/submitAction", map[string]any{"actionName": "feedback",
		"actionValue": map[string]any{"reaction": "dislike", "feedback": `{"feedbackText":"Wrong answer"}`}})
	fb["replyToId"] = "m2"
	b.mustServe(b.activity(fb))
	if feedback == nil || feedback.Value != "negative" || feedback.Values["feedback"] != "Wrong answer" || feedback.MessageID != "m2" {
		t.Errorf("feedback = %+v", feedback)
	}
}

func TestEventsSentAgainAreDropped(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []string
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = append(got, fmt.Sprint(e.RawEmoji, " ", e.Added))
		return nil
	})
	b.chat.OnAction("", func(_ context.Context, e *chat.ActionEvent) error {
		got = append(got, e.ActionID)
		return nil
	})
	reaction := messageActivity("")
	reaction["type"], reaction["id"] = "messageReaction", "f:1"
	reaction["reactionsAdded"] = []any{map[string]any{"type": "like"}, map[string]any{"type": "heart"}}
	reaction["reactionsRemoved"] = []any{map[string]any{"type": "sad"}}
	submit := messageActivity("")
	submit["id"], submit["value"] = "f:2", map[string]any{"actionId": AutoSubmitActionID, "size": "L", "color": "red"}
	for _, act := range []map[string]any{reaction, reaction, submit, submit} {
		b.mustServe(b.activity(act))
	}
	if want := []string{"like true", "heart true", "sad false", "color", "size"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want each once: %q", got, want)
	}
}

func TestRateLimitIsWaitedOut(t *testing.T) {
	b := newTestBot(t, Config{})
	calls := 0
	b.api.fail = func(w http.ResponseWriter, _ connectorCall) bool {
		if calls++; calls > 1 {
			return false
		}
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	if _, err := b.adapter.PostMessage(t.Context(), b.personalThread(), chat.Text("hi")); err != nil || calls != 2 {
		t.Errorf("posting: %v after %d calls, want it to work the second time", err, calls)
	}
	calls = 0
	if err := b.adapter.StartTyping(t.Context(), b.personalThread(), chat.TypingOptions{}); !errors.Is(err, chat.ErrRateLimited) || calls != 1 {
		t.Errorf("typing: %v after %d calls, want it given up at once", err, calls)
	}
}

func TestStreamInAOneToOneChat(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := time.Unix(1_700_000_000, 0)
	b.adapter.now = func() time.Time { return clock }
	threadID := ThreadID{ConversationID: "a:personal", ServiceURL: b.api.srv.URL, ConversationType: Personal}.String()
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"Hello", " there", ", friend"} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
			clock = clock.Add(2 * time.Second)
		}
	}
	sent, err := b.adapter.Stream(t.Context(), threadID, chunks, chat.StreamOptions{FeedbackButtons: true})
	if err != nil {
		t.Fatal(err)
	}
	calls := b.api.callsTo("POST", "/v3/conversations/a:personal/activities")
	if len(calls) != 4 {
		t.Fatalf("sent %d activities, want 3 updates and the final message", len(calls))
	}
	for i, c := range calls[:3] {
		cd := c.Body["channelData"].(map[string]any)
		if c.Body["type"] != "typing" || cd["streamSequence"] != float64(i+1) {
			t.Errorf("update %d = %v", i, c.Body)
		}
		if i > 0 && cd["streamId"] != "act-1" {
			t.Errorf("update %d lacks the stream ID: %v", i, cd)
		}
	}
	final := calls[3].Body
	cd := final["channelData"].(map[string]any)
	if final["type"] != "message" || final["text"] != "Hello there, friend" || cd["streamType"] != "final" || cd["feedbackLoop"] == nil {
		t.Errorf("final = %v", final)
	}
	if sent.ID != "act-1" {
		t.Errorf("sent.ID = %q", sent.ID)
	}
}

func TestStreamKeepsWhatTeamsAcceptedAsAPrefix(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := time.Unix(1_700_000_000, 0)
	b.adapter.now = func() time.Time { return clock }
	threadID := ThreadID{ConversationID: "a:personal", ServiceURL: b.api.srv.URL, ConversationType: Personal}.String()
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"Hello {{emoji:wa", "ve}} there {", "{emoji:thumbs_up}}"} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
			clock = clock.Add(2 * time.Second)
		}
	}
	if _, err := b.adapter.Stream(t.Context(), threadID, chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, c := range b.api.callsTo("POST", "/v3/conversations/a:personal/activities") {
		texts = append(texts, c.Body["text"].(string))
	}
	want := []string{"Hello ", "Hello 👋 there ", "Hello 👋 there 👍", "Hello 👋 there 👍"}
	if !slices.Equal(texts, want) {
		t.Errorf("texts %q, want %q", texts, want)
	}
}

func TestStreamSendsAtMostOneRequestASecond(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := time.Unix(1_700_000_000, 0)
	b.adapter.now = func() time.Time { return clock }
	var waited time.Duration
	b.adapter.sleep = func(ctx context.Context, d time.Duration) error {
		if waitsForChunks(ctx) {
			<-ctx.Done()
			return ctx.Err()
		}
		if d > 0 {
			waited += d
			clock = clock.Add(d)
		}
		return nil
	}
	threadID := ThreadID{ConversationID: "a:personal", ServiceURL: b.api.srv.URL, ConversationType: Personal}.String()
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"a", "b", "c"} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
			clock = clock.Add(600 * time.Millisecond)
		}
	}
	// The Chat's default interval is half a second, twice Teams' limit.
	if _, err := b.adapter.Stream(t.Context(), threadID, chunks, chat.StreamOptions{UpdateInterval: 500 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	calls := b.api.callsTo("POST", "/v3/conversations/a:personal/activities")
	if len(calls) != 3 {
		t.Fatalf("sent %d activities, want updates at 0s and 1.2s and the final message", len(calls))
	}
	if waited != 400*time.Millisecond {
		t.Errorf("waited %v before the final message, want 400ms", waited)
	}
}

func TestStreamSurvivesFailedUpdates(t *testing.T) {
	refuse := func(status int, message string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "3")
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":{"code":"ContentStreamNotAllowed","message":"`+message+`"}}`)
		}
	}
	tests := []struct {
		name string
		fail map[int]func(http.ResponseWriter) // by call, from 1
		want string                            // each call's method, activity type and stream sequence
	}{
		{"server error", map[int]func(http.ResponseWriter){2: refuse(500, "oops")},
			"POST typing 1, POST typing 2, POST typing 3, POST message"},
		{"error starting", map[int]func(http.ResponseWriter){1: refuse(503, "busy")},
			"POST typing 1, POST typing 1, POST typing 2, POST message"},
		{"rate limited", map[int]func(http.ResponseWriter){2: refuse(429, "quota")},
			"POST typing 1, POST typing 2, POST message"},
		{"timed out", map[int]func(http.ResponseWriter){2: refuse(403, "Content stream finished due to exceeded streaming time."), 3: refuse(403, "already completed")},
			"POST typing 1, POST typing 2, POST message, PUT message"},
		{"final fails once", map[int]func(http.ResponseWriter){4: refuse(502, "bad gateway")},
			"POST typing 1, POST typing 2, POST typing 3, POST message, POST message"},
		{"streaming not allowed", map[int]func(http.ResponseWriter){1: refuse(403, "Content stream is not allowed")},
			"POST typing 1, POST message"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			clock := b.fakeClock()
			calls := 0
			b.api.fail = func(w http.ResponseWriter, _ connectorCall) bool {
				calls++
				if f := tt.fail[calls]; f != nil {
					f(w)
					return true
				}
				return false
			}
			sent, err := b.adapter.Stream(t.Context(), b.personalThread(), textEvery(clock, 2*time.Second, "a", "b", "c"), chat.StreamOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if sent.ID == "" {
				t.Error("the message has no ID")
			}
			var got []string
			all := b.api.all()
			for _, c := range all {
				s := c.Method + " " + c.Body["type"].(string)
				if cd, _ := c.Body["channelData"].(map[string]any); cd["streamSequence"] != nil {
					s += fmt.Sprint(" ", cd["streamSequence"])
				}
				got = append(got, s)
			}
			if s := strings.Join(got, ", "); s != tt.want {
				t.Errorf("calls:\n%s\nwant\n%s", s, tt.want)
			}
			if last := all[len(all)-1]; last.Body["text"] != "abc" {
				t.Errorf("final text %q, want the whole reply", last.Body["text"])
			}
		})
	}
}

func TestStreamThatBreaksOffSendsWhatArrived(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := b.fakeClock()
	broken := errors.New("model overloaded")
	ctx, cancel := context.WithCancel(t.Context())
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for c, err := range textEvery(clock, 2*time.Second, "Half an ", "answer") {
			if !yield(c, err) {
				return
			}
		}
		cancel() // the final message must not need the caller's context
		yield(chat.StreamChunk{}, broken)
	}
	sent, err := b.adapter.Stream(ctx, b.personalThread(), chunks, chat.StreamOptions{})
	if !errors.Is(err, broken) {
		t.Errorf("err = %v, want the model's", err)
	}
	if sent == nil || sent.ID != "act-1" {
		t.Errorf("sent = %+v, want the streamed message", sent)
	}
	all := b.api.all()
	if last := all[len(all)-1].Body; last["type"] != "message" || last["text"] != "Half an answer" {
		t.Errorf("last activity = %v, want the final message with the text so far", last)
	}
}

func TestStreamThatNeverStartedWaitsOutTheRateLimit(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := b.fakeClock()
	start := *clock
	var at []time.Duration
	b.api.fail = func(w http.ResponseWriter, _ connectorCall) bool {
		at = append(at, clock.Sub(start))
		if len(at) > 2 {
			return false
		}
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	sent, err := b.adapter.Stream(t.Context(), b.personalThread(), textEvery(clock, time.Second, "hi"), chat.StreamOptions{})
	if err != nil || sent.ID == "" {
		t.Fatalf("sent %+v, %v", sent, err)
	}
	if want := []time.Duration{0, 5 * time.Second, 10 * time.Second}; !slices.Equal(at, want) {
		t.Errorf("requests at %v, want %v", at, want)
	}
}

func TestPostAfterAStreamIsNotRepeatedWhenItMayHaveArrived(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := b.fakeClock()
	b.api.fail = func(w http.ResponseWriter, _ connectorCall) bool {
		w.WriteHeader(http.StatusInternalServerError)
		return true
	}
	if _, err := b.adapter.Stream(t.Context(), b.personalThread(), textEvery(clock, time.Second, "hi"), chat.StreamOptions{}); err == nil {
		t.Error("no error for a reply that was not sent")
	}
	if calls := b.api.all(); len(calls) != 2 { // the update and the post
		t.Errorf("%d calls, want 2", len(calls))
	}
}

func TestStreamSaysWhatWasDelivered(t *testing.T) {
	for _, tt := range []struct {
		name      string
		finalFail bool
		want      string
	}{
		{"producer fails", false, "Half an 👋 answer"},
		{"final message fails", true, "Half an 👋 "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			clock := b.fakeClock()
			b.api.fail = func(w http.ResponseWriter, c connectorCall) bool {
				if tt.finalFail && c.Body["type"] == "message" {
					w.WriteHeader(http.StatusBadGateway)
					return true
				}
				return false
			}
			chunks := func(yield func(chat.StreamChunk, error) bool) {
				for c, err := range textEvery(clock, 100*time.Millisecond, "Half an {{emoji:wave}} ", "answer") {
					yield(c, err)
				}
				yield(chat.StreamChunk{}, errors.New("model overloaded"))
			}
			sent, err := b.adapter.Stream(t.Context(), b.personalThread(), chunks, chat.StreamOptions{})
			if err == nil || sent == nil || sent.Delivered == nil || *sent.Delivered != tt.want {
				t.Errorf("sent %+v, %v; want %q delivered", sent, err, tt.want)
			}
		})
	}
}

// Stop can come while Teams answers the first update. Without its ID the reply
// would be posted next to the unfinished one.
func TestStreamStoppedDuringItsFirstUpdateIsOneMessage(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cut := &cutcall.Transport{Match: func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/activities") }, Cut: cancel}
	b := newTestBot(t, Config{HTTPClient: cut.Client()})
	b.adapter.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("Hello"), nil) && yield(chat.StreamChunk{}, ctx.Err())
	}
	if _, err := b.adapter.Stream(ctx, b.personalThread(), chunks, chat.StreamOptions{}); !errors.Is(err, context.Canceled) {
		t.Errorf("error %v, want the cancellation", err)
	}
	calls := b.api.all()
	if len(calls) != 2 || calls[1].Body["type"] != "message" || !strings.Contains(fmt.Sprint(calls[1].Body["channelData"]), "streamId:act-1") {
		t.Errorf("calls %+v; want the update and the end of its stream", calls)
	}
}

func TestStreamCancelledQuietlyIsAnError(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := b.fakeClock()
	ctx, cancel := context.WithCancel(t.Context())
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for c, err := range textEvery(clock, 2*time.Second, "Half an ") {
			yield(c, err)
		}
		cancel()
	}
	sent, err := b.adapter.Stream(ctx, b.personalThread(), chunks, chat.StreamOptions{})
	if !errors.Is(err, context.Canceled) || sent == nil || sent.ID == "" {
		t.Errorf("sent %+v, %v; want the partial message and the cancellation", sent, err)
	}
}

func TestStreamOfOnlySpaceSendsNothing(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := b.fakeClock()
	if _, err := b.adapter.Stream(t.Context(), b.personalThread(), textEvery(clock, time.Second, "\n", " "), chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	if calls := b.api.all(); len(calls) != 0 {
		t.Errorf("sent %+v, want nothing, since Teams refuses an empty message", calls)
	}
}

func TestStreamElsewherePostsOnce(t *testing.T) {
	b := newTestBot(t, Config{})
	threadID := ThreadID{ConversationID: "19:chat@thread.v2", ServiceURL: b.api.srv.URL}.String()
	if _, err := b.adapter.Stream(t.Context(), threadID, chat.TextChunks(func(yield func(string, error) bool) {
		_ = yield("one ", nil) && yield("two", nil)
	}), chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	calls := b.api.all()
	if len(calls) != 1 || calls[0].Body["text"] != "one two" {
		t.Errorf("calls = %v, want one post of the whole reply", calls)
	}
}

func TestFilesGetTheTokenOnlyFromTheConnector(t *testing.T) {
	b := newTestBot(t, Config{})
	const connector = "https://smba.trafficmanager.net/amer/"
	tests := []struct {
		name, serviceURL, fileURL, auth string
	}{
		{"connector file", connector, "https://smba.trafficmanager.net/amer/v3/attachments/1/views/original", "Bearer bot-token"},
		{"government connector", GCCCloud.ServiceURL, "https://smba.infra.gcc.teams.microsoft.com/v3/attachments/1", "Bearer bot-token"},
		{"look-alike host", connector, "https://evilsmba.trafficmanager.net/x", ""},
		{"other connector", connector, "https://api.botframework.com/x", ""},
		{"signed link", connector, "https://contoso.sharepoint.com/f?tempauth=1", ""},
		{"local emulator", "http://localhost:3978", "http://localhost:3978/v3/attachments/1", "Bearer bot-token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got *http.Request
			b.adapter.http = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				got = r
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data")), Header: http.Header{}, Request: r}, nil
			})}
			att := b.adapter.attachment(ActivityAttachment{ContentType: "image/png", ContentURL: tt.fileURL}, tt.serviceURL)
			// The file must still download after the message was serialised.
			att.Fetch = nil
			body, err := b.adapter.RehydrateAttachment(att).Fetch(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			body.Close()
			if auth := got.Header.Get("Authorization"); auth != tt.auth {
				t.Errorf("Authorization = %q, want %q", auth, tt.auth)
			}
		})
	}

	forged := chat.Attachment{FetchMetadata: map[string]string{"url": "https://evil.example/x", "auth": "bot", "connectorOrigin": "https://smba.trafficmanager.net"}}
	if _, err := b.adapter.RehydrateAttachment(forged).Fetch(t.Context()); err == nil {
		t.Error("the token was sent to a host other than the connector")
	}
	if _, err := b.adapter.attachment(ActivityAttachment{ContentURL: "http://files.example/x"}, connector).Fetch(t.Context()); err == nil {
		t.Error("a file was downloaded over plain HTTP")
	}
}

// Teams adds the message's own HTML as an attachment, and cards are not files.
func TestOnlyFilesAreAttachments(t *testing.T) {
	b := newTestBot(t, Config{})
	m := b.adapter.message(&Activity{Type: "message", ID: "1", Text: "see", Attachments: []ActivityAttachment{
		{ContentType: "text/html", Content: json.RawMessage(`"<p>see</p>"`)},
		{ContentType: adaptiveCardType, Content: json.RawMessage(`{"type":"AdaptiveCard"}`)},
		{ContentType: "text/html", ContentURL: "https://contoso.sharepoint.com/page.html", Name: "page.html"},
		{ContentType: "image/png", ContentURL: "https://contoso.sharepoint.com/a.png", Name: "a.png"},
	}}, b.personalThread())
	var names []string
	for _, att := range m.Attachments {
		names = append(names, att.Name)
	}
	if !slices.Equal(names, []string{"page.html", "a.png"}) {
		t.Errorf("attachments %q, want the two files", names)
	}
}

func TestFileDownloadInfo(t *testing.T) {
	b := newTestBot(t, Config{})
	att := ActivityAttachment{ContentType: "application/vnd.microsoft.teams.file.download.info", ContentURL: "https://contoso.sharepoint.com/view", Name: "plan.docx"}
	if got := b.adapter.attachment(att, ""); got.URL != "" || got.Fetch != nil || got.Type != chat.AttachmentFile {
		t.Errorf("file without a download URL = %+v", got)
	}
	att.Content = json.RawMessage(`{"downloadUrl":"https://contoso.sharepoint.com/dl?t=1","fileType":"png"}`)
	if got := b.adapter.attachment(att, ""); got.URL != "https://contoso.sharepoint.com/dl?t=1" || got.Type != chat.AttachmentImage || got.MIMEType != "image/png" {
		t.Errorf("file = %+v", got)
	}
}

func TestReceivedAttachmentIsSentInline(t *testing.T) {
	b := newTestBot(t, Config{})
	fetch := func(data string) func(context.Context) (io.ReadCloser, error) {
		return func(context.Context) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(data)), nil }
	}
	image := chat.Attachment{Type: chat.AttachmentImage, MIMEType: "image/*", Name: "a.png", URL: "https://smba.trafficmanager.net/x", Fetch: fetch(pngImage(t, 1, 1))}
	sent, err := b.adapter.PostMessage(t.Context(), b.personalThread(), chat.PostableMessage{Body: chat.TextBody("see"), Attachments: []chat.Attachment{image}})
	if err != nil {
		t.Fatal(err)
	}
	body := b.api.all()[0].Body
	if got := mustJSON(t, body["attachments"]); !strings.Contains(got, `"contentUrl":"data:image/png;base64,iVBORw0KGgo`) || strings.Contains(got, "smba") {
		t.Errorf("attachments = %s, want the bytes inline", got)
	}
	if _, err := b.adapter.EditMessage(t.Context(), b.personalThread(), sent.ID, chat.PostableMessage{Body: chat.TextBody("seen"), Attachments: []chat.Attachment{image}}); err != nil {
		t.Errorf("edit: %v", err)
	}
	if got := mustJSON(t, b.api.all()[1].Body["attachments"]); !strings.Contains(got, "data:image/png") {
		t.Errorf("edited attachments = %s, want the image kept", got)
	}

	big := image
	big.Fetch = fetch(pngImage(t, 1, 1) + strings.Repeat("x", maxInlineImage))
	if _, err := b.adapter.PostMessage(t.Context(), b.personalThread(), chat.PostableMessage{Attachments: []chat.Attachment{big}}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("sending an image over 1 MB: %v, want ErrNotSupported", err)
	}
	file := chat.Attachment{Type: chat.AttachmentFile, MIMEType: "application/pdf", Fetch: fetch("%PDF")}
	if _, err := b.adapter.PostMessage(t.Context(), b.personalThread(), chat.PostableMessage{Attachments: []chat.Attachment{file}}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("sending a file inline: %v, want ErrNotSupported", err)
	}
}

func TestLinkedImageHasAnImageType(t *testing.T) {
	tests := []struct {
		name string
		att  chat.Attachment
		want string
	}{
		{"given", chat.Attachment{Type: chat.AttachmentImage, MIMEType: "image/gif", URL: "https://example.com/a.png"}, "image/gif"},
		{"from the name", chat.Attachment{Type: chat.AttachmentImage, Name: "a.JPG", URL: "https://example.com/a.png"}, "image/jpeg"},
		{"from the URL", chat.Attachment{Type: chat.AttachmentImage, URL: "https://example.com/a.gif?v=1.2"}, "image/gif"},
		{"from the URL, with a name that says nothing", chat.Attachment{Type: chat.AttachmentImage, MIMEType: "image/*", Name: "Sales in v1.2", URL: "https://example.com/a.jpg"}, "image/jpeg"},
		{"unknown", chat.Attachment{Type: chat.AttachmentImage, URL: "https://example.com/chart?id=1"}, "image/png"},
		{"not an image", chat.Attachment{Type: chat.AttachmentFile, URL: "https://example.com/a.png"}, "application/octet-stream"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			if _, err := b.adapter.PostMessage(t.Context(), b.personalThread(), chat.PostableMessage{Attachments: []chat.Attachment{tt.att}}); err != nil {
				t.Fatal(err)
			}
			got := mustJSON(t, b.api.all()[0].Body["attachments"])
			if !strings.Contains(got, `"contentType":"`+tt.want+`"`) || !strings.Contains(got, `"contentUrl":"`+tt.att.URL+`"`) {
				t.Errorf("attachments = %s, want %s with its URL", got, tt.want)
			}
		})
	}
}

func TestFilesMustBeImagesTeamsTakesInline(t *testing.T) {
	small := pngImage(t, 800, 600)
	tests := []struct {
		name string
		file chat.FileUpload
		want string // the content type sent, or "" for ErrNotSupported
	}{
		{"image", chat.FileUpload{Filename: "a.png", MIMEType: "image/png", Data: []byte(small)}, "image/png"},
		{"image without a type", chat.FileUpload{Filename: "a", Data: []byte(small)}, "image/png"},
		{"document", chat.FileUpload{Filename: "a.pdf", MIMEType: "application/pdf", Data: []byte("%PDF-1.7")}, ""},
		{"wrong type", chat.FileUpload{Filename: "a.webp", MIMEType: "image/webp", Data: []byte(small)}, "image/png"},
		{"format Teams does not show", chat.FileUpload{Filename: "a.webp", MIMEType: "image/webp", Data: []byte("RIFF\x24\x00\x00\x00WEBPVP8 ")}, ""},
		{"too many pixels", chat.FileUpload{Filename: "a.png", MIMEType: "image/png", Data: []byte(pngImage(t, 1025, 10))}, ""},
		{"large image", chat.FileUpload{Filename: "a.png", MIMEType: "image/png", Data: []byte(small + strings.Repeat("x", maxInlineImage))}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			m := chat.PostableMessage{Body: chat.TextBody("see"), Files: []chat.FileUpload{tt.file}}
			_, postErr := b.adapter.PostMessage(t.Context(), b.personalThread(), m)
			_, editErr := b.adapter.EditMessage(t.Context(), b.personalThread(), "act-1", m)
			calls := b.api.all()
			if tt.want == "" {
				if !errors.Is(postErr, chat.ErrNotSupported) || !errors.Is(editErr, chat.ErrNotSupported) || len(calls) != 0 {
					t.Errorf("post: %v, edit: %v, %d calls; want ErrNotSupported and none", postErr, editErr, len(calls))
				}
				return
			}
			if postErr != nil || editErr != nil || len(calls) != 2 {
				t.Fatalf("post: %v, edit: %v, %d calls", postErr, editErr, len(calls))
			}
			for _, c := range calls {
				if got := mustJSON(t, c.Body["attachments"]); !strings.Contains(got, `"contentType":"`+tt.want+`"`) {
					t.Errorf("%s attachments = %s, want %s", c.Method, got, tt.want)
				}
			}
		})
	}
}

func TestWebhookAsksForARetryWithoutSigningKeys(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.keysDown = true
	if w := b.serve(b.activity(messageActivity("hi")), b.token(nil)); w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 so that Teams tries again", w.Code)
	}
}

func TestSearchWritesTheUserContextOnceAMinute(t *testing.T) {
	b := newTestBot(t, Config{})
	clock := b.fakeClock()
	key := serviceURLKey("29:alice")
	search := func() bool {
		if err := b.state.Delete(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		if w := b.serve(b.activity(invokeActivity("application/search", map[string]any{"queryText": "a", "dataset": "city"})), b.token(claims{"exp": clock.Add(time.Hour).Unix(), "nbf": clock.Unix()})); w.Code != http.StatusOK {
			t.Fatalf("status %d", w.Code)
		}
		raw, err := b.state.Get(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		return raw != nil
	}
	if !search() {
		t.Error("the first search did not write the context")
	}
	if *clock = clock.Add(time.Second); search() {
		t.Error("the next key press wrote the context again")
	}
	if *clock = clock.Add(time.Minute); !search() {
		t.Error("the context was not written again after a minute")
	}
}

func TestSearchAnswersWithoutASlowHandler(t *testing.T) {
	b := newTestBot(t, Config{})
	release := make(chan struct{})
	b.chat.OnOptionsLoad("city", func(context.Context, *chat.OptionsLoadEvent) ([]chat.OptionGroup, error) {
		<-release // heeds no context
		return nil, nil
	})
	start := time.Now()
	w := b.mustServe(b.activity(invokeActivity("application/search", map[string]any{"queryText": "a", "dataset": "city"})))
	close(release)
	if d := time.Since(start); d > 2*searchTimeout {
		t.Errorf("answered after %v", d)
	}
	if !strings.Contains(w.Body.String(), `"results":[]`) {
		t.Errorf("response = %s, want no results", w.Body.String())
	}
}

func TestDialogButtonWithoutADialogIsAnsweredAtOnce(t *testing.T) {
	b := newTestBot(t, Config{DialogOpenTimeout: time.Minute})
	var e *chat.ActionEvent
	b.chat.OnAction("feedback", func(_ context.Context, got *chat.ActionEvent) error { e = got; return nil })
	start := time.Now()
	w := b.mustServe(b.activity(invokeActivity("task/fetch", map[string]any{"data": map[string]any{
		"actionId": "feedback", "note": "x", "regions": "eu,us", multiInputsKey: []any{"regions"}}})))
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("answered after %v, want as soon as the handler is done", d)
	}
	if w.Body.Len() != 0 {
		t.Errorf("response = %s, want none", w.Body.String())
	}
	if _, ok := e.Values["regions"]; ok || e.Values["note"] != "x" || len(e.MultiValues["regions"]) != 2 {
		t.Errorf("values = %v, multi = %v", e.Values, e.MultiValues)
	}
	if _, err := b.adapter.OpenModal(t.Context(), e.TriggerID, &card.Modal{}, ""); err == nil {
		t.Error("OpenModal claims to open a dialog after the button was answered")
	}
}

func TestAutoSubmitActionsComeInOrder(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []string
	b.chat.OnAction("", func(_ context.Context, e *chat.ActionEvent) error {
		got = append(got, e.ActionID+"="+e.Value)
		return nil
	})
	b.mustServe(b.activity(invokeActivity("adaptiveCard/action", map[string]any{"action": map[string]any{"data": map[string]any{
		"actionId": AutoSubmitActionID, "d": "4", "b": "2%2C5,3", "a": "1", "c": "3", multiInputsKey: []any{"b"}}}})))
	if want := []string{"a=1", "b=", "c=3", "d=4"}; !slices.Equal(got, want) {
		t.Errorf("actions %q, want %q", got, want)
	}
}

func TestCardHasASummary(t *testing.T) {
	b := newTestBot(t, Config{})
	c := &card.Card{Title: "Order 7", Children: []card.Child{card.Text{Content: "Shipped"}}}
	if _, err := b.adapter.PostMessage(t.Context(), b.personalThread(), chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	if got := b.api.all()[0].Body["summary"]; got != "Order 7\n\nShipped" {
		t.Errorf("summary = %q, want the card's text for notifications", got)
	}
}

// Tokens are renewed early. When that fails, the old one still works.
func TestFailedRenewalKeepsAValidToken(t *testing.T) {
	b := newTestBot(t, Config{})
	tokens, now := b.adapter.tokens, time.Now()
	tokens.now = func() time.Time { return now }
	if _, err := tokens.token(t.Context(), "scope"); err != nil {
		t.Fatal(err)
	}
	tokens.http = &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) { return nil, errors.New("down") })}
	now = now.Add(time.Hour - time.Minute)
	if token, err := tokens.token(t.Context(), "scope"); err != nil || token != "bot-token" {
		t.Errorf("a minute before it expires: %q, %v", token, err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := tokens.token(oneshot.Context(t.Context()), "scope"); err == nil {
		t.Error("an expired token was used")
	}
}

// Microsoft asks bots to repeat calls that fail with these statuses.
func TestCallsAreRepeatedAsMicrosoftAsks(t *testing.T) {
	for status, repeated := range map[int]bool{412: true, 502: true, 504: true, 500: false, 403: false} {
		b := newTestBot(t, Config{})
		b.adapter.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
		failures := 2
		b.api.fail = func(w http.ResponseWriter, _ connectorCall) bool {
			if failures == 0 {
				return false
			}
			failures--
			w.WriteHeader(status)
			return true
		}
		if _, err := b.adapter.PostMessage(t.Context(), b.personalThread(), chat.Text("hi")); (err == nil) != repeated {
			t.Errorf("%d: error %v", status, err)
		}
	}
}

func TestTokenWaiterGivesUpWithItsContext(t *testing.T) {
	b := newTestBot(t, Config{})
	b.adapter.tokens.lock <- struct{}{} // another caller is getting a token
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := b.adapter.tokens.token(ctx, "scope"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the context's", err)
	}
}

// testBot is a Chat with a Teams adapter, a fake Bot Connector and a fake
// Entra token endpoint, all on one test server.
type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeTeams
	key     *rsa.PrivateKey
	state   chat.StateStore
}

const testAppID = "00000000-0000-0000-0000-000000000abc"

type claims map[string]any

func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	api := newFakeTeams(t, &key.PublicKey)
	cfg.AppID = testAppID
	cfg.AppPassword = "secret"
	cfg.Cloud = Cloud{
		LoginEndpoint:     api.srv.URL + "/login",
		LoginTenant:       "botframework.com",
		BotScope:          "https://api.botframework.com/.default",
		OpenIDMetadataURL: api.srv.URL + "/v1/.well-known/openidconfiguration",
		TokenIssuer:       "https://api.botframework.com",
	}
	if cfg.DialogOpenTimeout == 0 {
		cfg.DialogOpenTimeout = 2 * time.Second
	}
	a := New(cfg)
	b := &testBot{t: t, adapter: a, api: api, key: key, state: memory.New()}
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "Bot",
		Adapters: []chat.Adapter{a},
		State:    b.state,
		Go:       func(task func()) { task() },
		Logger:   slog.New(slog.DiscardHandler),
		OnError:  func(_ context.Context, err error) { t.Errorf("chat error: %v", err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	b.chat = c
	return b
}

// fakeClock makes the adapter read the returned clock, which sleeping moves
// on.
func (b *testBot) fakeClock() *time.Time {
	clock := time.Unix(1_700_000_000, 0)
	b.adapter.now = func() time.Time { return clock }
	b.adapter.sleep = func(ctx context.Context, d time.Duration) error {
		if waitsForChunks(ctx) {
			<-ctx.Done()
			return ctx.Err()
		}
		clock = clock.Add(max(d, 0))
		return ctx.Err()
	}
	return &clock
}

// waitsForChunks reports whether ctx is that of an update waiting for its turn
// while a stream goes on. The final message has a deadline.
func waitsForChunks(ctx context.Context) bool {
	_, final := ctx.Deadline()
	return !final
}

// personalThread is a one-to-one chat with the bot.
func (b *testBot) personalThread() string {
	return ThreadID{ConversationID: "a:personal", ServiceURL: b.api.srv.URL, ConversationType: Personal}.String()
}

// textEvery yields texts, moving clock on by d after each.
func textEvery(clock *time.Time, d time.Duration, texts ...string) iter.Seq2[chat.StreamChunk, error] {
	return func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range texts {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
			*clock = clock.Add(d)
		}
	}
}

// pngImage is an empty PNG image.
func pngImage(t *testing.T, width, height int) string {
	t.Helper()
	var b strings.Builder
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (b *testBot) claims(extra claims) claims {
	c := claims{
		"iss":        "https://api.botframework.com",
		"aud":        testAppID,
		"exp":        time.Now().Add(time.Hour).Unix(),
		"nbf":        time.Now().Add(-time.Minute).Unix(),
		"serviceurl": b.api.srv.URL + "/",
	}
	for k, v := range extra {
		c[k] = v
	}
	return c
}

func (b *testBot) token(extra claims) string { return signToken(b.key, "test-key", b.claims(extra)) }

// activity fills in the service URL of the fake connector.
func (b *testBot) activity(act map[string]any) map[string]any {
	act["serviceUrl"] = b.api.srv.URL
	return act
}

func (b *testBot) serve(act map[string]any, token string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(act)
	r := httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("teams").ServeHTTP(w, r)
	return w
}

func (b *testBot) mustServe(act map[string]any) *httptest.ResponseRecorder {
	b.t.Helper()
	w := b.serve(act, b.token(nil))
	if w.Code != http.StatusOK {
		b.t.Fatalf("webhook status %d: %s", w.Code, w.Body.String())
	}
	return w
}

// messageActivity is a message from Alice in a group chat that mentions
// the bot.
func messageActivity(text string) map[string]any {
	return map[string]any{
		"type":         "message",
		"id":           "1700000000001",
		"timestamp":    "2026-12-21T10:00:00.000Z",
		"channelId":    "msteams",
		"from":         map[string]any{"id": "29:alice", "name": "Alice", "aadObjectId": "aad-alice"},
		"recipient":    map[string]any{"id": "28:" + testAppID, "name": "Bot"},
		"conversation": map[string]any{"id": "19:chat@thread.v2", "conversationType": "groupChat", "tenantId": "tenant-1"},
		"text":         text,
		"entities":     []any{map[string]any{"type": "mention", "mentioned": map[string]any{"id": "28:" + testAppID, "name": "Bot"}, "text": "<at>Bot</at>"}},
	}
}

func invokeActivity(name string, value map[string]any) map[string]any {
	act := messageActivity("")
	act["type"] = "invoke"
	act["name"] = name
	act["value"] = value
	delete(act, "entities")
	return act
}

func signToken(key *rsa.PrivateKey, kid string, c claims) string {
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	payload, _ := json.Marshal(c)
	signing := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		panic(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// fakeTeams serves Bot Framework's signing keys, an Entra token endpoint
// and a Bot Connector that records activities.
type fakeTeams struct {
	srv *httptest.Server
	// fail, if set, answers a connector call itself when it returns true.
	fail func(w http.ResponseWriter, c connectorCall) bool
	// keysDown makes the signing keys unavailable.
	keysDown bool

	mu      sync.Mutex
	calls   []connectorCall
	next    int
	streams map[string]*fakeStream // by ID
}

// fakeStream is what Teams remembers of a streamed message.
type fakeStream struct {
	text     string
	sequence float64
	ended    bool
}

type connectorCall struct {
	Method, Path, Auth string
	Body               map[string]any
}

func newFakeTeams(t *testing.T, pub *rsa.PublicKey) *fakeTeams {
	f := &fakeTeams{}
	jwks, _ := json.Marshal(map[string]any{"keys": []any{map[string]any{
		"kty": "RSA", "kid": "test-key", "use": "sig", "endorsements": []string{"msteams"},
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}}})
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/.well-known/keys" && f.keysDown:
			http.Error(w, "down", http.StatusBadGateway)
			return
		case r.URL.Path == "/v1/.well-known/keys":
			w.Write(jwks)
			return
		case strings.HasPrefix(r.URL.Path, "/login/"):
			_ = r.ParseForm()
			if r.Form.Get("client_secret") != "secret" || r.Form.Get("grant_type") != "client_credentials" {
				http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"access_token":"bot-token","expires_in":3600}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		call := connectorCall{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body}
		f.calls = append(f.calls, call)
		f.next++
		id := "act-" + strconv.Itoa(f.next)
		f.mu.Unlock()
		if f.fail != nil && f.fail(w, call) {
			return
		}
		if code, message := f.stream(call, id); message != "" {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, `{"error":{"code":"ContentStreamNotAllowed","message":"`+message+`"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"` + id + `"}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// stream applies Teams' rules for streamed messages to an activity, and
// returns the status and message Teams refuses it with, if it does.
//
// See https://learn.microsoft.com/microsoftteams/platform/bots/streaming-ux#error-codes
func (f *fakeTeams) stream(c connectorCall, id string) (int, string) {
	entities, _ := c.Body["entities"].([]any)
	var info map[string]any
	for _, e := range entities {
		if e, _ := e.(map[string]any); e["type"] == "streaminfo" {
			info = e
		}
	}
	if c.Method != http.MethodPost || info == nil {
		return 0, ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	text, _ := c.Body["text"].(string)
	streamID, _ := info["streamId"].(string)
	sequence, numbered := info["streamSequence"].(float64)
	final := info["streamType"] == "final"
	content := text // what later updates must start with
	if info["streamType"] == "informative" {
		content = ""
	}
	switch {
	case strings.Contains(c.Path, "/19:") && c.Body["replyToId"] == nil:
		return http.StatusForbidden, "Content stream is not allowed"
	case content == "" && len(text) > 1000:
		return http.StatusBadRequest, "Informative text too long"
	case strings.TrimSpace(text) == "":
		return http.StatusBadRequest, "Start streaming activities should include text"
	case final != (c.Body["type"] == "message") || final == numbered:
		return http.StatusBadRequest, "Bad stream type or sequence"
	case streamID == "" && (final || sequence != 1):
		return http.StatusBadRequest, "A stream starts at 1"
	case streamID == "":
		if f.streams == nil {
			f.streams = map[string]*fakeStream{}
		}
		f.streams[id] = &fakeStream{text: content, sequence: 1}
		return 0, ""
	}
	s := f.streams[streamID]
	switch {
	case s == nil:
		return 0, "" // started by a test's own answer
	case s.ended:
		return http.StatusForbidden, "Content stream is not allowed on an already completed streamed message"
	case content != "" && !strings.HasPrefix(content, s.text):
		return http.StatusForbidden, "Request streamed content should contain the previously streamed content"
	case !final && sequence <= s.sequence:
		return http.StatusBadRequest, "Sequence number already seen"
	}
	s.text, s.sequence, s.ended = content, sequence, final
	return 0, ""
}

func (f *fakeTeams) callsTo(method, path string) []connectorCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []connectorCall
	for _, c := range f.calls {
		if c.Method == method && c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeTeams) all() []connectorCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]connectorCall(nil), f.calls...)
}
