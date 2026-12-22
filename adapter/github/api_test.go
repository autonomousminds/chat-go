package github

import (
	"io"
	"net/http"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestDescribesThreads(t *testing.T) {
	ctx := t.Context()
	b := newTestBot(t, Config{Token: "pat"})
	replies := map[string]string{
		"/repos/acme/app":           `{"id":1,"name":"app","full_name":"acme/app","owner":{"login":"acme"}}`,
		"/repos/acme/app/issues/10": `{"number":10,"title":"It breaks","state":"open"}`,
		"/repos/acme/app/pulls/42":  `{"number":42,"title":"Fix it","state":"closed"}`,
	}
	b.api.override = func(w http.ResponseWriter, r *http.Request) bool {
		reply, ok := replies[r.URL.Path]
		if ok {
			_, _ = io.WriteString(w, reply)
		}
		return ok
	}
	for _, tt := range []struct {
		thread, name string
		metadata     map[string]any
	}{
		{ThreadID{Owner: "acme", Repo: "app", Number: 10, Issue: true}.String(), "app #10", map[string]any{"type": "issue", "issueTitle": "It breaks", "issueState": "open"}},
		{ThreadID{Owner: "acme", Repo: "app", Number: 42}.String(), "app #42", map[string]any{"prTitle": "Fix it", "prState": "closed", "reviewCommentId": nil}},
		{ThreadID{Owner: "acme", Repo: "app", Number: 42, ReviewCommentID: 7}.String(), "app #42", map[string]any{"prNumber": 42, "reviewCommentId": int64(7)}},
	} {
		info, err := b.adapter.FetchThread(ctx, tt.thread)
		if err != nil {
			t.Fatal(err)
		}
		if info.ID != tt.thread || info.ChannelID != "github:acme/app" || info.ChannelName != tt.name {
			t.Errorf("%s = %+v", tt.thread, info)
		}
		for k, want := range tt.metadata {
			if info.Metadata[k] != want {
				t.Errorf("%s: %s = %v, want %v", tt.thread, k, info.Metadata[k], want)
			}
		}
	}
	repo, err := b.adapter.FetchRepository(ctx, "github:acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if repo.FullName != "acme/app" {
		t.Errorf("repository = %+v", repo)
	}
	for _, id := range []string{"slack:C1:1", ThreadID{Owner: "acme", Repo: "app", Number: 99}.String(), ThreadID{Owner: "acme", Repo: "app", Number: 99, Issue: true}.String()} {
		if _, err := b.adapter.FetchThread(ctx, id); err == nil {
			t.Errorf("FetchThread(%q) succeeded", id)
		}
	}
	for _, id := range []string{"slack:C1", "github:acme/gone"} {
		if _, err := b.adapter.FetchRepository(ctx, id); err == nil {
			t.Errorf("FetchRepository(%q) succeeded", id)
		}
	}
}

// A message rebuilt from its raw payload is the message it came from.
func TestParseRaw(t *testing.T) {
	a := New(Config{Token: "pat"})
	repo := repositoryOf("acme", "app")
	comment := Comment{ID: 7, Body: "**hi**", User: &User{ID: 500, Login: "alice"}}
	reply := comment
	reply.InReplyToID = 3
	issue := &Issue{ID: 1, Number: 10, Title: "It breaks", Body: "often", User: comment.User}
	for _, tt := range []struct {
		raw    RawMessage
		thread ThreadID
		text   string
	}{
		{RawMessage{Type: rawIssueComment, Comment: comment, Repository: repo, Number: 42, ThreadType: "pr"}, ThreadID{Owner: "acme", Repo: "app", Number: 42}, "hi"},
		{RawMessage{Type: rawIssueComment, Comment: comment, Repository: repo, Number: 10, ThreadType: "issue"}, ThreadID{Owner: "acme", Repo: "app", Number: 10, Issue: true}, "hi"},
		{RawMessage{Type: rawReviewComment, Comment: comment, Repository: repo, Number: 42}, ThreadID{Owner: "acme", Repo: "app", Number: 42, ReviewCommentID: 7}, "hi"},
		{RawMessage{Type: rawReviewComment, Comment: reply, Repository: repo, Number: 42}, ThreadID{Owner: "acme", Repo: "app", Number: 42, ReviewCommentID: 3}, "hi"},
		{RawMessage{Type: rawIssueComment, Issue: issue, Repository: repo, Number: 10, ThreadType: "issue"}, ThreadID{Owner: "acme", Repo: "app", Number: 10, Issue: true}, "It breaks"},
	} {
		m := a.ParseRaw(&tt.raw)
		if m.ThreadID != tt.thread.String() || !strings.HasPrefix(m.Text, tt.text) || m.Author.UserName != "alice" {
			t.Errorf("%+v became %+v", tt.raw, m)
		}
	}
}

func TestCommentBodies(t *testing.T) {
	a := New(Config{Token: "pat"})
	for want, m := range map[string]chat.PostableMessage{
		"a *b* 🚀":           chat.Text("a *b* {{emoji:rocket}}"),
		"> [!NOTE]\n> read": chat.Markdown("> [!NOTE]\n> read"),
		"tree":              chat.FromAST(markdown.Doc(markdown.P(markdown.T("tree")))),
		"**Title**":         chat.CardMessage(&card.Card{Title: "Title"}),
	} {
		if got, err := a.render(m); err != nil || strings.TrimSpace(got) != want {
			t.Errorf("render(%+v) = %q, %v; want %q", m, got, err, want)
		}
	}
	for name, m := range map[string]chat.PostableMessage{
		"native": chat.NativeMessage("x", ""),
		"blank":  chat.Text(" "),
		"file":   {Body: chat.TextBody("x"), Files: []chat.FileUpload{{Filename: "a"}}},
	} {
		if _, err := a.render(m); err == nil {
			t.Errorf("a %s message was rendered", name)
		}
	}
}
