package notion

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
	"mime"
	"mime/multipart"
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
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDMatchesTypeScript(t *testing.T) {
	tests := []struct {
		id   ThreadID
		want string
	}{
		{ThreadID{PageID: pageID}, "notion:" + pageID},
		{ThreadID{PageID: pageID, DiscussionID: discussionID}, "notion:" + pageID + ":" + discussionID},
		{ThreadID{PageID: pageID, BlockID: blockID}, "notion:" + pageID + ":block:" + blockID},
	}
	for _, tt := range tests {
		if got := tt.id.String(); got != tt.want {
			t.Errorf("%+v encodes as %q, want %q", tt.id, got, tt.want)
		}
		if back, err := DecodeThreadID(tt.want); err != nil || back != tt.id {
			t.Errorf("DecodeThreadID(%q) = %+v, %v", tt.want, back, err)
		}
	}
	compact := strings.ToUpper(strings.ReplaceAll(pageID, "-", ""))
	if got, err := DecodeThreadID("notion:" + compact); err != nil || got.PageID != pageID {
		t.Errorf("compact page ID decoded as %+v, %v", got, err)
	}
	if got := (ThreadID{PageID: compact, DiscussionID: discussionID, BlockID: blockID}).String(); got != "notion:"+pageID+":"+discussionID {
		t.Errorf("discussion and block encode as %q", got)
	}
	for _, bad := range []string{"notion:", "notion:abc", "slack:" + pageID, "notion:" + pageID + ":x:" + blockID, "notion:" + pageID + ":" + discussionID + ":" + blockID + ":x"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) error %v", bad, err)
		}
	}
	a := New(Config{})
	if ch, err := a.ChannelID("notion:" + pageID + ":" + discussionID); err != nil || ch != "notion:"+pageID {
		t.Errorf("ChannelID = %q, %v", ch, err)
	}
	if u, _ := PageURL("notion:" + pageID + ":" + discussionID); u != "https://www.notion.so/"+strings.ReplaceAll(pageID, "-", "")+"?d="+discussionID {
		t.Errorf("PageURL = %q", u)
	}
}

