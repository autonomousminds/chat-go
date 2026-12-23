package x

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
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
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/cutcall"
	"github.com/autonomousminds/chat-go/internal/secret"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDs(t *testing.T) {
	for _, tt := range []struct {
		id   string
		want ThreadID
	}{
		{"x:post:500", ThreadID{KindPost, "500"}},
		{"x:dm:111", ThreadID{KindDM, "111"}},
		{"x:dm:a:b", ThreadID{KindDM, "a:b"}},
	} {
		got, err := DecodeThreadID(tt.id)
		if err != nil || got != tt.want || got.String() != tt.id {
			t.Errorf("DecodeThreadID(%q) = %+v, %v", tt.id, got, err)
		}
	}
	for _, bad := range []string{"", "x:", "x:post", "x:post:", "x:group:1", "slack:post:1"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) = %v", bad, err)
		}
	}
	a := New(Config{})
	if ch, _ := a.ChannelID("x:post:500"); ch != PublicChannel {
		t.Errorf("post channel %q", ch)
	}
	if ch, _ := a.ChannelID("x:dm:111"); ch != "x:dm:111" {
		t.Errorf("DM channel %q", ch)
	}
	if !a.IsDM("x:dm:111") || a.IsDM("x:post:500") {
		t.Error("IsDM")
	}
	if id, err := a.OpenDM(t.Context(), "111"); id != "x:dm:111" || err != nil {
		t.Errorf("OpenDM = %q, %v", id, err)
	}
}

