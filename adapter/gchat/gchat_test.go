package gchat

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/jwt"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDMatchesTypeScript(t *testing.T) {
	tests := []struct {
		id   ThreadID
		want string
	}{
		{ThreadID{Space: "spaces/ABC123"}, "gchat:spaces/ABC123"},
		{ThreadID{Space: "spaces/ABC123", Thread: "spaces/ABC123/threads/xyz"}, "gchat:spaces/ABC123:c3BhY2VzL0FCQzEyMy90aHJlYWRzL3h5eg"},
		{ThreadID{Space: "spaces/DM123", DM: true}, "gchat:spaces/DM123:dm"},
		{ThreadID{Space: "spaces/DM123", Thread: "spaces/DM123/threads/t1", DM: true}, "gchat:spaces/DM123:c3BhY2VzL0RNMTIzL3RocmVhZHMvdDE:dm"},
	}
	for _, tt := range tests {
		if got := tt.id.String(); got != tt.want {
			t.Errorf("%+v encodes as %q, want %q", tt.id, got, tt.want)
		}
		back, err := DecodeThreadID(tt.want)
		if err != nil || back != tt.id {
			t.Errorf("DecodeThreadID(%q) = %+v, %v", tt.want, back, err)
		}
	}
	for _, bad := range []string{"", "gchat", "gchat:", "slack:C1", "gchat:spaces/A:!!"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) error %v", bad, err)
		}
	}
}

func TestRequestVerification(t *testing.T) {
	b := newTestBot(t, Config{WorkspaceAddOnServiceAccountEmail: "service-42@gcp-sa-gsuiteaddons.iam.gserviceaccount.com"})
	endpointToken := func(email string) string {
		return b.oidcToken(claims{"aud": testEndpoint, "email": email})
	}
	pushToken := func(email string) string {
		return b.oidcToken(claims{"aud": testPushAudience, "email": email})
	}
	tests := []struct {
		name  string
		push  bool
		token string
		want  int
	}{
		{"Chat's ID token", false, endpointToken(chatServiceAccount), http.StatusOK},
		{"the app's add-on account", false, endpointToken("service-42@gcp-sa-gsuiteaddons.iam.gserviceaccount.com"), http.StatusOK},
		{"Chat's own project-number token", false, b.chatToken(claims{"aud": testProjectNumber}), http.StatusOK},
		{"Pub/Sub's push account", true, pushToken(testPushAccount), http.StatusOK},

		{"no token", false, "", http.StatusUnauthorized},
		{"a token for another URL", false, b.oidcToken(claims{"aud": "https://evil.example", "email": chatServiceAccount}), http.StatusUnauthorized},
		{"anyone's ID token for the URL", false, endpointToken("mallory@gmail.com"), http.StatusUnauthorized},
		{"another add-on's account", false, endpointToken("service-7@gcp-sa-gsuiteaddons.iam.gserviceaccount.com"), http.StatusUnauthorized},
		{"an unverified email", false, b.oidcToken(claims{"aud": testEndpoint, "email": chatServiceAccount, "email_verified": false}), http.StatusUnauthorized},
		{"an expired token", false, b.oidcToken(claims{"aud": testEndpoint, "email": chatServiceAccount, "exp": time.Now().Add(-time.Hour).Unix()}), http.StatusUnauthorized},
		{"a project token for another project", false, b.chatToken(claims{"aud": "999"}), http.StatusUnauthorized},
		{"the push account on the event path", false, endpointToken(testPushAccount), http.StatusUnauthorized},
		{"Chat's token on the push path", true, pushToken(chatServiceAccount), http.StatusUnauthorized},
		{"an event token as a push", true, endpointToken(chatServiceAccount), http.StatusUnauthorized},
		{"another push account", true, pushToken("other@proj.iam.gserviceaccount.com"), http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := map[string]any{"chat": map[string]any{}}
			if tt.push {
				body = pushBody("google.workspace.chat.message.v1.updated", map[string]any{})
			}
			if w := b.serve(body, tt.token); w.Code != tt.want {
				t.Errorf("status %d, want %d: %s", w.Code, tt.want, w.Body.String())
			}
		})
	}
}

func TestMentionGetsAThreadedReply(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		_, err := th.Post(ctx, chat.Markdown("**done** {{emoji:thumbs_up}}"))
		return err
	})
	// "😀 " is three UTF-16 code units: the mention starts at 3.
	msg := message("spaces/S1/messages/M1", "spaces/S1/threads/T1", "😀 @Chatbot hi", mention(3, 8))
	w := b.mustServe(messageEvent("spaces/S1", "SPACE", msg))
	if w.Body.String() != "{}\n" {
		t.Errorf("response %q", w.Body.String())
	}
	if got == nil {
		t.Fatal("mention handler did not run")
	}
	wantThread := ThreadID{Space: "spaces/S1", Thread: "spaces/S1/threads/T1"}.String()
	if got.Text != "😀 @Bot hi" || got.ThreadID != wantThread || !got.IsMention {
		t.Errorf("message %q in %s, mention %v", got.Text, got.ThreadID, got.IsMention)
	}
	if got.Author.UserID != "users/alice" || got.Author.FullName != "Alice" || got.Author.Email != "alice@example.com" || got.Author.IsMe {
		t.Errorf("author %+v", got.Author)
	}
	posts := b.api.callsTo(http.MethodPost, "/v1/spaces/S1/messages")
	if len(posts) != 1 {
		t.Fatalf("%d posts", len(posts))
	}
	p := posts[0]
	if p.Query.Get("messageReplyOption") != "REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD" {
		t.Errorf("query %v", p.Query)
	}
	if p.JSON["text"] != "*done* 👍" || p.JSON["thread"].(map[string]any)["name"] != "spaces/S1/threads/T1" {
		t.Errorf("posted %v", p.JSON)
	}
}

// Google Chat also writes the offsets of a mention as 0.0 and 14.0. The
// annotation is from an event it sent to an add-on in February 2026.
func TestMentionWithFractionalOffsets(t *testing.T) {
	b := newTestBot(t, Config{})
	var mentions []*chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		mentions = append(mentions, m)
		return nil
	})
	annotation := json.RawMessage(`{
		"type": "USER_MENTION", "startIndex": 0.0, "length": 14.0,
		"userMention": {"user": {"name": "` + testBotUserID + `", "displayName": "Chat SDK Demo", "type": "BOT"}, "type": "MENTION"}
	}`)
	msg := message("spaces/S1/messages/M1", "spaces/S1/threads/T1", "@Chat SDK Demo Hey")
	msg["annotations"] = []json.RawMessage{annotation}
	b.mustServe(messageEvent("spaces/S1", "SPACE", msg))
	if len(mentions) != 1 || mentions[0].Text != "@Bot Hey" {
		t.Errorf("mentions = %+v, want one that says %q", mentions, "@Bot Hey")
	}
}

func TestLegacyEventsOfAChatAppThatIsNotAnAddOn(t *testing.T) {
	b := newTestBot(t, Config{})
	var mentioned *chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		mentioned = m
		return nil
	})
	var clicked *chat.ActionEvent
	b.chat.OnAction("approve", func(_ context.Context, e *chat.ActionEvent) error {
		clicked = e
		return nil
	})
	// Only apps that are not add-ons authenticate with the project number,
	// and they get events with the fields at the top level.
	token := b.chatToken(claims{"aud": testProjectNumber})
	msg := message("spaces/S1/messages/M1", "spaces/S1/threads/T1", "@Chatbot hi", mention(0, 8))
	legacyMessage := map[string]any{"type": "MESSAGE", "eventTime": "2026-12-21T10:00:00Z", "space": map[string]any{"name": "spaces/S1", "type": "ROOM"}, "message": msg, "user": msg["sender"]}
	if w := b.serve(legacyMessage, token); w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if mentioned == nil || mentioned.Text != "@Bot hi" {
		t.Fatalf("mention %+v", mentioned)
	}
	legacyClick := map[string]any{
		"type": "CARD_CLICKED", "space": map[string]any{"name": "spaces/S1", "type": "ROOM"},
		"message": map[string]any{"name": "spaces/S1/messages/C1", "thread": map[string]any{"name": "spaces/S1/threads/T1"}},
		"user":    msg["sender"],
		"common":  map[string]any{"invokedFunction": testEndpoint, "parameters": map[string]any{"actionId": "approve", "value": "yes"}},
	}
	if w := b.serve(legacyClick, token); w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if clicked == nil || clicked.Value != "yes" || clicked.User.UserID != "users/alice" {
		t.Errorf("action %+v", clicked)
	}
}

