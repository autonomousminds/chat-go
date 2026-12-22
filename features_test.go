package chat_test

import (
	"context"
	"errors"
	"testing"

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