func TestRenderMarkdown(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"emphasis", "**bold** and *italic*", "bold and italic"},
		{"heading", "# Title", "Title"},
		{"bullets", "- one\n- two", "• one\n• two"},
		{"numbers", "1. one\n2. two", "1. one\n2. two"},
		{"code", "```ts\nconst a = 1;\n```", "const a = 1;"},
		{"code edges", "a\n\n```\n\n  x\n\ny\n\n```\n\nb", "a\n\n  x\n\ny\n\nb"},
		{"blank code edges", "a\n\n```\n  \nx\n  \n```\n\nb", "a\n\nx\n\nb"},
		{"empty code", "a\n\n```\n```\n\nb", "a\n\nb"},
		{"empty quote", "Before\n\n>\n\nAfter", "Before\n\nAfter"},
		{"blank block", "Before\n\n&#32;\n\nAfter", "Before\n\nAfter"},
		{"table", "| a | b |\n| - | - |\n| 1 | 2 |", "a | b\n--|--\n1 | 2"},
		{"quoted break", "> a\n>\n> ---\n>\n> b", "a\n\n---\n\nb"},
		{"quote paragraphs", "> First.\n>\n> Second.", "First.\n\nSecond."},
		{"quoted list", "> Intro:\n>\n> - one\n> - two", "Intro:\n\n• one\n• two"},
		{"quote between", "Before\n\n> a\n>\n> b\n\nAfter", "Before\n\na\n\nb\n\nAfter"},
		{"nested quotes", "> Outer.\n>\n> > Inner one.\n> >\n> > Inner two.\n>\n> After.", "Outer.\n\nInner one.\n\nInner two.\n\nAfter."},
		{"quoted code", "> Code:\n>\n> ```\n> a\n> b\n> ```", "Code:\n\na\nb"},
		{"quote line breaks", "> one\n> two", "one\ntwo"},
		{"quoted image", "> ![chart](https://chat-sdk.dev/a.png)\n>\n> text", "chart (https://chat-sdk.dev/a.png)\n\ntext"},
		{"quote in item", "- item\n\n  > q1\n  >\n  > q2\n- next", "• item\n\n  q1\n\n  q2\n• next"},
		{"item opening quote", "1. > q1\n   >\n   > q2\n2. next", "1. q1\n\n   q2\n2. next"},
		{"quoted list and code in item", "- item\n\n  > Steps:\n  >\n  > - a\n  >   - b\n  >\n  > ```\n  > x\n  >\n  > y\n  > ```\n- next",
			"• item\n\n  Steps:\n\n  • a\n    • b\n\n  x\n\n  y\n• next"},
		{"nested item quotes", "- outer\n  - inner\n\n    > q1\n    >\n    > q2", "• outer\n  • inner\n\n    q1\n\n    q2"},
		{"code in item", "- item\n\n  ```\n  a\n\n  b\n  ```\n- next", "• item\n\n  a\n\n  b\n• next"},
		{"table in item", "- item\n\n  | a | b |\n  | - | - |\n  | 1 | 2 |\n- next", "• item\n\n  a | b\n  --|--\n  1 | 2\n• next"},
		{"blank code line in item", "- item\n\n  ```\n\n  x\n  ```\n- next", "• item\n\n  x\n• next"},
		{"item starting with code", "- ```\n\n  x\n  ```\n- next", "• x\n• next"},
		{"breaks in item", "- one\\\n  two\n- next", "• one\n  two\n• next"},
		{"soft breaks in item", "- one\n  two\n- next", "• one\n  two\n• next"},
		{"link", "see [the docs](https://x.dev/guide)", "see the docs (https://x.dev/guide)"},
		{"bare link", "<https://x.dev>", "https://x.dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RenderMarkdown(parseMD(tt.in)); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseText(t *testing.T) {
	link := "https://chat-sdk.dev"
	tests := []struct{ in, want string }{
		{"first block\n\nsecond block", `[P[T"first block"] P[T"second block"]]`},
		{"#launch day", `[P[T"#launch day"]]`},
		{"2 * 3 * 4", `[P[T"2 * 3 * 4"]]`},
		{"line one\nline two", `[P[T"line one\nline two"]]`},
		{"see (" + link + ")\n\n<" + link + ">", `[P[T"see (" L"https://chat-sdk.dev" T")"] P[T"<" L"https://chat-sdk.dev" T">"]]`},
	}
	for _, tt := range tests {
		if got := tree(ParseText(tt.in)); got != tt.want {
			t.Errorf("ParseText(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
	long := strings.Repeat("_", 20000) + " " + link
	if got := tree(ParseText(long)); !strings.HasSuffix(got, `L"https://chat-sdk.dev"]]`) {
		t.Errorf("long text lost its link: …%s", got[len(got)-40:])
	}
}

func TestCardText(t *testing.T) {
	tests := []struct {
		name string
		card *card.Card
		want string
	}{
		{"text", &card.Card{Title: "Title", Subtitle: "Subtitle", Children: []card.Child{card.Text{Content: "Body text"}}}, "Title\nSubtitle\nBody text"},
		{"fields", &card.Card{Children: []card.Child{card.Fields{{Label: "Status", Value: "Open"}, {Label: "Priority", Value: "High"}}}}, "Status: Open\nPriority: High"},
		{"buttons", &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "approve", Label: "Approve"}, card.LinkButton{Label: "View docs", URL: "https://chat-sdk.dev"}}}}, "View docs: https://chat-sdk.dev"},
		{"callback buttons only", &card.Card{Title: "Deploy", Children: []card.Child{card.Actions{card.Button{ID: "approve", Label: "Approve"}}}}, "Deploy"},
		{"divider link image", &card.Card{Children: []card.Child{card.Divider{}, card.Link{Label: "Docs", URL: "https://chat-sdk.dev"}, card.Image{Alt: "logo", URL: "https://example.com/logo.png"}}},
			"---\nDocs: https://chat-sdk.dev\nhttps://example.com/logo.png"},
		{"section", &card.Card{Children: []card.Child{card.Section{card.Text{Content: "Inner"}, card.Link{Label: "K", URL: "https://example.com"}}}}, "Inner\nK: https://example.com"},
		{"table", &card.Card{Children: []card.Child{card.Table{Headers: []string{"Name", "Count"}, Rows: [][]string{{"a", "1"}}}}}, "Name | Count\n-----|------\na    | 1"},
	}
	for _, tt := range tests {
		if got := CardText(tt.card); got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestTablesAreDrawnAroundTheirEmoji(t *testing.T) {
	const table = "| A | B |\n|---|---|\n| {{emoji:thumbs_up}} | 1 |"
	for _, m := range []chat.PostableMessage{
		chat.Markdown(table),
		chat.FromAST(markdown.Parse(table)),
		chat.CardMessage(&card.Card{Children: []card.Child{
			card.Table{Headers: []string{"A", "B"}, Rows: [][]string{{"{{emoji:thumbs_up}}", "1"}}},
		}}),
	} {
		got, err := New(Config{}).render(m)
		if want := "A | B\n--|--\n👍 | 1"; err != nil || got != want {
			t.Errorf("table = %q, %v, want %q", got, err, want)
		}
	}
}

func TestCRC(t *testing.T) {
	b := newTestBot(t, Config{})
	get := func(query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		b.chat.Webhook("x").ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/webhook"+query, nil))
		return w
	}
	token := "abcdefghijklmnop"
	w := get("?crc_token=" + token)
	var answer struct {
		ResponseToken string `json:"response_token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); w.Code != http.StatusOK || err != nil {
		t.Fatalf("CRC: %d %s", w.Code, w.Body)
	}
	if answer.ResponseToken != sign(token) {
		t.Errorf("response_token %q", answer.ResponseToken)
	}
	if w := get(""); w.Code != http.StatusBadRequest {
		t.Errorf("no token: %d", w.Code)
	}
	forged := `{"data":{"event_type":"dm.received"}}`
	if w := get("?crc_token=" + url.QueryEscape(forged)); w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "response_token") {
		t.Errorf("webhook-shaped token: %d %s", w.Code, w.Body)
	}
	// The answer signs the token alone, which is never event JSON.
	if w := b.serve(token, answer.ResponseToken); w.Code != http.StatusBadRequest {
		t.Errorf("replayed CRC answer: %d", w.Code)
	}
}

func TestWebhooksAreChecked(t *testing.T) {
	b := newTestBot(t, Config{})
	body := mentionEvent("501", "@testbot hi")
	for _, tt := range []struct {
		name, signature string
		want            int
	}{
		{"no signature", "", http.StatusUnauthorized},
		{"wrong signature", "sha256=" + base64.StdEncoding.EncodeToString([]byte("nope")), http.StatusUnauthorized},
		{"not base64", "sha256=%%%", http.StatusUnauthorized},
		{"valid", sign(body), http.StatusOK},
	} {
		if w := b.serve(body, tt.signature); w.Code != tt.want {
			t.Errorf("%s: %d, want %d", tt.name, w.Code, tt.want)
		}
	}
	if w := b.serve("{", sign("{")); w.Code != http.StatusBadRequest {
		t.Errorf("bad JSON: %d", w.Code)
	}
	b.mustServe(`{"data":{"event_type":"profile.update.bio","payload":{}}}`)
}

func TestMentionsGetChainedReplies(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		if _, err := th.Post(ctx, chat.Markdown("**one** {{emoji:wave}}")); err != nil {
			return err
		}
		_, err := th.Post(ctx, chat.Text("two"))
		return err
	})
	b.mustServe(mentionEvent("501", "@testbot what time is it"))
	if got == nil {
		t.Fatal("handler did not run")
	}
	if got.ID != "501" || got.ThreadID != "x:post:500" || !got.IsMention || got.Author.UserName != "alt_account" || got.Author.FullName != "Alt Account" || got.Author.IsMe {
		t.Errorf("message %+v", got)
	}
	if !got.Metadata.DateSent.Equal(time.Date(2026, 7, 7, 13, 17, 1, 0, time.UTC)) {
		t.Errorf("sent %v", got.Metadata.DateSent)
	}
	posts := b.api.callsTo("POST /2/tweets")
	if len(posts) != 2 {
		t.Fatalf("%d posts", len(posts))
	}
	if want := `{"reply":{"in_reply_to_tweet_id":"501"},"text":"one 👋"}`; posts[0].body() != want || posts[0].Auth != "Bearer user-token" {
		t.Errorf("first reply %s (%s), want %s", posts[0].body(), posts[0].Auth, want)
	}
	if want := `{"reply":{"in_reply_to_tweet_id":"post-1"},"text":"two"}`; posts[1].body() != want {
		t.Errorf("second reply %s, want %s", posts[1].body(), want)
	}
	page, err := b.adapter.FetchMessages(t.Context(), "x:post:500", chat.FetchOptions{})
	if err != nil || len(page.Messages) != 3 {
		t.Fatalf("history %v, %v", page, err)
	}
	if m := page.Messages[2]; m.ID != "post-2" || !m.Author.IsMe || m.Author.UserName != "testbot" || m.Text != "two" {
		t.Errorf("own reply %+v", m)
	}
}

func TestRepliesWithoutAMentionAnswerTheConversation(t *testing.T) {
	b := newTestBot(t, Config{})
	if _, err := b.adapter.PostMessage(t.Context(), "x:post:500", chat.Text("hi")); err != nil {
		t.Fatal(err)
	}
	if got := b.api.callsTo("POST /2/tweets")[0].body(); got != `{"reply":{"in_reply_to_tweet_id":"500"},"text":"hi"}` {
		t.Errorf("sent %s", got)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "x:post:500", chat.Text("  ")); !errors.Is(err, ErrEmptyMessage) {
		t.Errorf("empty message: %v", err)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "x:post:500", chat.PostableMessage{Body: chat.NativeBody{Message: map[string]any{}}}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("native message: %v", err)
	}
}

func TestReplyTargetsAreBounded(t *testing.T) {
	r := newRecent(3)
	for _, k := range []string{"a", "b", "c"} {
		r.set(k, k+"1")
	}
	r.set("a", "a2") // a is now the most recent
	r.set("d", "d1")
	if _, ok := r.get("b"); ok {
		t.Error("the least recently set entry was kept")
	}
	if v, ok := r.get("a"); !ok || v != "a2" {
		t.Errorf("a = %q, %v", v, ok)
	}
	r.deleteIf("a", "a1")
	if _, ok := r.get("a"); !ok {
		t.Error("deleteIf removed a different value")
	}
	r.deleteIf("a", "a2")
	if _, ok := r.get("a"); ok {
		t.Error("deleteIf kept the value")
	}
}

func TestDirectMessages(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []*chat.Message
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = append(got, m)
		_, err := th.Post(ctx, chat.Text("hello!"))
		return err
	})
	b.mustServe(dmEvent("dm.received", dm{"1900000000000000003", "111", "999", "hey from your alt"}))
	if len(got) != 1 {
		t.Fatalf("%d messages", len(got))
	}
	m := got[0]
	if m.ThreadID != "x:dm:111" || m.ID != "1900000000000000003" || m.Text != "hey from your alt" || m.Author.UserName != "alt_account" || m.Author.IsMe {
		t.Errorf("message %+v", m)
	}
	if !m.Metadata.DateSent.Equal(time.UnixMilli(1783430823813)) {
		t.Errorf("sent %v", m.Metadata.DateSent)
	}
	sends := b.api.callsTo("POST /2/dm_conversations/with/111/messages")
	if len(sends) != 1 || sends[0].body() != `{"text":"hello!"}` {
		t.Fatalf("sends %+v", sends)
	}

	// The echo of that reply, and a DM the account sent elsewhere, are the
	// bot's own and reach no handler.
	b.mustServe(dmEvent("dm.sent", dm{"dm-1", "999", "111", "hello!"}))
	b.mustServe(dmEvent("dm.sent", dm{"9500", "999", "111", "cold-start echo"}))
	if len(got) != 1 {
		t.Errorf("own DMs reached the handler: %d", len(got))
	}
	cached, _ := b.adapter.FetchMessage(t.Context(), "x:dm:111", "9500")
	if cached == nil || !cached.Author.IsMe || cached.ThreadID != "x:dm:111" {
		t.Errorf("echo %+v", cached)
	}

	b.mustServe(dmEvent("dm.received", dm{"9101", "111", "999", "first of batch"}, dm{"9102", "222", "999", "second of batch"}))
	if len(got) != 3 || got[1].ThreadID != "x:dm:111" || got[2].ThreadID != "x:dm:222" || got[2].Author.UserName != "grace" || got[2].Text != "second of batch" {
		t.Errorf("batch %+v %+v", got[1], got[2])
	}
}

func TestMedia(t *testing.T) {
	b := newTestBot(t, Config{})
	png := []byte("\x89PNG fake image")
	_, err := b.adapter.PostMessage(t.Context(), "x:post:500", chat.PostableMessage{
		Body:  chat.TextBody("chart"),
		Files: []chat.FileUpload{{Filename: "chart.png", Data: png}},
	})
	if err != nil {
		t.Fatal(err)
	}
	inits := b.api.callsTo("POST /2/media/upload/initialize")
	if len(inits) != 1 || inits[0].body() != `{"media_category":"tweet_image","media_type":"image/png","total_bytes":15}` {
		t.Fatalf("initialize %+v", inits)
	}
	appends := b.api.callsTo("POST /2/media/upload/media-1/append")
	if len(appends) != 1 || appends[0].Form["segment_index"] != "0" || appends[0].Form["media"] != string(png) || appends[0].FileType != "image/png" {
		t.Fatalf("append %+v", appends)
	}
	if len(b.api.callsTo("POST /2/media/upload/media-1/finalize")) != 1 {
		t.Fatal("not finalized")
	}
	if got := b.api.callsTo("POST /2/tweets")[0].body(); got != `{"media":{"media_ids":["media-1"]},"reply":{"in_reply_to_tweet_id":"500"},"text":"chart"}` {
		t.Errorf("post %s", got)
	}

	// A DM takes media alone, fetched from an attachment, as a DM image.
	_, err = b.adapter.PostMessage(t.Context(), "x:dm:111", chat.PostableMessage{Attachments: []chat.Attachment{{
		Name: "photo.jpg",
		Fetch: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("jpeg bytes")), nil
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := b.api.callsTo("POST /2/media/upload/initialize")[1].body(); got != `{"media_category":"dm_image","media_type":"image/jpeg","total_bytes":10}` {
		t.Errorf("DM initialize %s", got)
	}
	if got := b.api.callsTo("POST /2/dm_conversations/with/111/messages")[0].body(); got != `{"attachments":[{"media_id":"media-1"}]}` {
		t.Errorf("DM %s", got)
	}

	file := chat.FileUpload{Filename: "a.png", Data: png}
	for _, tt := range []struct {
		name string
		m    chat.PostableMessage
		want error
	}{
		{"five files", chat.PostableMessage{Files: []chat.FileUpload{file, file, file, file, file}}, ErrTooManyMedia},
		{"gif", chat.PostableMessage{Files: []chat.FileUpload{{Filename: "a.gif", Data: png}}}, ErrUnsupportedMedia},
		{"no type", chat.PostableMessage{Files: []chat.FileUpload{{Filename: "data", Data: png}}}, ErrUnsupportedMedia},
		{"too large", chat.PostableMessage{Files: []chat.FileUpload{{Filename: "a.png", Data: make([]byte, MaxImageSize+1)}}}, ErrMediaTooLarge},
		{"URL only", chat.PostableMessage{Attachments: []chat.Attachment{{URL: "https://example.com/a.png"}}}, ErrNoMediaSource},
	} {
		if _, err := b.adapter.PostMessage(t.Context(), "x:post:500", tt.m); !errors.Is(err, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, err, tt.want)
		}
	}
	if n := len(b.api.callsTo("POST /2/media/upload/initialize")); n != 2 {
		t.Errorf("a refused message uploaded media: %d uploads", n)
	}
}

func TestChannelPostsEditsAndDeletes(t *testing.T) {
	b := newTestBot(t, Config{})
	sent, err := b.adapter.PostChannelMessage(t.Context(), PublicChannel, chat.Text("launch day"))
	if err != nil || sent.ID != "post-1" || sent.ThreadID != "x:post:post-1" {
		t.Fatalf("PostChannelMessage = %+v, %v", sent, err)
	}
	if got := b.api.callsTo("POST /2/tweets")[0].body(); got != `{"text":"launch day"}` {
		t.Errorf("post %s", got)
	}
	if _, err := b.adapter.PostChannelMessage(t.Context(), "x:other", chat.Text("x")); !errors.Is(err, ErrNotPublicChannel) {
		t.Errorf("other channel: %v", err)
	}

	edited, err := b.adapter.EditMessage(t.Context(), "x:post:500", "601", chat.Markdown("*fixed*"))
	if err != nil || edited.ID != "post-2" {
		t.Fatalf("EditMessage = %+v, %v", edited, err)
	}
	if got := b.api.callsTo("POST /2/tweets")[1].body(); got != `{"edit_options":{"previous_post_id":"601"},"text":"fixed"}` {
		t.Errorf("edit %s", got)
	}
	withFile := chat.Text("x")
	withFile.Files = []chat.FileUpload{{Filename: "a.png", Data: []byte("png")}}
	if _, err := b.adapter.EditMessage(t.Context(), "x:post:500", "601", withFile); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("edit with a file: %v", err)
	}
	if _, err := b.adapter.EditMessage(t.Context(), "x:dm:111", "1", chat.Text("x")); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("DM edit: %v", err)
	}

	reply, _ := b.adapter.PostMessage(t.Context(), "x:post:500", chat.Text("oops"))
	if err := b.adapter.DeleteMessage(t.Context(), "x:post:500", reply.ID); err != nil {
		t.Fatal(err)
	}
	if m, _ := b.adapter.FetchMessage(t.Context(), "x:post:500", reply.ID); m != nil {
		t.Error("a deleted reply is still remembered")
	}
	_, _ = b.adapter.PostMessage(t.Context(), "x:post:500", chat.Text("again"))
	if got := b.api.callsTo("POST /2/tweets")[3].body(); !strings.Contains(got, `"in_reply_to_tweet_id":"`+edited.ID+`"`) {
		t.Errorf("reply after delete %s", got)
	}
	if err := b.adapter.DeleteMessage(t.Context(), "x:dm:111", "dm-9"); err != nil || len(b.api.callsTo("DELETE /2/dm_events/dm-9")) != 1 {
		t.Errorf("DM delete: %v", err)
	}
}

func TestAChannelPostIsInItsThreadAfterARestart(t *testing.T) {
	b := newTestBot(t, Config{})
	th, err := b.chat.Thread("x:post:post-1")
	if err != nil {
		t.Fatal(err)
	}
	expect := func(want ...string) {
		t.Helper()
		b.adapter.cache = newMessageCache(defaultCachePerThread, defaultCacheWeight) // as after a restart
		var got []string
		for m, err := range th.Messages(t.Context()) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, m.Text)
		}
		if !slices.Equal(got, want) {
			t.Errorf("the thread has %q, want %q", got, want)
		}
	}
	ch, err := b.chat.Channel(PublicChannel)
	if err != nil {
		t.Fatal(err)
	}
	post, err := ch.Post(t.Context(), chat.Text("launch day"))
	if err != nil {
		t.Fatal(err)
	}
	expect("launch day")
	if post, err = post.Edit(t.Context(), chat.Text("launch week")); err != nil {
		t.Fatal(err)
	}
	expect("launch week")
	if err := post.Delete(t.Context()); err != nil {
		t.Fatal(err)
	}
	expect()
}

func TestLikes(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx := t.Context()
	if err := b.adapter.AddReaction(ctx, "x:post:500", "501", chat.EmojiHeart); err != nil {
		t.Fatal(err)
	}
	if err := b.adapter.AddReaction(ctx, "x:post:500", "502", "like"); err != nil {
		t.Fatal(err)
	}
	likes := b.api.callsTo("POST /2/users/999/likes")
	if len(likes) != 2 || likes[0].body() != `{"tweet_id":"501"}` {
		t.Errorf("likes %+v", likes)
	}
	if err := b.adapter.RemoveReaction(ctx, "x:post:500", "501", "❤️"); err != nil || len(b.api.callsTo("DELETE /2/users/999/likes/501")) != 1 {
		t.Errorf("unlike: %v", err)
	}
	if err := b.adapter.AddReaction(ctx, "x:post:500", "501", chat.EmojiThumbsUp); !errors.Is(err, ErrNotLike) {
		t.Errorf("thumbs up: %v", err)
	}
	if err := b.adapter.AddReaction(ctx, "x:dm:111", "1", chat.EmojiHeart); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("DM like: %v", err)
	}
}

func TestStreamPostsOnce(t *testing.T) {
	b := newTestBot(t, Config{})
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		for _, s := range []string{"**Hello", "** wor", "ld"} {
			if !yield(chat.TextChunk(s), nil) {
				return
			}
		}
	}
	if _, err := b.adapter.Stream(t.Context(), "x:post:500", chunks, chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	posts := b.api.callsTo("POST /2/tweets")
	if len(posts) != 1 || !strings.Contains(posts[0].body(), `"text":"Hello world"`) {
		t.Errorf("posts %+v", posts)
	}
}

// Stop can come while X answers the post.
func TestStreamStoppedWhileItIsPostedIsReturned(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cut := &cutcall.Transport{Match: func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/2/tweets") }, Cut: stop}
	b := newTestBot(t, Config{HTTPClient: cut.Client()})
	chunks := func(yield func(chat.StreamChunk, error) bool) { yield(chat.TextChunk("Hello"), nil) }
	sent, err := b.adapter.Stream(ctx, "x:post:500", chunks, chat.StreamOptions{})
	if n := len(b.api.callsTo("POST /2/tweets")); n != 1 || err != nil || sent == nil {
		t.Errorf("%d posts, returned %+v, %v; want one, and that it is returned", n, sent, err)
	}
}

func TestFetching(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx := t.Context()
	page, err := b.adapter.FetchMessages(ctx, "x:dm:111", chat.FetchOptions{Limit: 500, Cursor: "next-1"})
	if err != nil {
		t.Fatal(err)
	}
	q := b.api.callsTo("GET /2/dm_conversations/with/111/dm_events")[0].Query
	if q.Get("max_results") != "100" || q.Get("pagination_token") != "next-1" || q.Get("event_types") != "MessageCreate" {
		t.Errorf("query %v", q)
	}
	if len(page.Messages) != 2 || page.NextCursor != "next-2" || page.Messages[0].ID != "d1" || !page.Messages[1].Author.IsMe {
		t.Errorf("page %+v", page)
	}

	m, err := b.adapter.FetchMessage(ctx, "x:post:500", "777")
	if err != nil || m == nil || m.Author.UserName != "carol" || m.ThreadID != "x:post:500" || m.MentionChecked {
		t.Errorf("FetchMessage = %+v, %v", m, err)
	}
	if m, err := b.adapter.FetchMessage(ctx, "x:post:500", "gone"); m != nil || err != nil {
		t.Errorf("missing post = %+v, %v", m, err)
	}
	if m, err := b.adapter.FetchMessage(ctx, "x:dm:111", "unknown"); m != nil || err != nil {
		t.Errorf("unknown DM = %+v, %v", m, err)
	}

	u, err := b.adapter.FetchUser(ctx, "111")
	if err != nil || u.UserName != "alt_account" || u.FullName != "Alt Account" || u.AvatarURL != "https://pbs.twimg.com/a.jpg" {
		t.Errorf("FetchUser = %+v, %v", u, err)
	}
	if u, err := b.adapter.FetchUser(ctx, "404"); u != nil || err != nil {
		t.Errorf("missing user = %+v, %v", u, err)
	}

	info, err := b.adapter.FetchThread(ctx, "x:dm:111")
	if err != nil || !info.IsDM || info.ChannelID != "x:dm:111" || info.Metadata["conversationId"] != "111" {
		t.Errorf("FetchThread = %+v, %v", info, err)
	}
}

func TestPostHistoryKeepsTheNewest100(t *testing.T) {
	a := New(Config{UserID: "999"})
	for id := 101; id >= 1; id-- {
		_, err := a.ParseMessage(&RawMessage{Kind: KindPost, Post: &Post{
			ID: fmt.Sprint(id), Text: "hello", ConversationID: "500",
			CreatedAt: time.Unix(int64(id), 0).UTC().Format(time.RFC3339),
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	recent, _ := a.FetchMessages(t.Context(), "x:post:500", chat.FetchOptions{})
	if recent.NextCursor != "52" {
		t.Errorf("cursor %q", recent.NextCursor)
	}
	older, _ := a.FetchMessages(t.Context(), "x:post:500", chat.FetchOptions{Cursor: recent.NextCursor})
	all := slices.Concat(older.Messages, recent.Messages)
	if older.NextCursor != "" || len(all) != 100 || all[0].ID != "2" || all[99].ID != "101" {
		t.Errorf("history of %d from %s to %s, cursor %q", len(all), all[0].ID, all[len(all)-1].ID, older.NextCursor)
	}
}

func TestHistoryShareABudget(t *testing.T) {
	a := New(Config{UserID: "999"})
	a.cache = newMessageCache(defaultCachePerThread, 10<<20)
	large := strings.Repeat("x", 1<<20) // about 2 MB each
	for i := 1; i <= 17; i++ {
		id := fmt.Sprint(i)
		if _, err := a.ParseMessage(&RawMessage{Kind: KindDM, DMEvent: &DMEvent{ID: id, SenderID: id, Text: large}}); err != nil {
			t.Fatal(err)
		}
	}
	if m, _ := a.FetchMessage(t.Context(), "x:dm:1", "1"); m != nil {
		t.Error("the oldest thread kept its message over the budget")
	}
	if m, _ := a.FetchMessage(t.Context(), "x:dm:17", "17"); m == nil {
		t.Error("the newest message was dropped")
	}
	if _, err := a.ParseMessage(&RawMessage{Kind: KindPost}); !errors.Is(err, ErrInvalidRaw) {
		t.Errorf("empty raw: %v", err)
	}
}

func TestAPIErrors(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.fail = func(w http.ResponseWriter) {
		w.Header().Set("x-rate-limit-reset", fmt.Sprint(time.Now().Add(10*time.Minute).Unix()))
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"title":"Too Many Requests","detail":"Too Many Requests"}`)
	}
	_, err := b.adapter.PostMessage(t.Context(), "x:post:500", chat.Text("hi"))
	var rl *chat.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter < 9*time.Minute || rl.RetryAfter > 10*time.Minute {
		t.Errorf("rate limit: %v", err)
	}
	b.api.fail = func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"title":"Unauthorized","detail":"Unauthorized","type":"about:blank","status":401}`)
	}
	var apiErr *APIError
	if _, err := b.adapter.PostMessage(t.Context(), "x:post:500", chat.Text("hi")); !errors.As(err, &apiErr) || !apiErr.AuthFailed() {
		t.Errorf("401: %v", err)
	}
	b.api.fail = func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"errors":[{"title":"Forbidden","detail":"You are not permitted to create a reply."}]}`)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "x:post:500", chat.Text("hi")); !errors.As(err, &apiErr) || apiErr.Detail != "You are not permitted to create a reply." {
		t.Errorf("errors without data: %v", err)
	}
}