func TestOwnMessagesAreNotMentions(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error {
		t.Error("handler ran for the bot's own message")
		return nil
	})
	msg := message("spaces/S1/messages/M2", "", "@Chatbot echo", mention(0, 8))
	msg["sender"] = map[string]any{"name": testBotUserID, "displayName": "Chatbot", "type": "BOT"}
	b.mustServe(messageEvent("spaces/S1", "SPACE", msg))
}

func TestPubSubMessageUsesTheCachedSender(t *testing.T) {
	b := newTestBot(t, Config{PubSubTopic: "projects/p/topics/chat"})
	var got []*chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = append(got, m)
		return nil
	})
	// A webhook teaches the adapter Alice's name and email.
	b.mustServe(messageEvent("spaces/S1", "SPACE", message("spaces/S1/messages/M1", "spaces/S1/threads/T1", "@Chatbot one", mention(0, 8))))

	// Pub/Sub messages carry neither, nor mention offsets.
	msg := message("spaces/S1/messages/M2", "spaces/S1/threads/T2", "@Chatbot two", map[string]any{
		"type": "USER_MENTION", "userMention": map[string]any{"user": map[string]any{"name": testBotUserID, "displayName": "Chatbot", "type": "BOT"}},
	})
	msg["sender"] = map[string]any{"name": "users/alice", "type": "HUMAN"}
	b.mustServe(pushBody("google.workspace.chat.message.v1.created", map[string]any{"message": msg}))

	if len(got) != 2 {
		t.Fatalf("%d mentions", len(got))
	}
	m := got[1]
	if m.Text != "@Bot two" || m.Author.FullName != "Alice" || m.Author.Email != "alice@example.com" {
		t.Errorf("message %q by %+v", m.Text, m.Author)
	}
	if m.ThreadID != (ThreadID{Space: "spaces/S1", Thread: "spaces/S1/threads/T2"}).String() {
		t.Errorf("thread %s", m.ThreadID)
	}
	// The push renewed the space's subscription.
	if n := len(b.api.callsTo(http.MethodPost, "/v1/subscriptions")); n != 1 {
		t.Errorf("%d subscriptions created", n)
	}
}

func TestOtherWorkspaceEventsAreAcknowledged(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error {
		t.Error("an updated message was delivered as new")
		return nil
	})
	msg := message("spaces/S1/messages/M1", "", "@Chatbot edited", mention(0, 8))
	w := b.mustServe(pushBody("google.workspace.chat.message.v1.updated", map[string]any{"message": msg}))
	if w.Body.String() != `{"success":true}`+"\n" {
		t.Errorf("response %q", w.Body.String())
	}
}

func TestCardClickBecomesAnAction(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.ActionEvent
	b.chat.OnAction("submit", func(_ context.Context, e *chat.ActionEvent) error {
		got = e
		return nil
	})
	b.mustServe(map[string]any{
		"chat": map[string]any{
			"user": map[string]any{"name": "users/alice", "displayName": "Alice", "type": "HUMAN"},
			"buttonClickedPayload": map[string]any{
				"space":   map[string]any{"name": "spaces/DM1", "spaceType": "DIRECT_MESSAGE"},
				"message": map[string]any{"name": "spaces/DM1/messages/C1"},
			},
		},
		"commonEventObject": map[string]any{
			"invokedFunction": testEndpoint,
			"parameters":      map[string]any{"actionId": "submit", "value": "ok"},
			"formInputs": map[string]any{
				"days":  map[string]any{"stringInputs": map[string]any{"value": []string{"mon", "tue"}}},
				"notes": map[string]any{"stringInputs": map[string]any{"value": []string{"bring cake"}}},
			},
		},
	})
	if got == nil {
		t.Fatal("action handler did not run")
	}
	// A direct message is one conversation: the message's own thread is dropped.
	wantThread := ThreadID{Space: "spaces/DM1", DM: true}.String()
	if got.Value != "ok" || got.ThreadID != wantThread || got.MessageID != "spaces/DM1/messages/C1" || got.User.UserID != "users/alice" {
		t.Errorf("action %+v", got)
	}
	if got.Values["notes"] != "bring cake" || strings.Join(got.MultiValues["days"], ",") != "mon,tue" {
		t.Errorf("values %v, multi %v", got.Values, got.MultiValues)
	}
}

func TestMentionUserIsWrittenAsGoogleChatReadsIt(t *testing.T) {
	a := New(Config{})
	mention := a.MentionUser("users/123")
	if mention != "<users/123>" {
		t.Errorf("MentionUser = %q", mention)
	}
	if got := RenderMarkdown(markdown.Parse("**Hi** " + mention + "!")); got != "*Hi* <users/123>!" {
		t.Errorf("in Markdown it is sent as %q", got)
	}
}

func TestReactionIsDeliveredInItsThread(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.ReactionEvent
	delivered := 0
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = e
		delivered++
		return nil
	})
	push := pushBody("google.workspace.chat.reaction.v1.created", map[string]any{"reaction": map[string]any{
		"name":  "spaces/S1/messages/M1/reactions/R1",
		"user":  map[string]any{"name": "users/alice", "type": "HUMAN"},
		"emoji": map[string]any{"unicode": "👍"},
	}})
	b.mustServe(push)
	b.mustServe(push) // Pub/Sub delivers at least once
	if delivered != 1 {
		t.Fatalf("reaction delivered %d times, want once", delivered)
	}
	wantThread := ThreadID{Space: "spaces/S1", Thread: "spaces/S1/threads/T1"}.String()
	if got.ThreadID != wantThread || got.MessageID != "spaces/S1/messages/M1" || got.Emoji != chat.EmojiThumbsUp || !got.Added {
		t.Errorf("reaction %+v", got)
	}
}

func TestReactionHasTheCachedName(t *testing.T) {
	b := newTestBot(t, Config{})
	var got chat.Author
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = e.User
		return nil
	})
	b.mustServe(messageEvent("spaces/S1", "SPACE", message("spaces/S1/messages/M1", "spaces/S1/threads/T1", "hi")))
	b.mustServe(pushBody("google.workspace.chat.reaction.v1.created", map[string]any{"reaction": map[string]any{
		"name":  "spaces/S1/messages/M1/reactions/R1",
		"user":  map[string]any{"name": "users/alice", "type": "HUMAN"},
		"emoji": map[string]any{"unicode": "👍"},
	}}))
	if got.FullName != "Alice" || got.UserName != "Alice" || got.Email != "alice@example.com" {
		t.Errorf("reaction by %+v, want Alice", got)
	}
}

func TestCustomEmojiReaction(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []string
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = append(got, string(e.Emoji)+" "+e.RawEmoji)
		return nil
	})
	var batch []any
	for i, emoji := range []map[string]any{
		{"name": "customEmojis/E1", "emojiName": ":party-parrot:"},
		{"name": "customEmojis/E1"},
	} {
		batch = append(batch, map[string]any{"reaction": map[string]any{
			"name":  "spaces/S1/messages/M1/reactions/R" + strconv.Itoa(i),
			"user":  map[string]any{"name": "users/alice", "type": "HUMAN"},
			"emoji": map[string]any{"customEmoji": emoji},
		}})
	}
	b.mustServe(pushBody("google.workspace.chat.reaction.v1.batchCreated", map[string]any{"reactions": batch}))
	if want := []string{"party-parrot :party-parrot:", "customEmojis/E1 customEmojis/E1"}; !slices.Equal(got, want) {
		t.Errorf("reactions %q, want %q", got, want)
	}
}

