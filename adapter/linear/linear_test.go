package linear

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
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
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/cutcall"
	"github.com/autonomousminds/chat-go/internal/failstore"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDMatchesTypeScript(t *testing.T) {
	tests := []struct {
		id   ThreadID
		want string
	}{
		{ThreadID{IssueID: "abc123-def456-789"}, "linear:abc123-def456-789"},
		{ThreadID{IssueID: "2174add1-f7c8-44e3-bbf3-2d60b5ea8bc9"}, "linear:2174add1-f7c8-44e3-bbf3-2d60b5ea8bc9"},
		{ThreadID{IssueID: "issue-123", CommentID: "comment-456"}, "linear:issue-123:c:comment-456"},
		{ThreadID{IssueID: "issue-123", AgentSessionID: "session-789"}, "linear:issue-123:s:session-789"},
		{ThreadID{IssueID: "issue-123", CommentID: "comment-456", AgentSessionID: "session-789"}, "linear:issue-123:c:comment-456:s:session-789"},
	}
	for _, tt := range tests {
		if got := tt.id.String(); got != tt.want {
			t.Errorf("%+v encodes as %q, want %q", tt.id, got, tt.want)
		}
		if back, err := DecodeThreadID(tt.want); err != nil || back != tt.id {
			t.Errorf("DecodeThreadID(%q) = %+v, %v", tt.want, back, err)
		}
	}
	for _, bad := range []string{"slack:C123:ts123", "linear:", "nonsense", "linear:a:b", "linear:i:s:x:c:y"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) error %v", bad, err)
		}
	}
	a := New(Config{})
	for id, want := range map[string]string{"linear:issue-123": "linear:issue-123", "linear:issue-123:c:comment-456": "linear:issue-123", "linear:issue-123:s:s1": "linear:issue-123"} {
		if got, err := a.ChannelID(id); err != nil || got != want {
			t.Errorf("ChannelID(%q) = %q, %v", id, got, err)
		}
	}
}

