package chattest_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestFailNext(t *testing.T) {
	refused := errors.New("refused")
	a := chattest.New("test")
	a.FailNext(refused, nil, refused)

	if _, err := a.PostMessage(t.Context(), "test:C1:T1", chat.Text("one")); !errors.Is(err, refused) {
		t.Errorf("first post: %v", err)
	}
	sent, err := a.PostMessage(t.Context(), "test:C1:T1", chat.Text("two"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.EditMessage(t.Context(), "test:C1:T1", sent.ID, chat.Text("three")); !errors.Is(err, refused) {
		t.Errorf("first edit: %v", err)
	}
	if _, err := a.EditMessage(t.Context(), "test:C1:T1", sent.ID, chat.Text("four")); err != nil {
		t.Errorf("second edit: %v", err)
	}
	if posts, edits := len(a.Posts()), len(a.Edits()); posts != 1 || edits != 1 {
		t.Errorf("recorded %d posts and %d edits, want only the one of each that worked", posts, edits)
	}
}

// A bot's test can check what the bot does when the platform is down.
func ExampleAdapter_FailNext() {
	ctx := context.Background()
	a := chattest.New("test")
	bot, err := chat.New(ctx, chat.Config{
		Adapters: []chat.Adapter{a},
		State:    memory.New(),
		OnError:  func(_ context.Context, err error) { fmt.Println("reported:", err) },
	})
	if err != nil {
		fmt.Println(err)
		return
	}
	bot.OnDirectMessage(func(ctx context.Context, t *chat.Thread, _ *chat.Message) error {
		_, err := t.Post(ctx, chat.Text("hi"))
		return err
	})
	a.FailNext(errors.New("platform is down"))
	a.Receive(ctx, "test:D1:T1", "hello")
	if err := bot.Shutdown(ctx); err != nil {
		fmt.Println(err)
	}
	fmt.Println("posts:", len(a.Posts()))
	// Output:
	// reported: platform is down
	// posts: 0
}