func TestConfiguration(t *testing.T) {
	tests := map[string]Config{
		"no token":     {},
		"two tokens":   {Token: "t", TokenSource: func(context.Context) (string, error) { return "t", nil }},
		"unknown mode": {Token: "t", MentionMode: "everything"},
	}
	for name, cfg := range tests {
		if err := New(cfg).Initialize(t.Context(), nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	api := newFakeNotion(t)
	api.status["GET /users/me"] = http.StatusUnauthorized
	a := New(Config{Token: "secret", APIURL: api.srv.URL})
	if err := a.Initialize(t.Context(), newHost(t)); err == nil {
		t.Error("Initialize succeeded without the bot user")
	}
}

func TestIdentityAndHeaders(t *testing.T) {
	var calls int
	b := newTestBot(t, Config{Token: "-", TokenSource: func(context.Context) (string, error) {
		calls++
		return fmt.Sprintf("tok-%d", calls), nil
	}})
	if b.adapter.BotUserID() != botID || b.adapter.WorkspaceID() != "ws-1" {
		t.Errorf("identity %q %q", b.adapter.BotUserID(), b.adapter.WorkspaceID())
	}
	if _, err := b.adapter.FetchMessages(t.Context(), "notion:"+pageID, chat.FetchOptions{Direction: chat.Forward}); err != nil {
		t.Fatal(err)
	}
	reqs := b.api.requests()
	// Initialize used tok-1; every request asks the TokenSource again.
	if len(reqs) != 1 || reqs[0].auth != "Bearer tok-2" || reqs[0].version != Version {
		t.Errorf("headers %+v", reqs)
	}

	empty := New(Config{TokenSource: func(context.Context) (string, error) { return "", nil }, APIURL: b.api.srv.URL})
	if err := empty.Initialize(t.Context(), newHost(t)); err == nil || len(b.api.requests()) != 1 {
		t.Errorf("empty token: %v", err)
	}
}

func TestWebhookVerification(t *testing.T) {
	var token string
	b := newTestBot(t, Config{OnVerificationToken: func(_ context.Context, tok string) { token = tok }})
	if w := b.serve([]byte(`{"verification_token":"secret_abc"}`), ""); w.Code != 200 || token != "secret_abc" {
		t.Errorf("handshake: %d, token %q", w.Code, token)
	}
	for _, body := range []string{`{"verification_token":null}`, `{"verification_token":""}`} {
		if w := b.serve([]byte(body), ""); w.Code != http.StatusUnauthorized || token != "secret_abc" {
			t.Errorf("%s: %d, token %q", body, w.Code, token)
		}
	}
	body := mustJSON(t, commentEvent("evt-1", nil))
	for name, tt := range map[string]struct {
		body []byte
		sig  string
		code int
	}{
		"no signature":      {body, "", 401},
		"wrong signature":   {body, sign(body, "other"), 401},
		"not sha256":        {body, "md5=" + strings.TrimPrefix(sign(body, verification), "sha256="), 401},
		"invalid JSON":      {[]byte("{"), "", 400},
		"valid, page event": {mustJSON(t, map[string]any{"id": "evt-p", "type": "page.content_updated", "entity": map[string]any{"id": pageID, "type": "page"}}), "sign", 200},
	} {
		sig := tt.sig
		if sig == "sign" {
			sig = sign(tt.body, verification)
		}
		if w := b.serve(tt.body, sig); w.Code != tt.code {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}

	unset := newTestBot(t, Config{VerificationToken: "-"})
	if w := unset.serve(body, sign(body, verification)); w.Code != http.StatusUnauthorized {
		t.Errorf("without a verification token: %d", w.Code)
	}
}

func TestCommentCreated(t *testing.T) {
	b := newTestBot(t, Config{})
	got := b.onMessages()
	b.api.setComment(fixtureComment(map[string]any{"rich_text": richText("@test-bot please ", "help", true)}))
	b.deliver(commentEvent("evt-1", nil))
	if len(*got) != 1 {
		t.Fatalf("delivered %d", len(*got))
	}
	m := (*got)[0]
	if m.ThreadID != "notion:"+pageID+":"+discussionID || m.ID != commentID || m.Text != "@test-bot please help" || !m.IsMention {
		t.Errorf("message %+v", m)
	}
	if m.Author.UserID != personID || m.Author.UserName != "Pat" || m.Author.IsBot != chat.NotBot || m.Author.IsMe {
		t.Errorf("author %+v", m.Author)
	}
	if m.Raw.(*RawMessage).PageID != pageID || m.Raw.(*RawMessage).Event.ID != "evt-1" {
		t.Errorf("raw %+v", m.Raw)
	}
	if n := len(b.api.calls("GET /blocks/")); n != 0 {
		t.Errorf("page comment walked %d blocks", n)
	}

	// A retry of the same event is dropped.
	b.deliver(commentEvent("evt-1", nil))
	if len(*got) != 1 {
		t.Errorf("duplicate delivered")
	}

	// A failed fetch is answered 500 and handled again when retried. Each
	// case below uses a new comment, since the Chat drops a message ID it
	// has already seen.
	const (
		retried = "c2000000-0000-0000-0000-000000000000"
		gone    = "c3000000-0000-0000-0000-000000000000"
		own     = "c4000000-0000-0000-0000-000000000000"
		first   = "c5000000-0000-0000-0000-000000000000"
		second  = "c6000000-0000-0000-0000-000000000000"
	)
	b.api.setComment(fixtureComment(map[string]any{"id": retried, "rich_text": richText("@test-bot again", "", false)}))
	b.api.failNext("GET /comments/"+retried, http.StatusBadGateway)
	body := mustJSON(t, commentEventFor("evt-2", retried))
	if w := b.serve(body, sign(body, verification)); w.Code != http.StatusInternalServerError {
		t.Errorf("transient failure answered %d", w.Code)
	}
	b.deliver(commentEventFor("evt-2", retried))
	if len(*got) != 2 {
		t.Errorf("retried event not delivered")
	}

	// A comment deleted before it is read is dropped for good.
	b.deliver(commentEventFor("evt-3", gone))
	b.api.setComment(fixtureComment(map[string]any{"id": gone, "rich_text": richText("@test-bot late", "", false)}))
	b.deliver(commentEventFor("evt-3", gone))
	if len(*got) != 2 {
		t.Errorf("gone comment delivered")
	}

	// The bot's own comments are its own.
	b.api.setComment(fixtureComment(map[string]any{"id": own, "created_by": map[string]any{"object": "user", "id": botID, "type": "bot"}, "rich_text": richText("@test-bot echo", "", false)}))
	b.deliver(commentEventFor("evt-4", own))
	if len(*got) != 2 {
		t.Errorf("bot comment delivered")
	}

	// A batch of events is handled one by one.
	for _, id := range []string{first, second} {
		b.api.setComment(fixtureComment(map[string]any{"id": id, "rich_text": richText("@test-bot batch", "", false)}))
	}
	b.deliver(map[string]any{"events": []any{commentEventFor("evt-5", first), commentEventFor("evt-6", second)}})
	if len(*got) != 4 {
		t.Errorf("batch delivered %d", len(*got)-2)
	}
}

func TestCommentOnBlock(t *testing.T) {
	b := newTestBot(t, Config{MentionMode: MentionAll})
	got := b.onMessages()
	b.api.setComment(fixtureComment(map[string]any{"parent": map[string]any{"type": "block_id", "block_id": blockID}}))
	b.api.blocks[blockID] = map[string]any{"id": blockID, "type": "paragraph", "parent": map[string]any{"type": "block_id", "block_id": parentBlockID}}
	b.api.blocks[parentBlockID] = map[string]any{"id": parentBlockID, "type": "toggle", "parent": map[string]any{"type": "page_id", "page_id": pageID}}
	b.deliver(commentEvent("evt-1", func(e map[string]any) { delete(e, "data") }))
	if len(*got) != 1 || (*got)[0].ThreadID != "notion:"+pageID+":"+discussionID {
		t.Fatalf("delivered %+v", *got)
	}
	if n := len(b.api.calls("GET /blocks/")); n != 2 {
		t.Errorf("walked %d blocks", n)
	}
	for _, key := range []string{"notion:block-page:" + blockID, "notion:block-page:" + parentBlockID, "notion:discussion-page:" + discussionID} {
		if v, _ := b.adapter.host.State().Get(t.Context(), key); string(v) != `"`+pageID+`"` {
			t.Errorf("state %s = %s", key, v)
		}
	}
	// The event's page needs no walk.
	b.deliver(commentEvent("evt-2", nil))
	if n := len(b.api.calls("GET /blocks/")); n != 2 {
		t.Errorf("event with a page walked blocks")
	}
}

func TestMentionModes(t *testing.T) {
	tests := []struct {
		cfg     Config
		text    string
		mention bool
		checked bool
	}{
		{Config{}, "hey @test-bot", true, true},
		{Config{}, "hey @" + botID + " there", true, true},
		{Config{}, "hey test-bot", false, true},
		{Config{}, "email@test-botany.com", false, true},
		{Config{MentionMode: MentionAll}, "anything", true, true},
		{Config{MentionMode: MentionKeyword, Keywords: []string{"deploy", "c++"}}, "Please DEPLOY now", true, true},
		{Config{MentionMode: MentionKeyword, Keywords: []string{"deploy"}}, "redeployment", false, false},
		{Config{MentionMode: MentionKeyword, Keywords: []string{"c++"}}, "is c++ fast?", true, true},
		{Config{MentionMode: MentionKeyword, Keywords: []string{"помощь"}}, "Нужна Помощь!", true, true},
		{Config{MentionMode: MentionKeyword, Keywords: []string{"art"}}, "déart art\u00e9 art", true, true},
		{Config{MentionMode: MentionKeyword, Keywords: []string{"art"}}, "éart arté", false, false},
		{Config{MentionMode: MentionKeyword, Keywords: []string{"展開"}}, "本番に展開して", true, true},
		{Config{}, "@test-botさん、お願い", true, true},
		{Config{}, "@test-bot에게", true, true},
	}
	for _, tt := range tests {
		b := newTestBot(t, tt.cfg)
		m := b.adapter.message(&Comment{ID: commentID, DiscussionID: discussionID, CreatedBy: CommentAuthor{ID: personID}, RichText: []RichText{{Type: "text", PlainText: tt.text}}}, "notion:"+pageID, nil)
		if m.IsMention != tt.mention || m.MentionChecked != tt.checked {
			t.Errorf("%+v %q: mention %v checked %v", tt.cfg.MentionMode, tt.text, m.IsMention, m.MentionChecked)
		}
	}
}

// A mention picked from Notion's menu has the bot's name in Notion as its
// text, not its UserName.
func TestMentionByID(t *testing.T) {
	b := newTestBot(t, Config{})
	for id, want := range map[string]bool{botID: true, personID: false} {
		var c Comment
		if err := json.Unmarshal(mustJSON(t, fixtureComment(map[string]any{"rich_text": []any{
			map[string]any{"type": "mention", "plain_text": "@Acme Helper", "mention": map[string]any{"type": "user", "user": map[string]any{"object": "user", "id": id}}},
			map[string]any{"type": "text", "plain_text": " help"},
		}})), &c); err != nil {
			t.Fatal(err)
		}
		if m := b.adapter.message(&c, "notion:"+pageID, nil); m.IsMention != want || !m.MentionChecked {
			t.Errorf("mention of %s: %v, checked %v", id, m.IsMention, m.MentionChecked)
		}
	}
}

func TestParseRichText(t *testing.T) {
	ann := func(f string) map[string]any {
		a := map[string]any{"bold": false, "italic": false, "strikethrough": false, "underline": false, "code": false, "color": "default"}
		if f != "" {
			a[f] = true
		}
		return a
	}
	spans := []any{
		map[string]any{"type": "text", "plain_text": "bold", "annotations": ann("bold")},
		map[string]any{"type": "text", "plain_text": " and ", "annotations": ann("")},
		map[string]any{"type": "text", "plain_text": "code", "annotations": ann("code")},
		map[string]any{"type": "text", "plain_text": " ", "annotations": ann("")},
		map[string]any{"type": "text", "plain_text": "link", "annotations": ann("italic"), "text": map[string]any{"content": "link", "link": map[string]any{"url": "https://example.com"}}},
		map[string]any{"type": "mention", "plain_text": "@Pat", "annotations": ann("bold"), "mention": map[string]any{"type": "user", "user": map[string]any{"id": personID}}},
		map[string]any{"type": "equation", "plain_text": "x", "annotations": ann(""), "equation": map[string]any{"expression": "x^2"}},
	}
	var rt []RichText
	if err := json.Unmarshal(mustJSON(t, spans), &rt); err != nil {
		t.Fatal(err)
	}
	if got := richTextMarkdown(rt); got != "**bold** and `code` _[link](https://example.com)_@Pat$x^2$" {
		t.Errorf("markdown %q", got)
	}
	b := newTestBot(t, Config{})
	c := &Comment{ID: commentID, DiscussionID: discussionID, RichText: rt, CreatedBy: CommentAuthor{ID: personID},
		CreatedTime: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), LastEditedTime: time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC),
		Attachments: []CommentAttachment{{Category: "image"}, {Category: "productivity"}}}
	c.Attachments[0].File.URL = "https://files/x.png"
	m := b.adapter.message(c, "notion:"+pageID+":"+discussionID, nil)
	if m.Text != "bold and code link@Patx" || !m.Metadata.Edited || m.Formatted == nil {
		t.Errorf("message %+v", m)
	}
	if len(m.Attachments) != 2 || m.Attachments[0].Type != chat.AttachmentImage || m.Attachments[1].Type != chat.AttachmentFile || m.Attachments[0].URL != "https://files/x.png" {
		t.Errorf("attachments %+v", m.Attachments)
	}
	if m.Author.UserName != personID {
		t.Errorf("author without a name %+v", m.Author)
	}
}

func TestCommentOwnership(t *testing.T) {
	for _, op := range []string{"edit", "delete"} {
		mutate := func(b *testBot, threadID, msgID string) error {
			if op == "edit" {
				_, err := b.adapter.EditMessage(t.Context(), threadID, msgID, chat.Text("Updated"))
				return err
			}
			return b.adapter.DeleteMessage(t.Context(), threadID, msgID)
		}
		mutation := "PATCH /comments/" + commentID
		if op == "delete" {
			mutation = "DELETE /comments/" + commentID
		}
		page, disc, blk := "notion:"+pageID, "notion:"+pageID+":"+discussionID, "notion:"+pageID+":block:"+blockID
		tests := []struct {
			name    string
			comment map[string]any
			blocks  map[string]any
			thread  string
			want    error // nil means the mutation is sent
		}{
			{"in the page", nil, nil, page, nil},
			{"in the discussion", nil, nil, disc, nil},
			{"compact and upper-case IDs", map[string]any{"parent": map[string]any{"type": "page_id", "page_id": strings.ToUpper(strings.ReplaceAll(pageID, "-", ""))}, "discussion_id": strings.ReplaceAll(discussionID, "-", "")}, nil, disc, nil},
			{"on another page", map[string]any{"parent": map[string]any{"type": "page_id", "page_id": otherPageID}}, nil, page, ErrNotInThread},
			{"in another discussion", map[string]any{"discussion_id": otherPageID}, nil, disc, ErrNotInThread},
			{"on a nested block of the page", map[string]any{"parent": map[string]any{"type": "block_id", "block_id": blockID}},
				map[string]any{blockID: blockOn("block_id", parentBlockID), parentBlockID: blockOn("page_id", pageID)}, blk, nil},
			{"on another block", map[string]any{"parent": map[string]any{"type": "block_id", "block_id": parentBlockID}},
				map[string]any{parentBlockID: blockOn("page_id", pageID)}, blk, ErrNotInThread},
			{"on a block of another page", map[string]any{"parent": map[string]any{"type": "block_id", "block_id": blockID}},
				map[string]any{blockID: blockOn("page_id", otherPageID)}, disc, ErrNotInThread},
			{"on a block that is gone", map[string]any{"parent": map[string]any{"type": "block_id", "block_id": blockID}}, nil, page, ErrNotInThread},
		}
		for _, tt := range tests {
			b := newTestBot(t, Config{})
			c := fixtureComment(tt.comment)
			b.api.setComment(c)
			maps.Copy(b.api.blocks, tt.blocks)
			err := mutate(b, tt.thread, commentID)
			sent := len(b.api.calls(mutation)) == 1
			if !errors.Is(err, tt.want) || (tt.want == nil) != sent {
				t.Errorf("%s %s: %v, mutation sent %v", op, tt.name, err, sent)
			}
		}

		b := newTestBot(t, Config{})
		if err := mutate(b, "notion:"+pageID, "missing0000000000000000000000000"); !errors.Is(err, ErrInvalidID) {
			t.Errorf("%s with an invalid ID: %v", op, err)
		}
		if err := mutate(b, "notion:"+pageID, "../pages/other"); !errors.Is(err, ErrInvalidID) || len(b.api.requests()) != 0 {
			t.Errorf("%s with a path as ID: %v, %d requests", op, err, len(b.api.requests()))
		}
		if err := mutate(b, "notion:"+pageID, otherPageID); !errors.Is(err, ErrNotInThread) {
			t.Errorf("%s of a missing comment: %v", op, err)
		}

		// A block that cannot be read stops the mutation with its error.
		b.api.setComment(fixtureComment(map[string]any{"parent": map[string]any{"type": "block_id", "block_id": blockID}}))
		b.api.blocks[blockID] = blockOn("page_id", pageID)
		b.api.failNext("GET /blocks/"+blockID, http.StatusForbidden)
		var api *APIError
		if err := mutate(b, "notion:"+pageID, commentID); !errors.As(err, &api) || api.StatusCode != http.StatusForbidden || len(b.api.calls(mutation)) != 0 {
			t.Errorf("%s with an unreadable block: %v", op, err)
		}

		// The page is checked afresh, whatever is cached.
		b.adapter.blockPages.Store(blockID, otherPageID)
		if err := mutate(b, "notion:"+pageID, commentID); err != nil {
			t.Errorf("%s with a stale cache: %v", op, err)
		}
		if v, _ := b.adapter.blockPages.Load(blockID); v != pageID {
			t.Errorf("cache not refreshed: %v", v)
		}
	}
}

func TestPostMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	sent, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID, chat.Markdown("# Title\n\n- one\n- **two** {{emoji:wave}}"))
	if err != nil {
		t.Fatal(err)
	}
	post := b.api.calls("POST /comments")[0]
	if got := mustString(t, post.body); got != `{"markdown":"**Title**\n\none\ntwo 👋","parent":{"page_id":"`+pageID+`"}}` &&
		got != `{"markdown":"**Title**\n\none\n**two** 👋","parent":{"page_id":"`+pageID+`"}}` {
		t.Errorf("post body %s", got)
	}
	if sent.ThreadID != "notion:"+pageID+":"+newDiscussionID || sent.ID != "posted-1" {
		t.Errorf("sent %+v", sent)
	}
	if v, _ := b.adapter.host.State().Get(t.Context(), "notion:discussion-page:"+newDiscussionID); string(v) != `"`+pageID+`"` {
		t.Errorf("new discussion not recorded: %s", v)
	}

	// Replying to the discussion it started needs no listing.
	if _, err := b.adapter.PostMessage(t.Context(), sent.ThreadID, chat.Text("again")); err != nil {
		t.Fatal(err)
	}
	if n := len(b.api.calls("GET /comments?")); n != 0 {
		t.Errorf("listed comments %d times", n)
	}
	if got := mustString(t, b.api.calls("POST /comments")[1].body); got != `{"discussion_id":"`+newDiscussionID+`","markdown":"again"}` {
		t.Errorf("reply %s", got)
	}

	// A card is its fallback text.
	if _, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID, chat.CardMessage(&card.Card{Title: "Status", Children: []card.Child{card.Text{Content: "All good"}, card.Actions{card.Button{ID: "ok", Label: "OK"}, card.LinkButton{Label: "Report", URL: "https://x.dev/r"}}}})); err != nil {
		t.Fatal(err)
	}
	if got := b.api.calls("POST /comments")[2].body["markdown"]; got != "**Status**\nAll good\nReport (https://x.dev/r)" {
		t.Errorf("card %q", got)
	}

	// A long message is split, the rest replying in its discussion.
	long := strings.Repeat("a", 1500) + "\n\n" + strings.Repeat("b", 1500)
	if _, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID, chat.Text(long)); err != nil {
		t.Fatal(err)
	}
	posts := b.api.calls("POST /comments")
	if len(posts) != 5 || posts[3].body["markdown"] != strings.Repeat("a", 1500) || posts[4].body["discussion_id"] != newDiscussionID {
		t.Errorf("split posts %d: %v", len(posts), posts[4].body)
	}
}