func TestConfiguration(t *testing.T) {
	tests := map[string]Config{
		"no auth":              {WebhookSecret: "s"},
		"two auth modes":       {APIKey: "k", AccessToken: "t", WebhookSecret: "s"},
		"client ID alone":      {ClientID: "id", WebhookSecret: "s"},
		"half credentials":     {ClientCredentials: &ClientCredentials{ClientID: "id"}, WebhookSecret: "s"},
		"no webhook check":     {APIKey: "k"},
		"unknown mode":         {APIKey: "k", WebhookSecret: "s", Mode: "chat"},
		"short encryption key": {ClientID: "id", ClientSecret: "secret", WebhookSecret: "s", EncryptionKey: strings.Repeat("ab", 16)},
	}
	for name, cfg := range tests {
		if err := New(cfg).Initialize(t.Context(), nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestIdentityAndAuthorization(t *testing.T) {
	b := newTestBot(t, Config{})
	if b.adapter.BotUserID() != "bot-user-id" || b.adapter.UserName() != "test-bot" {
		t.Errorf("identity %q %q", b.adapter.BotUserID(), b.adapter.UserName())
	}
	if got := b.api.calls("ChatViewer")[0].auth; got != "lin_api_key" {
		t.Errorf("API key sent as %q, want it bare", got)
	}

	oauth := newTestBot(t, Config{AccessToken: "oauth-token"})
	if got := oauth.api.calls("ChatViewer")[0].auth; got != "Bearer oauth-token" {
		t.Errorf("access token sent as %q", got)
	}

	failing := newTestBot(t, Config{}, func(f *fakeLinear) {
		f.ops["ChatViewer"] = func(gqlCall) any { return gqlError(http.StatusOK, "authentication error", "", "bad key") }
	})
	if failing.adapter.BotUserID() != "" {
		t.Error("bot ID set after a failed viewer query")
	}
}

func TestWebhookVerification(t *testing.T) {
	b := newTestBot(t, Config{})
	body := mustJSON(t, commentWebhook(nil))
	now := time.Now().UnixMilli()
	tests := []struct {
		name   string
		body   []byte
		sig    string
		status int
		text   string
	}{
		{"no signature", body, "", 400, "Missing webhook signature"},
		{"not hex", body, "invalid-hex-signature", 400, "Invalid webhook"},
		{"other secret", body, sign(body, "wrong-secret"), 400, "Invalid webhook"},
		{"valid", body, sign(body, webhookSecret), 200, ""},
		{"ten minutes old", withTimestamp(t, now-10*60*1000), "", 400, "Invalid webhook"},
		{"thirty seconds old", withTimestamp(t, now-30*1000), "", 200, ""},
		{"no timestamp", withTimestamp(t, 0), "", 400, "Invalid webhook"},
		{"invalid JSON", []byte("not-valid-json{{{"), "", 400, "Invalid webhook"},
		{"unknown type", []byte(fmt.Sprintf(`{"type":"Issue","action":"create","organizationId":"org-123","webhookTimestamp":%d}`, now)), "", 200, ""},
	}
	for _, tt := range tests {
		sig := tt.sig
		if sig == "" && tt.name != "no signature" {
			sig = sign(tt.body, webhookSecret)
		}
		w := b.serveSigned(tt.body, sig)
		if w.Code != tt.status || !strings.Contains(w.Body.String(), tt.text) {
			t.Errorf("%s: %d %q, want %d %q", tt.name, w.Code, w.Body.String(), tt.status, tt.text)
		}
	}
}

func TestCustomVerifier(t *testing.T) {
	var refuse bool
	b := newTestBot(t, Config{WebhookSecret: "-", VerifyWebhook: func(r *http.Request, body []byte) error {
		if again, err := io.ReadAll(r.Body); err != nil || !bytes.Equal(again, body) {
			t.Errorf("the request's body reads as %q, %v", again, err)
		}
		if refuse {
			return errors.New("no")
		}
		return nil
	}})
	got := b.onMessages()
	body := mustJSON(t, commentWebhook(map[string]any{"body": "@test-bot hi"}))
	if w := b.serveSigned(body, ""); w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	if len(*got) != 1 {
		t.Fatalf("delivered %d messages", len(*got))
	}
	refuse = true
	if w := b.serveSigned(body, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("refused request answered %d", w.Code)
	}
}

func TestCommentCreated(t *testing.T) {
	b := newTestBot(t, Config{})
	got := b.onMessages()
	b.deliver(commentWebhook(map[string]any{"body": "@test-bot Hello from **webhook**"}))
	b.deliver(commentWebhook(map[string]any{"id": "reply-1", "parentId": "comment-abc", "body": "@test-bot again"}))
	b.deliver(commentWebhook(map[string]any{"id": "c3", "issueId": nil, "body": "@test-bot no issue"}))
	b.deliver(commentWebhook(map[string]any{"id": "c4", "user": nil, "body": "@test-bot no user"}))
	b.deliver(commentWebhook(map[string]any{"id": "c5", "userId": "bot-user-id", "user": map[string]any{"id": "bot-user-id", "name": "Bot"}, "body": "@test-bot self"}))
	b.deliver(commentWebhook(map[string]any{"id": "c6", "body": "not for the bot"}))
	if len(*got) != 2 {
		t.Fatalf("delivered %v", ids(*got))
	}
	m := (*got)[0]
	if m.ThreadID != "linear:issue-123:c:comment-abc" || m.ID != "comment-abc" || m.Text != "@test-bot Hello from webhook" {
		t.Errorf("message %+v", m)
	}
	if m.Author.UserID != "user-456" || m.Author.UserName != "Test User" || m.Author.FullName != "Test User" || m.Author.IsBot != chat.NotBot || m.Author.IsMe {
		t.Errorf("author %+v", m.Author)
	}
	if !m.Metadata.DateSent.Equal(time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)) || m.Metadata.Edited {
		t.Errorf("metadata %+v", m.Metadata)
	}
	raw := m.Raw.(*RawMessage)
	if raw.Kind != "comment" || raw.OrganizationID != "org-123" || raw.Comment.URL != "https://linear.app/test/issue/TEST-1#comment-abc" {
		t.Errorf("raw %+v", raw)
	}
	if (*got)[1].ThreadID != "linear:issue-123:c:comment-abc" || (*got)[1].ID != "reply-1" {
		t.Errorf("reply %+v", (*got)[1])
	}
}

func TestCommentLifecycle(t *testing.T) {
	b := newTestBot(t, Config{})
	created := b.onMessages()
	type update struct{ threadID, id, text, prevText string }
	var updates []update
	var prev []*chat.Message
	b.chat.OnMessageUpdated(func(_ context.Context, th *chat.Thread, m, previous *chat.Message) error {
		updates = append(updates, update{th.ID(), m.ID, m.Text, previous.Text})
		prev = append(prev, previous)
		if !m.Metadata.EditedAt.Equal(time.Date(2026, 4, 1, 12, 4, 3, 0, time.UTC)) || m.Author.UserID != "author" {
			t.Errorf("updated message %+v", m)
		}
		return nil
	})
	var deleted []chat.MessageDeletedEvent
	b.chat.OnMessageDeleted(func(_ context.Context, e *chat.MessageDeletedEvent) error {
		deleted = append(deleted, *e)
		return nil
	})

	b.deliver(commentUpdate(t, nil))
	if len(updates) != 1 || updates[0] != (update{"linear:issue-123:c:root", "reply", "The new text", "Original text"}) || prev[0].Metadata.Edited {
		t.Fatalf("updates %+v, previous %+v", updates, prev)
	}

	// The previous text's edit time comes from updatedFrom.
	for _, tt := range []struct {
		from map[string]any
		want time.Time
	}{
		{map[string]any{"editedAt": nil}, time.Time{}},
		{map[string]any{"editedAt": "2026-04-01T12:01:00.000Z"}, time.Date(2026, 4, 1, 12, 1, 0, 0, time.UTC)},
		{map[string]any{}, time.Date(2026, 4, 1, 12, 2, 0, 0, time.UTC)},
	} {
		prev = nil
		from := map[string]any{"body": "Original text", "updatedAt": "2026-04-01T12:02:00.000Z"}
		maps.Copy(from, tt.from)
		b.deliver(commentUpdate(t, func(p map[string]any) { p["updatedFrom"] = from }))
		if len(prev) != 1 || prev[0].Metadata.Edited != !tt.want.IsZero() || !prev[0].Metadata.EditedAt.Equal(tt.want) {
			t.Errorf("updatedFrom %v: previous metadata %+v", tt.from, prev[0].Metadata)
		}
	}

	// Changes other than the text, and the bot's own edits, are not
	// delivered.
	updates = nil
	b.deliver(commentUpdate(t, func(p map[string]any) { p["updatedFrom"] = map[string]any{"resolvedAt": nil} }))
	b.deliver(commentUpdate(t, func(p map[string]any) { p["updatedFrom"] = map[string]any{"body": "The **new** text"} }))
	b.deliver(commentUpdate(t, func(p map[string]any) {
		d := p["data"].(map[string]any)
		d["user"], d["userId"] = nil, "bot-user-id"
	}))
	if len(updates) != 0 {
		t.Errorf("delivered %+v", updates)
	}
	b.deliver(commentUpdate(t, func(p map[string]any) {
		p["updatedFrom"] = map[string]any{"body": ""}
		d := p["data"].(map[string]any)
		d["user"], d["parentId"] = nil, nil
	}))
	if len(updates) != 1 || updates[0].threadID != "linear:issue-123:c:reply" || updates[0].prevText != "" {
		t.Errorf("update without a user: %+v", updates)
	}

	b.deliver(commentUpdate(t, func(p map[string]any) { p["action"], p["updatedFrom"] = "remove", nil }))
	b.deliver(commentUpdate(t, func(p map[string]any) {
		p["action"], p["data"] = "remove", map[string]any{"issueId": "issue-123", "id": "root"}
	}))
	b.deliver(commentUpdate(t, func(p map[string]any) {
		p["action"] = "remove"
		p["data"].(map[string]any)["issueId"] = nil
	}))
	if len(deleted) != 2 {
		t.Fatalf("deleted %+v", deleted)
	}
	d := deleted[0]
	if d.ThreadID != "linear:issue-123:c:root" || d.ChannelID != "linear:issue-123" || d.MessageID != "reply" ||
		!d.DeletedAt.Equal(time.Date(2026, 4, 1, 12, 4, 5, 0, time.UTC)) || d.PreviousMessage == nil || d.PreviousMessage.Text != "The new text" {
		t.Errorf("deletion %+v", d)
	}
	if raw, ok := d.Raw.(json.RawMessage); !ok || !strings.Contains(string(raw), `"reactionData"`) {
		t.Errorf("deletion's Raw is %T, not the webhook", d.Raw)
	}
	if deleted[1].ThreadID != "linear:issue-123:c:root" || deleted[1].MessageID != "root" || deleted[1].PreviousMessage != nil {
		t.Errorf("root deletion %+v", deleted[1])
	}
	if len(*created) != 0 {
		t.Errorf("edits delivered as new messages: %v", ids(*created))
	}
}

func TestStopSignal(t *testing.T) {
	b := newTestBot(t, Config{Mode: ModeAgentSessions})
	var causes []error
	b.chat.OnMention(func(ctx context.Context, _ *chat.Thread, _ *chat.Message) error {
		b.deliver(sessionPayload(map[string]any{"action": "prompted", "signal": "stop"}))
		causes = append(causes, context.Cause(ctx))
		return nil
	})
	b.deliver(sessionPayload(nil))
	if len(causes) != 1 || !errors.Is(causes[0], chat.ErrTurnAborted) {
		t.Errorf("handlers ended with %v, want one stopped turn", causes)
	}
	if got := b.api.calls("ChatAgentActivityCreate"); len(got) != 1 || !strings.Contains(string(mustJSON(t, got[0].vars)), `"type":"response"`) {
		t.Errorf("activities %+v, want one response that confirms the stop", got)
	}
}

func TestAgentSessionEvents(t *testing.T) {
	b := newTestBot(t, Config{Mode: ModeAgentSessions})
	got := b.onMessages()
	b.deliver(sessionPayload(nil))
	b.deliver(sessionPayload(map[string]any{"action": "prompted"}))
	b.deliver(sessionPayload(map[string]any{"action": "prompted", "sourceCommentId": nil}))
	b.deliver(sessionPayload(map[string]any{"creator": nil, "comment": nil, "sessionId": "s2"}))
	b.deliver(sessionPayload(map[string]any{"appUserId": "other-bot", "sessionId": "s3"}))
	b.deliver(commentWebhook(map[string]any{"body": "@test-bot comments are not sessions"}))
	if len(*got) != 4 {
		t.Fatalf("delivered %v", ids(*got))
	}
	first := (*got)[0]
	raw := first.Raw.(*RawMessage)
	if first.ThreadID != "linear:issue-123:s:agent-session-1" || first.ID != "comment-root" || first.Text != "@test-bot Hello there" ||
		raw.Kind != "agent_session_comment" || raw.AgentSessionID != "agent-session-1" || raw.AgentSessionPromptContext != "Issue TEST-1\n\n@get-bot Hello there" {
		t.Errorf("created %+v %+v", first, raw)
	}
	if first.Author.UserName != "test-user" || first.Author.FullName != "Test User" {
		t.Errorf("author %+v", first.Author)
	}
	if p := (*got)[1]; p.ThreadID != first.ThreadID || p.ID != "comment-source" || p.Text != "Hello from app actor" || p.Raw.(*RawMessage).Comment.ParentID != "comment-root" {
		t.Errorf("prompted %+v", p)
	}
	if p := (*got)[2]; p.ID != "agent-activity-1" {
		t.Errorf("prompt without a comment has ID %q", p.ID)
	}
	auto := (*got)[3]
	if auto.ThreadID != "linear:issue-123:s:s2" || auto.ID != "agent-session-s2" || auto.Author.UserID != "linear-automation" || auto.Author.IsBot != chat.Bot ||
		auto.Text != "Issue TEST-1\n\n@get-bot Hello there" {
		t.Errorf("automation session %+v", auto)
	}
	if len(b.api.calls("ChatAgentActivityCreate")) != 0 {
		t.Error("the adapter acknowledged a session by itself")
	}

	comments := newTestBot(t, Config{})
	gotComments := comments.onMessages()
	comments.deliver(sessionPayload(nil))
	if len(*gotComments) != 0 {
		t.Error("comment mode delivered an agent session")
	}
}

func TestPostEditDeleteComments(t *testing.T) {
	b := newTestBot(t, Config{})
	th := b.thread("linear:issue-123:c:comment-root")
	sent, err := th.Post(t.Context(), chat.Markdown("Hello {{emoji:wave}}"))
	if err != nil {
		t.Fatal(err)
	}
	call := b.api.calls("ChatCommentCreate")[0]
	if input := call.vars["input"].(map[string]any); input["issueId"] != "issue-123" || input["parentId"] != "comment-root" || input["body"] != "Hello 👋" {
		t.Errorf("commentCreate input %v", input)
	}
	raw := sent.Raw.(*RawMessage)
	if sent.ID != "new-comment" || raw.Comment.User.ID != "bot-user-id" || raw.Comment.User.Type != "bot" || raw.OrganizationID != "org-123" || raw.Comment.ParentID != "comment-root" {
		t.Errorf("sent %+v %+v", sent, raw)
	}

	// The bot's own comment is edited without a lookup.
	if _, err := sent.Edit(t.Context(), chat.Markdown("Edited")); err != nil {
		t.Fatal(err)
	}
	if n := len(b.api.calls("ChatComment")); n != 0 {
		t.Errorf("editing the bot's comment looked it up %d times", n)
	}
	if v := b.api.calls("ChatCommentUpdate")[0].vars; v["id"] != "new-comment" || v["input"].(map[string]any)["body"] != "Edited" {
		t.Errorf("commentUpdate %v", v)
	}

	if _, err := b.thread("linear:issue-123").Post(t.Context(), chat.CardMessage(&card.Card{Title: "Status", Children: []card.Child{card.Text{Content: "All good"}}})); err != nil {
		t.Fatal(err)
	}
	call = b.api.calls("ChatCommentCreate")[1]
	if input := call.vars["input"].(map[string]any); input["parentId"] != nil || input["body"] != "**Status**\n\nAll good" {
		t.Errorf("issue comment input %v", input)
	}
	if _, err := th.Post(t.Context(), chat.PostableMessage{Body: chat.TextBody("x"), Files: []chat.FileUpload{{Filename: "a.txt"}}}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("files: %v", err)
	}

	// Other comments are checked to be in the thread first.
	b.api.addComment("reply", "issue-123", "comment-root", "user-456", "A reply")
	b.api.addComment("foreign", "issue-999", "", "user-456", "Elsewhere")
	if _, err := b.adapter.EditMessage(t.Context(), th.ID(), "reply", chat.Markdown("ok")); err != nil {
		t.Error(err)
	}
	for _, id := range []string{"foreign", "missing"} {
		if err := b.adapter.DeleteMessage(t.Context(), th.ID(), id); !errors.Is(err, ErrNotInThread) {
			t.Errorf("deleting %s: %v", id, err)
		}
	}
	if err := b.adapter.DeleteMessage(t.Context(), th.ID(), "reply"); err != nil {
		t.Error(err)
	}
	if n := len(b.api.calls("ChatCommentDelete")); n != 1 {
		t.Errorf("%d deletions", n)
	}
	b.api.failNext("ChatComment", gqlError(http.StatusOK, "", "RATELIMITED", "Rate limit exceeded"))
	var rl *chat.RateLimitError
	if err := b.adapter.DeleteMessage(oneshot.Context(t.Context()), th.ID(), "reply"); !errors.As(err, &rl) {
		t.Errorf("rate limit: %v", err)
	}
	// Otherwise the call is repeated.
	b.api.failNext("ChatComment", gqlError(http.StatusOK, "", "RATELIMITED", "Rate limit exceeded"))
	if err := b.adapter.DeleteMessage(t.Context(), th.ID(), "reply"); err != nil {
		t.Error(err)
	}
}

func TestIssueIdentifierThreads(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.addComment("reply", issueUUID, "root", "user-456", "Hi")
	b.api.addComment("other", "another-issue", "", "user-456", "Hi")
	m, err := b.adapter.FetchMessage(t.Context(), "linear:TEST-1:c:root", "reply")
	if err != nil || m == nil || m.ThreadID != "linear:"+issueUUID+":c:root" {
		t.Fatalf("FetchMessage = %+v, %v", m, err)
	}
	if m, err := b.adapter.FetchMessage(t.Context(), "linear:TEST-1", "other"); m != nil || err != nil {
		t.Errorf("foreign comment: %+v, %v", m, err)
	}
	if m, err := b.adapter.FetchMessage(t.Context(), "linear:NOPE-9", "reply"); m != nil || err != nil {
		t.Errorf("unknown identifier: %+v, %v", m, err)
	}
	// A mixed-case UUID needs no issue lookup.
	before := len(b.api.calls("ChatIssue"))
	if m, err := b.adapter.FetchMessage(t.Context(), "linear:"+strings.ToUpper(issueUUID), "reply"); m == nil || err != nil {
		t.Errorf("upper-case UUID: %+v, %v", m, err)
	}
	if len(b.api.calls("ChatIssue")) != before {
		t.Error("UUID thread looked its issue up")
	}
	b.api.failNext("ChatComment", gqlError(http.StatusInternalServerError, "", "", "boom"))
	if _, err := b.adapter.FetchMessage(t.Context(), "linear:TEST-1", "reply"); err == nil {
		t.Error("API failure reported as not found")
	}
}

func TestReactions(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.addComment("reply", "issue-123", "root", "user-456", "Hi")
	th := "linear:issue-123:c:root"
	for _, tt := range []struct {
		emoji chat.Emoji
		want  string
	}{{"thumbs_up", "👍"}, {"heart", "❤️"}, {"laugh", "😄"}, {"hooray", "🎉"}, {"custom_emoji", "custom_emoji"}} {
		if err := b.adapter.AddReaction(t.Context(), th, "reply", tt.emoji); err != nil {
			t.Fatal(err)
		}
		calls := b.api.calls("ChatReactionCreate")
		if input := calls[len(calls)-1].vars["input"].(map[string]any); input["emoji"] != tt.want || input["commentId"] != "reply" {
			t.Errorf("%s sent as %v", tt.emoji, input)
		}
	}

	b.api.reactions["reply"] = []any{
		map[string]any{"id": "r1", "emoji": "👍", "user": map[string]any{"id": "user-456"}},
		map[string]any{"id": "r2", "emoji": "👍", "user": map[string]any{"id": "bot-user-id"}},
	}
	if err := b.adapter.RemoveReaction(t.Context(), th, "reply", "thumbs_up"); err != nil {
		t.Fatal(err)
	}
	if err := b.adapter.RemoveReaction(t.Context(), th, "reply", "heart"); err != nil {
		t.Fatal(err)
	}
	if calls := b.api.calls("ChatReactionDelete"); len(calls) != 1 || calls[0].vars["id"] != "r2" {
		t.Errorf("reactionDelete calls %+v", calls)
	}

	var got []chat.ReactionEvent
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = append(got, *e)
		return nil
	})
	b.deliver(map[string]any{
		"type": "Reaction", "action": "create", "organizationId": "org-123", "webhookTimestamp": time.Now().UnixMilli(),
		"data": map[string]any{"id": "r3", "emoji": "🎉", "commentId": "reply", "userId": "user-456",
			"user": map[string]any{"id": "user-456", "name": "Test User", "url": "https://linear.app/test/profiles/test-user"}},
	})
	b.deliver(map[string]any{
		"type": "Reaction", "action": "remove", "organizationId": "org-123", "webhookTimestamp": time.Now().UnixMilli(),
		"data": map[string]any{"id": "r4", "emoji": "thumbsup", "commentId": "reply", "userId": "user-456"},
	})
	b.deliver(map[string]any{
		"type": "Reaction", "action": "create", "organizationId": "org-123", "webhookTimestamp": time.Now().UnixMilli(),
		"data": map[string]any{"id": "r5", "emoji": "👀", "commentId": "reply", "externalUserId": "ext-1"},
	})
	if len(got) != 3 {
		t.Fatalf("reactions %+v", got)
	}
	if got[0].DeliveryID == "" {
		t.Error("no delivery ID")
	}
	if e := got[0]; e.ThreadID != th || e.MessageID != "reply" || e.Emoji != "party" || e.RawEmoji != "🎉" || !e.Added || e.User.UserName != "test-user" {
		t.Errorf("reaction %+v", e)
	}
	if e := got[1]; e.Emoji != "thumbs_up" || e.Added {
		t.Errorf("removal %+v", e)
	}
	if u := got[2].User; u.UserID != "ext-1" || u.IsMe {
		t.Errorf("user of an external reaction %+v", u)
	}
}