func TestInitialize(t *testing.T) {
	b := newTestBot(t, Config{UserID: "-", UserName: "-"}) // "-" asks /2/users/me
	if b.adapter.BotUserID() != "999" || b.adapter.UserName() != "testbot" {
		t.Errorf("identity %q %q", b.adapter.BotUserID(), b.adapter.UserName())
	}
	for _, tt := range []struct {
		name string
		cfg  Config
	}{
		{"no consumer secret", Config{AccessToken: "t"}},
		{"no token", Config{ConsumerSecret: "s"}},
		{"half managed", Config{ConsumerSecret: "s", ClientID: "c"}},
		{"bad key", Config{ConsumerSecret: "s", AccessToken: "t", EncryptionKey: "short", UserID: "1", UserName: "b"}},
	} {
		if err := New(tt.cfg).Initialize(t.Context(), nil); err == nil {
			t.Errorf("%s: no error", tt.name)
		}
	}
	api := newFakeAPI(t)
	api.fail = func(w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) }
	a := New(Config{ConsumerSecret: "s", AccessToken: "t", APIURL: api.srv.URL})
	if err := a.Initialize(t.Context(), newTestBot(t, Config{}).adapter.host); err == nil {
		t.Error("no error without the bot's ID")
	}
}

func TestTokenFunc(t *testing.T) {
	calls := 0
	b := newTestBot(t, Config{AccessToken: "-", Token: func(context.Context) (string, error) {
		calls++
		return fmt.Sprintf("dynamic-%d", calls), nil
	}})
	_, _ = b.adapter.PostMessage(t.Context(), "x:post:500", chat.Text("hi"))
	if got := b.api.callsTo("POST /2/tweets")[0].Auth; got != "Bearer dynamic-1" {
		t.Errorf("auth %q", got)
	}
}

