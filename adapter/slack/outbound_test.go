package slack

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestFilesAndTextGoOutAsOneMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("files.getUploadURLExternal", func(url.Values) any {
		return map[string]any{"ok": true, "upload_url": b.api.srv.URL + "/upload/F1", "file_id": "F1"}
	})
	b.api.respond("files.completeUploadExternal", func(url.Values) any {
		return map[string]any{"ok": true, "files": []any{map[string]any{
			"id": "F1", "shares": map[string]any{"public": map[string]any{"C1": []any{map[string]any{"ts": "1700000000.000700"}}}},
		}}}
	})
	sent, err := b.adapter.PostMessage(t.Context(), "slack:C1:1700000000.000100", chat.PostableMessage{
		Markdown: "Here is the **report**",
		Files:    []chat.FileUpload{{Filename: "report.csv", Data: []byte("a,b\n1,2\n")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sent.ID != "1700000000.000700" {
		t.Errorf("ID = %q, want the sharing message's ts", sent.ID)
	}
	if posts := b.api.callsTo("chat.postMessage"); len(posts) != 0 {
		t.Errorf("posted %d separate messages, want the text with the file", len(posts))
	}
	done := b.api.callsTo("files.completeUploadExternal")
	if len(done) != 1 {
		t.Fatalf("completed %d uploads, want 1", len(done))
	}
	args := done[0].Args
	if args.Get("initial_comment") != "Here is the *report*" || args.Get("channel_id") != "C1" || args.Get("thread_ts") != "1700000000.000100" {
		t.Errorf("completeUploadExternal args = %v", args)
	}
}

func TestFileShareIsAwaited(t *testing.T) {
	b := newTestBot(t, Config{})
	b.adapter.client.shareWaits = []time.Duration{0, 0}
	b.api.respond("files.getUploadURLExternal", func(url.Values) any {
		return map[string]any{"ok": true, "upload_url": b.api.srv.URL + "/upload/F1", "file_id": "F1"}
	})
	infos := 0
	b.api.respond("files.info", func(url.Values) any {
		infos++
		if infos < 2 {
			return map[string]any{"ok": true, "file": map[string]any{"id": "F1"}}
		}
		return map[string]any{"ok": true, "file": map[string]any{
			"id": "F1", "shares": map[string]any{"private": map[string]any{"G1": []any{map[string]any{"ts": "1700000000.000800"}}}},
		}}
	})
	sent, err := b.adapter.PostMessage(t.Context(), "slack:G1:", chat.PostableMessage{
		Files: []chat.FileUpload{{Filename: "a.png", Data: []byte("png")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sent.ID != "1700000000.000800" {
		t.Errorf("ID = %q after %d files.info calls", sent.ID, infos)
	}
}

func TestFileShareWithoutFilesReadScope(t *testing.T) {
	b := newTestBot(t, Config{})
	b.adapter.client.shareWaits = []time.Duration{0}
	b.api.respond("files.getUploadURLExternal", func(url.Values) any {
		return map[string]any{"ok": true, "upload_url": b.api.srv.URL + "/upload/F1", "file_id": "F1"}
	})
	b.api.respond("files.info", func(url.Values) any {
		return map[string]any{"ok": false, "error": "missing_scope"}
	})
	sent, err := b.adapter.PostMessage(t.Context(), "slack:C1:", chat.PostableMessage{
		Files: []chat.FileUpload{{Filename: "a.csv", Data: []byte("a,b")}},
	})
	if err != nil {
		t.Fatalf("a shared file was reported as failed: %v", err)
	}
	if sent.ID != "file-F1" {
		t.Errorf("ID = %q, want the file-ID fallback", sent.ID)
	}
}

func TestLongMarkdownIsSplit(t *testing.T) {
	b := newTestBot(t, Config{})
	para := strings.Repeat("word ", 1000) // 5,000 characters
	code := "```go\n" + strings.Repeat("x := 1\n", 800) + "```"
	md := para + "\n\n" + para + "\n\n" + code
	if _, err := b.adapter.PostMessage(t.Context(), "slack:C1:1700000000.000100", chat.PostableMessage{Markdown: md}); err != nil {
		t.Fatal(err)
	}
	posts := b.api.callsTo("chat.postMessage")
	if len(posts) < 2 {
		t.Fatalf("posted %d messages, want the text split", len(posts))
	}
	for i, p := range posts {
		text := p.Args.Get("markdown_text")
		if n := utf16.Len(text); n > maxMarkdownText {
			t.Errorf("piece %d has %d characters", i, n)
		}
		if strings.Count(text, "```")%2 != 0 {
			t.Errorf("piece %d leaves a code block open", i)
		}
		if p.Args.Get("thread_ts") != "1700000000.000100" {
			t.Errorf("piece %d is not in the thread", i)
		}
	}
	if _, err := b.adapter.EditMessage(t.Context(), "slack:C1:1700000000.000100", "1700000000.000500", chat.PostableMessage{Markdown: md}); !errors.Is(err, ErrTooLong) {
		t.Errorf("editing to %d characters: err = %v, want ErrTooLong", len(md), err)
	}
}

func TestSplitMarkdownKeepsCodeBlocksWhole(t *testing.T) {
	tests := []struct {
		name string
		md   string
	}{
		{"language-tagged block over three messages", "```python\n" + strings.Repeat("x = 1\n", 6500) + "```"},
		{"indented code", "Intro\n\n```python\n" + strings.Repeat("if ok:\n    run()\n", 1500) + "```\nAfter"},
		{"one line longer than a message", strings.Repeat("ab ", 9000)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pieces := splitMarkdown(tt.md, maxMarkdownText)
			if len(pieces) < 2 {
				t.Fatalf("got %d pieces, want the text split", len(pieces))
			}
			var code []string
			for i, p := range pieces {
				if n := utf16.Len(p); n > maxMarkdownText {
					t.Errorf("piece %d has %d characters", i, n)
				}
				if strings.Count(p, "```")%2 != 0 {
					t.Errorf("piece %d leaves a code block open", i)
				}
				for line := range strings.Lines(p) {
					if !strings.HasPrefix(line, "```") {
						code = append(code, line)
					}
				}
			}
			if strings.Contains(tt.md, "```") {
				var want []string
				for line := range strings.Lines(tt.md) {
					if !strings.HasPrefix(line, "```") {
						want = append(want, line)
					}
				}
				if !slices.Equal(code, want) {
					t.Error("the lines of the pieces differ from the original lines")
				}
				if !strings.HasPrefix(pieces[1], "```python\n") {
					t.Errorf("piece 1 starts %q, want the block reopened with its language", pieces[1][:12])
				}
			}
		})
	}
}

func TestForWorkspaceScopesCallsAndCaches(t *testing.T) {
	api := newFakeSlack(t)
	a := New(Config{
		SigningSecret: testSigningSecret,
		APIURL:        api.srv.URL + "/api/",
		Installations: installations{"T1": {BotToken: "xoxb-t1"}, "T2": {BotToken: "xoxb-t2"}},
	})
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "bot",
		Adapters: []chat.Adapter{a},
		State:    memory.New(),
		Logger:   slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })

	if _, err := a.ForWorkspace(t.Context(), "T9"); !errors.Is(err, ErrNoInstallation) {
		t.Errorf("ForWorkspace(T9): err = %v, want ErrNoInstallation", err)
	}
	ctx1, err := a.ForWorkspace(t.Context(), "T1")
	if err != nil {
		t.Fatal(err)
	}
	ctx2, err := a.ForWorkspace(t.Context(), "T2")
	if err != nil {
		t.Fatal(err)
	}
	if team, ok := TeamFrom(ctx2); !ok || team != "T2" {
		t.Errorf("TeamFrom = %q, %v, want T2", team, ok)
	}
	if _, ok := TeamFrom(t.Context()); ok {
		t.Error("TeamFrom found a team in a bare context")
	}
	if cacheScope(ctx1) == cacheScope(ctx2) || cacheScope(ctx1) == "" {
		t.Errorf("scopes %q and %q, want distinct", cacheScope(ctx1), cacheScope(ctx2))
	}
	if _, err := a.PostMessage(ctx2, "slack:C1:", chat.Text("hi")); err != nil {
		t.Fatal(err)
	}
	if posts := api.callsTo("chat.postMessage"); len(posts) != 1 || posts[0].Auth != "Bearer xoxb-t2" {
		t.Errorf("posts = %+v, want one with T2's token", posts)
	}
	bare1, bare2 := WithToken(t.Context(), "xoxb-t1"), WithToken(t.Context(), "xoxb-t2")
	if cacheScope(bare1) == cacheScope(bare2) || cacheScope(bare1) == "" {
		t.Errorf("bare token scopes %q and %q, want distinct", cacheScope(bare1), cacheScope(bare2))
	}
}

// installations is an InstallationStore over a map of team IDs.
type installations map[string]Installation

func (m installations) Installation(_ context.Context, id string, _ bool) (*Installation, error) {
	inst, ok := m[id]
	if !ok {
		return nil, nil
	}
	return &inst, nil
}

func TestNativeBlocksAreSentAsTheyAre(t *testing.T) {
	b := newTestBot(t, Config{})
	blocks := []Block{{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": "raw *blocks*"}}}
	if _, err := b.adapter.PostMessage(t.Context(), "slack:C1:", chat.PostableMessage{Native: blocks, FallbackText: "raw blocks"}); err != nil {
		t.Fatal(err)
	}
	posts := b.api.callsTo("chat.postMessage")
	if len(posts) != 1 || !strings.Contains(posts[0].Args.Get("blocks"), "raw *blocks*") || posts[0].Args.Get("text") != "raw blocks" {
		t.Errorf("posts = %+v", posts)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "slack:C1:", chat.PostableMessage{Native: "nope"}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("a Native string: err = %v, want ErrNotSupported", err)
	}
}

func TestPlansAreDrawnAsPlanBlocks(t *testing.T) {
	b := newTestBot(t, Config{})
	th, err := b.chat.Thread("slack:C1:1700000000.000100")
	if err != nil {
		t.Fatal(err)
	}
	p := chat.NewPlan(chat.PlanText("Looking"))
	if err := th.PostPlan(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	task, err := p.AddTask(t.Context(), chat.AddTaskOptions{Title: chat.PlanText("Query"), Details: chat.PlanItems("orders", "refunds")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdateTask(t.Context(), chat.PlanTaskUpdate{Output: chat.PlanMarkdown("**42** rows")}); err != nil {
		t.Fatal(err)
	}
	posts, updates := b.api.callsTo("chat.postMessage"), b.api.callsTo("chat.update")
	if len(posts) != 1 || len(updates) != 2 || p.ID() != "1700000000.000500" {
		t.Fatalf("%d posts, %d updates, plan %q", len(posts), len(updates), p.ID())
	}
	if got := posts[0].Args; got.Get("thread_ts") != "1700000000.000100" || got.Get("text") != "Looking\n- (in_progress) Looking" {
		t.Errorf("post args %v", got)
	}
	last := updates[1].Args
	if last.Get("ts") != "1700000000.000500" || last.Get("text") != "Query\n- (complete) Looking\n- (in_progress) Query" {
		t.Errorf("update args %v", last)
	}
	var blocks []map[string]any
	if err := json.Unmarshal([]byte(last.Get("blocks")), &blocks); err != nil {
		t.Fatal(err)
	}
	want := `[{"tasks":[{"status":"complete","task_id":"` + p.Tasks()[0].ID + `","title":"Looking","type":"task_card"},` +
		`{"details":{"elements":[{"elements":[{"elements":[{"text":"orders","type":"text"}],"type":"rich_text_section"},{"elements":[{"text":"refunds","type":"text"}],"type":"rich_text_section"}],"style":"bullet","type":"rich_text_list"}],"type":"rich_text"},` +
		`"output":{"elements":[{"elements":[{"text":"42 rows","type":"text"}],"type":"rich_text_section"}],"type":"rich_text"},` +
		`"status":"in_progress","task_id":"` + task.ID + `","title":"Query","type":"task_card"}],"title":"Query","type":"plan"}]`
	if got, _ := json.Marshal(blocks); string(got) != want {
		t.Errorf("blocks\n%s\nwant\n%s", got, want)
	}

	// A plan posted in a channel starts its own thread.
	sent, err := b.adapter.PostPlan(t.Context(), "slack:C1", chat.NewPlan(chat.PlanText("Top")).Model())
	if err != nil || sent.ThreadID != "slack:C1:1700000000.000500" {
		t.Errorf("channel plan: %+v, %v", sent, err)
	}
}

func TestFetchUserHasTimeZone(t *testing.T) {
	b := newTestBot(t, Config{})
	u, err := b.adapter.FetchUser(t.Context(), "U1")
	if err != nil {
		t.Fatal(err)
	}
	if u.TimeZone != "Europe/Berlin" || u.FullName != "Alice A" {
		t.Errorf("user = %+v", u)
	}
}