func TestPostTargets(t *testing.T) {
	disc := "notion:" + pageID + ":" + discussionID

	unknown := newTestBot(t, Config{})
	if _, err := unknown.adapter.PostMessage(t.Context(), disc, chat.Text("x")); !errors.Is(err, ErrUnknownDiscussion) {
		t.Errorf("unknown discussion: %v", err)
	}
	if _, err := unknown.adapter.PostMessage(t.Context(), disc, chat.Text("x")); !errors.Is(err, ErrUnknownDiscussion) || len(unknown.api.calls("GET /comments?")) != 1 {
		t.Errorf("a miss is listed again: %v", err)
	}

	listed := newTestBot(t, Config{})
	listed.api.listing = [][]any{{fixtureComment(map[string]any{"discussion_id": otherDiscussionID})}, {fixtureComment(map[string]any{"discussion_id": strings.ToUpper(discussionID)})}}
	if _, err := listed.adapter.PostMessage(t.Context(), disc, chat.Text("x")); err != nil {
		t.Errorf("discussion on a later page: %v", err)
	}
	if v, _ := listed.adapter.host.State().Get(t.Context(), "notion:discussion-page:"+otherDiscussionID); v != nil {
		t.Errorf("other listed discussion written to state: %s", v)
	}

	// A discussion recorded on another page is refused without listing.
	foreign := newTestBot(t, Config{})
	_ = foreign.adapter.host.State().Set(t.Context(), "notion:discussion-page:"+discussionID, json.RawMessage(`"`+otherPageID+`"`), 0)
	if _, err := foreign.adapter.PostMessage(t.Context(), disc, chat.PostableMessage{Body: chat.TextBody("x"), Files: []chat.FileUpload{{Filename: "a.txt", Data: []byte("a")}}}); !errors.Is(err, ErrNotInThread) {
		t.Errorf("foreign discussion: %v", err)
	}
	if n := len(foreign.api.calls("POST /file_uploads")) + len(foreign.api.calls("GET /comments?")); n != 0 {
		t.Errorf("foreign discussion made %d calls", n)
	}

	// Block discussions start on blocks of the page only.
	blocks := newTestBot(t, Config{})
	blocks.api.blocks[blockID] = map[string]any{"id": blockID, "type": "paragraph", "parent": map[string]any{"type": "block_id", "block_id": parentBlockID}}
	blocks.api.blocks[parentBlockID] = blockOn("page_id", pageID)
	blocks.api.blocks[otherBlockID] = map[string]any{"id": otherBlockID, "type": "child_page", "parent": map[string]any{"type": "page_id", "page_id": pageID}}
	sent, err := blocks.adapter.PostMessage(t.Context(), "notion:"+pageID+":block:"+blockID, chat.Text("on the block"))
	if err != nil {
		t.Fatal(err)
	}
	if got := blocks.api.calls("POST /comments")[0].body["parent"]; mustString(t, got) != `{"block_id":"`+blockID+`"}` {
		t.Errorf("block parent %v", got)
	}
	if sent.ThreadID != "notion:"+pageID+":"+newDiscussionID {
		t.Errorf("thread %q", sent.ThreadID)
	}
	for _, target := range []string{"notion:" + otherPageID + ":block:" + blockID, "notion:" + pageID + ":block:" + otherBlockID, "notion:" + pageID + ":block:" + missingID} {
		if _, err := blocks.adapter.PostMessage(t.Context(), target, chat.Text("x")); !errors.Is(err, ErrNotInThread) {
			t.Errorf("%s: %v", target, err)
		}
	}
}