func TestBatchedWorkspaceEvents(t *testing.T) {
	b := newTestBot(t, Config{})
	var messages, reactions []string
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		messages = append(messages, m.ID)
		return nil
	})
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		reactions = append(reactions, fmt.Sprint(e.RawEmoji, " ", e.Added))
		return nil
	})
	var batch []any
	for _, id := range []string{"M2", "M3"} {
		batch = append(batch, map[string]any{"message": message("spaces/S1/messages/"+id, "spaces/S1/threads/"+id, "@Chatbot hi", mention(0, 8))})
	}
	push := pushBody("google.workspace.chat.message.v1.batchCreated", map[string]any{"messages": batch})
	b.mustServe(push)
	b.mustServe(push) // Pub/Sub delivers at least once
	if want := []string{"spaces/S1/messages/M2", "spaces/S1/messages/M3"}; !slices.Equal(messages, want) {
		t.Errorf("messages %v, want %v", messages, want)
	}

	batch = nil
	for i, emoji := range []string{"👍", "👀"} {
		batch = append(batch, map[string]any{"reaction": map[string]any{
			"name":  "spaces/S1/messages/M1/reactions/R" + strconv.Itoa(i),
			"user":  map[string]any{"name": "users/alice", "type": "HUMAN"},
			"emoji": map[string]any{"unicode": emoji},
		}})
	}
	for _, kind := range []string{"batchCreated", "batchDeleted"} {
		push := pushBody("google.workspace.chat.reaction.v1."+kind, map[string]any{"reactions": batch})
		push["message"].(map[string]any)["messageId"] = kind
		b.mustServe(push)
		b.mustServe(push)
	}
	if want := []string{"👍 true", "👀 true", "👍 false", "👀 false"}; !slices.Equal(reactions, want) {
		t.Errorf("reactions %v, want %v", reactions, want)
	}
}

func TestPushedMessageWithOnlyItsNameIsFetched(t *testing.T) {
	b := newTestBot(t, Config{})
	status := http.StatusBadGateway
	b.api.answer = func(w http.ResponseWriter, c apiCall) bool {
		if !strings.HasPrefix(c.Path, "/v1/spaces/S1/messages/") {
			return false
		}
		if status != http.StatusOK {
			http.Error(w, "{}", status)
			return true
		}
		id := strings.TrimPrefix(c.Path, "/v1/")
		_ = json.NewEncoder(w).Encode(message(id, "spaces/S1/threads/T1", "@Chatbot hi", mention(0, 8)))
		return true
	}
	var got []string
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = append(got, m.ID+" "+m.Text)
		return nil
	})
	push := func(id string) map[string]any {
		return pushBody("google.workspace.chat.message.v1.batchCreated", map[string]any{"messages": []any{
			map[string]any{"message": map[string]any{"name": "spaces/S1/messages/" + id}},
		}})
	}
	token := b.oidcToken(claims{"aud": testPushAudience, "email": testPushAccount})
	if w := b.serve(push("M1"), token); w.Code != http.StatusServiceUnavailable {
		t.Errorf("status %d while Google is down, want a retry", w.Code)
	}
	status = http.StatusOK
	b.mustServe(push("M1"))
	if want := []string{"spaces/S1/messages/M1 @Bot hi"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}

	// One the app may not read must not use up the webhook's copy.
	status = http.StatusForbidden
	b.mustServe(push("M2"))
	b.mustServe(messageEvent("spaces/S1", "SPACE", message("spaces/S1/messages/M2", "spaces/S1/threads/T1", "@Chatbot two", mention(0, 8))))
	if len(got) != 2 || got[1] != "spaces/S1/messages/M2 @Bot two" {
		t.Errorf("got %q, want the webhook's copy", got)
	}
}

func TestPushedDirectMessageHasTheDMsThreadID(t *testing.T) {
	// A push names the message's space and doesn't say what it is.
	b := newTestBot(t, Config{})
	spaceCalls, down := 0, true
	b.api.answer = func(w http.ResponseWriter, c apiCall) bool {
		if c.Path != "/v1/spaces/S1" {
			return false
		}
		spaceCalls++
		if down {
			http.Error(w, "down", http.StatusBadGateway)
			return true
		}
		_, _ = io.WriteString(w, `{"name":"spaces/S1","spaceType":"DIRECT_MESSAGE"}`)
		return true
	}
	var got []string
	b.chat.OnDirectMessage(func(_ context.Context, thread *chat.Thread, _ *chat.Message) error {
		got = append(got, thread.ID())
		return nil
	})
	push := func(id string) map[string]any {
		msg := message("spaces/S1/messages/"+id, "spaces/S1/threads/"+id, "hi")
		msg["space"] = map[string]any{"name": "spaces/S1"}
		return pushBody("google.workspace.chat.message.v1.created", map[string]any{"message": msg})
	}
	token := b.oidcToken(claims{"aud": testPushAudience, "email": testPushAccount})
	if w := b.serve(push("M1"), token); w.Code != http.StatusServiceUnavailable || len(got) != 0 {
		t.Errorf("status %d and %v while the space is out of reach, want a retry", w.Code, got)
	}
	down = false
	b.mustServe(push("M1"))
	b.mustServe(push("M2"))
	want := ThreadID{Space: "spaces/S1", DM: true}.String()
	if !slices.Equal(got, []string{want, want}) {
		t.Errorf("threads %v, want %s twice", got, want)
	}
	if spaceCalls != 2 {
		t.Errorf("the space was asked for %d times, want once after the failure", spaceCalls)
	}

	// The same holds for a message that is looked up.
	b.api.answer = func(w http.ResponseWriter, _ apiCall) bool {
		_, _ = io.WriteString(w, `{"name":"spaces/S1/messages/M1","thread":{"name":"spaces/S1/threads/M1"},"space":{"name":"spaces/S1"}}`)
		return true
	}
	m, err := b.adapter.FetchMessage(t.Context(), want, "spaces/S1/messages/M1")
	if err != nil || m.ThreadID != want {
		t.Errorf("fetched %+v, %v; want it in %s", m, err, want)
	}
}

func TestOpenDM(t *testing.T) {
	b := newTestBot(t, Config{ImpersonateUser: "admin@example.com"})
	id, err := b.adapter.OpenDM(t.Context(), "users/known")
	if err != nil || id != "gchat:spaces/DMKNOWN:dm" {
		t.Errorf("existing DM: %q, %v", id, err)
	}
	if _, err := b.adapter.OpenDM(t.Context(), "users/new"); !errors.Is(err, ErrCannotOpenDM) {
		t.Errorf("new DM with an unknown email: %v, want ErrCannotOpenDM", err)
	}
	var subjects []string
	token := b.adapter.tokens.custom
	b.adapter.tokens.custom = func(ctx context.Context, scopes []string, subject string) (string, error) {
		subjects = append(subjects, subject)
		return token(ctx, scopes, subject)
	}
	if err := b.adapter.users.set(t.Context(), &User{Name: "users/new", DisplayName: "New", Email: "new@example.com"}); err != nil {
		t.Fatal(err)
	}
	id, err = b.adapter.OpenDM(t.Context(), "users/new")
	if err != nil || id != "gchat:spaces/DMNEW:dm" {
		t.Errorf("new DM: %q, %v", id, err)
	}
	setups := b.api.callsTo(http.MethodPost, "/v1/spaces:setup")
	if len(setups) != 1 || setups[0].Auth != "Bearer user-token" || !slices.Contains(subjects, "new@example.com") {
		t.Fatalf("setups %+v as %v", setups, subjects)
	}
	if space, _ := setups[0].JSON["space"].(map[string]any); space["singleUserBotDm"] != true || setups[0].JSON["memberships"] != nil {
		t.Errorf("setup body %v, want an app DM with no memberships", setups[0].JSON)
	}
	if !b.adapter.IsDM(id) {
		t.Errorf("IsDM(%q) = false", id)
	}
}

func TestMessagesOfAnotherSpaceAreRefused(t *testing.T) {
	b := newTestBot(t, Config{})
	thread := ThreadID{Space: "spaces/A", Thread: "spaces/A/threads/T"}.String()
	for _, msg := range []string{"spaces/B/messages/M1", "spaces/A/messages/M1/../../../B/messages/M1", "spaces/A/messages/M1?x=1", "M1"} {
		if _, err := b.adapter.EditMessage(t.Context(), thread, msg, chat.Text("x")); err == nil {
			t.Errorf("EditMessage(%q) succeeded", msg)
		}
		if err := b.adapter.DeleteMessage(t.Context(), thread, msg); err == nil {
			t.Errorf("DeleteMessage(%q) succeeded", msg)
		}
	}
	if calls := b.api.all(); len(calls) != 0 {
		t.Errorf("API called: %+v", calls)
	}
}

