package slack

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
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
		Body:  chat.MarkdownBody("Here is the **report**"),
		Files: []chat.FileUpload{{Filename: "report.csv", Data: []byte("a,b\n1,2\n")}},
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

func TestLongMarkdownIsSplit(t *testing.T) {
	b := newTestBot(t, Config{})
	para := strings.Repeat("word ", 1000) // 5,000 characters
	code := "```go\n" + strings.Repeat("x := 1\n", 800) + "```"
	md := para + "\n\n" + para + "\n\n" + code
	if _, err := b.adapter.PostMessage(t.Context(), "slack:C1:1700000000.000100", chat.PostableMessage{Body: chat.MarkdownBody(md)}); err != nil {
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
	if _, err := b.adapter.EditMessage(t.Context(), "slack:C1:1700000000.000100", "1700000000.000500", chat.PostableMessage{Body: chat.MarkdownBody(md)}); !errors.Is(err, ErrTooLong) {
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

func TestForEnterprise(t *testing.T) {
	b := newMultiWorkspaceBot(t, installations{"E1": {BotToken: "xoxe-e1"}})
	ctx, err := b.adapter.ForEnterprise(t.Context(), "E1")
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := EnterpriseFrom(ctx); id != "E1" || !ok {
		t.Errorf("EnterpriseFrom = %q, %t", id, ok)
	}
	if token, ok := TokenFrom(ctx); token != "xoxe-e1" || !ok {
		t.Errorf("TokenFrom = %q, %t", token, ok)
	}
	if id, ok := EnterpriseFrom(t.Context()); id != "" || ok {
		t.Errorf("EnterpriseFrom without a workspace = %q, %t", id, ok)
	}
	if _, err := b.adapter.ForEnterprise(t.Context(), "E9"); !errors.Is(err, ErrNoInstallation) {
		t.Errorf("ForEnterprise(E9): err = %v, want ErrNoInstallation", err)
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

func TestNativeBlocksAreSentAsTheyAre(t *testing.T) {
	b := newTestBot(t, Config{})
	blocks := []Block{{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": "raw *blocks*"}}}
	if _, err := b.adapter.PostMessage(t.Context(), "slack:C1:", chat.PostableMessage{Body: chat.NativeBody{Message: blocks, FallbackText: "raw blocks"}}); err != nil {
		t.Fatal(err)
	}
	posts := b.api.callsTo("chat.postMessage")
	if len(posts) != 1 || !strings.Contains(posts[0].Args.Get("blocks"), "raw *blocks*") || posts[0].Args.Get("text") != "raw blocks" {
		t.Errorf("posts = %+v", posts)
	}
	if _, err := b.adapter.PostMessage(t.Context(), "slack:C1:", chat.PostableMessage{Body: chat.NativeBody{Message: "nope"}}); !errors.Is(err, chat.ErrNotSupported) {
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
	if err != nil || sent.ThreadID != "slack:C1:1700000000.000501" {
		t.Errorf("channel plan: %+v, %v", sent, err)
	}
}

func TestPlanTaskWithoutItemsHasNoDetails(t *testing.T) {
	// Slack rejects a list without items.
	if b := planRichText(chat.PlanItems([]string{}...)); b != nil {
		t.Errorf("block = %v, want none", b)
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

func TestSplitMarkdownFencesAndTables(t *testing.T) {
	row := "| 1 | 2 |\n"
	tests := []struct {
		name  string
		md    string
		start string // of every piece but the first
		end   string // of every piece but the last
	}{
		{"four-backtick fence around a shorter one", "````md\n```\n" + strings.Repeat("x\n", 100) + "```\n````", "````md\n", "\n````"},
		{"tilde fence", "~~~go\n" + strings.Repeat("x\n", 100) + "~~~", "~~~go\n", "\n~~~"},
		{"code span on a line", "```x```\n" + strings.Repeat("word\n", 40), "word", "word"},
		{"table", "| a | b |\n|---|---|\n" + strings.Repeat(row, 20), "| a | b |\n|---|---|\n| 1", "| 2 |"},
		{"table whose header ends a piece", strings.Repeat("x", 85) + "\n| a | b |\n|---|---|\n| 1 | 2 |", "| a | b |\n|---|---|\n| 1", "xxx"},
		{"opening line longer than a piece", "```" + strings.Repeat("i", 150) + "\n" + strings.Repeat("x\n", 60) + "```", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pieces := splitMarkdown(tt.md, 100)
			if len(pieces) < 2 || len(pieces) > 10 {
				t.Fatalf("got %d pieces: %q", len(pieces), pieces)
			}
			for i, p := range pieces {
				if utf16.Len(p) > 100 {
					t.Errorf("piece %d has %d characters", i, utf16.Len(p))
				}
				if i > 0 && !strings.HasPrefix(p, tt.start) {
					t.Errorf("piece %d starts %q, want %q", i, p, tt.start)
				}
				if i < len(pieces)-1 && !strings.HasSuffix(p, tt.end) {
					t.Errorf("piece %d ends %q, want %q", i, p, tt.end)
				}
			}
		})
	}
}

// A code block is closed and opened again in every message, so a fence as long
// as a message can be no code block.
func TestSplitMarkdownWithAnEndlessFence(t *testing.T) {
	for name, line := range map[string]string{
		"backticks": strings.Repeat("`", 30_000),
		"tildes":    strings.Repeat("~", 30_000),
		"quotes":    strings.Repeat(">", 30_000) + "```",
	} {
		if n := len(splitMarkdown(line, maxMarkdownText)); n > 4 {
			t.Errorf("%s: %d messages, want 3 or 4", name, n)
		}
	}
}

func TestNamesInCodeAreNoMentions(t *testing.T) {
	for _, md := range []string{
		"````md\n```java\n@Override\n```\n````\nThanks @bob",
		"~~~\n@Override\n~~~\nThanks @bob",
		"Thanks @bob\n\n```java\n@Override",
		"- ```java\n  @Override\n\nThanks @bob",
		"- a\n\n  1. ```java\n     @Override\n  - thanks @bob",
		"  ```java\n    ```\n@Override\n```\nThanks @bob",
		"- - -\n\n  ```java\n@Override\n  ```\nThanks @bob",
		"- * * *\n\n  ```java\n  @Override\n\nThanks @bob",
		"> -\t```java\n>   @Override\n>   ```\nThanks @bob",
		"-\t```java\n    @Override\n\n  Thanks @bob",
	} {
		b := newTestBot(t, Config{})
		if _, err := b.adapter.PostMessage(t.Context(), "slack:C1:", chat.Markdown(md)); err != nil {
			t.Fatal(err)
		}
		got := b.api.callsTo("chat.postMessage")[0].Args.Get("markdown_text")
		if want := strings.Replace(md, "@bob", "<@bob>", 1); got != want {
			t.Errorf("posted %q, want %q", got, want)
		}
	}
}

func TestFilesThatCannotBeSentAreErrors(t *testing.T) {
	b := newTestBot(t, Config{})
	files := chat.PostableMessage{Body: chat.TextBody("see"), Files: []chat.FileUpload{{Filename: "a.txt", Data: []byte("a")}}}
	byURL := chat.PostableMessage{Body: chat.TextBody("see"), Attachments: []chat.Attachment{{URL: "https://x.com/a.png"}}}
	const thread = "slack:C1:1700000000.000100"
	_, post := b.adapter.PostMessage(t.Context(), thread, byURL)
	_, edit := b.adapter.EditMessage(t.Context(), thread, "1700000000.000200", files)
	_, ephemeral := b.adapter.PostEphemeral(t.Context(), thread, "U1", files)
	_, scheduled := b.adapter.ScheduleMessage(t.Context(), thread, byURL, time.Now().Add(time.Hour))
	for name, err := range map[string]error{"post": post, "edit": edit, "ephemeral": ephemeral, "scheduled": scheduled} {
		if !errors.Is(err, chat.ErrNotSupported) {
			t.Errorf("%s: err = %v, want ErrNotSupported", name, err)
		}
	}
}

func TestScheduleMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	now := time.Unix(1_700_000_000, 0)
	b.adapter.now = func() time.Time { return now }
	if _, err := b.adapter.ScheduleMessage(t.Context(), "slack:C1:", chat.Text("hi"), now.Add(900*time.Millisecond)); err == nil {
		t.Error("scheduled a message for the current second")
	}
	if _, err := b.adapter.ScheduleMessage(t.Context(), "slack:C1:", chat.PostableMessage{Body: chat.MarkdownBody(strings.Repeat("x", maxMarkdownText+1))}, now.Add(time.Hour)); !errors.Is(err, ErrTooLong) {
		t.Errorf("a long message: err = %v, want ErrTooLong", err)
	}
	if _, err := b.adapter.ScheduleMessage(t.Context(), "slack:C1:", chat.Text("hi"), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	calls := b.api.callsTo("chat.scheduleMessage")
	if len(calls) != 1 || calls[0].Args.Get("unfurl_links") != "false" || calls[0].Args.Get("unfurl_media") != "false" {
		t.Errorf("scheduleMessage calls = %v, want one that does not unfurl", calls)
	}
}

func TestChannelMessageWithFilesOfUnknownTS(t *testing.T) {
	b := newTestBot(t, Config{})
	b.adapter.client.shareWaits = nil
	b.api.respond("files.getUploadURLExternal", func(url.Values) any {
		return map[string]any{"ok": true, "upload_url": b.api.srv.URL + "/upload/F1", "file_id": "F1"}
	})
	sent, err := b.adapter.PostChannelMessage(t.Context(), "slack:C1", chat.PostableMessage{Files: []chat.FileUpload{{Filename: "a", Data: []byte("a")}}})
	if err != nil {
		t.Fatal(err)
	}
	if sent.ID != "file-F1" || sent.ThreadID != "slack:C1:" {
		t.Errorf("sent = %+v, want the channel as its thread", sent)
	}
}

func TestBrokenEphemeralIDsAreErrors(t *testing.T) {
	b := newTestBot(t, Config{})
	for _, id := range []string{"ephemeral:1.1", "ephemeral:1.1:!", "ephemeral:1.1:e30="} {
		if _, err := b.adapter.EditMessage(t.Context(), "slack:C1:1.0", id, chat.Text("x")); err == nil {
			t.Errorf("EditMessage(%q) succeeded", id)
		}
		if err := b.adapter.DeleteMessage(t.Context(), "slack:C1:1.0", id); err == nil {
			t.Errorf("DeleteMessage(%q) succeeded", id)
		}
	}
	if n := len(b.api.callsTo("chat.update")) + len(b.api.callsTo("chat.delete")); n != 0 {
		t.Errorf("%d calls to Slack with a broken ID", n)
	}
}

func TestSuggestedPromptsForAConversation(t *testing.T) {
	b := newTestBot(t, Config{AgentView: true})
	if err := b.adapter.SetSuggestedPrompts(t.Context(), "slack:D1:", "", []SuggestedPrompt{{Title: "a", Message: "b"}}); err != nil {
		t.Fatal(err)
	}
	if args := b.api.callsTo("assistant.threads.setSuggestedPrompts")[0].Args; args.Has("thread_ts") {
		t.Errorf("args = %v, want no thread_ts", args)
	}
}

func TestUploadIsNotAnErrorOnceTheFileIsShared(t *testing.T) {
	for name, info := range map[string]map[string]any{
		"no files:read scope": {"ok": false, "error": "missing_scope"},
		"Slack fails":         {"ok": false, "error": "internal_error"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			b.adapter.client.shareWaits = []time.Duration{0}
			b.api.respond("files.getUploadURLExternal", func(url.Values) any {
				return map[string]any{"ok": true, "upload_url": b.api.srv.URL + "/upload", "file_id": "F1"}
			})
			b.api.respond("files.info", func(url.Values) any { return info })
			m := chat.PostableMessage{Body: chat.TextBody("report"), Files: []chat.FileUpload{{Filename: "a.txt", Data: []byte("a")}}}
			sent, err := b.adapter.PostMessage(t.Context(), "slack:C1:1.1", m)
			if err != nil || sent.ID != "file-F1" {
				t.Errorf("sent %+v, %v; want file-F1", sent, err)
			}
		})
	}
}

func TestLongPostThatFailsHalfwayReturnsWhatWasSent(t *testing.T) {
	for _, tt := range []struct {
		name string
		m    chat.PostableMessage
		arg  string // holds the message's text
	}{
		{"Markdown", chat.Markdown(strings.Repeat("line\n", 3000)), "markdown_text"},
		{"text", chat.Text(strings.Repeat("# a *b*\n", 8000)), "text"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			n := 0
			b.api.respond("chat.postMessage", func(url.Values) any {
				if n++; n == 2 {
					return map[string]any{"ok": false, "error": "is_archived"}
				}
				return map[string]any{"ok": true, "ts": "1.1"}
			})
			sent, err := b.adapter.PostChannelMessage(t.Context(), "slack:C1", tt.m)
			if sent == nil || sent.ID != "1.1" || sent.ThreadID != "slack:C1:1.1" || sent.Delivered == nil {
				t.Fatalf("sent = %+v, want the first message", sent)
			}
			want := strings.TrimSpace(b.api.callsTo("chat.postMessage")[0].Args.Get(tt.arg))
			if got := strings.TrimSpace(markdown.FromMarkdownToPlainText(*sent.Delivered)); want == "" || got != want {
				t.Errorf("Delivered %.60q (%d bytes), want the first message's %.60q (%d)", got, len(got), want, len(want))
			}
			if perr, ok := errors.AsType[*chat.PlatformError](err); !ok || perr.Code != "is_archived" {
				t.Errorf("err = %v, want is_archived", err)
			}
		})
	}
}

func TestLongPlainTextStaysAsTyped(t *testing.T) {
	tests := map[string]string{
		"list":  strings.Repeat("x", maxPlainText-10) + "\n- a\n    tail of the item",
		"table": "| A | B |\n|---|---|\n" + strings.Repeat("| 1 | 2 |\n", 4500) + "| 3 | 4 |",
	}
	for name, text := range tests {
		b := newTestBot(t, Config{})
		if _, err := b.adapter.PostMessage(t.Context(), "slack:C1:", chat.Text(text)); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range b.api.callsTo("chat.postMessage") {
			got = append(got, c.Args.Get("text"))
		}
		if len(got) != 2 || strings.Join(got, "\n") != text {
			t.Errorf("%s: %d messages, the last starting %.40q, want the text cut in two", name, len(got), got[len(got)-1])
		}
	}
}

func TestSplitMarkdownReadsLikeTheWhole(t *testing.T) {
	blocks := []string{
		"alpha beta gamma\n", "p1 @bob\nq2 r3\n", "- item one\n- item two\n  more\n",
		"1. first\n   - nested deep\n   - nested b\n2. second\n",
		"- a\n    - b\n        - c\n        - d\n            - e\n    - f\n- g\n",
		"```go\nx := 1\n    y := 2\n\n- z\n```\n", "- step\n  ```sh\n  run a\n    run b\n  - c\n  ```\n- next\n",
		"1. step\n\n   ```\n   aa\n\n   # bb\n   ```\n\n2. more\n", "- a\n  - b\n    ```\n    deep\n      deeper\n    ```\n    after\n",
		"- a\n  - b\n    - c\n      - d\n        - e\n          ```\n          deep\n          code\n          ```\n",
		"> quote a\n> quote b\n", "> ```\n> code a\n> - code b\n> ```\n", "# head\n", "long " + strings.Repeat("w", 150) + "\n", "~~~\n```\nin\n```\n~~~\n",
	}
	words := func(md string) string { return strings.Join(strings.Fields(markdown.FromMarkdownToPlainText(md)), "") }
	for seed := range uint64(2000) {
		r := rand.New(rand.NewPCG(seed, 0))
		var b strings.Builder
		for range 2 + r.IntN(8) {
			b.WriteString(blocks[r.IntN(len(blocks))] + "\n")
		}
		md, limit, got := b.String(), 60+r.IntN(100), ""
		pieces := splitMarkdown(md, limit)
		for _, p := range pieces {
			got += words(p)
			if n := utf16.Len(p); n > limit {
				t.Fatalf("seed %d: a piece of %d characters, over %d", seed, n, limit)
			}
		}
		if want := words(md); got != want {
			t.Fatalf("seed %d: pieces %q\nread %q\nwant %q", seed, pieces, got, want)
		}
	}
}

func TestLongPlainTextIsSplit(t *testing.T) {
	b := newTestBot(t, Config{})
	text := strings.Repeat("a line of a log\n", 3000) // 48,000 characters
	if _, err := b.adapter.PostMessage(t.Context(), "slack:C1:1.1", chat.Text(text)); err != nil {
		t.Fatal(err)
	}
	posts := b.api.callsTo("chat.postMessage")
	if len(posts) != 2 {
		t.Fatalf("%d messages, want 2", len(posts))
	}
	if got := strings.Count(posts[0].Args.Get("text")+"\n"+posts[1].Args.Get("text"), "a line of a log"); got != 3000 {
		t.Errorf("messages hold %d lines, want 3000", got)
	}
	if _, err := b.adapter.EditMessage(t.Context(), "slack:C1:1.1", "1.2", chat.Text(text)); !errors.Is(err, ErrTooLong) {
		t.Errorf("edit: err = %v, want ErrTooLong", err)
	}
}

func TestEditsStayWithinSlacksLimitOnText(t *testing.T) {
	b := newTestBot(t, Config{})
	long := strings.Repeat("word ", 1000)
	m := chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Children: []card.Child{card.Text{Content: long[:2500]}, card.Text{Content: long[:2500]}}}}}
	if _, err := b.adapter.EditMessage(t.Context(), "slack:C1:1.1", "1.2", m); err != nil {
		t.Errorf("a card whose fallback text is long: %v", err)
	}
	if _, err := b.adapter.EditMessage(t.Context(), "slack:C1:1.1", "1.2", chat.Text(long)); !errors.Is(err, ErrTooLong) {
		t.Errorf("a text of %d characters: err = %v, want ErrTooLong", len(long), err)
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