func TestFiles(t *testing.T) {
	b := newTestBot(t, Config{ExternalURLPollDelays: []time.Duration{0, 5 * time.Second, 10 * time.Second}})
	_, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID, chat.PostableMessage{
		Body:        chat.TextBody("report"),
		Files:       []chat.FileUpload{{Filename: "r.csv", MIMEType: "text/csv", Data: []byte("a,b")}},
		Attachments: []chat.Attachment{{URL: "https://example.com/ok.png", Name: "ok.png"}, {URL: "https://example.com/slow.png"}, {URL: "https://example.com/bad.png"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := b.api.sentFiles; len(got) != 1 || got[0] != "r.csv:text/csv:a,b" {
		t.Errorf("sent files %v", got)
	}
	post := b.api.calls("POST /comments")[0].body
	if got := mustString(t, post["attachments"]); got != `[{"file_upload_id":"upload-1","type":"file_upload"},{"file_upload_id":"upload-2","type":"file_upload"}]` {
		t.Errorf("attachments %s", got)
	}
	if post["markdown"] != "report\n\nhttps://example.com/slow.png\nhttps://example.com/bad.png" {
		t.Errorf("markdown %q", post["markdown"])
	}
	if got := b.clock.slept; !slices.Equal(got, []time.Duration{5 * time.Second, 10 * time.Second}) {
		t.Errorf("polled with waits %v", got)
	}

	if _, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID, chat.PostableMessage{Files: make([]chat.FileUpload, 4)}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("four files: %v", err)
	}
	b.api.setComment(fixtureComment(nil))
	if _, err := b.adapter.EditMessage(t.Context(), "notion:"+pageID, commentID, chat.PostableMessage{Body: chat.TextBody("x"), Files: []chat.FileUpload{{Filename: "f"}}}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("files in an edit: %v", err)
	}

	noWait := newTestBot(t, Config{ExternalURLPollDelays: []time.Duration{}})
	if _, err := noWait.adapter.PostMessage(t.Context(), "notion:"+pageID, chat.PostableMessage{Body: chat.TextBody("x"), Attachments: []chat.Attachment{{URL: "https://example.com/slow.png"}}}); err != nil {
		t.Fatal(err)
	}
	if len(noWait.api.calls("GET /file_uploads/")) != 0 || noWait.api.calls("POST /comments")[0].body["markdown"] != "x\n\nhttps://example.com/slow.png" {
		t.Error("an empty poll list waited")
	}
}

// Notion requires a filename to import a URL, and a file type from its
// extension or the content type.
func TestImportedFilename(t *testing.T) {
	tests := []struct {
		att  chat.Attachment
		want string
	}{
		{chat.Attachment{Name: "cat.png"}, `{"external_url":"https://e.com/a%20b.jpg?sig=x.y","filename":"cat.png","mode":"external_url"}`},
		{chat.Attachment{}, `{"external_url":"https://e.com/a%20b.jpg?sig=x.y","filename":"a b.jpg","mode":"external_url"}`},
		{chat.Attachment{Name: "image"}, `{"external_url":"https://e.com/a%20b.jpg?sig=x.y","filename":"image.jpg","mode":"external_url"}`},
		{chat.Attachment{Name: "image", MIMEType: "image/png"}, `{"content_type":"image/png","external_url":"https://e.com/a%20b.jpg?sig=x.y","filename":"image","mode":"external_url"}`},
	}
	for _, tt := range tests {
		b := newTestBot(t, Config{})
		tt.att.URL = "https://e.com/a%20b.jpg?sig=x.y"
		if _, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID, chat.PostableMessage{Body: chat.TextBody("x"), Attachments: []chat.Attachment{tt.att}}); err != nil {
			t.Fatal(err)
		}
		if got := mustString(t, b.api.calls("POST /file_uploads")[0].body); got != tt.want {
			t.Errorf("import %s, want %s", got, tt.want)
		}
	}
}

func TestRateLimits(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.setComment(fixtureComment(nil))
	b.api.failNext("PATCH /comments/"+commentID, http.StatusTooManyRequests, "0.02")
	b.api.failNext("PATCH /comments/"+commentID, 529, "0.01")
	start := time.Now()
	if _, err := b.adapter.EditMessage(t.Context(), "notion:"+pageID, commentID, chat.Text("ok")); err != nil {
		t.Fatal(err)
	}
	if calls, took := len(b.api.calls("PATCH /comments/"+commentID)), time.Since(start); calls != 3 || took < 30*time.Millisecond {
		t.Errorf("%d calls in %v, want 3 after the 30ms that Notion asked for", calls, took)
	}
	for range 6 {
		b.api.failNext("GET /comments/"+commentID, http.StatusTooManyRequests, "0.01")
	}
	var rl *chat.RateLimitError
	if err := b.adapter.DeleteMessage(t.Context(), "notion:"+pageID, commentID); !errors.As(err, &rl) || rl.RetryAfter != 10*time.Millisecond {
		t.Errorf("exhausted retries: %v", err)
	}

	b.api.failNext("PATCH /comments/"+commentID, http.StatusNotFound)
	if _, err := b.adapter.EditMessage(t.Context(), "notion:"+pageID, commentID, chat.Text("x")); err == nil || !strings.Contains(err.Error(), "only lets a connection change the comments it wrote") {
		t.Errorf("edit of another's comment: %v", err)
	}

	// The budget spaces out calls.
	slow := newTestBot(t, Config{RequestsPerSecond: 3})
	slow.clock.slept = nil
	for range 4 {
		if _, err := slow.adapter.FetchMessages(t.Context(), "notion:"+pageID, chat.FetchOptions{Direction: chat.Forward}); err != nil {
			t.Fatal(err)
		}
	}
	if len(slow.clock.slept) == 0 {
		t.Error("four calls a second were not spaced out")
	}
}

func TestStream(t *testing.T) {
	b := newTestBot(t, Config{})
	th := "notion:" + pageID + ":" + discussionID
	_ = b.adapter.host.State().Set(t.Context(), "notion:discussion-page:"+discussionID, json.RawMessage(`"`+pageID+`"`), 0)
	sent, err := b.adapter.Stream(t.Context(), th, func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("Hello"), nil) &&
			yield(chat.TextChunk(" world"), nil) &&
			b.clock.advance(1600*time.Millisecond) &&
			yield(chat.StreamChunk{PlanTitle: "ignored"}, nil) &&
			yield(chat.TextChunk("!"), nil)
	}, chat.StreamOptions{UpdateInterval: 500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	posts, patches := b.api.calls("POST /comments"), b.api.calls("PATCH /comments/")
	if len(posts) != 1 || posts[0].body["markdown"] != "Hello" {
		t.Errorf("posts %+v", posts)
	}
	var bodies []any
	for _, p := range patches {
		bodies = append(bodies, p.body["markdown"])
	}
	if !slices.Equal(bodies, []any{"Hello world", "Hello world!"}) {
		t.Errorf("edits %v", bodies)
	}
	if sent.ID != "posted-1" || len(b.api.calls("GET /blocks/"))+len(b.api.calls("GET /comments/")) != 0 {
		t.Errorf("sent %+v", sent)
	}
}

func TestFetchMessages(t *testing.T) {
	b := newTestBot(t, Config{})
	c := func(id, disc string) any {
		return fixtureComment(map[string]any{"id": id, "discussion_id": disc})
	}
	other := otherDiscussionID
	b.api.listing = [][]any{{c(id(1), discussionID), c(id(2), other), c(id(3), discussionID)}, {c(id(4), discussionID), c(id(5), other)}}
	page, err := b.adapter.FetchMessages(t.Context(), "notion:"+pageID+":"+discussionID, chat.FetchOptions{Direction: chat.Forward, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got := msgIDs(page.Messages); !slices.Equal(got, []string{id(1)}) || page.NextCursor != "cursor-1" {
		t.Errorf("forward %v %q", got, page.NextCursor)
	}
	if q := b.api.calls("GET /comments?")[0].query; q != "block_id="+pageID+"&page_size=1" {
		t.Errorf("query %q", q)
	}
	page, err = b.adapter.FetchMessages(t.Context(), "notion:"+pageID+":"+discussionID, chat.FetchOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := msgIDs(page.Messages); !slices.Equal(got, []string{id(3), id(4)}) || page.NextCursor != id(3) {
		t.Errorf("backward %v %q", got, page.NextCursor)
	}
	older, err := b.adapter.FetchMessages(t.Context(), "notion:"+pageID+":"+discussionID, chat.FetchOptions{Limit: 2, Cursor: page.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	if got := msgIDs(older.Messages); !slices.Equal(got, []string{id(1)}) || older.NextCursor != "" {
		t.Errorf("before that %v %q", got, older.NextCursor)
	}
	if _, err := b.adapter.FetchMessages(t.Context(), "notion:"+pageID+":"+discussionID, chat.FetchOptions{Cursor: id(9)}); err == nil {
		t.Error("the cursor of a deleted comment gave no error")
	}
	if page.Messages[0].ThreadID != "notion:"+pageID+":"+discussionID {
		t.Errorf("thread %q", page.Messages[0].ThreadID)
	}
	page, _ = b.adapter.FetchMessages(t.Context(), "notion:"+pageID, chat.FetchOptions{})
	if got := msgIDs(page.Messages); len(got) != 5 || page.Messages[1].ThreadID != "notion:"+pageID+":"+other {
		t.Errorf("page %v", got)
	}

	b.api.setComment(fixtureComment(nil))
	if m, err := b.adapter.FetchMessage(t.Context(), "notion:"+pageID+":"+discussionID, commentID); err != nil || m == nil || m.ID != commentID {
		t.Errorf("FetchMessage %+v, %v", m, err)
	}
	if m, err := b.adapter.FetchMessage(t.Context(), "notion:"+pageID+":"+other, commentID); m != nil || err != nil {
		t.Errorf("FetchMessage in another discussion %+v, %v", m, err)
	}
	info, _ := b.adapter.FetchThread(t.Context(), "notion:"+pageID+":"+discussionID)
	if info.ChannelID != "notion:"+pageID || info.Metadata["discussionId"] != discussionID {
		t.Errorf("thread %+v", info)
	}
}

// Notion shows the backslash of a hard line break. One in Text is meant.
func TestHardLineBreaks(t *testing.T) {
	a := New(Config{})
	if got := a.RenderMarkdown(markdown.Parse("one  \ntwo\\\nthree\n```\na \\\nb\n```")); got != "one\ntwo\nthree\n\na \\\\\nb" {
		t.Errorf("Markdown %q", got)
	}
	const text = "C:\\Users\\\nOpen it"
	if got, _, err := a.render(t.Context(), chat.Text(text), true); got != text || err != nil {
		t.Errorf("Text %q, %v", got, err)
	}
}

func TestFlattenMarkdown(t *testing.T) {
	tests := map[string]string{
		"# Title\n\nBody":                   "**Title**\n\nBody",
		"```\nconst x = 1\n```":             "`const x = 1`",
		"```go\na\nb\n```":                  "a\nb",
		"~~~go `x`\na\n```\n~~~\n*b*":       "a\n\\`\\`\\`\n*b*",
		"~~~sh\necho ~~~\n# next\n~~~~~\nb": "echo \\~\\~\\~\n# next\nb",
		"- one\n- two\n1. three":            "one\ntwo\nthree",
		"> quoted":                          "quoted",
		"In which year?\n\n2026. ":          "In which year?\n\n2026.",
		"| A | B |\n|---|---|\n| 1 | 2 |":   "A — B\n\n1 — 2",
		"plain **bold** and _it_ [l](u)  ":  "plain **bold** and _it_ [l](u)",

		// Code is left as it is.
		"a\n```sh\n# list\n- x\n> y\n```\nb": "a\n# list\n- x\n> y\nb",
		"```c++\nint x;\n```":                "`int x;`",
		"````\n```\nx\n```\n````":            "\\`\\`\\`\nx\n\\`\\`\\`",
		"```\n*p = a[0]\n<b> $x `\\\n```":    "\\*p = a\\[0\\]\n\\<b> \\$x \\`\\\\",
		"a\n\n    x*y*z":                     "a\n\n    x\\*y\\*z",
		"- a\n  ```\n  # b\n    c\n  ```":    "a\n# b\n  c",
		"> ```\n> # a\n>\n> b\n> ```\n> end": "# a\n\nb\nend",
		"```\nnot closed":                    "`not closed`",
		"> ```\n> > out.txt\n> b\n> ```":     "> out.txt\nb",
		"> > ```\n> > > c\n> > d\n> > ```":   "> c\nd",
		"Run:\n\n    # Set it\n    - x\n\nb": "Run:\n\n    # Set it\n    - x\n\nb",
		"- a\n\n    # b\n\nc\n\n    # d":     "a\n\n**b**\n\nc\n\n    # d",
		"use ```x``` here":                   "use ```x``` here",

		"## **Title**":                     "**Title**",
		"# Use **a** in `x**y**z`":         "**Use a in `x**y**z`**",
		"> > nested":                       "nested",
		"- a\n\n    **b**":                 "a\n\n**b**",
		"- a\n\n  | x | y |\n  |---|---|":  "a\n\nx — y",
		"> a\n>\n> b":                      "a\n\nb",
		"| a \\| b | c |\n|---|---|":       "a | b — c",
		"a\n\n***\n\nb":                    "a\n\n\nb",
		"# A\r\n| x | y |\r\n":             "**A**\nx — y",
		"- # h\n- > q\n- - a\n- > - b":     "**h**\nq\na\nb",
		"# **a *b* c** d":                  "**a *b* c d**",
		"# **bold *it***":                  "**bold *it***",
		"# **a \\* b** \\*\\*c":            "**a \\* b \\*\\*c**",
		"- > ```\n  > a\n  > b\n  > ```":   "a\nb",
		"> - ```\n>   a\n>     b\n>   ```": "a\n  b",
		"|a|b|\n|-|-|\n***\n|c|d|\n|-|-|":  "a — b\n\nc — d",
		"|a|b|\n|-|-|\n|1|2|\n|-|-|\n|3||": "a — b\n\n1 — 2\n- — -\n3",
	}
	for in, want := range tests {
		if got := flattenMarkdown(in); got != want {
			t.Errorf("flattenMarkdown(%q) = %q, want %q", in, got, want)
		}
	}
}

// Notion reads "$x$" as an equation, so other dollar signs are escaped.
func TestDollarSigns(t *testing.T) {
	a := New(Config{})
	for in, want := range map[string]string{
		"from $5 to $10":                    `from \$5 to \$10`,
		"$5-$10 or $HOME/bin:$PATH":         `\$5-\$10 or \$HOME/bin:\$PATH`,
		"$5":                                `\$5`,
		"**$5** or US$ 7, not $x$ 7":        `**\$5** or US\$ 7, not $x$ 7`,
		`$5 is in C:\ $`:                    `\$5 is in C:\ \$`,
		"so $x^2$ and $$E = mc^2$$, for $1": `so $x^2$ and $E = mc^2$, for \$1`,
		"`$a $b` costs $1":                  "`$a $b` costs \\$1",
		"[a](https://e.com/$x) $1":          `[a](https://e.com/$x) \$1`,
		`$\alpha \beta$ costs $1`:           `$\alpha \beta$ costs \$1`,
		"```\necho $a$\nb\n```":             "echo \\$a\\$\nb",
	} {
		if got := a.RenderMarkdown(markdown.Parse(in)); got != want {
			t.Errorf("RenderMarkdown(%q) = %q, want %q", in, got, want)
		}
	}
}

// The backslashes of an equation are LaTeX, not Markdown's escapes, and a
// comment has equations only on one line, between single dollar signs.
func TestEquations(t *testing.T) {
	b := newTestBot(t, Config{})
	for in, want := range map[string]string{
		`the set $\{a, b\}$ for $5`:                        `the set $\{a, b\}$ for \$5`,
		`$$\begin{pmatrix} a & b \\ c & d \end{pmatrix}$$`: `$\begin{pmatrix} a & b \\ c & d \end{pmatrix}$`,
		`$a_{i}b_{j} * 2 < 3$ in $[0,1]$`:                  `$a_{i}b_{j} * 2 < 3$ in $[0,1]$`,
		"So:\n\n$$\nE = mc^2\n$$\n\nDone":                  "So:\n\n$E = mc^2$\n\nDone",
		"- so:\n  $$\n  \\{x\\}\n  $$":                     "so:\n$\\{x\\}$",
		"`$\\{a\\}$` [x](https://e.com/$a$ \"$b$\") \\$1":  "`$\\{a\\}$` [x](https://e.com/$a$ \"$b$\") \\$1",
		"```\n$$\nx\n$$\n```":                              "\\$\\$\nx\n\\$\\$",
		"from \\$5 to 6$":                                  "from \\$5 to 6\\$",
		"| a | b |\n|---|---|\n| $\\|x\\|$ | $\\{y\\}$ |":  "a — b\n\n$|x|$ — $\\{y\\}$",
		"&#xE000;0&#57345; $x$":                            "\ue0000\ue001 $x$",
		"[Budget][$5 plan]\n\n[$5 plan]: https://e.com":    "[Budget](https://e.com)",
		"$$\r\nx^2\r\n$$":                                  "$x^2$",
		"$$\na \\\\\n\\text{\\$5}\n$$":                     "$a \\\\ \\text{\\$5}$",
		"$\\|x\\|$\n\n| a |\n|---|\n| $\\|x\\|$ |":         "$\\|x\\|$\n\na\n\n$|x|$",
		"\ue0000\ue001 $x$":                                "\ue0000\ue001 $x$",
	} {
		if _, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID, chat.Markdown(in)); err != nil {
			t.Fatal(err)
		}
		posts := b.api.calls("POST /comments")
		if got := posts[len(posts)-1].body["markdown"]; got != want {
			t.Errorf("PostMessage(%q) sent %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{`$a\*b\*c$`, `$x\_1 + \_y\_$`} {
		if got, want := New(Config{}).RenderMarkdown(markdown.Parse(in)), strings.ReplaceAll(in, `\`, ""); got != want {
			t.Errorf("RenderMarkdown(%q) = %q, want %q", in, got, want)
		}
	}
}

// Code between two backticks may hold one, which must not pair with others.
func TestDollarSignAfterCodeWithABacktick(t *testing.T) {
	const in = "``a`b`` and `$c` for $1"
	if got, want := escapeDollars(in), "``a`b`` and `$c` for \\$1"; got != want {
		t.Errorf("escapeDollars(%q) = %q, want %q", in, got, want)
	}
}

// A card's text is Markdown as written, with its escapes.
func TestEscapedDollarSigns(t *testing.T) {
	for in, want := range map[string]string{
		`$$\text{\$5}$$ or $\$5$, not \$5 or $5`: `$\text{\$5}$ or $\$5$, not \$5 or \$5`,
		`in $]0,1[$, for $1`:                     `in $]0,1[$, for \$1`,
		`Total $5 (was \$10). Change ($-5$).`:    `Total \$5 (was \$10). Change ($-5$).`,
		`$5\$ and $6`:                            `\$5\$ and \$6`,
	} {
		if got := escapeDollars(in); got != want {
			t.Errorf("escapeDollars(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitComment(t *testing.T) {
	if got := splitComment("hello world", 1900); !slices.Equal(got, []string{"hello world"}) {
		t.Errorf("short %q", got)
	}
	if got := splitComment("", 1900); got != nil {
		t.Errorf("empty %q", got)
	}
	para := strings.Repeat("a", 80)
	text := strings.Join([]string{para, para, para, para, para}, "\n\n")
	chunks := splitComment(text, 200)
	if len(chunks) < 2 || strings.ReplaceAll(strings.Join(chunks, ""), "\n", "") != strings.ReplaceAll(text, "\n", "") {
		t.Errorf("paragraphs %q", chunks)
	}
	for _, c := range chunks {
		if len(c) > 200 {
			t.Errorf("chunk of %d", len(c))
		}
	}
	if got := splitComment(strings.Repeat("z", 500), 200); len(got) != 3 || strings.Join(got, "") != strings.Repeat("z", 500) {
		t.Errorf("long line %d", len(got))
	}
	if got := splitComment(strings.Repeat("word ", 60), 202); len(got) != 2 || strings.Trim(got[0]+got[1], "word ") != "" || !strings.HasSuffix(got[0], " word") || !strings.HasPrefix(got[1], "word ") {
		t.Errorf("a word was cut %q", got)
	}
	if got := splitComment(strings.Repeat("😀", 150), 200); len(got) != 2 || got[0] != strings.Repeat("😀", 100) {
		t.Errorf("emoji split %d", len(got))
	}
}

// A link or styled text works only in one piece.
func TestSplitLineKeepsMarkdownWhole(t *testing.T) {
	words := strings.Repeat("word ", 36) // 180 characters
	for _, unit := range []string{"[read the docs](https://example.com)", "**very bold text of some length**", "`some code that has spaces in it`", "$a + b + c + d + e + f + g + h$"} {
		want := []string{strings.TrimSpace(words), unit + ". More"}
		if got := splitComment(words+want[1], 200); !slices.Equal(got, want) {
			t.Errorf("%q", got)
		}
	}
	long := "**" + strings.Repeat("word ", 60) + "end**"
	if got := splitComment("a "+long, 200); len(got) != 3 || got[0] != "a" || strings.Join(got[1:], " ") != long {
		t.Errorf("one long unit %q", got)
	}
}

// Styled text, code and links in one another are not cut either.
func TestSplitLineKeepsNestedMarkdownWhole(t *testing.T) {
	for _, unit := range []string{
		"*a **b c** d*", "**a `x*y` b**", "~~a `x~y` b~~", "``a`b c``", "[a `]x` b](https://e.com)", "**a [l](https://e.com/*) b**",
	} {
		line := "some words " + unit + " end"
		for limit := len(unit); limit < len(line); limit++ {
			if got := splitLine(line, limit); !slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, unit) }) {
				t.Errorf("splitLine(%q, %d) = %q", line, limit, got)
			}
		}
	}
}

func TestSplitKeepsIndentation(t *testing.T) {
	a := New(Config{})
	line := "    return " + strings.TrimSpace(strings.Repeat("value ", 50))
	long := "    " + strings.Repeat("x", 250)
	for _, tt := range []struct {
		code string
		want []string // how the comments start
	}{
		{"def f():\n" + line, []string{"def f():", "    return value", "value"}},
		{"def f():\n" + long, []string{"def f():", "    xxx", "xxx"}},
		{strings.Repeat("a", 195) + "\n    b = 1\n    c = 2", []string{"aaa", "    b = 1\n    c = 2"}},
	} {
		got := splitComment(a.RenderMarkdown(markdown.Parse("```py\n"+tt.code+"\n```")), 200)
		if !slices.EqualFunc(got, tt.want, strings.HasPrefix) {
			t.Errorf("%q", got)
		}
	}
}

func TestInlineDiscussionHistory(t *testing.T) {
	onBlock := map[string]any{"type": "block_id", "block_id": blockID}
	setup := func(t *testing.T) *testBot {
		b := newTestBot(t, Config{MentionMode: MentionAll})
		b.onMessages()
		b.api.blocks[blockID] = blockOn("page_id", pageID)
		// Notion lists a block's comments under the block, not the page.
		b.api.blockListing[blockID] = []any{
			fixtureComment(map[string]any{"parent": onBlock}),
			fixtureComment(map[string]any{"id": id(1), "discussion_id": otherDiscussionID, "parent": onBlock}),
		}
		return b
	}
	fetch := func(b *testBot, thread string) []string {
		t.Helper()
		page, err := b.adapter.FetchMessages(t.Context(), thread, chat.FetchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return msgIDs(page.Messages)
	}
	disc := "notion:" + pageID + ":" + discussionID

	b := setup(t)
	b.api.setComment(fixtureComment(map[string]any{"parent": onBlock}))
	b.deliver(commentEvent("evt-1", nil))
	if got := fetch(b, disc); !slices.Equal(got, []string{commentID}) {
		t.Errorf("discussion learnt from a webhook: %v", got)
	}
	// Another page's thread ID does not reach the block.
	if got := fetch(b, "notion:"+otherPageID+":"+discussionID); len(got) != 0 {
		t.Errorf("discussion through another page: %v", got)
	}

	b = setup(t)
	sent, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID+":block:"+blockID, chat.Text("hi"))
	if err != nil {
		t.Fatal(err)
	}
	b.api.blockListing[blockID] = []any{fixtureComment(map[string]any{"id": id(2), "discussion_id": newDiscussionID, "parent": onBlock})}
	if got := fetch(b, sent.ThreadID); !slices.Equal(got, []string{id(2)}) {
		t.Errorf("discussion the bot started: %v", got)
	}

	b = setup(t)
	if got := fetch(b, "notion:"+pageID+":block:"+blockID); !slices.Equal(got, []string{commentID, id(1)}) {
		t.Errorf("block thread: %v", got)
	}
	if _, err := b.adapter.FetchMessages(t.Context(), "notion:"+otherPageID+":block:"+blockID, chat.FetchOptions{}); !errors.Is(err, ErrNotInThread) {
		t.Errorf("block of another page: %v", err)
	}
}

// A thread ID that names a block as its page must not record the block as
// the page of the block's discussions.
func TestDiscussionPageIsNotABlock(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.blocks[blockID] = blockOn("page_id", pageID)
	b.api.blockListing[blockID] = []any{
		fixtureComment(map[string]any{"discussion_id": otherDiscussionID, "parent": map[string]any{"type": "block_id", "block_id": blockID}}),
		fixtureComment(map[string]any{"parent": map[string]any{"type": "block_id", "block_id": blockID}}),
	}
	if _, err := b.adapter.PostMessage(t.Context(), "notion:"+blockID+":"+discussionID, chat.Text("x")); !errors.Is(err, ErrNotInThread) {
		t.Errorf("block as the page: %v", err)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID+":"+discussionID, chat.Text("x")); err != nil {
		t.Errorf("the discussion's own page: %v", err)
	}
	if v, ok := b.adapter.discussionPages.Load(otherDiscussionID); ok {
		t.Errorf("other discussion recorded on %v", v)
	}
}

// Notion's request may be cancelled while the comment is fetched; the event
// must still be handled on the retry.
func TestCancelledEventIsNotRecorded(t *testing.T) {
	b := newTestBot(t, Config{MentionMode: MentionAll})
	host := stubHost{state: ctxStore{b.adapter.host.State()}}
	ctx, cancel := context.WithCancel(t.Context())
	b.adapter.cfg.TokenSource = func(ctx context.Context) (string, error) {
		cancel()
		return "", ctx.Err()
	}
	var ev WebhookEvent
	if err := json.Unmarshal(mustJSON(t, commentEvent("evt-1", nil)), &ev); err != nil {
		t.Fatal(err)
	}
	if err := b.adapter.handleEvent(ctx, host, &ev); !errors.Is(err, context.Canceled) {
		t.Fatalf("handleEvent = %v", err)
	}
	if v, _ := b.adapter.host.State().Get(t.Context(), "notion:event:evt-1"); v != nil {
		t.Error("the event is recorded as handled")
	}
}

func TestUndecodableEvent(t *testing.T) {
	b := newTestBot(t, Config{})
	for _, payload := range []any{
		commentEvent("evt-1", func(e map[string]any) { e["attempt_number"] = "one" }),
		map[string]any{"events": "none"},
	} {
		body := mustJSON(t, payload)
		if w := b.serve(body, sign(body, verification)); w.Code != http.StatusInternalServerError {
			t.Errorf("%s answered %d", body, w.Code)
		}
	}
}

func TestBotAuthors(t *testing.T) {
	a := New(Config{})
	for typ, want := range map[string]chat.BotStatus{"person": chat.NotBot, "bot": chat.Bot, "agent": chat.Bot} {
		var ev WebhookEvent
		data := mustJSON(t, map[string]any{"id": "e", "type": "comment.created", "authors": []any{map[string]any{"id": personID, "type": typ}}})
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatal(err)
		}
		// Notion's comments name their creator by ID only.
		m := a.message(&Comment{ID: commentID, CreatedBy: CommentAuthor{ID: personID}}, "notion:"+pageID, &ev)
		if m.Author.IsBot != want {
			t.Errorf("author of type %s: IsBot %v, want %v", typ, m.Author.IsBot, want)
		}
	}
}

func TestParseRaw(t *testing.T) {
	a := New(Config{})
	for category, want := range map[string]chat.AttachmentType{
		"image": chat.AttachmentImage, "audio": chat.AttachmentAudio, "video": chat.AttachmentVideo,
		"pdf": chat.AttachmentFile, "productivity": chat.AttachmentFile, "unknown": chat.AttachmentFile,
	} {
		raw := &RawMessage{PageID: pageID}
		data := mustJSON(t, fixtureComment(map[string]any{"attachments": []any{map[string]any{"category": category, "file": map[string]any{"url": "https://example.com/a"}}}}))
		if err := json.Unmarshal(data, &raw.Comment); err != nil {
			t.Fatal(err)
		}
		m := a.ParseRaw(raw)
		if m.ThreadID != "notion:"+pageID+":"+discussionID || len(m.Attachments) != 1 || m.Attachments[0].Type != want || m.Attachments[0].Name != category {
			t.Errorf("%s: %+v", category, m)
		}
	}

	names := []struct {
		name, resolved any
		full, user     string
	}{
		{"Alice", "Alias", "Alice", "Alice"},
		{nil, "Alias", "Alias", personID},
		{nil, "   ", personID, personID},
		{nil, nil, personID, personID},
	}
	for _, tt := range names {
		raw := &RawMessage{PageID: pageID}
		data := mustJSON(t, fixtureComment(map[string]any{
			"created_by":   map[string]any{"object": "user", "id": personID, "name": tt.name},
			"display_name": map[string]any{"type": "custom", "resolved_name": tt.resolved},
		}))
		if err := json.Unmarshal(data, &raw.Comment); err != nil {
			t.Fatal(err)
		}
		if got := a.ParseRaw(raw).Author; got.FullName != tt.full || got.UserName != tt.user || got.UserID != personID {
			t.Errorf("name %v, display name %v: %+v", tt.name, tt.resolved, got)
		}
	}
}

func TestRichTextMarkdownIsParsed(t *testing.T) {
	bold, code := Annotations{Bold: true}, Annotations{Code: true}
	tests := []struct {
		name  string
		spans []RichText
		want  string
	}{
		{"spaces inside a style", []RichText{{PlainText: "a"}, {PlainText: " bold ", Annotations: bold}, {PlainText: "b"}}, "a **bold** b"},
		{"only spaces", []RichText{{PlainText: "a"}, {PlainText: " ", Annotations: bold}, {PlainText: "b"}}, "a b"},
		{"backtick in code", []RichText{{PlainText: "a`b", Annotations: code}}, "`` a`b ``"},
		{"a color inside bold", []RichText{{PlainText: "a", Annotations: bold}, {PlainText: "b", Annotations: Annotations{Bold: true, Color: "red"}}}, "**ab**"},
		{"one code span in two colors", []RichText{{PlainText: "a", Annotations: code}, {PlainText: "b", Annotations: Annotations{Code: true, Color: "red"}}}, "`ab`"},
		{"punctuation before a letter", []RichText{{PlainText: "注意：", Annotations: bold}, {PlainText: "请看"}}, "**注意**：请看"},
		{"punctuation after a letter", []RichText{{PlainText: "见"}, {PlainText: "（一）", Annotations: bold}, {PlainText: " a"}}, "见（**一）** a"},
		{"punctuation before a space", []RichText{{PlainText: "Note:", Annotations: bold}, {PlainText: " a"}}, "**Note:** a"},
		{"only punctuation", []RichText{{PlainText: "a"}, {PlainText: "...", Annotations: bold}, {PlainText: "b"}}, "a...b"},
		{"code in a bold sentence", []RichText{{PlainText: "Run (", Annotations: bold}, {PlainText: "make", Annotations: Annotations{Bold: true, Code: true}}, {PlainText: ").", Annotations: bold}}, "**Run (`make`).**"},
		{"a mention in a bold sentence", []RichText{{PlainText: "Ask ", Annotations: bold}, {Type: "mention", PlainText: "@Pat", Annotations: bold}, {PlainText: "!", Annotations: bold}}, "**Ask @Pat!**"},
		{"italic beside bold", []RichText{{PlainText: "Due", Annotations: bold}, {PlainText: ": today", Annotations: Annotations{Italic: true}}}, "**Due**_: today_"},
		{"a mention after a bold colon", []RichText{{PlainText: "See:", Annotations: bold}, {Type: "mention", PlainText: "Roadmap"}}, "**See**:Roadmap"},
		{"bold paragraphs", []RichText{{PlainText: "Title\n\n", Annotations: bold}, {PlainText: "Summary", Annotations: Annotations{Bold: true, Italic: true}}}, "**Title**\n\n**_Summary_**"},
		{"a bold list", []RichText{{PlainText: "a\n\nb\nc", Annotations: bold}}, "**a**\n\n**b**\n**c**"},
		{"brackets over two lines of a link", []RichText{{PlainText: "a [b\nc] d", Href: "https://e.com"}}, "[a \\[b](https://e.com)\n[c\\] d](https://e.com)"},
		{"typed backticks in a link", []RichText{{PlainText: "`a[0]`", Href: "https://e.com"}}, "[\\`a\\[0\\]\\`](https://e.com)"},
		{"typed Markdown in a link", []RichText{{PlainText: "*a_b_* &nbsp; <b> ~~c~~", Href: "https://e.com"}}, "[\\*a\\_b\\_\\* \\&nbsp; \\<b> \\~\\~c\\~\\~](https://e.com)"},
		{"backticks in code", []RichText{{PlainText: "```", Annotations: code}}, "```` ``` ````"},
		{"code that is partly bold", []RichText{{PlainText: "a", Annotations: code}, {PlainText: "b", Annotations: Annotations{Bold: true, Code: true}}, {PlainText: "c"}}, "`ab`c"},
		{"code in two styles on two lines", []RichText{{PlainText: "a\n", Annotations: Annotations{Bold: true, Code: true}}, {PlainText: "b", Annotations: code}}, "**`a`**\n`b`"},
		{"bold strikethrough beside a letter", []RichText{{PlainText: "a", Annotations: Annotations{Bold: true, Strikethrough: true}}, {PlainText: "b"}}, "~~a~~b"},
		{"strikethrough that is partly italic", []RichText{{PlainText: "a"}, {PlainText: "b", Annotations: Annotations{Italic: true, Strikethrough: true}}, {PlainText: "c", Annotations: Annotations{Strikethrough: true}}}, "a~~bc~~"},
		{"an exclamation mark before a link", []RichText{{PlainText: "Look!"}, {PlainText: "docs", Href: "https://e.com"}}, "Look\\![docs](https://e.com)"},
		{"an escaped exclamation mark before a link", []RichText{{PlainText: `a\!`}, {PlainText: "docs", Href: "https://e.com"}}, `a\![docs](https://e.com)`},
		{"an exclamation mark after two backslashes", []RichText{{PlainText: `a\\!`}, {PlainText: "docs", Href: "https://e.com"}}, `a\\\![docs](https://e.com)`},
		{"parenthesis in a link", []RichText{{PlainText: "x", Href: "https://e.com/a)b"}}, "[x](<https://e.com/a)b>)"},
	}
	for _, tt := range tests {
		if got := richTextMarkdown(tt.spans); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

// What an equation or a mention holds is no formatting.
func TestEquationsAndMentionsAreLiteral(t *testing.T) {
	const expression = `\{a*b*c\} \\ _d_`
	eq := RichText{Type: "equation", PlainText: expression}
	eq.Equation = &struct {
		Expression string `json:"expression"`
	}{expression}
	spans := []RichText{eq, {Type: "mention", PlainText: " *My* page "}, {Type: "mention", PlainText: "https://e.com/a_b"}}
	got := markdown.PlainText(markdown.Parse(richTextMarkdown(spans)))
	if want := "$" + expression + "$ *My* page https://e.com/a_b"; got != want {
		t.Errorf("text %q, want %q", got, want)
	}
}

func TestLinkLabelIsLiteral(t *testing.T) {
	const label = "`&nbsp;` *a* _b_ ~~c~~ a[0] <b> \\ d"
	root := markdown.Parse(richTextMarkdown([]RichText{{PlainText: label, Href: "https://e.com"}}))
	if got := markdown.PlainText(root); got != label {
		t.Errorf("label %q, want %q", got, label)
	}
}

func TestFetchedAttachment(t *testing.T) {
	b := newTestBot(t, Config{})
	att := chat.Attachment{Name: "a.txt", MIMEType: "text/plain", Fetch: func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("data")), nil
	}}
	m := chat.PostableMessage{Body: chat.TextBody("x"), Attachments: []chat.Attachment{att}}
	if _, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID, m); err != nil {
		t.Fatal(err)
	}
	if got := b.api.sentFiles; !slices.Equal(got, []string{"a.txt:text/plain:data"}) {
		t.Errorf("sent files %v", got)
	}
	m.Attachments = []chat.Attachment{{Name: "lost.txt"}}
	if _, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID, m); err == nil {
		t.Error("an attachment with neither data nor a URL was dropped")
	}
	m.Attachments = []chat.Attachment{att, att, att, att}
	if _, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID, m); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("four attachments without a URL: %v", err)
	}
}

func TestStreamLongReply(t *testing.T) {
	first, second := strings.Repeat("a", 1500), strings.Repeat("b", 1500)
	for name, chunks := range map[string][]string{
		"in pieces": {first, "\n\n" + second},
		"at once":   {first + "\n\n" + second},
	} {
		b := newTestBot(t, Config{})
		sent, err := b.adapter.Stream(t.Context(), "notion:"+pageID, textStream(b.clock, chunks...), chat.StreamOptions{})
		if err != nil {
			t.Fatal(err)
		}
		posts := b.api.calls("POST /comments")
		if len(posts) != 2 || posts[0].body["markdown"] != first || posts[1].body["markdown"] != second || posts[1].body["discussion_id"] != newDiscussionID {
			t.Errorf("%s: %d posts", name, len(posts))
		}
		for _, p := range b.api.calls("PATCH /comments/") {
			if p.body["markdown"] != first {
				t.Errorf("%s: edited to %d characters", name, len(p.body["markdown"].(string)))
			}
		}
		if sent.ID != "posted-1" {
			t.Errorf("%s: sent %q", name, sent.ID)
		}
	}
}

func TestStreamEditFailure(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failNext("PATCH /comments/posted-1", http.StatusBadGateway)
	if _, err := b.adapter.Stream(t.Context(), "notion:"+pageID, textStream(b.clock, "one", " two", " three"), chat.StreamOptions{}); err != nil {
		t.Errorf("a failed edit on the way ended the stream: %v", err)
	}
	patches := b.api.calls("PATCH /comments/")
	if last := patches[len(patches)-1].body["markdown"]; last != "one two three" {
		t.Errorf("last edit %q", last)
	}

	b = newTestBot(t, Config{})
	b.api.status["PATCH /comments/posted-1"] = http.StatusBadGateway
	if _, err := b.adapter.Stream(t.Context(), "notion:"+pageID, textStream(b.clock, "one", " two"), chat.StreamOptions{}); err == nil {
		t.Error("a failed last edit is not reported")
	}
}

// Neither a failed start nor a failed last edit may cost the reader the reply.
func TestStreamSurvivesAShortOutage(t *testing.T) {
	for _, tt := range []struct {
		name, route string
		texts       []string
	}{
		{"start", "POST /comments", []string{"one", " two", " three"}},
		{"last edit", "PATCH /comments/posted-1", []string{"one two", " three"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{StreamingEditInterval: time.Hour})
			b.api.failNext(tt.route, http.StatusBadGateway)
			none := ""
			if _, err := b.adapter.Stream(t.Context(), "notion:"+pageID, textStream(b.clock, tt.texts...), chat.StreamOptions{Placeholder: &none}); err != nil {
				t.Fatal(err)
			}
			calls := append(b.api.calls("POST /comments"), b.api.calls("PATCH /comments/")...)
			if last := calls[len(calls)-1].body["markdown"]; last != "one two three" {
				t.Errorf("the page shows %q", last)
			}
		})
	}
}

// The first comment could not be posted, and then the model fails too.
func TestStreamThatFailsAfterAFailedStartShowsWhatArrived(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failNext("POST /comments", http.StatusBadGateway)
	errModel := errors.New("the model failed")
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("one"), nil) && yield(chat.TextChunk(" two"), nil) && yield(chat.StreamChunk{}, errModel)
	}
	sent, err := b.adapter.Stream(t.Context(), "notion:"+pageID, chunks, chat.StreamOptions{})
	if !errors.Is(err, errModel) || sent == nil {
		t.Errorf("returned %+v, %v; want the comment and why the stream ended", sent, err)
	}
	calls := b.api.calls("POST /comments")
	if last := calls[len(calls)-1].body["markdown"]; len(calls) != 2 || last != "one two" {
		t.Errorf("%d attempts to comment, the last with %q", len(calls), last)
	}
}

// The "…" left behind would look like a reply that never comes.
func TestPlaceholderOfAFailedStreamGoesInAShortOutage(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failNext("DELETE /comments/posted-1", http.StatusBadGateway)
	errModel := errors.New("the model failed")
	_, err := b.adapter.Stream(t.Context(), "notion:"+pageID, func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.StreamChunk{Task: &chat.TaskUpdate{ID: "1"}}, nil) && yield(chat.StreamChunk{}, errModel)
	}, chat.StreamOptions{})
	if n := len(b.api.calls("DELETE /comments/")); n != 2 || !errors.Is(err, errModel) {
		t.Errorf("%d attempts to delete the placeholder, error %v", n, err)
	}
}