func TestManagedRefresh(t *testing.T) {
	managed := Config{AccessToken: "-", ClientID: "client-1", RefreshToken: "initial-refresh"}
	post := func(b *testBot) error {
		_, err := b.adapter.PostMessage(context.Background(), "x:post:500", chat.Text("hi"))
		return err
	}

	t.Run("refreshes once and saves the rotated token", func(t *testing.T) {
		b := newTestBot(t, managed)
		if err := post(b); err != nil {
			t.Fatal(err)
		}
		if err := post(b); err != nil {
			t.Fatal(err)
		}
		refreshes := b.api.callsTo("POST /2/oauth2/token")
		if len(refreshes) != 1 {
			t.Fatalf("%d refreshes", len(refreshes))
		}
		form := refreshes[0].Form
		if form["grant_type"] != "refresh_token" || form["refresh_token"] != "initial-refresh" || form["client_id"] != "client-1" || refreshes[0].Auth != "" {
			t.Errorf("refresh %+v", refreshes[0])
		}
		if got := b.api.callsTo("POST /2/tweets")[0].Auth; got != "Bearer fresh-access-1" {
			t.Errorf("auth %q", got)
		}
		stored := b.stored("x:oauth:client-1")
		if stored["accessToken"] != "fresh-access-1" || stored["refreshToken"] != "rotated-1" {
			t.Errorf("stored %v", stored)
		}
	})

	t.Run("resumes from the stored token", func(t *testing.T) {
		b := newTestBot(t, managed)
		b.store("x:oauth:client-1", map[string]any{"accessToken": "stale", "expiresAt": 0, "refreshToken": "stored-refresh"})
		if err := post(b); err != nil {
			t.Fatal(err)
		}
		if got := b.api.callsTo("POST /2/oauth2/token")[0].Form["refresh_token"]; got != "stored-refresh" {
			t.Errorf("refreshed with %q", got)
		}
	})

	t.Run("uses a token another instance refreshed", func(t *testing.T) {
		b := newTestBot(t, managed)
		b.store("x:oauth:client-1", map[string]any{"accessToken": "shared", "expiresAt": time.Now().Add(time.Hour).UnixMilli(), "refreshToken": "r"})
		if err := post(b); err != nil {
			t.Fatal(err)
		}
		if len(b.api.callsTo("POST /2/oauth2/token")) != 0 || b.api.callsTo("POST /2/tweets")[0].Auth != "Bearer shared" {
			t.Error("did not use the shared token")
		}
	})

	t.Run("confidential clients use basic auth", func(t *testing.T) {
		cfg := managed
		cfg.ClientSecret = "shh"
		b := newTestBot(t, cfg)
		if err := post(b); err != nil {
			t.Fatal(err)
		}
		r := b.api.callsTo("POST /2/oauth2/token")[0]
		if want := "Basic " + base64.StdEncoding.EncodeToString([]byte("client-1:shh")); r.Auth != want || r.Form["client_id"] != "" {
			t.Errorf("refresh %+v", r)
		}
	})

	t.Run("a refused refresh fails the call", func(t *testing.T) {
		b := newTestBot(t, managed)
		b.api.refuseRefresh = true
		if err := post(b); !errors.Is(err, ErrRefreshFailed) {
			t.Errorf("error %v", err)
		}
	})

	t.Run("concurrent calls share one refresh", func(t *testing.T) {
		b := newTestBot(t, managed)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if err := post(b); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if n := len(b.api.callsTo("POST /2/oauth2/token")); n != 1 {
			t.Errorf("%d refreshes", n)
		}
	})

	t.Run("a refused token is renewed once", func(t *testing.T) {
		b := newTestBot(t, managed)
		b.api.rejectToken = "fresh-access-1"
		if err := post(b); err != nil {
			t.Fatal(err)
		}
		posts := b.api.callsTo("POST /2/tweets")
		if len(posts) != 2 || posts[1].Auth != "Bearer fresh-access-2" {
			t.Errorf("posts %+v", posts)
		}
	})

	t.Run("encrypts the saved token", func(t *testing.T) {
		cfg := managed
		cfg.EncryptionKey = base64.StdEncoding.EncodeToString(make([]byte, 32))
		b := newTestBot(t, cfg)
		if err := post(b); err != nil {
			t.Fatal(err)
		}
		raw, _ := b.adapter.host.State().Get(t.Context(), "x:oauth:client-1")
		if strings.Contains(string(raw), "rotated-1") || strings.Contains(string(raw), "fresh-access") {
			t.Fatalf("saved in the clear: %s", raw)
		}
		var s struct{ RefreshToken secret.Sealed }
		_ = json.Unmarshal(raw, &s)
		if got, err := secret.Open(s.RefreshToken, make([]byte, 32)); got != "rotated-1" || err != nil {
			t.Errorf("sealed refresh token = %q, %v", got, err)
		}
	})
}

