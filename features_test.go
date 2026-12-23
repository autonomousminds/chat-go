package chat_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/chattest"
)

func TestPlatformThatCanOnlyPost(t *testing.T) {
	ctx := t.Context()
	platform := chattest.New("test")
	bot, _ := newBot(t, postOnly{platform}, chat.Concurrency{})
	th := thread(t, bot, "test:C1:T1")

	m, err := th.Post(ctx, chat.Text("hi"))
	if err != nil {
		t.Fatal(err)
	}
	_, editErr := m.Edit(ctx, chat.Text("hello"))
	plan := chat.NewPlan(chat.PlanText("Deploy"))
	if err := th.PostPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	_, planErr := plan.AddTask(ctx, chat.AddTaskOptions{Title: chat.PlanText("Build")})
	for name, err := range map[string]error{
		"Edit":           editErr,
		"Delete":         m.Delete(ctx),
		"AddReaction":    m.AddReaction(ctx, chat.EmojiHeart),
		"RemoveReaction": m.RemoveReaction(ctx, chat.EmojiHeart),
		"Plan.AddTask":   planErr,
	} {
		if !errors.Is(err, chat.ErrNotSupported) {
			t.Errorf("%s = %v, want ErrNotSupported", name, err)
		}
	}
	if err := th.StartTyping(ctx, "Thinking"); err != nil {
		t.Errorf("StartTyping = %v", err)
	}
}

// Without editing, a reply appears once, when it is complete.
func TestStreamToAPlatformThatCanOnlyPost(t *testing.T) {
	platform := chattest.New("test")
	bot, _ := newBot(t, postOnly{platform}, chat.Concurrency{})
	th := thread(t, bot, "test:C1:T1")
	if _, err := th.Stream(t.Context(), chat.TextChunks(text("Hello ", "**world**")), chat.StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	failing := func(yield func(string, error) bool) {
		if yield("Half an", nil) {
			yield("", errModel)
		}
	}
	if m, err := th.Stream(t.Context(), chat.TextChunks(failing), chat.StreamOptions{}); !errors.Is(err, errModel) || m == nil {
		t.Errorf("failed stream = %+v, %v", m, err)
	}
	if m, err := th.Stream(t.Context(), chat.TextChunks(text(" ")), chat.StreamOptions{}); err != nil || m.ID != "" {
		t.Errorf("stream without text = %+v, %v", m, err)
	}
	posts := platform.Posts()
	if len(posts) != 2 || posts[0].Message.Body != chat.MarkdownBody("Hello **world**") || posts[1].Message.Body != chat.MarkdownBody("Half an") {
		t.Errorf("posted %+v", posts)
	}
}

// Some platforms, such as X, replace an edited message with a new one.
func TestEditThatGivesTheMessageANewID(t *testing.T) {
	ctx := t.Context()
	a := renaming{chattest.New("test")}
	bot, _ := newBot(t, a, chat.Concurrency{})
	th := thread(t, bot, "test:C1:T1")
	m, err := th.Post(ctx, chat.Text("one"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"two", "three"} {
		if m, err = m.Edit(ctx, chat.Text(s)); err != nil {
			t.Fatal(err)
		}
	}
	plan := chat.NewPlan(chat.PlanText("Deploy"))
	if err := th.PostPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"Build", "Release"} {
		if _, err := plan.AddTask(ctx, chat.AddTaskOptions{Title: chat.PlanText(title)}); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"sent1", "sent1+", "sent2", "sent2+"}
	edits := a.Edits()
	for i, e := range edits {
		if i < len(want) && e.MessageID != want[i] {
			t.Errorf("edit %d is of %q, want %q", i, e.MessageID, want[i])
		}
	}
	if len(edits) != len(want) || m.ID != "sent1++" {
		t.Errorf("%d edits, the message is now %q", len(edits), m.ID)
	}
}

// The thread and ID an edit returns belong together: Telegram knows a message
// of @news by the channel's number after an edit.
func TestEditThatNamesTheThreadDifferently(t *testing.T) {
	ctx := t.Context()
	a := &moving{Adapter: chattest.New("test")}
	bot, _ := newBot(t, a, chat.Concurrency{})
	th := thread(t, bot, "test:C1:news")
	m, err := th.Post(ctx, chat.Text("one"))
	if err != nil {
		t.Fatal(err)
	}
	if m, err = m.Edit(ctx, chat.Text("two")); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete(ctx); err != nil {
		t.Errorf("deleting an edited message: %v", err)
	}
	plan := chat.NewPlan(chat.PlanText("Deploy"))
	if err := th.PostPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"Build", "Release"} {
		if _, err := plan.AddTask(ctx, chat.AddTaskOptions{Title: chat.PlanText(title)}); err != nil {
			t.Errorf("adding %s: %v", title, err)
		}
	}
	if _, err := th.Stream(ctx, chat.TextChunks(text("Hello")), chat.StreamOptions{}); err != nil {
		t.Errorf("Stream = %v", err)
	}
}