// Stop can come while Notion answers the first comment.
func TestStreamStoppedDuringItsFirstPostIsOneComment(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cut := &cutcall.Transport{Match: func(r *http.Request) bool { return r.Method == http.MethodPost }, Cut: cancel}
	b := newTestBot(t, Config{HTTPClient: cut.Client()})
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.TextChunk("Hello"), nil) && yield(chat.StreamChunk{}, ctx.Err())
	}
	sent, err := b.adapter.Stream(ctx, "notion:"+pageID, chunks, chat.StreamOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v, want the cancellation", err)
	}
	if n := len(b.api.calls("POST /comments")); n != 1 || sent == nil {
		t.Errorf("%d comments, returned %+v; want one, and that it is returned", n, sent)
	}
}

// A reply without text, such as one of tool calls only, leaves no "…" behind.
func TestBlankStream(t *testing.T) {
	task := chat.StreamChunk{Task: &chat.TaskUpdate{ID: "1", Status: chat.TaskComplete}}
	for name, chunks := range map[string][]chat.StreamChunk{"no chunks": nil, "a task": {task}, "white space": {chat.TextChunk(" "), chat.TextChunk("\n")}} {
		b := newTestBot(t, Config{})
		sent, err := b.adapter.Stream(t.Context(), "notion:"+pageID, func(yield func(chat.StreamChunk, error) bool) {
			for _, c := range chunks {
				if !yield(c, nil) {
					return
				}
			}
		}, chat.StreamOptions{})
		if err != nil || sent == nil || *sent != (chat.SentMessage{ThreadID: "notion:" + pageID}) {
			t.Errorf("%s: sent %+v, error %v", name, sent, err)
		}
		if posts, deletes := len(b.api.calls("POST /comments")), len(b.api.calls("DELETE /comments/")); posts != deletes {
			t.Errorf("%s: %d comments posted, %d deleted", name, posts, deletes)
		}
	}
}