// How long a post can be depends on the account, so X is asked first.
func TestTableAddressesThatXRefusesAreLeftOut(t *testing.T) {
	b := newTestBot(t, Config{})
	m := chat.Markdown("| A |\n|---|\n| [b](https://x.dev/" + strings.Repeat("a", 15) + ") |\n\nend")
	const without = "A\n-\nb\n\nend"
	var detail string
	fail := func(w http.ResponseWriter) {
		b.api.fail = nil
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, mustJSON(map[string]any{"title": "Forbidden", "detail": detail}))
	}
	post := func() error { _, err := b.adapter.PostMessage(t.Context(), "x:post:500", m); return err }
	for name, send := range map[string]func() error{
		"reply":   post,
		"DM":      func() error { _, err := b.adapter.PostMessage(t.Context(), "x:dm:111", m); return err },
		"channel": func() error { _, err := b.adapter.PostChannelMessage(t.Context(), PublicChannel, m); return err },
		"edit":    func() error { _, err := b.adapter.EditMessage(t.Context(), "x:post:500", "601", m); return err },
	} {
		detail = "Your post is too long."
		b.api.fail = fail
		if err := send(); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		path := "POST /2/tweets"
		if name == "DM" {
			path = "POST /2/dm_conversations/with/111/messages"
		}
		calls := b.api.callsTo(path)
		if got := calls[len(calls)-1].body(); !strings.Contains(got, strconv.Quote(without)) {
			t.Errorf("%s: sent %s", name, got)
		}
	}
	if err := post(); err != nil {
		t.Fatal(err)
	}
	calls := b.api.callsTo("POST /2/tweets")
	if got := calls[len(calls)-1].body(); !strings.Contains(got, "[1] https://x.dev/") {
		t.Errorf("a post that X takes: %s", got)
	}

	detail = "You are not allowed to create a Tweet with duplicate content."
	b.api.fail = fail
	if err := post(); err == nil {
		t.Error("a duplicate was posted again without its addresses")
	}

	before := len(b.api.callsTo("POST /2/tweets"))
	b.api.fail = func(w http.ResponseWriter) {
		b.api.fail = nil
		w.Header().Set("x-rate-limit-reset", fmt.Sprint(time.Now().Add(10*time.Minute).Unix()))
		w.WriteHeader(http.StatusTooManyRequests)
	}
	if err := post(); !errors.Is(err, chat.ErrRateLimited) {
		t.Errorf("rate limited: %v", err)
	}
	if n := len(b.api.callsTo("POST /2/tweets")) - before; n != 1 {
		t.Errorf("%d requests under a rate limit, want 1", n)
	}
}