func TestAgentSessionReplies(t *testing.T) {
	b := newTestBot(t, Config{Mode: ModeAgentSessions})
	th := b.thread("linear:issue-123:s:session-789")
	if err := b.adapter.StartTyping(t.Context(), th.ID(), chat.TypingOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := b.adapter.StartTyping(t.Context(), "linear:issue-123:c:root", chat.TypingOptions{}); err != nil {
		t.Fatal(err)
	}
	sent, err := th.Post(t.Context(), chat.Markdown("Agent **response**."))
	if err != nil {
		t.Fatal(err)
	}
	acts := b.api.activityInputs()
	want := []string{
		`{"agentSessionId":"session-789","content":{"body":"Thinking...","type":"thought"},"ephemeral":true}`,
		`{"agentSessionId":"session-789","content":{"body":"Agent **response**.","type":"response"}}`,
	}
	if !slices.Equal(acts, want) {
		t.Errorf("activities\n%s\nwant\n%s", strings.Join(acts, "\n"), strings.Join(want, "\n"))
	}
	raw := sent.Raw.(*RawMessage)
	if sent.ID != "activity-2" || raw.Kind != "agent_session_comment" || raw.Comment.User.ID != "bot-user-id" || raw.Comment.Body != "Agent **response**." {
		t.Errorf("sent %+v %+v", sent, raw)
	}
	if _, err := b.adapter.EditMessage(t.Context(), th.ID(), sent.ID, chat.Markdown("x")); !errors.Is(err, ErrAppendOnly) {
		t.Errorf("edit: %v", err)
	}
	if err := b.adapter.DeleteMessage(t.Context(), th.ID(), sent.ID); !errors.Is(err, ErrAppendOnly) {
		t.Errorf("delete: %v", err)
	}

	// A reply Linear stores as a comment is returned as that comment.
	b.api.activityComment = map[string]any{"id": "c-1", "body": "Agent **response**.", "createdAt": "2025-06-01T12:00:00.000Z", "updatedAt": "2025-06-01T12:00:00.000Z",
		"issue": map[string]any{"id": "issue-123"}, "parent": map[string]any{"id": "root"}, "botActor": map[string]any{"id": "bot-user-id", "name": "Test Bot"}}
	sent, err = th.Post(t.Context(), chat.Markdown("again"))
	if err != nil || sent.ID != "c-1" || sent.Raw.(*RawMessage).Comment.User.Type != "bot" {
		t.Errorf("comment-backed reply %+v, %v", sent, err)
	}
}

func TestAgentSessionStream(t *testing.T) {
	b := newTestBot(t, Config{Mode: ModeAgentSessions})
	th := b.thread("linear:issue-123:s:session-789")
	chunks := []chat.StreamChunk{
		chat.TextChunk("Looking into it.\n\n"),
		{Task: &chat.TaskUpdate{ID: "t1", Title: "Search", Status: chat.TaskInProgress}},
		{Task: &chat.TaskUpdate{ID: "t1", Title: "Search", Status: chat.TaskComplete, Output: "3 results"}},
		{Task: &chat.TaskUpdate{ID: "t2", Title: "Fetch", Status: chat.TaskError, Output: "timeout"}},
		{PlanTitle: "Answer the question"},
		chat.TextChunk("Here is "),
		chat.TextChunk("the **answer**."),
	}
	sent, err := th.Stream(t.Context(), func(yield func(chat.StreamChunk, error) bool) {
		for _, c := range chunks {
			if !yield(c, nil) {
				return
			}
		}
	}, chat.StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`{"agentSessionId":"session-789","content":{"body":"Looking into it.","type":"thought"}}`,
		`{"agentSessionId":"session-789","content":{"action":"Search","parameter":"","type":"action"},"ephemeral":true}`,
		`{"agentSessionId":"session-789","content":{"action":"Search","parameter":"","result":"3 results","type":"action"}}`,
		`{"agentSessionId":"session-789","content":{"body":"Fetch\ntimeout","type":"error"}}`,
		`{"agentSessionId":"session-789","content":{"body":"Here is the **answer**.","type":"response"}}`,
	}
	if got := b.api.activityInputs(); !slices.Equal(got, want) {
		t.Errorf("activities\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	plan := b.api.calls("ChatAgentSessionUpdate")
	if len(plan) != 1 || mustString(t, plan[0].vars) != `{"id":"session-789","input":{"plan":[{"content":"Answer the question","status":"completed"}]}}` {
		t.Errorf("plan updates %+v", plan)
	}
	if sent.ID != "activity-5" {
		t.Errorf("sent %q", sent.ID)
	}
}

// What only shows progress must not cost the reader the answer.
func TestAgentStreamOutlivesFailedProgress(t *testing.T) {
	down := gqlError(http.StatusBadGateway, "", "", "down")
	for _, tt := range []struct {
		name, op string
		progress chat.StreamChunk
	}{
		{"task", "ChatAgentActivityCreate", chat.StreamChunk{Task: &chat.TaskUpdate{ID: "t1", Title: "Search", Status: chat.TaskInProgress}}},
		{"plan", "ChatAgentSessionUpdate", chat.StreamChunk{PlanTitle: "Answer the question"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{Mode: ModeAgentSessions})
			b.api.failNext(tt.op, down)
			_, err := b.adapter.Stream(t.Context(), "linear:issue-123:s:session-789", func(yield func(chat.StreamChunk, error) bool) {
				_ = yield(tt.progress, nil) && yield(chat.TextChunk("The answer."), nil)
			}, chat.StreamOptions{})
			if err != nil {
				t.Errorf("the reply failed: %v", err)
			}
			if got := b.api.activityInputs(); len(got) == 0 || !strings.Contains(got[len(got)-1], `"body":"The answer.","type":"response"`) {
				t.Errorf("activities %v", got)
			}
		})
	}
}

// Stop can come while Linear answers the response.
func TestAgentStreamStoppedDuringItsResponseIsReturned(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cut := &cutcall.Transport{Match: func(*http.Request) bool { return true }, Cut: stop}
	b := newTestBot(t, Config{Mode: ModeAgentSessions})
	b.adapter.http = cut.Client()
	sent, err := b.adapter.Stream(ctx, "linear:issue-123:s:session-789", func(yield func(chat.StreamChunk, error) bool) {
		yield(chat.TextChunk("The answer."), nil)
	}, chat.StreamOptions{})
	if n := len(b.api.activityInputs()); n != 1 || err != nil || sent == nil {
		t.Errorf("%d activities, returned %+v, %v; want one, and that it is returned", n, sent, err)
	}
}

func TestCommentStreamIsLeftToTheChat(t *testing.T) {
	b := newTestBot(t, Config{})
	th := b.thread("linear:issue-123:c:root")
	sent, err := th.Stream(t.Context(), chat.TextChunks(func(yield func(string, error) bool) {
		_ = yield("Hello ", nil) && yield("world", nil)
	}), chat.StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if sent.ID != "new-comment" || len(b.api.calls("ChatCommentCreate")) != 1 {
		t.Errorf("sent %+v", sent)
	}
	updates := b.api.calls("ChatCommentUpdate")
	if len(updates) == 0 || updates[len(updates)-1].vars["input"].(map[string]any)["body"] != "Hello world" {
		t.Errorf("updates %+v", updates)
	}
	if len(b.api.calls("ChatComment")) != 0 {
		t.Error("streaming looked up the bot's own comment")
	}
}

func TestFetchMessages(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.commentPage = []any{
		apiComment("c2", "issue-123", "", "user-456", "Second", "2025-01-02T00:00:00Z"),
		botComment("c1", "issue-123", "First", "2025-01-01T00:00:00Z"),
	}
	b.api.pageInfo = map[string]any{"hasNextPage": true, "hasPreviousPage": false, "endCursor": "cursor-1"}
	page, err := b.adapter.FetchMessages(t.Context(), "linear:issue-123", chat.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(page.Messages); !slices.Equal(got, []string{"c1", "c2"}) || page.NextCursor != "cursor-1" {
		t.Errorf("page %v next %q", got, page.NextCursor)
	}
	if bot := page.Messages[0].Author; bot.IsBot != chat.Bot || !bot.IsMe || bot.UserName != "Test Bot" {
		t.Errorf("bot author %+v", bot)
	}
	if m := page.Messages[1]; !m.Metadata.Edited || m.ThreadID != "linear:issue-123:c:c2" {
		t.Errorf("edited comment %+v", m)
	}
	call := b.api.calls("ChatIssueComments")[0]
	if mustString(t, call.vars) != `{"filter":{"parent":{"null":true}},"first":50,"id":"issue-123"}` {
		t.Errorf("vars %s", mustString(t, call.vars))
	}

	// Forward pages ask for the last items and stop when Linear repeats the
	// cursor.
	b.api.pageInfo = map[string]any{"hasNextPage": false, "hasPreviousPage": true, "endCursor": "cursor-1"}
	page, err = b.adapter.FetchMessages(t.Context(), "linear:issue-123", chat.FetchOptions{Direction: chat.Forward, Limit: 10, Cursor: "cursor-1"})
	if err != nil || page.NextCursor != "" {
		t.Errorf("repeated cursor: %q, %v", page.NextCursor, err)
	}
	if v := b.api.calls("ChatIssueComments")[1].vars; v["last"] != float64(10) || v["before"] != "cursor-1" || v["first"] != nil {
		t.Errorf("forward vars %v", v)
	}

	// A comment thread pages the top-level comment with its replies.
	b.api.addComment("root", "issue-123", "", "user-456", "Root")
	if _, err := b.adapter.FetchMessages(t.Context(), "linear:issue-123:c:root", chat.FetchOptions{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	if v := mustString(t, b.api.calls("ChatCommentThread")[0].vars); v != `{"filter":{"or":[{"id":{"eq":"root"}},{"parent":{"id":{"eq":"root"}}}]},"first":5}` {
		t.Errorf("thread vars %s", v)
	}
	if _, err := b.adapter.FetchMessages(t.Context(), "linear:other-issue:c:root", chat.FetchOptions{}); !errors.Is(err, ErrNotInThread) {
		t.Errorf("thread on another issue: %v", err)
	}
	if _, err := b.adapter.FetchMessages(t.Context(), "linear:NOPE-9:c:root", chat.FetchOptions{}); !errors.Is(err, ErrNotInThread) {
		t.Errorf("thread on an issue that does not exist: %v", err)
	}
}

func TestFetchAgentSession(t *testing.T) {
	b := newTestBot(t, Config{Mode: ModeAgentSessions})
	b.api.sessions["with-comment"] = map[string]any{"id": "with-comment", "url": "https://linear.app/s", "issue": map[string]any{"id": "issue-123"}, "comment": map[string]any{"id": "root"}}
	b.api.sessions["no-comment"] = map[string]any{"id": "no-comment", "url": "https://linear.app/s", "issue": map[string]any{"id": "issue-123"}, "comment": nil}
	b.api.commentPage = []any{apiComment("root", "issue-123", "", "user-456", "@test-bot help", "2025-01-01T00:00:00Z")}
	page, err := b.adapter.FetchMessages(t.Context(), "linear:issue-123:s:with-comment", chat.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if m := page.Messages[0]; m.ThreadID != "linear:issue-123:s:with-comment" || !m.IsMention {
		t.Errorf("session comment %+v", m)
	}
	b.api.activities = []any{
		map[string]any{"id": "a2", "createdAt": "2025-01-01T00:00:02Z", "updatedAt": "2025-01-01T00:00:02Z", "content": map[string]any{"__typename": "AgentActivityActionContent", "action": "Search", "parameter": "docs", "result": "found"}},
		map[string]any{"id": "a1", "createdAt": "2025-01-01T00:00:01Z", "updatedAt": "2025-01-01T00:00:01Z", "user": map[string]any{"id": "user-456", "name": "Test User", "displayName": "test"}, "sourceComment": map[string]any{"id": "prompt-comment"}, "content": map[string]any{"__typename": "AgentActivityPromptContent", "body": "help"}},
	}
	page, err = b.adapter.FetchMessages(t.Context(), "linear:issue-123:s:no-comment", chat.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// A prompt has the ID its webhook gave it.
	if len(page.Messages) != 2 || page.Messages[0].ID != "prompt-comment" || page.Messages[1].ID != "a2" || page.Messages[0].Author.UserName != "test" || page.Messages[0].Author.IsBot != chat.NotBot ||
		page.Messages[1].Text != "Search: docs\nfound" || !page.Messages[1].Author.IsMe {
		t.Errorf("activities %+v", page.Messages)
	}
	if _, err := b.adapter.FetchMessages(t.Context(), "linear:issue-999:s:no-comment", chat.FetchOptions{}); !errors.Is(err, ErrNotInThread) {
		t.Errorf("session on another issue: %v", err)
	}
}

func TestParseRawRebuildsTheMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.commentPage = []any{botComment("c1", "issue-123", "**First**", "2025-01-01T00:00:00Z")}
	page, err := b.adapter.FetchMessages(t.Context(), "linear:issue-123", chat.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := page.Messages[0]
	stored := mustJSON(t, want.Raw)
	var raw RawMessage
	if err := json.Unmarshal(stored, &raw); err != nil {
		t.Fatal(err)
	}
	got := b.adapter.ParseRaw(t.Context(), &raw)
	if got.ID != want.ID || got.ThreadID != want.ThreadID || got.Text != "First" || got.Author != want.Author {
		t.Errorf("ParseRaw = %+v, want %+v", got, want)
	}
}

func TestFetchThreadAndUser(t *testing.T) {
	b := newTestBot(t, Config{})
	info, err := b.adapter.FetchThread(t.Context(), "linear:issue-123:s:session-1")
	if err != nil {
		t.Fatal(err)
	}
	if info.ChannelID != "linear:issue-123" || info.ChannelName != "TEST-1: Test issue" || info.Metadata["agentSessionId"] != "session-1" || info.Metadata["url"] != "https://linear.app/test/issue/TEST-1" {
		t.Errorf("thread %+v", info)
	}
	u, err := b.adapter.FetchUser(t.Context(), "user-456")
	if err != nil || u == nil || u.UserName != "test" || u.FullName != "Test User" || u.Email != "test@example.com" || u.IsBot {
		t.Errorf("user %+v, %v", u, err)
	}
	if u, err := b.adapter.FetchUser(t.Context(), "app-1"); err != nil || u == nil || !u.IsBot {
		t.Errorf("app %+v, %v", u, err)
	}
	if u, err := b.adapter.FetchUser(t.Context(), "nobody"); u != nil || err != nil {
		t.Errorf("missing user %+v, %v", u, err)
	}
}

func TestClientCredentials(t *testing.T) {
	b := newTestBot(t, Config{APIKey: "-", ClientCredentials: &ClientCredentials{ClientID: "cid", ClientSecret: "csecret"}, Mode: ModeAgentSessions})
	forms := b.api.tokenForms()
	if len(forms) != 1 || forms[0].Get("grant_type") != "client_credentials" || forms[0].Get("scope") != "read,write,comments:create,issues:create,app:mentionable" {
		t.Fatalf("token requests %v", forms)
	}
	if got := b.api.calls("ChatViewer")[0].auth; got != "Bearer cc-token-1" {
		t.Errorf("viewer auth %q", got)
	}
	// The token lasts 30 days less an hour.
	b.adapter.now = func() time.Time { return time.Now().Add(30*24*time.Hour - 30*time.Minute) }
	if _, err := b.adapter.FetchUser(t.Context(), "user-456"); err != nil {
		t.Fatal(err)
	}
	if forms := b.api.tokenForms(); len(forms) != 2 {
		t.Errorf("expired token not renewed: %d requests", len(forms))
	}
	// A revoked token is renewed once.
	b.api.failNext("ChatUser", gqlError(http.StatusUnauthorized, "authentication error", "", "token revoked"))
	if u, err := b.adapter.FetchUser(t.Context(), "user-456"); err != nil || u == nil || u.UserID != "user-456" {
		t.Fatalf("with a revoked token: %+v, %v", u, err)
	}
	if forms := b.api.tokenForms(); len(forms) != 3 {
		t.Errorf("revoked token not renewed: %d requests", len(forms))
	}

	custom := newTestBot(t, Config{APIKey: "-", ClientCredentials: &ClientCredentials{ClientID: "cid", ClientSecret: "csecret", Scopes: []string{"read"}}})
	if got := custom.api.tokenForms()[0].Get("scope"); got != "read" {
		t.Errorf("scope %q", got)
	}

	failing := New(Config{ClientCredentials: &ClientCredentials{ClientID: "cid", ClientSecret: "csecret"}, WebhookSecret: "s", TokenURL: "http://127.0.0.1:1/oauth/token"})
	if err := failing.Initialize(oneshot.Context(t.Context()), b.adapter.host); err == nil {
		t.Error("Initialize succeeded without a token")
	}
}

func TestMultiTenant(t *testing.T) {
	key := strings.Repeat("ab", 32)
	b := newTestBot(t, Config{APIKey: "-", ClientID: "cid", ClientSecret: "csecret", EncryptionKey: key})
	if len(b.api.calls("ChatViewer")) != 0 || b.adapter.BotUserID() != "" {
		t.Error("multi-tenant Initialize looked up a viewer")
	}
	if _, err := b.adapter.FetchUser(t.Context(), "user-456"); !errors.Is(err, ErrNoInstallation) {
		t.Errorf("call outside a webhook: %v", err)
	}

	r := httptest.NewRequest(http.MethodGet, "/oauth?code=the-code", nil)
	res, err := b.adapter.HandleOAuthCallback(t.Context(), r, "https://app.example/oauth")
	if err != nil {
		t.Fatal(err)
	}
	if res.OrganizationID != "org-123" || res.Installation.BotUserID != "bot-user-id" || res.Installation.AccessToken != "oauth-token-1" || res.Installation.RefreshToken != "refresh-1" {
		t.Errorf("installation %+v", res)
	}
	form := b.api.tokenForms()[0]
	if form.Get("grant_type") != "authorization_code" || form.Get("code") != "the-code" || form.Get("redirect_uri") != "https://app.example/oauth" {
		t.Errorf("token form %v", form)
	}
	stored, _ := b.adapter.host.State().Get(t.Context(), "linear:installation:org-123")
	if strings.Contains(string(stored), "oauth-token-1") || strings.Contains(string(stored), "refresh-1") || !strings.Contains(string(stored), `"botUserId":"bot-user-id"`) {
		t.Errorf("stored installation %s", stored)
	}

	for _, q := range []string{"/oauth?error=access_denied&error_description=no", "/oauth"} {
		if _, err := b.adapter.HandleOAuthCallback(t.Context(), httptest.NewRequest(http.MethodGet, q, nil), "https://app.example/oauth"); err == nil {
			t.Errorf("%s: no error", q)
		}
	}

	// Webhooks act for their organization.
	got := b.onMessages()
	b.deliver(commentWebhook(map[string]any{"body": "@test-bot hi"}))
	if len(*got) != 1 {
		t.Fatalf("delivered %d", len(*got))
	}
	if m := (*got)[0]; m.Author.IsMe || m.Raw.(*RawMessage).OrganizationID != "org-123" {
		t.Errorf("tenant message %+v", m)
	}
	if auth := b.api.calls("ChatViewer")[0].auth; auth != "Bearer oauth-token-1" {
		t.Errorf("OAuth viewer auth %q", auth)
	}
	ctx, err := b.adapter.ForOrganization(t.Context(), "org-123")
	if err != nil {
		t.Fatal(err)
	}
	if org, ok := OrganizationFrom(ctx); !ok || org != "org-123" {
		t.Errorf("organization %q", org)
	}
	if _, err := b.adapter.FetchUser(ctx, "user-456"); err != nil {
		t.Fatal(err)
	}
	calls := b.api.calls("ChatUser")
	if calls[len(calls)-1].auth != "Bearer oauth-token-1" {
		t.Errorf("tenant call auth %q", calls[len(calls)-1].auth)
	}
	if _, err := b.adapter.ForOrganization(t.Context(), "org-unknown"); !errors.Is(err, ErrNoInstallation) {
		t.Errorf("unknown organization: %v", err)
	}
	other := mustJSON(t, commentWebhook(map[string]any{"body": "@test-bot hi", "organizationId": "org-unknown"}))
	if w := b.serveSigned(other, sign(other, webhookSecret)); w.Code != 200 || len(*got) != 1 {
		t.Errorf("webhook without installation: %d, %d messages", w.Code, len(*got))
	}

	// An installation about to expire is renewed and saved.
	inst, _ := b.adapter.Installation(t.Context(), "org-123")
	inst.ExpiresAt = time.Now().Add(time.Minute)
	if err := b.adapter.SetInstallation(t.Context(), *inst); err != nil {
		t.Fatal(err)
	}
	if _, err := b.adapter.ForOrganization(t.Context(), "org-123"); err != nil {
		t.Fatal(err)
	}
	form = b.api.tokenForms()[1]
	if form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "refresh-1" {
		t.Errorf("refresh form %v", form)
	}
	if inst, _ := b.adapter.Installation(t.Context(), "org-123"); inst.AccessToken != "oauth-token-2" || inst.RefreshToken != "refresh-2" {
		t.Errorf("renewed installation %+v", inst)
	}

	// A plaintext installation from before encryption is still read.
	_ = b.adapter.host.State().Set(t.Context(), "linear:installation:org-plain", json.RawMessage(`{"accessToken":"plain","botUserId":"b","expiresAt":null,"organizationId":"org-plain"}`), 0)
	if inst, err := b.adapter.Installation(t.Context(), "org-plain"); err != nil || inst.AccessToken != "plain" || !inst.ExpiresAt.IsZero() {
		t.Errorf("plaintext installation %+v, %v", inst, err)
	}

	b.deliver(map[string]any{"type": "OAuthApp", "action": "revoked", "organizationId": "org-123", "webhookTimestamp": time.Now().UnixMilli()})
	if inst, err := b.adapter.Installation(t.Context(), "org-123"); inst != nil || err != nil {
		t.Errorf("revoked installation %+v, %v", inst, err)
	}
}

func TestRefusedTokenRequestNamesItsOperation(t *testing.T) {
	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	defer refuses.Close()
	a := New(Config{ClientID: "cid", ClientSecret: "csecret", WebhookSecret: "s", TokenURL: refuses.URL})
	_, err := a.HandleOAuthCallback(t.Context(), httptest.NewRequest(http.MethodGet, "/oauth?code=expired", nil), "https://app.example/oauth")
	if api, ok := errors.AsType[*APIError](err); !ok || api.StatusCode != http.StatusBadRequest {
		t.Errorf("err = %v, want an APIError with status 400", err)
	}
	if platform, ok := errors.AsType[*chat.PlatformError](err); !ok || platform.Op != "token" || platform.StatusCode != http.StatusBadRequest {
		t.Errorf("err = %v, want a PlatformError of the token request", err)
	}
}

func TestTokenSource(t *testing.T) {
	var fail bool
	src := func(context.Context) (string, error) {
		if fail {
			return "", errors.New("connector down")
		}
		return "rotating", nil
	}
	b := newTestBot(t, Config{APIKey: "-", TokenSource: src}, func(f *fakeLinear) {
		f.failNext("ChatViewer", gqlError(http.StatusBadGateway, "", "", "down"))
	})
	if b.adapter.BotUserID() != "" {
		t.Fatal("bot learnt despite the failure")
	}
	got := b.onMessages()
	b.deliver(commentWebhook(map[string]any{"body": "@test-bot hi"}))
	if len(*got) != 1 || b.adapter.BotUserID() != "bot-user-id" {
		t.Errorf("lazy identity: %d messages, bot %q", len(*got), b.adapter.BotUserID())
	}
	if auth := b.api.calls("ChatViewer")[1].auth; auth != "Bearer rotating" {
		t.Errorf("auth %q", auth)
	}

	fail = true
	b2 := newTestBot(t, Config{APIKey: "-", TokenSource: src})
	body := mustJSON(t, commentWebhook(nil))
	if w := b2.serveSigned(body, sign(body, webhookSecret)); w.Code != http.StatusInternalServerError {
		t.Errorf("webhook without a bot identity answered %d", w.Code)
	}
}

func TestBotIdentityIsRetried(t *testing.T) {
	// Without its own user ID the bot would answer itself.
	b := newTestBot(t, Config{}, func(f *fakeLinear) {
		f.failNext("ChatViewer", gqlError(http.StatusBadGateway, "", "", "down"))
		f.failNext("ChatViewer", gqlError(http.StatusBadGateway, "", "", "still down"))
	})
	got := b.onMessages()
	own := mustJSON(t, commentWebhook(map[string]any{"user": map[string]any{"id": "bot-user-id", "name": "Bot"}, "body": "@test-bot self"}))
	if w := b.serveSigned(own, sign(own, webhookSecret)); w.Code != http.StatusInternalServerError {
		t.Errorf("webhook without a bot identity answered %d", w.Code)
	}
	b.deliver(commentWebhook(map[string]any{"user": map[string]any{"id": "bot-user-id", "name": "Bot"}, "body": "@test-bot self"}))
	if len(*got) != 0 || b.adapter.BotUserID() != "bot-user-id" {
		t.Errorf("delivered %v as bot %q", ids(*got), b.adapter.BotUserID())
	}
}

func TestRateLimitPrefersRetryAfter(t *testing.T) {
	reset := fmt.Sprint(time.Now().Add(time.Hour).UnixMilli())
	tests := []struct {
		name     string
		header   http.Header
		api      APIError
		min, max time.Duration
	}{
		{"Retry-After", http.Header{"Retry-After": {"2"}, "X-Ratelimit-Requests-Reset": {reset}}, APIError{Code: "RATELIMITED"}, 2 * time.Second, 2 * time.Second},
		{"reset only", http.Header{"X-Ratelimit-Requests-Reset": {reset}}, APIError{Code: "RATELIMITED"}, 59 * time.Minute, time.Hour},
		{"type only", http.Header{"Retry-After": {"2"}}, APIError{Type: "ratelimited"}, 2 * time.Second, 2 * time.Second},
	}
	for _, tt := range tests {
		err := rateLimited(&http.Response{StatusCode: http.StatusBadRequest, Header: tt.header}, &tt.api)
		var rl *chat.RateLimitError
		if !errors.As(err, &rl) || rl.RetryAfter < tt.min || rl.RetryAfter > tt.max {
			t.Errorf("%s: %#v", tt.name, err)
		}
	}
}

func TestRemoveReactionByLinearName(t *testing.T) {
	// Linear stores a standard emoji under its own name for it.
	b := newTestBot(t, Config{})
	b.api.addComment("reply", "issue-123", "root", "user-456", "Hi")
	for i, tt := range []struct {
		emoji chat.Emoji
		name  string
	}{{"laugh", "smile"}, {"smile", "blush"}, {"hooray", "tada"}, {"party", "tada"}, {"thumbs_up", "+1"}} {
		b.api.reactionName = tt.name
		if err := b.adapter.AddReaction(t.Context(), "linear:issue-123:c:root", "reply", tt.emoji); err != nil {
			t.Fatal(err)
		}
		b.api.reactions["reply"] = []any{
			map[string]any{"id": "other", "emoji": "rocket", "user": map[string]any{"id": "bot-user-id"}},
			map[string]any{"id": "mine", "emoji": tt.name, "user": map[string]any{"id": "bot-user-id"}},
		}
		if err := b.adapter.RemoveReaction(t.Context(), "linear:issue-123:c:root", "reply", tt.emoji); err != nil {
			t.Fatal(err)
		}
		if calls := b.api.calls("ChatReactionDelete"); len(calls) != i+1 || calls[i].vars["id"] != "mine" {
			t.Fatalf("%s: reactionDelete calls %+v", tt.emoji, calls)
		}
	}
}

func TestRemoveReactionPrefersTheExactOne(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.addComment("reply", "issue-123", "root", "user-456", "Hi")
	bot := map[string]any{"id": "bot-user-id"}
	b.api.reactions["reply"] = []any{
		map[string]any{"id": "partying", "emoji": "🥳", "user": bot},
		map[string]any{"id": "tada", "emoji": "🎉", "user": bot},
	}
	if err := b.adapter.RemoveReaction(t.Context(), "linear:issue-123:c:root", "reply", "hooray"); err != nil {
		t.Fatal(err)
	}
	if calls := b.api.calls("ChatReactionDelete"); len(calls) != 1 || calls[0].vars["id"] != "tada" {
		t.Errorf("deletions %+v", calls)
	}
}

func TestRemoveReactionWithoutIdentity(t *testing.T) {
	b := newTestBot(t, Config{}, func(f *fakeLinear) {
		f.failNext("ChatViewer", gqlError(http.StatusBadGateway, "", "", "down"))
	})
	b.api.addComment("reply", "issue-123", "root", "user-456", "Hi")
	b.api.reactions["reply"] = []any{map[string]any{"id": "external", "emoji": "👍", "user": nil}}
	if err := b.adapter.RemoveReaction(t.Context(), "linear:issue-123:c:root", "reply", "thumbs_up"); err == nil {
		t.Error("no error")
	}
	if calls := b.api.calls("ChatReactionDelete"); len(calls) != 0 {
		t.Errorf("deleted another user's reaction: %+v", calls)
	}
}

func TestReactionToDeletedComment(t *testing.T) {
	// newTestBot fails the test on an error reported to the Chat.
	b := newTestBot(t, Config{})
	b.deliver(map[string]any{
		"type": "Reaction", "action": "remove", "organizationId": "org-123", "webhookTimestamp": time.Now().UnixMilli(),
		"data": map[string]any{"id": "r", "emoji": "tada", "commentId": "gone", "userId": "user-456"},
	})
}

func TestFailedAgentStreamSendsWhatArrived(t *testing.T) {
	failed := errors.New("model failed")
	task := chat.StreamChunk{Task: &chat.TaskUpdate{Title: "Search", Status: chat.TaskComplete}}
	tests := []struct {
		name   string
		chunks []chat.StreamChunk
		fail   gqlResponse // of the first activity, if set
		err    error       // of the chunks
		want   []string    // bodies of the activities that Linear has
		text   string      // of the message returned, "" for none
	}{
		{name: "before any text", err: failed},
		{"with text", []chat.StreamChunk{chat.TextChunk("One.\n\n"), task, chat.TextChunk("Two")}, gqlResponse{}, failed, []string{"One.", "Search", "Two"}, "One.\n\nTwo"},
		{"after a thought", []chat.StreamChunk{chat.TextChunk("One.\n\n"), task}, gqlResponse{}, failed, []string{"One.", "Search"}, "One."},
		{"a refused thought", []chat.StreamChunk{chat.TextChunk("One.\n\n"), task}, gqlError(http.StatusBadGateway, "", "", "down"), failed, []string{"Search", "One."}, "One."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{Mode: ModeAgentSessions})
			skip := 0
			if tt.fail.status != 0 {
				b.api.failNext("ChatAgentActivityCreate", tt.fail)
				skip = 1
			}
			sent, err := b.thread("linear:issue-123:s:s1").Stream(t.Context(), func(yield func(chat.StreamChunk, error) bool) {
				for _, c := range tt.chunks {
					if !yield(c, nil) {
						return
					}
				}
				if tt.err != nil {
					yield(chat.StreamChunk{}, tt.err)
				}
			}, chat.StreamOptions{})
			if err == nil || tt.err != nil && !errors.Is(err, tt.err) {
				t.Errorf("error %v", err)
			}
			text := ""
			if sent != nil {
				text = sent.Text
			}
			if text != tt.text {
				t.Errorf("message %q, want %q", text, tt.text)
			}
			acts := b.api.activityInputs()[skip:]
			if len(acts) != len(tt.want) {
				t.Fatalf("activities %q", acts)
			}
			for i, want := range tt.want {
				if !strings.Contains(acts[i], want) {
					t.Errorf("activity %d is %s, want %q", i, acts[i], want)
				}
			}
		})
	}
}

func TestStreamDoesNotRepeatAnUnansweredActivity(t *testing.T) {
	task := chat.StreamChunk{Task: &chat.TaskUpdate{Title: "Search", Status: chat.TaskComplete}}
	tests := []struct {
		name      string
		chunks    []chat.StreamChunk
		lost      int      // the activity whose response is lost, from 1
		want      []string // bodies of the activities that Linear has
		delivered string   // of the message returned, "" for none
	}{
		{"the response", []chat.StreamChunk{chat.TextChunk("One.")}, 1, []string{"One."}, ""},
		{"a response after a thought", []chat.StreamChunk{chat.TextChunk("One.\n\n"), task, chat.TextChunk("Two.")}, 3, []string{"One.", "Search", "Two."}, "One.\n\n"},
		{"a thought before more text", []chat.StreamChunk{chat.TextChunk("One.\nTwo."), task}, 1, []string{"One.", "Search", "Two."}, "Two."},
	}
	run := func(t *testing.T, name string, lose func(*http.Response) (*http.Response, error)) {
		for _, tt := range tests {
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				b := newTestBot(t, Config{Mode: ModeAgentSessions})
				calls := 0
				b.adapter.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					resp, err := http.DefaultTransport.RoundTrip(r)
					if calls++; err == nil && calls == tt.lost {
						resp.Body.Close()
						return lose(resp)
					}
					return resp, err
				})}
				sent, err := b.adapter.Stream(t.Context(), "linear:issue-123:s:s1", func(yield func(chat.StreamChunk, error) bool) {
					for _, c := range tt.chunks {
						if !yield(c, nil) {
							return
						}
					}
				}, chat.StreamOptions{})
				if err == nil {
					t.Error("no error")
				}
				delivered := ""
				if sent != nil {
					delivered = *sent.Delivered
				}
				if delivered != tt.delivered {
					t.Errorf("delivered %q, want %q", delivered, tt.delivered)
				}
				acts := b.api.activityInputs()
				if len(acts) != len(tt.want) {
					t.Fatalf("activities %q", acts)
				}
				for i, want := range tt.want {
					if !strings.Contains(acts[i], want) {
						t.Errorf("activity %d is %s, want %q", i, acts[i], want)
					}
				}
			})
		}
	}
	run(t, "no response", func(*http.Response) (*http.Response, error) {
		return nil, errors.New("timeout awaiting response headers")
	})
	run(t, "bad gateway", func(resp *http.Response) (*http.Response, error) {
		resp.StatusCode, resp.Body = http.StatusBadGateway, io.NopCloser(strings.NewReader("<html>Bad gateway</html>"))
		return resp, nil
	})
}

func TestStreamKeepsALinkWhole(t *testing.T) {
	b := newTestBot(t, Config{Mode: ModeAgentSessions})
	chunks := []chat.StreamChunk{
		chat.TextChunk("See [docs](http"),
		{Task: &chat.TaskUpdate{Title: "Search", Status: chat.TaskComplete}},
		chat.TextChunk("s://x.example)"),
	}
	_, err := b.thread("linear:issue-123:s:s1").Stream(t.Context(), func(yield func(chat.StreamChunk, error) bool) {
		for _, c := range chunks {
			if !yield(c, nil) {
				return
			}
		}
	}, chat.StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	acts := b.api.activityInputs()
	if last := acts[len(acts)-1]; last != `{"agentSessionId":"s1","content":{"body":"See [docs](https://x.example)","type":"response"}}` {
		t.Errorf("activities %s", strings.Join(acts, "\n"))
	}
}

func TestFetchCommentAuthorsAndEdits(t *testing.T) {
	b := newTestBot(t, Config{})
	deleted := apiComment("deleted", issueUUID, "", "", "From a deleted account", "2025-01-01T00:00:00Z")
	delete(deleted, "user")
	external := apiComment("external", issueUUID, "", "", "From Slack", "2025-01-02T00:00:00Z")
	delete(external, "user")
	external["externalUser"] = map[string]any{"id": "ext-1", "name": "Eve External", "displayName": "eve"}
	resolved := apiComment("resolved", issueUUID, "", "user-456", "Resolved, not edited", "2025-01-03T00:00:00Z")
	resolved["updatedAt"] = "2025-01-04T00:00:00Z"
	agent := apiComment("agent", issueUUID, "", "app-1", "From an agent", "2025-01-04T00:00:00Z")
	agent["user"].(map[string]any)["app"] = true
	b.api.commentPage = []any{deleted, external, resolved, agent}

	page, err := b.adapter.FetchMessages(t.Context(), "linear:TEST-1", chat.FetchOptions{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(page.Messages); !slices.Equal(got, []string{"deleted", "external", "resolved", "agent"}) {
		t.Fatalf("page %v", got)
	}
	if a := page.Messages[0].Author; a.UserID != "unknown" || a.IsMe {
		t.Errorf("author of a deleted account's comment %+v", a)
	}
	if a := page.Messages[1].Author; a.UserID != "ext-1" || a.UserName != "eve" || a.FullName != "Eve External" || a.IsBot != chat.NotBot {
		t.Errorf("external author %+v", a)
	}
	if a := page.Messages[3].Author; a.UserID != "app-1" || a.IsBot != chat.Bot {
		t.Errorf("author of an agent's comment %+v", a)
	}
	if page.Messages[2].Metadata.Edited {
		t.Error("a resolved comment is reported as edited")
	}
	// The thread ID is the one webhooks use, with the issue's UUID.
	if id := page.Messages[2].ThreadID; id != "linear:"+issueUUID+":c:resolved" {
		t.Errorf("thread ID %q", id)
	}
	if v := b.api.calls("ChatIssueComments")[0].vars["first"]; v != float64(250) {
		t.Errorf("page size %v, want Linear's maximum", v)
	}
}

// Linear gives a token only once, so one that is not stored is lost.
func TestInstallationSurvivesAFailedStoreCall(t *testing.T) {
	store := failstore.New(1)
	a := New(Config{ClientID: "id", ClientSecret: "shh", WebhookSecret: webhookSecret})
	bot, err := chat.New(t.Context(), chat.Config{UserName: "test-bot", Adapters: []chat.Adapter{a}, State: store, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bot.Shutdown(context.Background()) })
	if err := a.SetInstallation(t.Context(), Installation{OrganizationID: "org-123", BotUserID: "bot", AccessToken: "new"}); err != nil {
		t.Fatal(err)
	}
	if inst, err := a.Installation(t.Context(), "org-123"); err != nil || inst == nil || inst.AccessToken != "new" || store.Failed() == "" {
		t.Errorf("Installation = %+v, %v after %q failed", inst, err, store.Failed())
	}
}

func TestInstallationRenewal(t *testing.T) {
	b := newTestBot(t, Config{APIKey: "-", ClientID: "cid", ClientSecret: "csecret"})
	expiring := Installation{OrganizationID: "org-123", BotUserID: "bot-user-id", AccessToken: "old", RefreshToken: "refresh-1", ExpiresAt: time.Now().Add(time.Hour)}
	if err := b.adapter.SetInstallation(t.Context(), expiring); err != nil {
		t.Fatal(err)
	}
	ctx, err := b.adapter.ForOrganization(t.Context(), "org-123")
	if err != nil {
		t.Fatal(err)
	}
	// A handler that outlives the token it started with gets a new one.
	b.adapter.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	for range 2 {
		if _, err := b.adapter.FetchUser(ctx, "user-456"); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range b.api.calls("ChatUser") {
		if c.auth != "Bearer oauth-token-2" {
			t.Errorf("call auth %q", c.auth)
		}
	}
	if n := len(b.api.tokenForms()); n != 1 {
		t.Errorf("%d renewals", n)
	}

	// An installation revoked while a renewal waited is not saved again.
	if err := b.adapter.DeleteInstallation(t.Context(), "org-123"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.adapter.refresh(t.Context(), &expiring); !errors.Is(err, ErrNoInstallation) {
		t.Errorf("renewing a revoked installation: %v", err)
	}
	if inst, err := b.adapter.Installation(t.Context(), "org-123"); inst != nil || err != nil {
		t.Errorf("revoked installation came back: %+v, %v", inst, err)
	}
}

func TestRenewedTokensOutliveTheRequest(t *testing.T) {
	// The webhook's request can end while the token is renewed. The new
	// refresh token must be saved all the same: the old one stops working.
	b := newTestBot(t, Config{APIKey: "-", ClientID: "cid", ClientSecret: "csecret"})
	if err := b.adapter.SetInstallation(t.Context(), Installation{OrganizationID: "org-123", BotUserID: "bot-user-id", AccessToken: "old", RefreshToken: "refresh-1", ExpiresAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.adapter.host = strictHost{b.adapter.host}
	b.adapter.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		cancel()
		body := `{"access_token":"new","refresh_token":"refresh-2","expires_in":86400}`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	_, _ = b.adapter.ForOrganization(ctx, "org-123")
	if inst, err := b.adapter.Installation(t.Context(), "org-123"); err != nil || inst.RefreshToken != "refresh-2" {
		t.Errorf("saved installation %+v, %v", inst, err)
	}
}

// Tokens are renewed early. When that fails, the old one still works.
func TestFailedRenewalKeepsAValidToken(t *testing.T) {
	down := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("down") })}

	b := newTestBot(t, Config{APIKey: "-", ClientID: "cid", ClientSecret: "csecret"})
	expiring := Installation{OrganizationID: "org-123", BotUserID: "bot-user-id", AccessToken: "old", RefreshToken: "refresh-1", ExpiresAt: time.Now().Add(time.Minute)}
	if err := b.adapter.SetInstallation(t.Context(), expiring); err != nil {
		t.Fatal(err)
	}
	b.adapter.http = down
	if _, err := b.adapter.ForOrganization(t.Context(), "org-123"); err != nil {
		t.Errorf("a minute before it expires: %v", err)
	}
	b.adapter.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, err := b.adapter.ForOrganization(oneshot.Context(t.Context()), "org-123"); err == nil {
		t.Error("an expired token was used")
	}

	b = newTestBot(t, Config{APIKey: "-", ClientCredentials: &ClientCredentials{ClientID: "cid", ClientSecret: "csecret"}})
	b.adapter.http = down
	b.adapter.now = func() time.Time { return time.Now().Add(30*24*time.Hour - 30*time.Minute) }
	if token, err := b.adapter.clientCredentialsToken(t.Context(), false); err != nil || token != "cc-token-1" {
		t.Errorf("half an hour before it expires: %q, %v", token, err)
	}
	if _, err := b.adapter.clientCredentialsToken(oneshot.Context(t.Context()), true); err == nil {
		t.Error("a refused token was used again")
	}
}

func TestIncompletePayloads(t *testing.T) {
	b := newTestBot(t, Config{})
	var updates int
	b.chat.OnMessageUpdated(func(context.Context, *chat.Thread, *chat.Message, *chat.Message) error {
		updates++
		return nil
	})
	b.deliver(commentUpdate(t, func(p map[string]any) { p["updatedFrom"] = map[string]any{"body": nil} }))
	if updates != 0 {
		t.Error("an update without a previous text was delivered")
	}
	// Without an organization the one of the credentials is kept.
	ctx, err := b.adapter.ForOrganization(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if org, _ := OrganizationFrom(ctx); org != "org-123" {
		t.Errorf("organization %q", org)
	}
}

func TestUserNameFromProfile(t *testing.T) {
	for url, want := range map[string]string{
		"https://linear.app/acme-workspace/profiles/Bob":                   "Bob",
		"https://linear.app/acme-workspace/profiles/bob-bob/?foo=bar#more": "bob-bob",
		"https://linear.app/acme-workspace/profiles/jos%C3%A9":             "josé",
		"https://linear.app/acme-workspace/profiles/100%":                  "100%",
		"https://linear.app/acme-workspace/issues/ABC-1":                   "",
	} {
		if got := userNameFromProfile(url); got != want {
			t.Errorf("%s: %q, want %q", url, got, want)
		}
	}
}

// Fixtures, the fake API and helpers.

const (
	webhookSecret = "test-webhook-secret"
	issueUUID     = "2174add1-f7c8-44e3-bbf3-2d60b5ea8bc9"
)

func commentWebhook(data map[string]any) map[string]any {
	d := map[string]any{
		"id":      "comment-abc",
		"body":    "Hello from webhook",
		"issueId": "issue-123",
		"userId":  "user-456",
		"user": map[string]any{
			"id": "user-456", "name": "Test User",
			"url": "https://linear.app/gitbook-x/profiles/Test User",
		},
		"createdAt": "2025-06-01T12:00:00.000Z",
		"updatedAt": "2025-06-01T12:00:00.000Z",
	}
	org := "org-123"
	for k, v := range data {
		if k == "organizationId" {
			org = v.(string)
			continue
		}
		d[k] = v
	}
	return map[string]any{
		"type": "Comment", "action": "create", "createdAt": "2025-06-01T12:00:00.000Z",
		"organizationId": org, "url": "https://linear.app/test/issue/TEST-1#comment-abc",
		"webhookId": "webhook-1", "webhookTimestamp": time.Now().UnixMilli(), "data": d,
	}
}

// commentUpdate is the TypeScript SDK's comment-update fixture.
func commentUpdate(t *testing.T, change func(map[string]any)) map[string]any {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal([]byte(`{
  "type": "Comment", "action": "update", "organizationId": "org-123", "webhookId": "webhook-1",
  "createdAt": "2026-04-01T12:04:05.000Z",
  "actor": {"type": "user", "id": "editor", "name": "Editor"},
  "data": {
    "id": "reply", "issueId": "issue-123", "parentId": "root", "userId": "author",
    "user": {"id": "author", "name": "Author", "url": "https://linear.app/example/profiles/author", "email": "author@example.com"},
    "body": "The **new** text",
    "createdAt": "2026-04-01T12:00:00.000Z", "updatedAt": "2026-04-01T12:04:04.000Z", "editedAt": "2026-04-01T12:04:03.000Z",
    "reactionData": []
  },
  "updatedFrom": {"body": "Original text", "updatedAt": "2026-04-01T12:00:00.000Z"}
}`), &p); err != nil {
		t.Fatal(err)
	}
	if change != nil {
		change(p)
	}
	p["webhookTimestamp"] = time.Now().UnixMilli()
	return p
}

func sessionPayload(o map[string]any) map[string]any {
	get := func(k string, def any) any {
		if v, ok := o[k]; ok {
			return v
		}
		return def
	}
	sessionID := get("sessionId", "agent-session-1")
	creator := get("creator", map[string]any{"id": "user-456", "name": "Test User", "url": "https://linear.app/test/profiles/test-user"})
	comment := get("comment", map[string]any{"id": "comment-root", "body": "@test-bot Hello there", "userId": "user-456"})
	return map[string]any{
		"type": "AgentSessionEvent", "action": get("action", "created"), "createdAt": "2025-06-01T12:00:00.000Z",
		"appUserId": get("appUserId", "bot-user-id"), "organizationId": "org-123", "webhookTimestamp": time.Now().UnixMilli(),
		"promptContext": "Issue TEST-1\n\n@get-bot Hello there",
		"agentSession": map[string]any{
			"id": sessionID, "appUserId": get("appUserId", "bot-user-id"), "issueId": "issue-123",
			"comment": comment, "creator": creator, "status": "active",
		},
		"agentActivity": map[string]any{
			"id": "agent-activity-1", "sourceCommentId": get("sourceCommentId", "comment-source"), "signal": o["signal"],
			"createdAt": "2025-06-01T12:00:00.000Z", "updatedAt": "2025-06-01T12:00:00.000Z",
			"content": map[string]any{"type": "prompt", "body": "Hello from app actor"},
			"user":    map[string]any{"id": "user-456", "name": "Test User", "url": "https://linear.app/test/profiles/test-user"},
		},
	}
}

func apiComment(id, issue, parent, user, body, created string) map[string]any {
	c := map[string]any{
		"id": id, "body": body, "createdAt": created, "updatedAt": created, "url": "https://linear.app/c/" + id,
		"issue": map[string]any{"id": issue},
		"user":  map[string]any{"id": user, "name": "Test User", "displayName": "test", "email": "test@example.com"},
	}
	if parent != "" {
		c["parent"] = map[string]any{"id": parent}
	}
	if id == "c2" {
		c["editedAt"] = "2025-01-03T00:00:00Z"
	}
	return c
}

func botComment(id, issue, body, created string) map[string]any {
	return map[string]any{
		"id": id, "body": body, "createdAt": created, "updatedAt": created,
		"issue": map[string]any{"id": issue}, "botActor": map[string]any{"name": "Test Bot", "userDisplayName": "Test Bot"},
	}
}

type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeLinear
}

// newTestBot returns a Chat with a Linear adapter on a fake API. It uses
// an API key unless cfg sets other credentials (APIKey "-" clears it).
func newTestBot(t *testing.T, cfg Config, opts ...func(*fakeLinear)) *testBot {
	t.Helper()
	api := newFakeLinear(t)
	for _, opt := range opts {
		opt(api)
	}
	switch cfg.APIKey {
	case "-":
		cfg.APIKey = ""
	case "":
		if cfg.AccessToken == "" {
			cfg.APIKey = "lin_api_key"
		}
	}
	switch cfg.WebhookSecret {
	case "-":
		cfg.WebhookSecret = ""
	case "":
		cfg.WebhookSecret = webhookSecret
	}
	cfg.UserName = "test-bot"
	cfg.APIURL = api.srv.URL + "/graphql"
	cfg.TokenURL = api.srv.URL + "/oauth/token"
	a := New(cfg)
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "test-bot",
		Adapters: []chat.Adapter{a},
		State:    memory.New(),
		Go:       func(task func()) { task() },
		Logger:   slog.New(slog.DiscardHandler),
		OnError:  func(_ context.Context, err error) { t.Errorf("chat error: %v", err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return &testBot{t: t, chat: c, adapter: a, api: api}
}

func (b *testBot) thread(id string) *chat.Thread {
	b.t.Helper()
	th, err := b.chat.Thread(id)
	if err != nil {
		b.t.Fatal(err)
	}
	return th
}

// onMessages collects the messages delivered to mention handlers.
func (b *testBot) onMessages() *[]*chat.Message {
	var got []*chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = append(got, m)
		return nil
	})
	return &got
}

// deliver posts a signed webhook and fails on an error status.
func (b *testBot) deliver(payload any) {
	b.t.Helper()
	body := mustJSON(b.t, payload)
	if w := b.serveSigned(body, sign(body, webhookSecret)); w.Code != http.StatusOK {
		b.t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

func (b *testBot) serveSigned(body []byte, sig string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/linear", strings.NewReader(string(body)))
	if sig != "" {
		r.Header.Set("Linear-Signature", sig)
	}
	r.Header.Set("Linear-Delivery", rand.Text())
	w := httptest.NewRecorder()
	b.chat.Webhook("linear").ServeHTTP(w, r)
	return w
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// strictHost is a Host whose state store, like one on a network, refuses
// writes when the context has ended.
type strictHost struct{ chat.Host }

func (h strictHost) State() chat.StateStore { return strictStore{h.Host.State()} }

type strictStore struct{ chat.StateStore }

func (s strictStore) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.StateStore.Set(ctx, key, value, ttl)
}

func withTimestamp(t *testing.T, ms int64) []byte {
	p := commentWebhook(nil)
	if ms == 0 {
		delete(p, "webhookTimestamp")
	} else {
		p["webhookTimestamp"] = ms
	}
	return mustJSON(t, p)
}

func sign(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func ids(ms []*chat.Message) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}
	return out
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustString(t *testing.T, v any) string { return string(mustJSON(t, v)) }

// fakeLinear is a fake Linear GraphQL API and OAuth token endpoint. Each
// operation is answered by the handler for its name.
type fakeLinear struct {
	t   *testing.T
	srv *httptest.Server
	ops map[string]func(gqlCall) any

	mu              sync.Mutex
	log             []gqlCall
	forms           []url.Values
	failures        map[string][]any
	comments        map[string]map[string]any
	reactions       map[string][]any
	reactionName    string // the emoji reactionCreate returns; "" echoes the input
	sessions        map[string]any
	commentPage     []any
	activities      []any
	pageInfo        map[string]any
	activityComment map[string]any
	activityN       int
	tokenN          int
}

type gqlCall struct {
	op   string
	vars map[string]any
	auth string
}

// gqlResponse is a response other than a plain data object.
type gqlResponse struct {
	status int
	body   any
}

func gqlError(status int, typ, code, msg string) gqlResponse {
	ext := map[string]any{}
	if typ != "" {
		ext["type"] = typ
	}
	if code != "" {
		ext["code"] = code
	}
	return gqlResponse{status, map[string]any{"errors": []any{map[string]any{"message": msg, "extensions": ext}}}}
}

var opPattern = regexp.MustCompile(`(?:query|mutation) (\w+)`)

func newFakeLinear(t *testing.T) *fakeLinear {
	f := &fakeLinear{
		t:         t,
		failures:  map[string][]any{},
		comments:  map[string]map[string]any{},
		reactions: map[string][]any{},
		sessions:  map[string]any{},
		pageInfo:  map[string]any{"hasNextPage": false, "hasPreviousPage": false, "endCursor": nil},
	}
	notFound := gqlError(http.StatusOK, "invalid input", "", "Entity not found: Comment")
	f.ops = map[string]func(gqlCall) any{
		"ChatViewer": func(gqlCall) any {
			return map[string]any{"viewer": map[string]any{"id": "bot-user-id", "displayName": "test-bot", "organization": map[string]any{"id": "org-123"}}}
		},
		"ChatComment": func(c gqlCall) any {
			com, ok := f.comments[c.vars["id"].(string)]
			if !ok {
				return notFound
			}
			out := maps.Clone(com)
			out["reactions"] = f.reactions[com["id"].(string)]
			if out["reactions"] == nil {
				out["reactions"] = []any{}
			}
			return map[string]any{"comment": out}
		},
		"ChatIssue": func(c gqlCall) any {
			switch c.vars["id"] {
			case "issue-123":
				return map[string]any{"issue": map[string]any{"id": "issue-123", "identifier": "TEST-1", "title": "Test issue", "url": "https://linear.app/test/issue/TEST-1"}}
			case "TEST-1":
				return map[string]any{"issue": map[string]any{"id": issueUUID, "identifier": "TEST-1", "title": "Test issue", "url": "https://linear.app/test/issue/TEST-1"}}
			}
			return gqlError(http.StatusOK, "invalid input", "", "Entity not found: Issue")
		},
		"ChatUser": func(c gqlCall) any {
			if c.vars["id"] == "app-1" {
				return map[string]any{"user": map[string]any{"id": "app-1", "name": "Agent", "displayName": "agent", "app": true}}
			}
			if c.vars["id"] != "user-456" {
				return gqlError(http.StatusOK, "invalid input", "", "Entity not found: User")
			}
			return map[string]any{"user": map[string]any{"id": "user-456", "name": "Test User", "displayName": "test", "email": "test@example.com"}}
		},
		"ChatCommentCreate": func(c gqlCall) any {
			input := c.vars["input"].(map[string]any)
			com := map[string]any{"id": "new-comment", "body": input["body"], "createdAt": "2025-06-01T12:00:00Z", "updatedAt": "2025-06-01T12:00:00Z",
				"issue": map[string]any{"id": input["issueId"]}, "botActor": map[string]any{"name": "test-bot"}}
			if p, ok := input["parentId"]; ok {
				com["parent"] = map[string]any{"id": p}
			}
			return map[string]any{"commentCreate": map[string]any{"success": true, "comment": com}}
		},
		"ChatCommentUpdate": func(c gqlCall) any {
			com := map[string]any{"id": c.vars["id"], "body": c.vars["input"].(map[string]any)["body"], "createdAt": "2025-06-01T12:00:00Z", "updatedAt": "2025-06-01T12:01:00Z"}
			return map[string]any{"commentUpdate": map[string]any{"success": true, "comment": com}}
		},
		"ChatCommentDelete": success("commentDelete"),
		"ChatReactionCreate": func(c gqlCall) any {
			name := f.reactionName
			if name == "" {
				name = c.vars["input"].(map[string]any)["emoji"].(string)
			}
			return map[string]any{"reactionCreate": map[string]any{"success": true, "reaction": map[string]any{"emoji": name}}}
		},
		"ChatReactionDelete":     success("reactionDelete"),
		"ChatAgentSessionUpdate": success("agentSessionUpdate"),
		"ChatAgentActivityCreate": func(c gqlCall) any {
			f.activityN++
			content := c.vars["input"].(map[string]any)["content"].(map[string]any)
			act := map[string]any{
				"id": fmt.Sprintf("activity-%d", f.activityN), "createdAt": "2025-06-01T12:00:00Z", "updatedAt": "2025-06-01T12:00:00Z",
				"content": map[string]any{"__typename": "AgentActivityResponseContent", "body": content["body"]},
			}
			if f.activityComment != nil {
				act["sourceComment"] = f.activityComment
			}
			return map[string]any{"agentActivityCreate": map[string]any{"success": true, "agentActivity": act}}
		},
		"ChatIssueComments": func(gqlCall) any {
			return map[string]any{"issue": map[string]any{"comments": map[string]any{"nodes": f.commentPage, "pageInfo": f.pageInfo}}}
		},
		"ChatCommentThread": func(gqlCall) any {
			return map[string]any{"comments": map[string]any{"nodes": f.commentPage, "pageInfo": f.pageInfo}}
		},
		"ChatAgentSession": func(c gqlCall) any {
			s, ok := f.sessions[c.vars["id"].(string)]
			if !ok {
				return gqlError(http.StatusOK, "invalid input", "", "Entity not found: AgentSession")
			}
			return map[string]any{"agentSession": s}
		},
		"ChatAgentActivities": func(gqlCall) any {
			return map[string]any{"agentSession": map[string]any{"activities": map[string]any{"nodes": f.activities, "pageInfo": f.pageInfo}}}
		},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func success(name string) func(gqlCall) any {
	return func(gqlCall) any { return map[string]any{name: map[string]any{"success": true}} }
}

func (f *fakeLinear) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/oauth/token" {
		_ = r.ParseForm()
		f.forms = append(f.forms, r.PostForm)
		f.tokenN++
		resp := map[string]any{"access_token": fmt.Sprintf("oauth-token-%d", f.tokenN), "refresh_token": fmt.Sprintf("refresh-%d", f.tokenN), "expires_in": 86400}
		if r.PostForm.Get("grant_type") == "client_credentials" {
			resp = map[string]any{"access_token": fmt.Sprintf("cc-token-%d", f.tokenN), "expires_in": 30 * 86400}
		}
		if r.PostForm.Get("grant_type") == "refresh_token" {
			resp["access_token"], resp["refresh_token"] = "oauth-token-2", "refresh-2"
		}
		_ = json.NewEncoder(w).Encode(resp)
		return
	}
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Errorf("bad request: %s", body)
		return
	}
	m := opPattern.FindStringSubmatch(req.Query)
	if m == nil {
		f.t.Errorf("no operation name in %s", req.Query)
		return
	}
	f.checkRequest(req.Query, req.Variables)
	call := gqlCall{op: m[1], vars: req.Variables, auth: r.Header.Get("Authorization")}
	f.log = append(f.log, call)
	var out any
	if fails := f.failures[call.op]; len(fails) > 0 {
		out, f.failures[call.op] = fails[0], fails[1:]
	} else if h, ok := f.ops[call.op]; ok {
		out = h(call)
	} else {
		f.t.Errorf("unexpected operation %s", call.op)
		out = gqlError(http.StatusBadRequest, "", "", "unknown operation")
	}
	status := http.StatusOK
	if resp, ok := out.(gqlResponse); ok {
		status, out = resp.status, resp.body
	} else {
		out = map[string]any{"data": out}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)
}

// checkRequest fails the test for a request that Linear would refuse: a
// variable or fragment that the query does not define, both paging
// directions at once, a page that is too large, or an empty comment.
func (f *fakeLinear) checkRequest(query string, vars map[string]any) {
	for name := range vars {
		if !strings.Contains(query, "$"+name+":") {
			f.t.Errorf("undeclared variable %s in %s", name, query)
		}
	}
	for _, m := range regexp.MustCompile(`\.\.\.(\w+)`).FindAllStringSubmatch(query, -1) {
		if n := strings.Count(query, "fragment "+m[1]+" on "); n != 1 {
			f.t.Errorf("fragment %s is defined %d times in %s", m[1], n, query)
		}
	}
	first, forward := vars["first"].(float64)
	last, backward := vars["last"].(float64)
	if forward && backward || first > 250 || last > 250 {
		f.t.Errorf("paging arguments %v", vars)
	}
	if input, _ := vars["input"].(map[string]any); strings.Contains(query, "CommentCreateInput") || strings.Contains(query, "CommentUpdateInput") {
		if body, _ := input["body"].(string); strings.TrimSpace(body) == "" {
			f.t.Errorf("empty comment %v", input)
		}
	}
}

func (f *fakeLinear) calls(op string) []gqlCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []gqlCall
	for _, c := range f.log {
		if c.op == op {
			out = append(out, c)
		}
	}
	return out
}

// activityInputs are the inputs of agentActivityCreate, as JSON.
func (f *fakeLinear) activityInputs() []string {
	var out []string
	for _, c := range f.calls("ChatAgentActivityCreate") {
		out = append(out, mustString(f.t, c.vars["input"]))
	}
	return out
}

func (f *fakeLinear) tokenForms() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.forms)
}

// failNext answers the next call of op with resp.
func (f *fakeLinear) failNext(op string, resp gqlResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[op] = append(f.failures[op], resp)
}

func (f *fakeLinear) addComment(id, issue, parent, user, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments[id] = apiComment(id, issue, parent, user, body, "2025-01-01T00:00:00Z")
}