func TestEditReplacesCardsWithText(t *testing.T) {
	b := newTestBot(t, Config{})
	thread := ThreadID{Space: "spaces/A"}.String()
	if _, err := b.adapter.EditMessage(t.Context(), thread, "spaces/A/messages/M1", chat.Text("now text")); err != nil {
		t.Fatal(err)
	}
	calls := b.api.callsTo(http.MethodPatch, "/v1/spaces/A/messages/M1")
	if len(calls) != 1 || calls[0].Query.Get("updateMask") != "text,cardsV2" || calls[0].JSON["text"] != "now text" {
		t.Fatalf("edit %+v", calls)
	}
	if cards, ok := calls[0].JSON["cardsV2"].([]any); !ok || len(cards) != 0 {
		t.Errorf("cardsV2 %v, want []", calls[0].JSON["cardsV2"])
	}
}

func TestEditReplacesTextWithCards(t *testing.T) {
	b := newTestBot(t, Config{})
	c := &card.Card{Title: "Done"}
	if _, err := b.adapter.EditMessage(t.Context(), ThreadID{Space: "spaces/A"}.String(), "spaces/A/messages/M1", chat.CardMessage(c)); err != nil {
		t.Fatal(err)
	}
	call := b.api.callsTo(http.MethodPatch, "/v1/spaces/A/messages/M1")[0]
	if text, ok := call.JSON["text"]; !ok || text != "" || call.Query.Get("updateMask") != "text,cardsV2" {
		t.Errorf("edit %v with mask %q, want the text the message had cleared", call.JSON, call.Query.Get("updateMask"))
	}
}

func TestCardWithoutATitleIsAccepted(t *testing.T) {
	b := newTestBot(t, Config{})
	for _, c := range []*card.Card{
		{},
		{Subtitle: "Only a subtitle"},
		{ImageURL: "https://example.com/a.png"},
		{Subtitle: "Both", ImageURL: "https://example.com/a.png"},
	} {
		if _, err := b.adapter.PostMessage(t.Context(), "gchat:spaces/S1", chat.PostableMessage{Body: chat.CardBody{Card: c}}); err != nil {
			t.Errorf("card %+v: %v", c, err)
		}
	}
}

func TestCardHasFallbackText(t *testing.T) {
	b := newTestBot(t, Config{})
	thread := ThreadID{Space: "spaces/A"}.String()
	c := &card.Card{Title: "CI", Children: []card.Child{card.Text{Content: "**Build** failed"}}}
	for fallback, want := range map[string]string{"": "CI\nBuild failed", "CI is red": "CI is red"} {
		m := chat.PostableMessage{Body: chat.CardBody{Card: c, FallbackText: fallback}}
		if _, err := b.adapter.PostMessage(t.Context(), thread, m); err != nil {
			t.Fatal(err)
		}
		calls := b.api.callsTo(http.MethodPost, "/v1/spaces/A/messages")
		if got := calls[len(calls)-1].JSON["fallbackText"]; got != want {
			t.Errorf("fallbackText = %q, want %q", got, want)
		}
	}
}

func TestTableColumnsLineUpBesideEmoji(t *testing.T) {
	a := New(Config{})
	body, err := a.messageBody(chat.PostableMessage{Body: chat.MarkdownBody("| a | b |\n|---|---|\n| {{emoji:thumbs_up}} | 1 |\n| ok | 2 |")})
	if want := "```\na  | b\n---|--\n👍  | 1\nok | 2\n```"; err != nil || body.Text != want {
		t.Errorf("text = %q, %v, want %q", body.Text, err, want)
	}
}

func TestPostedMessageNamesItsThread(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.answer = func(w http.ResponseWriter, c apiCall) bool {
		_, _ = io.WriteString(w, `{"name":"spaces/A/messages/M9","thread":{"name":"spaces/A/threads/NEW"},"space":{"name":"spaces/A","spaceType":"SPACE"}}`)
		return true
	}
	want := ThreadID{Space: "spaces/A", Thread: "spaces/A/threads/NEW"}.String()
	sent, err := b.adapter.PostChannelMessage(t.Context(), "gchat:spaces/A", chat.Text("hi"))
	if err != nil || sent.ThreadID != want {
		t.Errorf("channel message is in %+v, %v; want %s", sent, err, want)
	}
	// Google starts a new thread when the one replied to is gone.
	sent, err = b.adapter.PostMessage(t.Context(), ThreadID{Space: "spaces/A", Thread: "spaces/A/threads/GONE"}.String(), chat.Text("hi"))
	if err != nil || sent.ThreadID != want {
		t.Errorf("reply is in %+v, %v; want %s", sent, err, want)
	}
	dm := ThreadID{Space: "spaces/A", DM: true}.String()
	b.api.answer = nil
	if sent, err = b.adapter.PostMessage(t.Context(), dm, chat.Text("hi")); err != nil || sent.ThreadID != dm {
		t.Errorf("direct message is in %+v, %v; want %s", sent, err, dm)
	}
}

func TestReplyToAMessageWithoutAThread(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		_, err := th.Post(ctx, chat.Text("hi"))
		return err
	})
	b.mustServe(messageEvent("spaces/S1", "SPACE", message("spaces/S1/messages/M1", "", "@Chatbot hi", mention(0, 8))))
	posts := b.api.callsTo(http.MethodPost, "/v1/spaces/S1/messages")
	if len(posts) != 1 || posts[0].JSON["thread"] != nil {
		t.Errorf("posts %+v, want one without a thread, since a message name is not one", posts)
	}
}

func TestMalformedNamesNeverReachThePath(t *testing.T) {
	b := newTestBot(t, Config{})
	for _, space := range []string{"spaces/A/../../x", "spaces/A?x=1", "users/A", "spaces/"} {
		if _, err := b.adapter.PostMessage(t.Context(), "gchat:"+space, chat.Text("hi")); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("posting to %q: %v, want ErrInvalidThreadID", space, err)
		}
	}
	att := b.adapter.RehydrateAttachment(chat.Attachment{FetchMetadata: map[string]string{"resourceName": "a/../../spaces/A"}})
	if _, err := att.Fetch(t.Context()); err == nil {
		t.Error("downloaded a resource name with dot segments")
	}
	if calls := b.api.all(); len(calls) != 0 {
		t.Errorf("API called: %+v", calls)
	}
}

func TestRemoveReactionLooksThroughEveryPage(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.answer = func(w http.ResponseWriter, c apiCall) bool {
		if c.Method != http.MethodGet {
			return false
		}
		body := `{"reactions":[{"name":"spaces/A/messages/M/reactions/r1","user":{"name":"users/alice"},"emoji":{"unicode":"👍"}}],"nextPageToken":"p2"}`
		if c.Query.Get("pageToken") == "p2" {
			body = `{"reactions":[{"name":"spaces/A/messages/M/reactions/r2","user":{"name":"` + testBotUserID + `"},"emoji":{"unicode":"👍"}}]}`
		}
		_, _ = io.WriteString(w, body)
		return true
	}
	// The fake has no reaction to delete, so it says 404.
	_ = b.adapter.RemoveReaction(t.Context(), ThreadID{Space: "spaces/A"}.String(), "spaces/A/messages/M", chat.EmojiThumbsUp)
	all := b.api.all()
	if last := all[len(all)-1]; last.Method != http.MethodDelete || last.Path != "/v1/spaces/A/messages/M/reactions/r2" {
		t.Errorf("last call %s %s, want the bot's reaction deleted", last.Method, last.Path)
	}
}

func TestWebhookAsksForARetryWithoutSigningKeys(t *testing.T) {
	b := newTestBot(t, Config{ProjectNumber: testProjectNumber})
	b.api.keysDown = true
	body := messageEvent("spaces/S1", "SPACE", message("spaces/S1/messages/M1", "", "hi"))
	if w := b.serve(body, b.chatToken(claims{"aud": testProjectNumber})); w.Code != http.StatusServiceUnavailable {
		t.Errorf("webhook status = %d, want 503 so that Google tries again", w.Code)
	}
	push := pushBody("google.workspace.chat.message.v1.created", map[string]any{})
	if w := b.serve(push, b.oidcToken(claims{"aud": testPushAudience, "email": testPushAccount})); w.Code != http.StatusServiceUnavailable {
		t.Errorf("push status = %d, want 503 so that Pub/Sub tries again", w.Code)
	}
}