func TestLongAndEscapedPosts(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = m
		return nil
	})
	event := func(id string, fields map[string]any) string {
		payload := map[string]any{"id": id, "conversation_id": "500", "author_id": "111"}
		maps.Copy(payload, fields)
		return mustJSON(map[string]any{"data": map[string]any{"event_type": "post.mention.create", "payload": payload}})
	}
	b.mustServe(event("1", map[string]any{"text": "@testbot is 1 &lt; 2 &amp;amp; true?"}))
	if got == nil || got.Text != "@testbot is 1 < 2 &amp; true?" {
		t.Errorf("escaped post = %+v", got)
	}
	b.mustServe(event("2", map[string]any{"text": "@testbot a long…", "note_tweet": map[string]any{"text": "@testbot a long story"}}))
	if got.Text != "@testbot a long story" {
		t.Errorf("long post = %q", got.Text)
	}

	// The bot's own posts read back as they were written.
	sent, err := b.adapter.PostMessage(t.Context(), "x:post:500", chat.Text("write &lt; for <"))
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := b.adapter.ParseMessage(sent.Raw.(*RawMessage)); m == nil || m.Text != "write &lt; for <" {
		t.Errorf("own post = %+v", m)
	}
}

func TestRepostsOfAMentionAreIgnored(t *testing.T) {
	for name, event := range map[string]map[string]any{
		"by reference": {"payload": map[string]any{
			"id": "2", "text": "RT @alice: hi @testbot", "author_id": "111",
			"referenced_tweets": []any{map[string]any{"type": "retweeted", "id": "1"}},
		}},
		"by includes": {
			"payload":  map[string]any{"id": "2", "text": "RT @alice: hi @testbot", "author_id": "111"},
			"includes": map[string]any{"tweets": []any{map[string]any{"id": "1", "text": "hi @testbot"}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error {
				t.Error("a repost was handled as a mention")
				return nil
			})
			event["event_type"] = "post.mention.create"
			b.mustServe(mustJSON(map[string]any{"data": event}))
		})
	}
}

func TestAnUnreadableEventDoesNotBlockTheOthers(t *testing.T) {
	b := newTestBot(t, Config{})
	mentions := 0
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error {
		mentions++
		return nil
	})
	good := strings.TrimSuffix(strings.TrimPrefix(mentionEvent("501", "@testbot hi"), `{"data":`), "}")
	b.mustServe(`{"data":[{"event_type":7},` + good + `]}`)
	if mentions != 1 {
		t.Errorf("%d mentions", mentions)
	}
}

func TestAnEditReplacesThePost(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx := t.Context()
	first, err := b.adapter.PostMessage(ctx, "x:post:500", chat.Text("draft"))
	if err != nil {
		t.Fatal(err)
	}
	edited, err := b.adapter.EditMessage(ctx, "x:post:500", first.ID, chat.Text("final"))
	if err != nil {
		t.Fatal(err)
	}
	page, _ := b.adapter.FetchMessages(ctx, "x:post:500", chat.FetchOptions{})
	if len(page.Messages) != 1 || page.Messages[0].Text != "final" || !page.Messages[0].Metadata.Edited {
		t.Errorf("history %+v", page.Messages)
	}
	if _, err := b.adapter.PostMessage(ctx, "x:post:500", chat.Text("next")); err != nil {
		t.Fatal(err)
	}
	if got := b.api.callsTo("POST /2/tweets")[2].body(); !strings.Contains(got, `"in_reply_to_tweet_id":"`+edited.ID+`"`) {
		t.Errorf("the next reply does not answer the edited post: %s", got)
	}
}