func TestFailedStream(t *testing.T) {
	failed := errors.New("model failed")
	first, second, third := strings.Repeat("a", 1500), strings.Repeat("b", 1500), strings.Repeat("c", 1500)
	tests := []struct {
		name    string
		chunks  []string
		setup   func(*fakeNotion)
		err     error  // of the chunks
		id      string // of the message returned, "" for none
		text    string
		deletes int
	}{
		{name: "before any chunk", err: failed},
		{name: "before any text", chunks: []string{" "}, err: failed, deletes: 1},
		{name: "with text", chunks: []string{"one", " two"}, err: failed, id: "posted-1", text: "one two"},
		{name: "a refused last edit", chunks: []string{"one", " two"}, id: "posted-1", text: "one", setup: func(f *fakeNotion) {
			f.status["PATCH /comments/posted-1"] = http.StatusBadGateway
		}},
		{name: "a refused last comment", chunks: []string{first, "\n\n" + second + "\n\n" + third}, id: "posted-2", text: first + "\n\n" + second, setup: func(f *fakeNotion) {
			f.failPost = 3
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			if tt.setup != nil {
				tt.setup(b.api)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			th, err := b.chat.Thread("notion:" + pageID)
			if err != nil {
				t.Fatal(err)
			}
			sent, err := th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
				textStream(b.clock, tt.chunks...)(yield)
				if tt.err != nil {
					cancel() // as when the turn is aborted
					yield(chat.StreamChunk{}, tt.err)
				}
			}, chat.StreamOptions{})
			if err == nil {
				t.Error("no error")
			}
			id, text := "", ""
			if sent != nil {
				id, text = sent.ID, sent.Text
			}
			if id != tt.id || text != tt.text {
				t.Errorf("message %q %q, want %q %q", id, text, tt.id, tt.text)
			}
			if n := len(b.api.calls("DELETE /comments/")); n != tt.deletes {
				t.Errorf("%d deletions", n)
			}
		})
	}
}