func TestMentionAnnotationOffsets(t *testing.T) {
	b := newTestBot(t, Config{})
	at := func(start, length *int, name string) Annotation {
		an := Annotation{Type: "USER_MENTION", StartIndex: start, Length: length}
		if err := json.Unmarshal([]byte(`{"user":{"name":"`+testBotUserID+`","displayName":"`+name+`"}}`), &an.UserMention); err != nil {
			t.Fatal(err)
		}
		return an
	}
	tests := []struct {
		name, text string
		an         Annotation
		want       string
	}{
		{"offsets", "🙂 @Chatbot hi", at(new(3), new(8), ""), "🙂 @Bot hi"},
		{"zero start left out", "@Chatbot hi", at(nil, new(8), "Chatbot"), "@Bot hi"},
		{"zero start, no name", "@Chatbot hi", at(nil, new(8), ""), "@Bot hi"},
		{"negative length", "@Chatbot hi", at(new(5), new(-3), ""), "@Chatbot hi"},
		{"past the end", "hi", at(new(50), new(8), ""), "hi@Bot"},
		{"no offsets", "hi @Chatbot", at(nil, nil, "Chatbot"), "hi @Bot"},
	}
	for _, tt := range tests {
		if got := b.adapter.normalizeMentions(&Message{Text: tt.text, Annotations: []Annotation{tt.an}}); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestChannelPagesEnd(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.answer = func(w http.ResponseWriter, c apiCall) bool {
		body := `{"messages":[` + root("5") + `,` + root("4") + `,` + root("3") + `],"nextPageToken":"p2"}`
		if c.Query.Get("pageToken") == "p2" {
			body = `{"messages":[` + root("2") + `]}`
		}
		_, _ = io.WriteString(w, body)
		return true
	}
	// A limit of 1 stops in the middle of a page of Google Chat's.
	for limit, want := range map[int][]string{5: {"2.2", "3.3", "4.4", "5.5"}, 1: {"5.5", "4.4", "3.3", "2.2"}} {
		var got []string
		cursor := ""
		for range 10 {
			page, err := b.adapter.FetchChannelMessages(t.Context(), "gchat:spaces/A", chat.FetchOptions{Limit: limit, Cursor: cursor})
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range page.Messages {
				got = append(got, strings.TrimPrefix(m.ID, "spaces/A/messages/"))
			}
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("limit %d: messages %v, want each once: %v", limit, got, want)
		}
	}
}

func TestListThreadsLeavesNoneOut(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.answer = func(w http.ResponseWriter, c apiCall) bool {
		body := `{"messages":[` + root("5") + `,` + root("4") + `,` + root("3") + `],"nextPageToken":"p2"}`
		if c.Query.Get("pageToken") == "p2" {
			body = `{"messages":[` + root("2") + `]}`
		}
		_, _ = io.WriteString(w, body)
		return true
	}
	var got []string
	cursor := ""
	for range 10 {
		page, err := b.adapter.ListThreads(t.Context(), "gchat:spaces/A", cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, th := range page.Threads {
			if th.ReplyCount != 1 {
				t.Errorf("%s has %d messages, want the one listed", th.ID, th.ReplyCount)
			}
			got = append(got, strings.TrimPrefix(th.RootMessage.ID, "spaces/A/messages/"))
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if want := []string{"5.5", "4.4", "3.3", "2.2"}; !slices.Equal(got, want) {
		t.Errorf("threads %v, want %v", got, want)
	}
}

func TestDecodeCursor(t *testing.T) {
	for cursor, want := range map[string]struct {
		token string
		skip  int
	}{"": {"", 0}, "p2": {"p2", 0}, "p2|3": {"p2", 3}, "|3": {"", 3}, "p2|-1": {"p2", 0}, "p2|x": {"p2", 0}} {
		if token, skip := decodeCursor(cursor); token != want.token || skip != want.skip {
			t.Errorf("decodeCursor(%q) = %q, %d, want %q, %d", cursor, token, skip, want.token, want.skip)
		}
	}
}

func TestSpaceOfANotification(t *testing.T) {
	tests := []struct {
		name string
		n    Notification
		want string
	}{
		{"its target", Notification{TargetResource: "//chat.googleapis.com/spaces/A", Space: &Space{Name: "spaces/B"}}, "spaces/A"},
		{"its space, when the target is a user", Notification{TargetResource: "//cloudidentity.googleapis.com/users/1", Space: &Space{Name: "spaces/B"}}, "spaces/B"},
		{"its message's, when the space has no name", Notification{Space: &Space{}, Message: &Message{Space: &Space{Name: "spaces/C"}}}, "spaces/C"},
		{"unknown", Notification{}, ""},
	}
	for _, tt := range tests {
		if got := tt.n.spaceName(); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestListingADirectMessageKeepsItsThreadID(t *testing.T) {
	// Read as a user, messages say only the name of their space.
	b := newTestBot(t, Config{})
	b.api.answer = func(w http.ResponseWriter, c apiCall) bool {
		body := `{"name":"spaces/A","spaceType":"DIRECT_MESSAGE"}`
		if strings.HasSuffix(c.Path, "/messages") {
			body = `{"messages":[` + strings.Replace(root("5"), `"text"`, `"space":{"name":"spaces/A"},"text"`, 1) + `]}`
		}
		_, _ = io.WriteString(w, body)
		return true
	}
	want := ThreadID{Space: "spaces/A", DM: true}.String()
	threads, err := b.adapter.ListThreads(t.Context(), "gchat:spaces/A", "", 0)
	if err != nil || len(threads.Threads) != 1 || threads.Threads[0].ID != want {
		t.Errorf("threads %+v, %v; want %s", threads, err, want)
	}
	page, err := b.adapter.FetchChannelMessages(t.Context(), "gchat:spaces/A", chat.FetchOptions{Limit: 1})
	if err != nil || len(page.Messages) != 1 || page.Messages[0].ThreadID != want {
		t.Errorf("messages %+v, %v; want them in %s", page, err, want)
	}
}

func TestRateLimitIsWaitedOut(t *testing.T) {
	b := newTestBot(t, Config{})
	tokens := 0
	b.adapter.tokens.custom = func(context.Context, []string, string) (string, error) {
		tokens++
		return "token", nil
	}
	calls := 0
	b.api.answer = func(w http.ResponseWriter, _ apiCall) bool {
		if calls++; calls > 1 {
			return false
		}
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	if _, err := b.adapter.PostMessage(t.Context(), ThreadID{Space: "spaces/A"}.String(), chat.Text("hi")); err != nil || calls != 2 {
		t.Errorf("posting: %v after %d calls, want it to work the second time", err, calls)
	}
	if tokens != 2 {
		t.Errorf("asked for %d tokens, want a fresh one after the wait", tokens)
	}
}

func TestFilesAreNotSupported(t *testing.T) {
	b := newTestBot(t, Config{})
	m := chat.Text("see file")
	m.Files = []chat.FileUpload{{Filename: "a.txt", Data: []byte("a")}}
	_, err := b.adapter.PostMessage(t.Context(), ThreadID{Space: "spaces/A"}.String(), m)
	if !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("error %v", err)
	}
}

func TestSpaceSubscriptionIsCreatedOnce(t *testing.T) {
	b := newTestBot(t, Config{PubSubTopic: "projects/p/topics/chat", ImpersonateUser: "admin@example.com"})
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := b.adapter.EnsureSpaceSubscription(t.Context(), "spaces/S1"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := b.adapter.EnsureSpaceSubscription(t.Context(), "spaces/S1"); err != nil {
		t.Fatal(err)
	}
	creates := b.api.callsTo(http.MethodPost, "/v1/subscriptions")
	if len(creates) != 1 {
		t.Fatalf("%d subscriptions created", len(creates))
	}
	c := creates[0]
	if c.Auth != "Bearer events-token" || c.JSON["targetResource"] != "//chat.googleapis.com/spaces/S1" || c.JSON["ttl"] != "86400s" {
		t.Errorf("create %+v", c.JSON)
	}
	if c.JSON["notificationEndpoint"].(map[string]any)["pubsubTopic"] != "projects/p/topics/chat" {
		t.Errorf("endpoint %v", c.JSON["notificationEndpoint"])
	}
	raw, err := b.state.Get(t.Context(), "gchat:space-sub:spaces/S1")
	if err != nil || !strings.Contains(string(raw), `"subscriptionName":"subscriptions/new"`) {
		t.Errorf("cached %s, %v", raw, err)
	}
}

func TestMessageRevivesALapsedSubscription(t *testing.T) {
	b := newTestBot(t, Config{PubSubTopic: "projects/p/topics/chat"})
	lapsed := &spaceSubscription{Name: "subscriptions/old", ExpireMS: time.Now().Add(-time.Hour).UnixMilli()}
	if err := lapsed.save(t.Context(), b.state, spaceSubscriptionKey("spaces/S1")); err != nil {
		t.Fatal(err)
	}
	b.mustServe(messageEvent("spaces/S1", "SPACE", message("spaces/S1/messages/M1", "spaces/S1/threads/T1", "@Chatbot hi", mention(0, 8))))
	if err := b.chat.Shutdown(context.Background()); err != nil { // waits for the work the message started
		t.Fatal(err)
	}
	if n := len(b.api.callsTo(http.MethodPost, "/v1/subscriptions")); n != 1 {
		t.Errorf("%d subscriptions created, want 1", n)
	}
}

func TestExistingSpaceSubscriptionIsReused(t *testing.T) {
	b := newTestBot(t, Config{PubSubTopic: "projects/p/topics/chat"})
	b.api.existing = `{"subscriptions":[` +
		`{"name":"subscriptions/suspended","state":"DELETED","expireTime":"` + time.Now().Add(22*time.Hour).Format(time.RFC3339) + `"},` +
		`{"name":"subscriptions/stale","expireTime":"` + time.Now().Add(10*time.Minute).Format(time.RFC3339) + `"},` +
		`{"name":"subscriptions/live","expireTime":"` + time.Now().Add(20*time.Hour).Format(time.RFC3339) + `"}]}`
	if err := b.adapter.EnsureSpaceSubscription(t.Context(), "spaces/S1"); err != nil {
		t.Fatal(err)
	}
	if n := len(b.api.callsTo(http.MethodPost, "/v1/subscriptions")); n != 0 {
		t.Errorf("%d subscriptions created", n)
	}
	lists := b.api.callsTo(http.MethodGet, "/v1/subscriptions")
	if len(lists) != 1 || lists[0].Query.Get("filter") != `event_types:"google.workspace.chat.message.v1.created" AND target_resource="//chat.googleapis.com/spaces/S1"` {
		t.Errorf("lists %+v", lists)
	}
	raw, _ := b.state.Get(t.Context(), "gchat:space-sub:spaces/S1")
	if !strings.Contains(string(raw), "subscriptions/live") {
		t.Errorf("cached %s", raw)
	}
	if err := b.adapter.EnsureSpaceSubscription(t.Context(), "spaces/S1/../../x"); err == nil {
		t.Error("a malformed space was accepted")
	}
}

func TestSubscriptionUpkeep(t *testing.T) {
	expires := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	done := func(d time.Duration) string {
		return `{"done":true,"response":{"name":"subscriptions/s1","expireTime":"` + expires(d) + `"}}`
	}
	tests := []struct {
		name, existing string
		answers        map[string]string // by method and path; "409" is a conflict
		wantCalls      []string          // without the first list
		wantErr        string
		wantLife       time.Duration // about how long the record says it lives
	}{
		{"about to expire", `{"subscriptions":[{"name":"subscriptions/s1","state":"ACTIVE","expireTime":"` + expires(20*time.Minute) + `"}]}`,
			map[string]string{"PATCH /v1/subscriptions/s1": done(24 * time.Hour)},
			[]string{"PATCH /v1/subscriptions/s1"}, "", 24 * time.Hour},
		{"suspended", `{"subscriptions":[{"name":"subscriptions/s1","state":"SUSPENDED","expireTime":"` + expires(20*time.Hour) + `"}]}`,
			map[string]string{"POST /v1/subscriptions/s1:reactivate": done(20 * time.Hour)},
			[]string{"POST /v1/subscriptions/s1:reactivate"}, "", 20 * time.Hour},
		{"operation failed", `{}`,
			map[string]string{"POST /v1/subscriptions": `{"done":true,"error":{"code":7,"message":"no access to the topic"}}`},
			[]string{"POST /v1/subscriptions"}, "no access to the topic", 0},
		{"operation takes a moment", `{}`,
			map[string]string{"POST /v1/subscriptions": `{"name":"operations/1"}`, "GET /v1/operations/1": done(24 * time.Hour)},
			[]string{"POST /v1/subscriptions", "GET /v1/operations/1"}, "", 24 * time.Hour},
		{"reactivated about to expire", `{"subscriptions":[{"name":"subscriptions/s1","state":"SUSPENDED","expireTime":"` + expires(2*time.Minute) + `"}]}`,
			map[string]string{
				"POST /v1/subscriptions/s1:reactivate": `{"name":"operations/1"}`,
				"GET /v1/operations/1":                 done(2 * time.Minute),
				"PATCH /v1/subscriptions/s1":           done(24 * time.Hour),
			},
			[]string{"POST /v1/subscriptions/s1:reactivate", "GET /v1/operations/1", "PATCH /v1/subscriptions/s1"}, "", 24 * time.Hour},
		{"operation never finishes", `{}`,
			map[string]string{"POST /v1/subscriptions": `{"name":"operations/1"}`, "GET /v1/operations/1": `{"name":"operations/1"}`},
			append([]string{"POST /v1/subscriptions"}, slices.Repeat([]string{"GET /v1/operations/1"}, 5)...), "not finished", 0},
		{"lost a race", `{}`,
			map[string]string{"POST /v1/subscriptions": "409"},
			[]string{"POST /v1/subscriptions", "GET /v1/subscriptions"}, "ALREADY_EXISTS", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{PubSubTopic: "projects/p/topics/chat"})
			b.api.existing = tt.existing
			b.adapter.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
			b.api.answer = func(w http.ResponseWriter, c apiCall) bool {
				body, ok := tt.answers[c.Method+" "+c.Path]
				if body == "409" {
					w.WriteHeader(http.StatusConflict)
					body = `{"error":{"code":409,"status":"ALREADY_EXISTS","message":"exists"}}`
				}
				_, _ = io.WriteString(w, body)
				return ok
			}
			err := b.adapter.EnsureSpaceSubscription(t.Context(), "spaces/S1")
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
			var calls []string
			for _, c := range b.api.all()[1:] {
				calls = append(calls, c.Method+" "+c.Path)
			}
			if !slices.Equal(calls, tt.wantCalls) {
				t.Errorf("calls %q, want %q", calls, tt.wantCalls)
			}
			record, err := readSpaceSubscription(t.Context(), b.state, spaceSubscriptionKey("spaces/S1"))
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantErr != "" {
				if record != nil {
					t.Errorf("recorded %+v for a failed subscription", record)
				}
				return
			}
			if life := time.Until(record.expires()); life > tt.wantLife+time.Minute || life < tt.wantLife-time.Minute {
				t.Errorf("recorded for %v, want about %v", life, tt.wantLife)
			}
		})
	}
}

func TestSubscriptionLifecycleEvents(t *testing.T) {
	push := func(event string) map[string]any {
		body := pushBody("google.workspace.events.subscription.v1."+event, map[string]any{"subscription": map[string]any{"name": "subscriptions/s1"}})
		body["message"].(map[string]any)["attributes"].(map[string]string)["ce-subject"] = "//workspaceevents.googleapis.com/subscriptions/s1"
		return body
	}
	setup := func(t *testing.T, target string) *testBot {
		b := newTestBot(t, Config{PubSubTopic: "projects/p/topics/chat"})
		b.api.answer = func(w http.ResponseWriter, c apiCall) bool {
			switch c.Method + " " + c.Path {
			case "GET /v1/subscriptions/s1":
				_, _ = io.WriteString(w, `{"name":"subscriptions/s1","targetResource":"`+target+`"}`)
			case "PATCH /v1/subscriptions/s1":
				_, _ = io.WriteString(w, `{"done":true,"response":{"name":"subscriptions/s1","expireTime":"`+time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339)+`"}}`)
			default:
				return false
			}
			return true
		}
		record := &spaceSubscription{Name: "subscriptions/s1", ExpireMS: time.Now().Add(12 * time.Hour).UnixMilli()}
		if err := record.save(t.Context(), b.state, spaceSubscriptionKey("spaces/S1")); err != nil {
			t.Fatal(err)
		}
		return b
	}
	record := func(b *testBot) *spaceSubscription {
		if err := b.chat.Shutdown(context.Background()); err != nil { // waits for the work the push started
			t.Fatal(err)
		}
		r, err := readSpaceSubscription(context.Background(), b.state, spaceSubscriptionKey("spaces/S1"))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	t.Run("reminder", func(t *testing.T) {
		b := setup(t, "//chat.googleapis.com/spaces/S1")
		b.mustServe(push("expirationReminder"))
		if r := record(b); r == nil || time.Until(r.expires()) < 23*time.Hour {
			t.Errorf("the subscription was not renewed: %+v", r)
		}
	})
	t.Run("suspended", func(t *testing.T) {
		b := setup(t, "//chat.googleapis.com/spaces/S1")
		b.mustServe(push("suspended"))
		if r := record(b); r != nil {
			t.Errorf("a suspended subscription is still on record: %+v", r)
		}
	})
	t.Run("sent again after a failure", func(t *testing.T) {
		for status, want := range map[int]int{http.StatusBadGateway: http.StatusServiceUnavailable, http.StatusNotFound: http.StatusOK} {
			for _, event := range []string{"expirationReminder", "suspended"} {
				b := setup(t, "//chat.googleapis.com/spaces/S1")
				b.api.answer = func(w http.ResponseWriter, _ apiCall) bool {
					w.WriteHeader(status)
					return true
				}
				if got := b.serve(push(event), b.oidcToken(claims{"aud": testPushAudience, "email": testPushAccount})).Code; got != want {
					t.Errorf("%s answered %d when Google answered %d, want %d", event, got, status, want)
				}
			}
		}
	})
	t.Run("not a space", func(t *testing.T) {
		b := setup(t, "//cloudidentity.googleapis.com/users/1")
		b.mustServe(push("expirationReminder"))
		record(b)
		if n := len(b.api.callsTo(http.MethodPatch, "/v1/subscriptions/s1")); n != 0 {
			t.Error("a subscription of something else was renewed")
		}
	})
}

func TestSubscriptionAttemptOutlivesItsCaller(t *testing.T) {
	var g subscriptionGroup
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := g.do(ctx, "k", func(ctx context.Context) error { return ctx.Err() }); err != nil {
		t.Errorf("the attempt ended with its caller: %v", err)
	}
	func() {
		defer func() { _ = recover() }()
		_ = g.do(t.Context(), "k", func(context.Context) error { panic("boom") })
	}()
	if len(g.running) != 0 {
		t.Error("an attempt that panicked still holds its key")
	}
}

func TestUserCacheIsBounded(t *testing.T) {
	c := newUserCache(memory.New())
	for i := range maxUsersInMemory + 10 {
		c.remember(fmt.Sprint("users/", i), cachedUser{})
	}
	if len(c.memory) > maxUsersInMemory {
		t.Errorf("%d users in memory", len(c.memory))
	}
}

func TestUserCacheLeavesOutUnknownUsers(t *testing.T) {
	c := newUserCache(memory.New())
	for _, u := range []*User{nil, {DisplayName: "Ann"}, {Name: "users/a"}, {Name: "users/a", DisplayName: "unknown"}} {
		if err := c.set(t.Context(), u); err != nil {
			t.Error(err)
		}
	}
	if len(c.memory) != 0 {
		t.Errorf("remembered %v", c.memory)
	}
}

func TestUserCacheKeepsAnEmailStoredMeanwhile(t *testing.T) {
	// The lookup of a user without an email finds nothing, and before its
	// result is stored another call stores the email.
	state := &hookedState{StateStore: memory.New()}
	c := newUserCache(state)
	state.afterGet = func() {
		state.afterGet = nil
		if err := c.set(t.Context(), &User{Name: "users/a", DisplayName: "Ann", Email: "ann@example.com"}); err != nil {
			t.Error(err)
		}
	}
	if err := c.set(t.Context(), &User{Name: "users/a", DisplayName: "Ann"}); err != nil {
		t.Fatal(err)
	}
	other, err := newUserCache(state).get(t.Context(), "users/a")
	if err != nil || other == nil || other.Email != "ann@example.com" {
		t.Errorf("stored user %+v, %v; want the email kept", other, err)
	}
}

func TestFetchMessagesOldestFirst(t *testing.T) {
	b := newTestBot(t, Config{})
	// Listed messages name their senders from what webhooks taught.
	b.mustServe(messageEvent("spaces/S1", "SPACE", message("spaces/S1/messages/M0", "", "hello")))
	thread := ThreadID{Space: "spaces/S1", Thread: "spaces/S1/threads/T1"}.String()
	page, err := b.adapter.FetchMessages(t.Context(), thread, chat.FetchOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 2 || page.Messages[0].ID != "spaces/S1/messages/old" || page.Messages[1].ID != "spaces/S1/messages/new" || page.NextCursor != "next" {
		t.Fatalf("page %+v", page)
	}
	if a := page.Messages[1].Author; a.FullName != "Alice" || a.Email != "alice@example.com" {
		t.Errorf("author %+v", a)
	}
	if a := page.Messages[0].Author; a.UserID != "users/bob" || a.FullName != "User bob" {
		t.Errorf("unknown author %+v", a)
	}
	q := b.api.callsTo(http.MethodGet, "/v1/spaces/S1/messages")[0].Query
	if q.Get("filter") != `thread.name = "spaces/S1/threads/T1"` || q.Get("orderBy") != "createTime desc" || q.Get("pageSize") != "2" {
		t.Errorf("query %v", q)
	}
}

const (
	testEndpoint      = "https://bot.example/api/webhooks/gchat"
	testPushAudience  = "https://bot.example/api/webhooks/gchat/pubsub"
	testPushAccount   = "push@proj.iam.gserviceaccount.com"
	testProjectNumber = "123456"
	testBotUserID     = "users/bot"
)

type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeGoogle
	state   chat.StateStore
}

// newTestBot returns a Chat with a Google Chat adapter that talks to a
// fake Google. Its tokens are "bot-token", "user-token" and
// "events-token", by identity.
func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	api := newFakeGoogle(t)
	cfg.BotUserID = testBotUserID
	cfg.UserName = "Bot"
	cfg.EndpointURL = testEndpoint
	cfg.ProjectNumber = testProjectNumber
	cfg.PubSubAudience = testPushAudience
	cfg.PubSubServiceAccountEmail = testPushAccount
	cfg.APIURL = api.srv.URL
	cfg.WorkspaceEventsURL = api.srv.URL
	cfg.Token = func(_ context.Context, scopes []string, subject string) (string, error) {
		switch {
		case subject != "" && strings.Join(scopes, " ") == strings.Join(eventsScopes, " "):
			return "events-token", nil
		case subject != "":
			return "user-token", nil
		}
		return "bot-token", nil
	}
	a := New(cfg)
	a.oidcKeys.URL = api.srv.URL + "/oauth2/v3/certs"
	a.chatKeys.URL = api.srv.URL + "/x509/chat"
	state := memory.New()
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "Bot",
		Adapters: []chat.Adapter{a},
		State:    state,
		Go:       func(task func()) { task() },
		Logger:   slog.New(slog.DiscardHandler),
		OnError:  func(_ context.Context, err error) { t.Errorf("chat error: %v", err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return &testBot{t: t, chat: c, adapter: a, api: api, state: state}
}

func (b *testBot) serve(body any, token string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, testEndpoint, strings.NewReader(string(raw)))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("gchat").ServeHTTP(w, r)
	return w
}

// mustServe posts an event or a push with a valid token for it.
func (b *testBot) mustServe(body map[string]any) *httptest.ResponseRecorder {
	b.t.Helper()
	token := b.oidcToken(claims{"aud": testEndpoint, "email": chatServiceAccount})
	if _, ok := body["subscription"]; ok {
		token = b.oidcToken(claims{"aud": testPushAudience, "email": testPushAccount})
	}
	w := b.serve(body, token)
	if w.Code != http.StatusOK {
		b.t.Fatalf("webhook status %d: %s", w.Code, w.Body.String())
	}
	return w
}

type claims map[string]any

// oidcToken is a Google ID token, signed with the fake's OpenID key.
func (b *testBot) oidcToken(extra claims) string {
	c := claims{"iss": "https://accounts.google.com", "email_verified": true, "exp": time.Now().Add(time.Hour).Unix()}
	for k, v := range extra {
		c[k] = v
	}
	return signToken(b.api.key, "oidc-1", c)
}

// chatToken is a token Chat's service account signs itself.
func (b *testBot) chatToken(extra claims) string {
	c := claims{"iss": chatServiceAccount, "exp": time.Now().Add(time.Hour).Unix()}
	for k, v := range extra {
		c[k] = v
	}
	return signToken(b.api.key, "chat-1", c)
}

// messageEvent is a message to the app, in the add-on event format.
func messageEvent(space, spaceType string, msg map[string]any) map[string]any {
	return map[string]any{
		"chat": map[string]any{
			"user":      msg["sender"],
			"eventTime": "2026-12-21T10:00:00Z",
			"messagePayload": map[string]any{
				"space":   map[string]any{"name": space, "spaceType": spaceType},
				"message": msg,
			},
		},
	}
}

// message is a message from Alice.
func message(name, thread, text string, annotations ...map[string]any) map[string]any {
	m := map[string]any{
		"name":        name,
		"sender":      map[string]any{"name": "users/alice", "displayName": "Alice", "email": "alice@example.com", "type": "HUMAN"},
		"createTime":  "2026-12-21T10:00:00Z",
		"text":        text,
		"annotations": annotations,
	}
	if thread != "" {
		m["thread"] = map[string]any{"name": thread}
	}
	return m
}

// root is the first message of a thread, as the API lists it.
func root(id string) string {
	return `{"name":"spaces/A/messages/` + id + `.` + id + `","thread":{"name":"spaces/A/threads/` + id + `"},"sender":{"name":"users/bob"},"text":"x"}`
}

// mention is an annotation mentioning the bot at a UTF-16 offset.
func mention(start, length int) map[string]any {
	return map[string]any{
		"type": "USER_MENTION", "startIndex": start, "length": length,
		"userMention": map[string]any{"user": map[string]any{"name": testBotUserID, "displayName": "Chatbot", "type": "BOT"}, "type": "MENTION"},
	}
}

// pushBody is a Pub/Sub push of a Workspace Events notification in
// spaces/S1.
func pushBody(eventType string, payload map[string]any) map[string]any {
	data, _ := json.Marshal(payload)
	return map[string]any{
		"message": map[string]any{
			"data":        base64.StdEncoding.EncodeToString(data),
			"messageId":   "pm-1",
			"publishTime": "2026-12-21T10:00:00Z",
			"attributes": map[string]string{
				"ce-type":    eventType,
				"ce-subject": "//chat.googleapis.com/spaces/S1",
				"ce-time":    "2026-12-21T10:00:00Z",
			},
		},
		"subscription": "projects/p/subscriptions/chat-push",
	}
}

func signToken(key *rsa.PrivateKey, kid string, c claims) string {
	raw, err := jwt.Sign(key, kid, c)
	if err != nil {
		panic(err)
	}
	return raw
}

// fakeGoogle serves Google's signing keys, the Chat API and the Workspace
// Events API, and records the API calls.
type fakeGoogle struct {
	srv *httptest.Server
	key *rsa.PrivateKey
	// existing is the body of a subscriptions.list response.
	existing string
	// answer, if set, answers an API call itself when it returns true.
	answer func(w http.ResponseWriter, c apiCall) bool
	// keysDown makes the signing keys unavailable.
	keysDown bool

	mu    sync.Mutex
	calls []apiCall
}

type apiCall struct {
	Method string
	Path   string
	Query  url.Values
	Auth   string
	JSON   map[string]any
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeGoogle{key: key, existing: `{}`}
	jwks, _ := json.Marshal(map[string]any{"keys": []any{map[string]string{
		"kid": "oidc-1", "kty": "RSA", "alg": "RS256", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}})
	certs, _ := json.Marshal(map[string]string{"chat-1": selfSigned(t, key)})
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.keysDown && !strings.HasPrefix(r.URL.Path, "/v1/") {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		switch r.URL.Path {
		case "/oauth2/v3/certs":
			_, _ = w.Write(jwks)
			return
		case "/x509/chat":
			_, _ = w.Write(certs)
			return
		}
		body, _ := io.ReadAll(r.Body)
		call := apiCall{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Auth: r.Header.Get("Authorization")}
		_ = json.Unmarshal(body, &call.JSON)
		f.mu.Lock()
		f.calls = append(f.calls, call)
		existing := f.existing
		f.mu.Unlock()
		if f.answer != nil && f.answer(w, call) {
			return
		}
		if !strings.HasPrefix(call.Auth, "Bearer ") {
			http.Error(w, `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"no token"}}`, http.StatusUnauthorized)
			return
		}
		notFound := func() {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":404,"status":"NOT_FOUND","message":"not found"}}`)
		}
		switch route := r.Method + " " + r.URL.Path; {
		case route == "GET /v1/spaces:findDirectMessage":
			if r.URL.Query().Get("name") == "users/known" {
				_, _ = io.WriteString(w, `{"name":"spaces/DMKNOWN","spaceType":"DIRECT_MESSAGE"}`)
				return
			}
			notFound()
		case route == "POST /v1/spaces:setup":
			_, _ = io.WriteString(w, `{"name":"spaces/DMNEW","spaceType":"DIRECT_MESSAGE"}`)
		case route == "GET /v1/subscriptions":
			// Google rejects a filter without an event type.
			if !strings.Contains(r.URL.Query().Get("filter"), "event_types:") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
				return
			}
			_, _ = io.WriteString(w, existing)
		case route == "POST /v1/subscriptions":
			_, _ = io.WriteString(w, `{"name":"operations/1","done":true,"response":{"name":"subscriptions/new","expireTime":"`+
				time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339)+`"}}`)
		case route == "GET /v1/spaces/S1/messages/M1":
			_, _ = io.WriteString(w, `{"name":"spaces/S1/messages/M1","thread":{"name":"spaces/S1/threads/T1"},"space":{"name":"spaces/S1","spaceType":"SPACE"}}`)
		case route == "GET /v1/spaces/S1/messages":
			_, _ = io.WriteString(w, `{"messages":[`+
				`{"name":"spaces/S1/messages/new","sender":{"name":"users/alice","type":"HUMAN"},"text":"second","createTime":"2026-12-21T10:01:00Z","thread":{"name":"spaces/S1/threads/T1"}},`+
				`{"name":"spaces/S1/messages/old","sender":{"name":"users/bob","type":"HUMAN"},"text":"first","createTime":"2026-12-21T10:00:00Z","thread":{"name":"spaces/S1/threads/T1"}}],`+
				`"nextPageToken":"next"}`)
		case route == "GET /v1/spaces/S1":
			_, _ = io.WriteString(w, `{"name":"spaces/S1","spaceType":"SPACE"}`)
		case route == "GET /v1/users/alice":
			notFound()
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages"):
			if problem := invalidMessage(call.JSON); problem != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"`+problem+`"}}`)
				return
			}
			space := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/"), "/messages")
			_ = json.NewEncoder(w).Encode(map[string]any{"name": space + "/messages/sent-1", "thread": call.JSON["thread"], "space": map[string]any{"name": space}})
		case r.Method == http.MethodPatch:
			_ = json.NewEncoder(w).Encode(map[string]any{"name": strings.TrimPrefix(r.URL.Path, "/v1/")})
		default:
			notFound()
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// invalidMessage says why Google Chat refuses to create a message, or "".
//
// See https://developers.google.com/workspace/chat/api/reference/rest/v1/cards
func invalidMessage(m map[string]any) string {
	cards, _ := m["cardsV2"].([]any)
	if text, _ := m["text"].(string); text == "" && len(cards) == 0 {
		return "message cannot be empty"
	}
	for _, c := range cards {
		c, _ := c.(map[string]any)["card"].(map[string]any)
		if header, ok := c["header"].(map[string]any); ok && (header["title"] == nil || header["title"] == "") {
			return "header.title is required"
		}
		sections, _ := c["sections"].([]any)
		if len(sections) == 0 {
			return "sections is required"
		}
		for _, s := range sections {
			if widgets, _ := s.(map[string]any)["widgets"].([]any); len(widgets) == 0 {
				return "a section needs a widget"
			}
		}
	}
	return ""
}

func (f *fakeGoogle) callsTo(method, path string) []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []apiCall
	for _, c := range f.calls {
		if c.Method == method && c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeGoogle) all() []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]apiCall(nil), f.calls...)
}

// selfSigned returns a PEM certificate for key, as Google publishes the
// Chat service account's keys.
func selfSigned(t *testing.T, key *rsa.PrivateKey) string {
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: chatServiceAccount},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// hookedState calls afterGet after each read.
type hookedState struct {
	chat.StateStore
	afterGet func()
}

func (s *hookedState) Get(ctx context.Context, key string) (json.RawMessage, error) {
	b, err := s.StateStore.Get(ctx, key)
	if s.afterGet != nil {
		s.afterGet()
	}
	return b, err
}