// A body that says nothing is as good as none, so the files go out alone.
func TestFilesWithAnEmptyBody(t *testing.T) {
	platform := chattest.New("test")
	bot, _ := newBot(t, platform, chat.Concurrency{})
	th := thread(t, bot, "test:C1:T1")
	bodies := []chat.Body{nil, chat.TextBody(""), chat.MarkdownBody(""), chat.ASTBody{}, chat.CardBody{}, chat.NativeBody{}}
	for _, b := range bodies {
		if _, err := th.Post(t.Context(), chat.PostableMessage{Body: b}); err == nil {
			t.Errorf("posting only %#v succeeded", b)
		}
		m := chat.PostableMessage{Body: b, Files: []chat.FileUpload{{Filename: "report.csv", Data: []byte("a,b")}}}
		if _, err := th.Post(t.Context(), m); err != nil {
			t.Errorf("posting a file and %#v: %v", b, err)
		}
	}
	posts := platform.Posts()
	if len(posts) != len(bodies) {
		t.Fatalf("%d posts, want %d", len(posts), len(bodies))
	}
	for i, p := range posts {
		if p.Message.Body != nil || len(p.Message.Files) != 1 {
			t.Errorf("post %d = %+v", i, p.Message)
		}
	}
}

// Stopping a turn stops the post of a complete reply, unless that is done within
// a second, but not that of what had arrived when the turn was stopped.
func TestCancelledStreamToAPlatformThatCanOnlyPost(t *testing.T) {
	for _, tt := range []struct {
		takes  time.Duration
		posted bool
	}{{900 * time.Millisecond, true}, {time.Hour, false}} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			a := &contextual{Adapter: chattest.New("test"), takes: tt.takes, posting: cancel}
			bot, _ := newBot(t, postOnly{a}, chat.Concurrency{})
			m, err := thread(t, bot, "test:C1:T1").Stream(ctx, chat.TextChunks(text("Hello")), chat.StreamOptions{})
			if (m != nil) != tt.posted || errors.Is(err, context.Canceled) == tt.posted {
				t.Errorf("stopped during a post that takes %v: %+v, %v", tt.takes, m, err)
			}
			shutdown(t, bot)
		})
	}

	a := &contextual{Adapter: chattest.New("test"), posting: func() {}}
	bot, _ := newBot(t, postOnly{a}, chat.Concurrency{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := func(yield func(string, error) bool) {
		if yield("Half an", nil) {
			cancel()
			yield(" answer", nil)
		}
	}
	m, err := thread(t, bot, "test:C1:T1").Stream(ctx, chat.TextChunks(stopped), chat.StreamOptions{})
	if !errors.Is(err, context.Canceled) || m == nil || !a.deadline {
		t.Errorf("stopped while streaming: %+v, %v; the post had a deadline: %v", m, err, a.deadline)
	}
}

var errModel = errors.New("model failed")

// postOnly is a platform with none of the optional features.
type postOnly struct{ chat.Adapter }

// renaming is a platform where an edit gives the message a new ID.
type renaming struct{ *chattest.Adapter }

func (a renaming) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	sent, err := a.Adapter.EditMessage(ctx, threadID, messageID, m)
	if err != nil {
		return nil, err
	}
	sent.ID += "+"
	return sent, nil
}

// moving is a platform where an edit answers with another name for the
// thread, and its message IDs work only together with that name.
type moving struct{ *chattest.Adapter }

func (a *moving) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	if err := a.check(threadID, messageID); err != nil {
		return nil, err
	}
	sent, err := a.Adapter.EditMessage(ctx, threadID, messageID, m)
	if err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: "100/" + strings.TrimPrefix(sent.ID, "100/"), ThreadID: "test:C1:100"}, nil
}

func (a *moving) DeleteMessage(ctx context.Context, threadID, messageID string) error {
	if err := a.check(threadID, messageID); err != nil {
		return err
	}
	return a.Adapter.DeleteMessage(ctx, threadID, messageID)
}

func (a *moving) check(threadID, messageID string) error {
	if strings.HasPrefix(messageID, "100/") != strings.HasSuffix(threadID, ":100") {
		return fmt.Errorf("message %s is not in %s", messageID, threadID)
	}
	return nil
}

// contextual is a platform whose posts heed their context.
type contextual struct {
	chat.Adapter
	posting  func() // called at the start of a post
	takes    time.Duration
	deadline bool // whether the last post had one
}

func (a *contextual) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	a.posting()
	_, a.deadline = ctx.Deadline()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(a.takes):
	}
	return a.Adapter.PostMessage(ctx, threadID, m)
}