// A turn stopped while the last edit waits must not leave half a reply.
func TestStreamCancelledAtItsEndIsCompleted(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sent, err := b.adapter.Stream(ctx, "notion:"+pageID, func(yield func(chat.StreamChunk, error) bool) {
		if yield(chat.TextChunk("one"), nil) && yield(chat.TextChunk(" two"), nil) {
			cancel()
		}
	}, chat.StreamOptions{})
	if err != nil || sent == nil || sent.Delivered != nil {
		t.Errorf("sent %+v, error %v", sent, err)
	}
	if edits := b.api.calls("PATCH /comments/"); len(edits) != 1 || edits[0].body["markdown"] != "one two" {
		t.Errorf("edits %v", edits)
	}
}

func TestAbortedStreamReturnsWhatWasPosted(t *testing.T) {
	b := newTestBot(t, Config{})
	th, err := b.chat.Thread("notion:" + pageID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sent, err := th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
		if yield(chat.TextChunk("one"), nil) {
			cancel()
			yield(chat.TextChunk(" two"), nil)
		}
	}, chat.StreamOptions{})
	if err == nil || sent == nil || sent.Text != "one" {
		t.Errorf("sent %+v, error %v", sent, err)
	}
}

func TestPartlyPostedMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failPost = 2
	first, second := strings.Repeat("a", 1500), strings.Repeat("b", 1500)
	sent, err := b.adapter.PostMessage(t.Context(), "notion:"+pageID, chat.Markdown(first+"\n\n"+second))
	if err == nil || sent == nil || sent.ID != "posted-1" || sent.Delivered == nil || *sent.Delivered != first {
		t.Errorf("sent %+v, error %v", sent, err)
	}
}

func TestRequest(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.setComment(fixtureComment(nil))
	b.api.failNext("GET /comments/"+commentID, http.StatusTooManyRequests, "0.01")
	var got struct{ ID string }
	if err := b.adapter.Request(t.Context(), http.MethodGet, "/comments/"+commentID, nil, &got); err != nil || got.ID != commentID {
		t.Errorf("Request = %v with comment %q, want %q", err, got.ID, commentID)
	}
	err := b.adapter.Request(t.Context(), http.MethodPost, "/comments", map[string]any{"bad": func() {}}, nil)
	if !errors.As(err, new(*json.UnsupportedTypeError)) {
		t.Errorf("a body that is not JSON: %v", err)
	}
}

func TestLongRateLimitIsReturned(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failNext("GET /comments", http.StatusTooManyRequests, "3600")
	_, err := b.adapter.FetchMessages(t.Context(), "notion:"+pageID, chat.FetchOptions{Direction: chat.Forward})
	var rl *chat.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != time.Hour {
		t.Errorf("error %v", err)
	}
}

func TestLongErrorBodyIsCut(t *testing.T) {
	err := apiError(http.MethodGet, "/x", http.StatusBadGateway, []byte(strings.Repeat("<p>é", 10_000)))
	if len(err.Error()) > 2000 || !strings.HasPrefix(err.Message, "<p>é") {
		t.Errorf("error of %d bytes", len(err.Error()))
	}
}

func TestSlowRequestBudget(t *testing.T) {
	b := newTestBot(t, Config{RequestsPerSecond: 0.5})
	b.clock.slept = nil
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	b.adapter.sleep = func(_ context.Context, d time.Duration) error {
		_ = b.clock.Sleep(ctx, d)
		return ctx.Err()
	}
	for range 2 {
		if err := b.adapter.limiter.wait(ctx); err != nil {
			t.Fatalf("a budget under one request a second never allows one: %v", err)
		}
	}
	var total time.Duration
	for _, d := range b.clock.slept {
		total += d
	}
	if total < 2*time.Second || total > 5*time.Second {
		t.Errorf("waited %v", total)
	}
}

// Fixtures, the fake API and helpers.

const (
	pageID            = "11111111-1111-4111-8111-111111111111"
	discussionID      = "22222222-2222-4222-8222-222222222222"
	commentID         = "33333333-3333-4333-8333-333333333333"
	botID             = "44444444-4444-4444-8444-444444444444"
	personID          = "55555555-5555-4555-8555-555555555555"
	blockID           = "66666666-6666-4666-8666-666666666666"
	parentBlockID     = "77777777-7777-4777-8777-777777777777"
	otherPageID       = "88888888-8888-4888-8888-888888888888"
	otherDiscussionID = "99999999-9999-4999-8999-999999999999"
	newDiscussionID   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	otherBlockID      = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	missingID         = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	verification      = "secret_verification"
)

func id(n int) string { return fmt.Sprintf("dddddddd-dddd-4ddd-8ddd-%012d", n) }

func fixtureComment(override map[string]any) map[string]any {
	c := map[string]any{
		"object": "comment", "id": commentID,
		"parent":        map[string]any{"type": "page_id", "page_id": pageID},
		"discussion_id": discussionID,
		"created_time":  "2026-01-01T00:00:00.000Z", "last_edited_time": "2026-01-01T00:00:00.000Z",
		"created_by": map[string]any{"object": "user", "id": personID, "name": "Pat", "type": "person"},
		"rich_text":  richText("Hello", "", false),
	}
	maps.Copy(c, override)
	return c
}

func richText(plain, bold string, withBold bool) []any {
	ann := map[string]any{"bold": false, "italic": false, "strikethrough": false, "underline": false, "code": false, "color": "default"}
	spans := []any{map[string]any{"type": "text", "plain_text": plain, "annotations": ann, "text": map[string]any{"content": plain}}}
	if withBold {
		b := maps.Clone(ann)
		b["bold"] = true
		spans = append(spans, map[string]any{"type": "text", "plain_text": bold, "annotations": b, "text": map[string]any{"content": bold}})
	}
	return spans
}

func blockOn(kind, parent string) map[string]any {
	key := "page_id"
	if kind == "block_id" {
		key = "block_id"
	}
	return map[string]any{"type": "paragraph", "parent": map[string]any{"type": kind, key: parent}}
}

func commentEvent(eventID string, change func(map[string]any)) map[string]any {
	e := map[string]any{
		"id": eventID, "type": "comment.created", "timestamp": "2026-01-01T00:00:00.000Z",
		"workspace_id": "ws-1", "subscription_id": "sub-1", "integration_id": "int-1",
		"entity":  map[string]any{"id": commentID, "type": "comment"},
		"authors": []any{map[string]any{"id": personID, "type": "person"}},
		"data":    map[string]any{"page_id": pageID, "parent": map[string]any{"id": pageID, "type": "page"}},
	}
	if change != nil {
		change(e)
	}
	return e
}

// commentEventFor returns a comment.created event for comment id.
func commentEventFor(eventID, id string) map[string]any {
	return commentEvent(eventID, func(e map[string]any) { e["entity"] = map[string]any{"id": id, "type": "comment"} })
}

type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeNotion
	clock   *fakeClock
}