func TestAnEditDropsNoOtherPost(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx := t.Context()
	var last *chat.SentMessage
	for range defaultCachePerThread {
		var err error
		if last, err = b.adapter.PostMessage(ctx, "x:post:500", chat.Text("hi")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.adapter.EditMessage(ctx, "x:post:500", last.ID, chat.Text("fixed")); err != nil {
		t.Fatal(err)
	}
	if n := len(b.adapter.cache.thread("x:post:500")); n != defaultCachePerThread {
		t.Errorf("%d posts left of %d", n, defaultCachePerThread)
	}
}

func TestTheFirstReplyAnswersTheEditedPost(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx := t.Context()
	post, err := b.adapter.PostChannelMessage(ctx, PublicChannel, chat.Text("draft"))
	if err != nil {
		t.Fatal(err)
	}
	edited, err := b.adapter.EditMessage(ctx, post.ThreadID, post.ID, chat.Text("final"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.adapter.PostMessage(ctx, post.ThreadID, chat.Text("more")); err != nil {
		t.Fatal(err)
	}
	if got := b.api.callsTo("POST /2/tweets")[2].body(); !strings.Contains(got, `"in_reply_to_tweet_id":"`+edited.ID+`"`) {
		t.Errorf("the reply does not answer the edited post: %s", got)
	}
}

func TestDeleteReportsARefusal(t *testing.T) {
	b := newTestBot(t, Config{})
	if err := b.adapter.DeleteMessage(t.Context(), "x:post:500", "kept"); !errors.Is(err, ErrNotDeleted) {
		t.Errorf("error %v", err)
	}
}

func TestMessagesStayInTheirThread(t *testing.T) {
	b := newTestBot(t, Config{})
	b.mustServe(dmEvent("dm.received", dm{"d-1", "111", "999", "a secret"}))
	if m, _ := b.adapter.FetchMessage(t.Context(), "x:dm:111", "d-1"); m == nil {
		t.Error("the DM is not in its thread")
	}
	if m, _ := b.adapter.FetchMessage(t.Context(), "x:dm:222", "d-1"); m != nil {
		t.Errorf("another thread shows the DM %q", m.Text)
	}
}

func TestPagingEndsWhenTheCursorIsForgotten(t *testing.T) {
	msgs := []*chat.Message{{ID: "5"}, {ID: "6"}}
	if page := paginate(msgs, chat.FetchOptions{Cursor: "3"}); len(page.Messages) != 0 || page.NextCursor != "" {
		t.Errorf("older messages than a forgotten one: %+v", page)
	}
	if page := paginate(msgs, chat.FetchOptions{Cursor: "3", Direction: chat.Forward}); len(page.Messages) != 2 {
		t.Errorf("newer messages than a forgotten one: %+v", page)
	}
}

func TestANewRefreshTokenReplacesARefusedOne(t *testing.T) {
	b := newTestBot(t, Config{AccessToken: "-", ClientID: "client-1", RefreshToken: "authorized-again"})
	b.api.deadRefresh = "revoked"
	b.store("x:oauth:client-1", map[string]any{"accessToken": "stale", "expiresAt": 0, "refreshToken": "revoked"})
	if _, err := b.adapter.PostMessage(t.Context(), "x:post:500", chat.Text("hi")); err != nil {
		t.Fatal(err)
	}
	if got := b.stored("x:oauth:client-1")["refreshToken"]; got != "rotated-1" {
		t.Errorf("stored refresh token %v", got)
	}
}

// X has rotated the refresh token when the handler's time runs out, so a
// graceful shutdown must wait until the new one is saved.
func TestShutdownWaitsForAnAbandonedRefresh(t *testing.T) {
	b := newTestBot(t, Config{AccessToken: "-", ClientID: "client-1", RefreshToken: "configured"})
	b.api.refreshing, b.api.release = make(chan struct{}), make(chan struct{})
	bot, err := chat.New(t.Context(), chat.Config{
		UserName: "testbot",
		Adapters: []chat.Adapter{b.adapter},
		State:    memory.New(),
		Logger:   slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	b.chat = bot
	handled := make(chan error, 1)
	bot.OnMention(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		ctx, cancel := context.WithCancel(ctx)
		go func() {
			<-b.api.refreshing
			cancel()
		}()
		_, err := th.Post(ctx, chat.Text("hi"))
		handled <- err
		return nil
	})
	b.mustServe(mentionEvent("600", "@testbot hi"))
	if err := <-handled; !errors.Is(err, context.Canceled) {
		t.Errorf("the handler's post: %v", err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- bot.Shutdown(context.Background()) }()
	select {
	case err := <-stopped:
		t.Error("Shutdown did not wait for the refresh")
		stopped <- err
	case <-time.After(50 * time.Millisecond):
	}
	close(b.api.release)
	if err := <-stopped; err != nil {
		t.Error(err)
	}
	if got := b.stored("x:oauth:client-1")["refreshToken"]; got != "rotated-1" {
		t.Errorf("saved refresh token %v", got)
	}
}

// testBot is a Chat with the X adapter, talking to a fake X API.
type testBot struct {
	t       *testing.T
	chat    *chat.Chat
	adapter *Adapter
	api     *fakeAPI
}

// newTestBot returns a bot for the account 999 "testbot". A field set to
// "-" in cfg is left empty.
func newTestBot(t *testing.T, cfg Config) *testBot {
	t.Helper()
	api := newFakeAPI(t)
	cfg.ConsumerSecret = consumerSecret
	cfg.APIURL = api.srv.URL
	cfg.AccessToken = orDefault(cfg.AccessToken, "user-token")
	cfg.UserID = orDefault(cfg.UserID, "999")
	cfg.UserName = orDefault(cfg.UserName, "testbot")
	a := New(cfg)
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "testbot",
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

func orDefault(v, def string) string {
	switch v {
	case "-":
		return ""
	case "":
		return def
	}
	return v
}

const consumerSecret = "test-consumer-secret"

func sign(body string) string {
	h := hmac.New(sha256.New, []byte(consumerSecret))
	h.Write([]byte(body))
	return "sha256=" + base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func (b *testBot) serve(body, signature string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	if signature != "" {
		r.Header.Set("X-Twitter-Webhooks-Signature", signature)
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("x").ServeHTTP(w, r)
	return w
}

func (b *testBot) mustServe(body string) {
	b.t.Helper()
	if w := b.serve(body, sign(body)); w.Code != http.StatusOK {
		b.t.Fatalf("webhook status %d: %s", w.Code, w.Body)
	}
}

func (b *testBot) store(key string, v any) {
	b.t.Helper()
	if err := b.adapter.host.State().Set(b.t.Context(), key, mustJSONRaw(v), 0); err != nil {
		b.t.Fatal(err)
	}
}

func (b *testBot) stored(key string) map[string]any {
	b.t.Helper()
	raw, err := b.adapter.host.State().Get(b.t.Context(), key)
	if err != nil {
		b.t.Fatal(err)
	}
	var v map[string]any
	_ = json.Unmarshal(raw, &v)
	return v
}

// mentionEvent is a post.mention.create delivery of the post id in the
// conversation 500, by alt_account.
func mentionEvent(id, text string) string {
	return mustJSON(map[string]any{"data": map[string]any{
		"event_uuid": "e-" + id,
		"event_type": "post.mention.create",
		"filter":     map[string]any{"user_id": "999"},
		"payload": map[string]any{
			"id": id, "conversation_id": "500", "author_id": "111", "text": text,
			"in_reply_to_user_id": "999", "created_at": "2026-07-07T13:17:01.000Z",
		},
		"includes": map[string]any{"users": []any{
			map[string]any{"id": "111", "name": "Alt Account", "username": "alt_account"},
			map[string]any{"id": "999", "name": "Test Bot", "username": "testbot"},
		}},
	}})
}

type dm struct{ id, sender, recipient, text string }

// dmEvent is a DM delivery in the Account Activity shape.
func dmEvent(eventType string, dms ...dm) string {
	var events []any
	for i, d := range dms {
		events = append(events, map[string]any{
			"type": "message_create", "id": d.id, "created_timestamp": fmt.Sprint(1783430823813 + i),
			"message_create": map[string]any{
				"sender_id":    d.sender,
				"target":       map[string]any{"recipient_id": d.recipient},
				"message_data": map[string]any{"text": d.text},
			},
		})
	}
	return mustJSON(map[string]any{"data": map[string]any{
		"event_type": eventType,
		"payload": map[string]any{
			"direct_message_events": events,
			"users": map[string]any{
				"111": map[string]any{"data": map[string]any{"id": "111", "name": "Alt Account", "username": "alt_account"}},
				"222": map[string]any{"data": map[string]any{"id": "222", "name": "Grace Hopper", "username": "grace"}},
				"999": map[string]any{"data": map[string]any{"id": "999", "name": "Test Bot", "username": "testbot"}},
			},
		},
	}})
}

// fakeAPI is the X API, recording the calls it gets.
type fakeAPI struct {
	srv           *httptest.Server
	fail          func(w http.ResponseWriter) // when set, answers posts, DMs and /2/users/me
	refuseRefresh bool
	deadRefresh   string // a refresh token that is refused
	rejectToken   string // answered with 401
	// When set, refreshing is closed as a refresh arrives, which is then
	// answered once release is closed.
	refreshing, release chan struct{}

	mu      sync.Mutex
	calls   []apiCall
	posts   int
	tokens  int
	sentDMs int
}

type apiCall struct {
	Route, Auth string
	Query       url.Values
	Body        map[string]any
	// Form holds the fields of a form or multipart body; FileType is the
	// type of a multipart file.
	Form     map[string]string
	FileType string
}

func (c apiCall) body() string { return mustJSON(c.Body) }

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.release != nil && r.URL.Path == "/2/oauth2/token" {
			close(f.refreshing)
			<-f.release
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		call := apiCall{Route: r.Method + " " + r.URL.Path, Auth: r.Header.Get("Authorization"), Query: r.URL.Query()}
		mt, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		switch mt {
		case "multipart/form-data":
			call.Form = map[string]string{}
			mr := multipart.NewReader(r.Body, params["boundary"])
			for p, err := mr.NextPart(); err == nil; p, err = mr.NextPart() {
				data, _ := io.ReadAll(p)
				call.Form[p.FormName()] = string(data)
				if p.FileName() != "" {
					call.FileType = p.Header.Get("Content-Type")
				}
			}
		case "application/x-www-form-urlencoded":
			_ = r.ParseForm()
			call.Form = map[string]string{}
			for k := range r.PostForm {
				call.Form[k] = r.PostForm.Get(k)
			}
		default:
			_ = json.NewDecoder(r.Body).Decode(&call.Body)
		}
		f.calls = append(f.calls, call)
		reply := func(s string) { _, _ = io.WriteString(w, s) }
		if f.rejectToken != "" && call.Auth == "Bearer "+f.rejectToken {
			w.WriteHeader(http.StatusUnauthorized)
			reply(`{"title":"Unauthorized","status":401}`)
			return
		}
		route := call.Route
		if strings.HasPrefix(route, "POST /2/dm_conversations/with/") && strings.HasSuffix(route, "/messages") {
			route = "POST DM"
		}
		if why := refusal(route, call); why != "" {
			w.WriteHeader(http.StatusBadRequest)
			reply(mustJSON(map[string]any{"title": "Invalid Request", "detail": why, "type": "https://api.twitter.com/2/problems/invalid-request"}))
			return
		}
		switch route {
		case "POST /2/oauth2/token":
			if f.refuseRefresh || f.deadRefresh != "" && call.Form["refresh_token"] == f.deadRefresh {
				w.WriteHeader(http.StatusBadRequest)
				reply(`{"error":"invalid_request","error_description":"Value passed for the token was invalid."}`)
				return
			}
			f.tokens++
			reply(fmt.Sprintf(`{"access_token":"fresh-access-%d","refresh_token":"rotated-%d","expires_in":7200,"token_type":"bearer"}`, f.tokens, f.tokens))
		case "GET /2/users/me":
			if f.fail != nil {
				f.fail(w)
				return
			}
			reply(`{"data":{"id":"999","name":"Test Bot","username":"testbot"}}`)
		case "POST /2/tweets":
			if f.fail != nil {
				f.fail(w)
				return
			}
			f.posts++
			reply(fmt.Sprintf(`{"data":{"id":"post-%d","text":"…"}}`, f.posts))
		case "POST DM":
			if f.fail != nil {
				f.fail(w)
				return
			}
			f.sentDMs++
			reply(fmt.Sprintf(`{"data":{"dm_conversation_id":"111-999","dm_event_id":"dm-%d"}}`, f.sentDMs))
		case "POST /2/media/upload/initialize":
			reply(`{"data":{"id":"media-1","media_key":"3_1","expires_after_secs":86400}}`)
		case "POST /2/media/upload/media-1/append":
			w.WriteHeader(http.StatusNoContent)
		case "POST /2/media/upload/media-1/finalize":
			reply(`{"data":{"id":"media-1","media_key":"3_1"}}`)
		case "DELETE /2/tweets/post-2", "DELETE /2/tweets/post-3", "DELETE /2/dm_events/dm-9":
			reply(`{"data":{"deleted":true}}`)
		case "DELETE /2/tweets/kept":
			reply(`{"data":{"deleted":false}}`)
		case "POST /2/users/999/likes", "DELETE /2/users/999/likes/501":
			reply(`{"data":{"liked":true}}`)
		case "GET /2/dm_conversations/with/111/dm_events":
			reply(`{"data":[
				{"id":"d2","text":"reply","sender_id":"999","created_at":"2026-07-07T13:18:00.000Z","dm_conversation_id":"111-999"},
				{"id":"d1","text":"hi","sender_id":"111","created_at":"2026-07-07T13:17:00.000Z","dm_conversation_id":"111-999"}
			],"meta":{"result_count":2,"next_token":"next-2"}}`)
		case "GET /2/tweets/777":
			reply(`{"data":{"id":"777","text":"hello @testbot","author_id":"333","conversation_id":"500","created_at":"2026-07-07T13:00:00.000Z"},
				"includes":{"users":[{"id":"333","name":"Carol","username":"carol"}]}}`)
		case "GET /2/tweets/post-2":
			reply(`{"data":{"id":"post-2","text":"fixed"}}`)
		case "GET /2/tweets/gone":
			reply(`{"errors":[{"value":"gone","detail":"Could not find tweet with id: [gone].","title":"Not Found Error","resource_type":"tweet","type":"https://api.twitter.com/2/problems/resource-not-found"}]}`)
		case "GET /2/users/111":
			reply(`{"data":{"id":"111","name":"Alt Account","username":"alt_account","profile_image_url":"https://pbs.twimg.com/a.jpg"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			reply(`{"title":"Not Found Error","detail":"no such route","type":"https://api.twitter.com/2/problems/resource-not-found"}`)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// refusal returns why X would refuse a call, or "".
//
// See https://docs.x.com/x-api
func refusal(route string, call apiCall) string {
	text, _ := call.Body["text"].(string)
	media, _ := call.Body["media"].(map[string]any)
	ids, _ := media["media_ids"].([]any)
	attachments, _ := call.Body["attachments"].([]any)
	size, _ := call.Body["total_bytes"].(float64)
	switch route {
	case "POST /2/tweets":
		if strings.TrimSpace(text) == "" && len(ids) == 0 || len(ids) > 4 {
			return "a post needs text or 1 to 4 media"
		}
	case "POST DM":
		if strings.TrimSpace(text) == "" && len(attachments) == 0 {
			return "a DM needs text or an attachment"
		}
	case "POST /2/media/upload/initialize":
		if size < 1 || call.Body["media_type"] == nil {
			return "total_bytes and media_type are required"
		}
	case "GET /2/dm_conversations/with/111/dm_events":
		if n, err := strconv.Atoi(call.Query.Get("max_results")); err != nil || n < 1 || n > 100 {
			return "max_results must be 1 to 100"
		}
	}
	return ""
}

func (f *fakeAPI) callsTo(route string) []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []apiCall
	for _, c := range f.calls {
		if c.Route == route {
			out = append(out, c)
		}
	}
	return out
}

func parseMD(s string) *markdown.Root { return markdown.Parse(s) }

// tree writes a paragraph, text and link tree compactly.
func tree(n markdown.Node) string {
	switch n := n.(type) {
	case *markdown.Text:
		return "T" + strconv.Quote(n.Value)
	case *markdown.Link:
		return "L" + strconv.Quote(n.URL)
	case *markdown.Paragraph:
		return "P" + treeChildren(n)
	}
	return treeChildren(n)
}

func treeChildren(n markdown.Node) string {
	parts := make([]string, 0, len(markdown.Children(n)))
	for _, c := range markdown.Children(n) {
		parts = append(parts, tree(c))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

func mustJSON(v any) string { return string(mustJSONRaw(v)) }

func mustJSONRaw(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return data
}