// newTestBot returns a Chat with a Notion adapter on a fake API and a fake
// clock. Token and VerificationToken "-" are cleared.
func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	api := newFakeNotion(t)
	switch cfg.Token {
	case "-":
		cfg.Token = ""
	case "":
		cfg.Token = "secret_token"
	}
	switch cfg.VerificationToken {
	case "-":
		cfg.VerificationToken = ""
	case "":
		cfg.VerificationToken = verification
	}
	if cfg.RequestsPerSecond == 0 {
		cfg.RequestsPerSecond = 1e6
	}
	cfg.UserName = "test-bot"
	cfg.APIURL = api.srv.URL + "/v1"
	a := New(cfg)
	clock := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	a.now, a.sleep = clock.Now, clock.Sleep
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
	api.reset()
	return &testBot{t: t, chat: c, adapter: a, api: api, clock: clock}
}

// newHost returns a Host for calling Initialize outside a Chat. Only the
// methods Initialize uses are implemented.
func newHost(*testing.T) chat.Host {
	return stubHost{state: memory.New()}
}

type stubHost struct {
	chat.Host
	state chat.StateStore
}

func (h stubHost) State() chat.StateStore { return h.state }
func (stubHost) Logger() *slog.Logger     { return slog.New(slog.DiscardHandler) }

func (b *testBot) onMessages() *[]*chat.Message {
	var got []*chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = append(got, m)
		return nil
	})
	return &got
}

func (b *testBot) deliver(payload any) {
	b.t.Helper()
	body := mustJSON(b.t, payload)
	if w := b.serve(body, sign(body, verification)); w.Code != http.StatusOK {
		b.t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

func (b *testBot) serve(body []byte, sig string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/notion", strings.NewReader(string(body)))
	if sig != "" {
		r.Header.Set("X-Notion-Signature", sig)
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("notion").ServeHTTP(w, r)
	return w
}

func sign(body []byte, key string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// textStream streams texts, with time for an edit between them.
func textStream(clock *fakeClock, texts ...string) func(func(chat.StreamChunk, error) bool) {
	return func(yield func(chat.StreamChunk, error) bool) {
		for _, text := range texts {
			if !yield(chat.TextChunk(text), nil) {
				return
			}
			clock.advance(2 * time.Second)
		}
	}
}

// ctxStore is a StateStore that, like a networked one, fails once the
// context is done.
type ctxStore struct{ chat.StateStore }

func (s ctxStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.StateStore.Delete(ctx, key)
}

func msgIDs(ms []*chat.Message) []string {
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

// fakeClock is a clock that sleeping advances.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	slept []time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.slept = append(c.slept, d)
	c.now = c.now.Add(d)
	return nil
}

// advance moves the clock on, and returns true to chain in a stream.
func (c *fakeClock) advance(d time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return true
}

// fakeNotion is a fake Notion REST API.
type fakeNotion struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	log      []apiCall
	status   map[string]int // "METHOD /path" -> status for every call
	failures map[string][]failure
	comments map[string]map[string]any
	blocks   map[string]any
	listing  [][]any // pages of GET /comments
	// blockListing is GET /comments for a block, by block ID.
	blockListing map[string][]any
	uploads      map[string]int
	uploaded     map[string]bool // file uploads that can be attached
	sentFiles    []string
	postN        int
	// failPost is the number of the POST /comments to refuse, from 1.
	failPost int
	uploadN  int
}

type apiCall struct {
	route   string // "METHOD /path" without /v1 or query
	query   string
	body    map[string]any
	auth    string
	version string
}

type failure struct {
	status     int
	retryAfter string
}

func newFakeNotion(t *testing.T) *fakeNotion {
	f := &fakeNotion{t: t, status: map[string]int{}, failures: map[string][]failure{}, comments: map[string]map[string]any{}, blocks: map[string]any{}, blockListing: map[string][]any{}, uploads: map[string]int{}, uploaded: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// reset forgets the calls made so far, such as Initialize's.
func (f *fakeNotion) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = nil
}

func (f *fakeNotion) setComment(c map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments[c["id"].(string)] = c
}

func (f *fakeNotion) failNext(route string, status int, retryAfter ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fl := failure{status: status}
	if len(retryAfter) > 0 {
		fl.retryAfter = retryAfter[0]
	}
	f.failures[route] = append(f.failures[route], fl)
}

func (f *fakeNotion) requests() []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

// calls returns the requests whose route matches prefix. A route with a query
// string matches as route+"?". A prefix ending in "/" or "?" matches every
// route that starts with it; any other prefix must match the route exactly.
func (f *fakeNotion) calls(prefix string) []apiCall {
	var out []apiCall
	for _, c := range f.requests() {
		route := c.route
		if c.query != "" {
			route += "?"
		}
		open := strings.HasSuffix(prefix, "/") || strings.HasSuffix(prefix, "?")
		if route == prefix || open && strings.HasPrefix(route, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeNotion) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/v1")
	route := r.Method + " " + path
	call := apiCall{route: route, query: r.URL.RawQuery, auth: r.Header.Get("Authorization"), version: r.Header.Get("Notion-Version")}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &call.body)
	}
	f.log = append(f.log, call)
	if call.auth == "" || call.version != Version || call.auth == "Bearer " {
		f.t.Errorf("%s: authorization %q, version %q", route, call.auth, call.version)
	}
	if size := r.URL.Query().Get("page_size"); size != "" {
		if n, err := strconv.Atoi(size); err != nil || n < 1 || n > 100 {
			f.t.Errorf("%s: page size %s", route, size)
		}
	}
	if fl := f.failures[route]; len(fl) > 0 {
		f.failures[route] = fl[1:]
		if fl[0].retryAfter != "" {
			w.Header().Set("Retry-After", fl[0].retryAfter)
		}
		http.Error(w, `{"object":"error","code":"failure","message":"injected"}`, fl[0].status)
		return
	}
	if s, ok := f.status[route]; ok {
		http.Error(w, `{"object":"error","code":"unauthorized","message":"no"}`, s)
		return
	}
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	notFound := func() {
		http.Error(w, `{"object":"error","status":404,"code":"object_not_found","message":"Could not find"}`, http.StatusNotFound)
	}
	rest := func(prefix string) (string, bool) { return strings.CutPrefix(path, prefix) }
	switch {
	case route == "GET /users/me":
		reply(map[string]any{"object": "user", "id": botID, "type": "bot", "name": "Test Bot", "bot": map[string]any{"workspace_id": "ws-1"}})
	case route == "GET /comments" && f.blockListing[r.URL.Query().Get("block_id")] != nil:
		reply(map[string]any{"object": "list", "results": f.blockListing[r.URL.Query().Get("block_id")], "has_more": false, "next_cursor": nil})
	case route == "GET /comments":
		cursor := r.URL.Query().Get("start_cursor")
		n := 0
		if cursor != "" {
			fmt.Sscanf(cursor, "cursor-%d", &n)
		}
		resp := map[string]any{"object": "list", "results": []any{}, "has_more": false, "next_cursor": nil}
		if n < len(f.listing) {
			resp["results"] = f.listing[n]
			if size := r.URL.Query().Get("page_size"); size == "1" {
				resp["results"] = f.listing[n][:1]
			}
			if n+1 < len(f.listing) || r.URL.Query().Get("page_size") == "1" {
				resp["has_more"], resp["next_cursor"] = true, fmt.Sprintf("cursor-%d", n+1)
			}
		}
		reply(resp)
	case route == "POST /comments" && f.postN+1 == f.failPost:
		http.Error(w, `{"object":"error","code":"failure","message":"injected"}`, http.StatusBadGateway)
	case route == "POST /comments":
		f.checkPost(call.body)
		f.postN++
		disc := newDiscussionID
		if d, ok := call.body["discussion_id"].(string); ok {
			disc = d
		}
		parent := map[string]any{"type": "page_id", "page_id": pageID}
		if p, ok := call.body["parent"].(map[string]any); ok && p["block_id"] != nil {
			parent = map[string]any{"type": "block_id", "block_id": p["block_id"]}
		}
		reply(fixtureComment(map[string]any{"id": fmt.Sprintf("posted-%d", f.postN), "discussion_id": disc, "parent": parent,
			"created_by": map[string]any{"object": "user", "id": botID}, "rich_text": richText(fmt.Sprint(call.body["markdown"]), "", false)}))
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/comments/"):
		c, ok := f.comments[strings.TrimPrefix(path, "/comments/")]
		if !ok {
			notFound()
			return
		}
		reply(c)
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/comments/"):
		reply(fixtureComment(map[string]any{"id": strings.TrimPrefix(path, "/comments/"), "rich_text": richText(fmt.Sprint(call.body["markdown"]), "", false)}))
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/comments/"):
		reply(map[string]any{"object": "comment"})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/blocks/"):
		id, _ := rest("/blocks/")
		b, ok := f.blocks[id]
		if !ok {
			notFound()
			return
		}
		reply(b)
	case route == "POST /file_uploads":
		if name, _ := call.body["filename"].(string); name == "" || call.body["content_type"] == nil && !strings.Contains(name, ".") {
			f.t.Errorf("a file upload Notion cannot tell the type of: %v", call.body)
		}
		f.uploadN++
		upID := fmt.Sprintf("upload-%d", f.uploadN)
		status := "pending"
		switch call.body["external_url"] {
		case "https://example.com/ok.png":
			f.uploads[upID] = 1 // uploaded on the first poll
		case "https://example.com/slow.png":
			f.uploads[upID] = 99
		case "https://example.com/bad.png":
			status = "failed"
		}
		reply(map[string]any{"object": "file_upload", "id": upID, "status": status})
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/send"):
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(r.Body, params["boundary"])
		part, err := mr.NextPart()
		if err != nil {
			f.t.Errorf("multipart: %v", err)
			return
		}
		data, _ := io.ReadAll(part)
		f.sentFiles = append(f.sentFiles, part.FileName()+":"+part.Header.Get("Content-Type")+":"+string(data))
		f.uploaded[strings.TrimSuffix(strings.TrimPrefix(path, "/file_uploads/"), "/send")] = true
		reply(map[string]any{"object": "file_upload", "status": "uploaded"})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/file_uploads/"):
		upID, _ := rest("/file_uploads/")
		f.uploads[upID]--
		status := "pending"
		if f.uploads[upID] <= 0 {
			status = "uploaded"
			f.uploaded[upID] = true
		}
		reply(map[string]any{"object": "file_upload", "id": upID, "status": status})
	default:
		f.t.Errorf("unexpected request %s", route)
		notFound()
	}
}

// checkPost fails the test for a comment Notion would refuse.
func (f *fakeNotion) checkPost(body map[string]any) {
	parent, _ := body["parent"].(map[string]any)
	if (len(parent) == 1) == (body["discussion_id"] != nil) {
		f.t.Errorf("a comment needs a parent or a discussion: %v", body)
	}
	md, _ := body["markdown"].(string)
	atts, _ := body["attachments"].([]any)
	if md == "" && len(atts) == 0 || len(md) > 4*maxCommentLength || len(atts) > maxAttachments {
		f.t.Errorf("a comment of %d bytes with %d attachments", len(md), len(atts))
	}
	for _, att := range atts {
		if id, _ := att.(map[string]any)["file_upload_id"].(string); !f.uploaded[id] {
			f.t.Errorf("file upload %q is attached before it is uploaded", id)
		}
	}
}
