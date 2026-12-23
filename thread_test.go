package chat_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestPostSucceedsWhenWhatFollowsFails(t *testing.T) {
	ctx := t.Context()
	a := newFullAdapter()
	a.TraitsValue.PersistThreadHistory = true
	a.stopTypingErr = errPlatform
	errs := &errorLog{}
	bot, _ := newFullBot(t, a, chat.Config{State: brokenHistory{memory.New()}, OnError: errs.add})
	th := thread(t, bot, "test:C1:T1")
	if err := th.StartTyping(ctx, "Thinking"); err != nil {
		t.Fatal(err)
	}
	sent, err := th.Post(ctx, chat.Text("hi"))
	if err != nil || sent == nil || sent.Text != "hi" {
		t.Fatalf("Post = %v, %v; the message is out, so want it and no error", sent, err)
	}
	got := errs.all()
	if len(got) != 4 || !errors.Is(got[0], errPlatform) || !errors.Is(got[3], errStore) {
		t.Errorf("OnError got %v, want the typing and the history failure, of three tries", got)
	}
}

// Platforms split long messages, so a send can fail part-way.
func TestPartialSendReturnsTheMessageAndTheError(t *testing.T) {
	ctx := t.Context()
	a := newFullAdapter()
	a.sendErr = errPlatform
	a.TraitsValue.PersistThreadHistory = true
	bot, state := newFullBot(t, a, chat.Config{})
	th := thread(t, bot, "test:C1:T1")
	ch, _ := bot.Channel("test:C1")
	for name, send := range map[string]func() (*chat.PostedMessage, error){
		"Post":         func() (*chat.PostedMessage, error) { return th.Post(ctx, chat.Text("hi")) },
		"Reply":        func() (*chat.PostedMessage, error) { return th.Reply(ctx, &chat.Message{ID: "m1"}, chat.Text("hi")) },
		"Channel.Post": func() (*chat.PostedMessage, error) { return ch.Post(ctx, chat.Text("hi")) },
		"Stream": func() (*chat.PostedMessage, error) {
			return th.Stream(ctx, chat.TextChunks(text("hi")), chat.StreamOptions{})
		},
	} {
		sent, err := send()
		if !errors.Is(err, errPlatform) || sent == nil || sent.Text != "hi" {
			t.Errorf("%s = %v, %v; want what was sent and the error", name, sent, err)
		}
	}
	// Nobody knows which part went out, so the history leaves it out. What a
	// stream sent is known.
	if ms, err := chat.ThreadHistory(ctx, state, th.ID(), 0); err != nil || len(ms) != 1 {
		t.Errorf("history has %d messages, %v; want the stream's only", len(ms), err)
	}
	a.delivered = new("the **first** half")
	if sent, err := th.Post(ctx, chat.Text("both halves")); !errors.Is(err, errPlatform) || sent.Text != "the first half" {
		t.Errorf("Post = %v, %v; want the part the adapter says it sent", sent, err)
	}
	if ms, err := chat.ThreadHistory(ctx, state, th.ID(), 1); err != nil || ms[0].Text != "the first half" {
		t.Errorf("history ends with %v, %v; want the part that was sent", ms, err)
	}
	a.delivered = new("")
	if sent, err := th.Post(ctx, chat.Text("only the file arrived")); !errors.Is(err, errPlatform) || sent == nil || sent.Text != "" {
		t.Errorf("Post = %v, %v; want a message without text", sent, err)
	}
	a.nothingSent = true
	for name, send := range map[string]func() (*chat.PostedMessage, error){
		"Post":         func() (*chat.PostedMessage, error) { return th.Post(ctx, chat.Text("hi")) },
		"Reply":        func() (*chat.PostedMessage, error) { return th.Reply(ctx, &chat.Message{ID: "m1"}, chat.Text("hi")) },
		"Channel.Post": func() (*chat.PostedMessage, error) { return ch.Post(ctx, chat.Text("hi")) },
		"Stream": func() (*chat.PostedMessage, error) {
			return th.Stream(ctx, chat.TextChunks(text("hi")), chat.StreamOptions{})
		},
	} {
		if sent, err := send(); !errors.Is(err, errPlatform) || sent != nil {
			t.Errorf("%s = %v, %v; want no message and the error", name, sent, err)
		}
	}
}

func TestFallbackStream(t *testing.T) {
	errModel := errors.New("model overloaded")
	none := ""
	tests := []struct {
		name        string
		chunks      []string
		err         error
		placeholder *string
		posts       []string
		final       string // the last edit; "" when there is none
		deleted     int
	}{
		{name: "replaces the placeholder", chunks: []string{"Hello ", "**you**"}, posts: []string{"..."}, final: "Hello **you**"},
		{name: "without a placeholder", chunks: []string{"\n", "Hi"}, placeholder: &none, posts: []string{"\nHi"}},
		{name: "waits for more than markup", chunks: []string{"#", " Title"}, placeholder: &none, posts: []string{"# Title"}},
		{name: "keeps what arrived", chunks: []string{"Half"}, err: errModel, posts: []string{"..."}, final: "Half"},
		{name: "removes a placeholder nothing replaced", err: errModel, posts: []string{"..."}, deleted: 1},
		{name: "posts nothing when nothing arrived", err: errModel, placeholder: &none},
		{name: "blanks the placeholder of an empty reply", posts: []string{"..."}, final: " "},
		{name: "posts nothing for an empty reply", placeholder: &none},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := chattest.New("test")
			bot, _ := newBot(t, a, chat.Concurrency{})
			chunks := func(yield func(string, error) bool) {
				for _, c := range tt.chunks {
					if !yield(c, nil) {
						return
					}
				}
				if tt.err != nil {
					yield("", tt.err)
				}
			}
			sent, err := thread(t, bot, "test:C1:T1").Stream(t.Context(), chat.TextChunks(chunks), chat.StreamOptions{Placeholder: tt.placeholder, UpdateInterval: time.Hour})
			if !errors.Is(err, tt.err) || (tt.err == nil) != (err == nil) {
				t.Errorf("error = %v, want %v", err, tt.err)
			}
			if gone := tt.err != nil && len(tt.chunks) == 0; (sent == nil) != gone {
				t.Errorf("message = %v", sent)
			}
			if got := contents(a.Posts()); !slices.Equal(got, tt.posts) {
				t.Errorf("posts = %q, want %q", got, tt.posts)
			}
			final := ""
			if e := contents(a.Edits()); len(e) > 0 {
				final = e[len(e)-1]
			}
			if final != tt.final || len(a.Deletes()) != tt.deleted {
				t.Errorf("last edit = %q, %d deletes; want %q, %d", final, len(a.Deletes()), tt.final, tt.deleted)
			}
		})
	}
}

func TestFallbackStreamSurvivesFailingEdits(t *testing.T) {
	a := newFullAdapter()
	a.noStreaming = true
	bot, _ := newFullBot(t, a, chat.Config{StreamingUpdateInterval: time.Millisecond})
	edits := func() int { a.mu.Lock(); defer a.mu.Unlock(); return a.editCalls }
	setErr := func(err error) { a.mu.Lock(); defer a.mu.Unlock(); a.editErr = err }
	setErr(errPlatform)
	chunks := func(yield func(string, error) bool) {
		if !yield("One.\n\n", nil) {
			return
		}
		waitFor(t, func() bool { return edits() >= 2 }) // it tries again
		setErr(&chat.RateLimitError{RetryAfter: time.Hour})
		n := edits()
		waitFor(t, func() bool { return edits() > n })
		n = edits()
		time.Sleep(20 * time.Millisecond)
		if got := edits(); got > n {
			t.Errorf("%d edits while rate limited", got-n)
		}
		setErr(nil)
		yield("Two.", nil)
	}
	sent, err := thread(t, bot, "test:C1:T1").Stream(t.Context(), chat.TextChunks(chunks), chat.StreamOptions{})
	if err != nil || sent.Text != "One.\n\nTwo." && sent.Text != "One.\nTwo." {
		t.Errorf("Stream = %+v, %v", sent, err)
	}
}

// A platform may refuse the last edit for good, as Slack does when the reply
// has become longer than a message. The reply is then posted instead.
func TestStreamWhoseLastEditFails(t *testing.T) {
	limited := &chat.RateLimitError{RetryAfter: time.Hour}
	for name, tt := range map[string]struct {
		editErr, postErr error
		posts, deletes   int
		text             string
		partSent         bool
	}{
		"too long":     {errPlatform, nil, 2, 1, "One.\n\nTwo.", false},
		"rate limited": {limited, nil, 1, 0, "One.", false},
		"all fails":    {errPlatform, errStore, 2, 0, "One.", false},
		"part sent":    {errPlatform, errStore, 2, 0, "One.", true},
	} {
		t.Run(name, func(t *testing.T) {
			a := newFullAdapter()
			a.noStreaming, a.nothingSent = true, !tt.partSent
			bot, _ := newFullBot(t, a, chat.Config{StreamingUpdateInterval: time.Millisecond})
			chunks := func(yield func(string, error) bool) {
				if !yield("One.\n\n", nil) {
					return
				}
				waitFor(t, func() bool { return len(a.Edits()) > 0 })
				a.mu.Lock()
				a.editErr, a.sendErr = tt.editErr, tt.postErr
				a.mu.Unlock()
				yield("Two.", nil)
			}
			sent, err := thread(t, bot, "test:C1:T1").Stream(t.Context(), chat.TextChunks(chunks), chat.StreamOptions{})
			if sent == nil || strings.TrimSpace(sent.Text) != tt.text || a.postCalls != tt.posts || len(a.Deletes()) != tt.deletes {
				t.Fatalf("Stream = %+v after %d posts and %d deletes", sent, a.postCalls, len(a.Deletes()))
			}
			if tt.deletes > 0 {
				if err != nil || a.Deletes()[0] == sent.ID {
					t.Errorf("error %v, deleted %v; want only the first message deleted", err, a.Deletes())
				}
			} else if !errors.Is(err, tt.editErr) || !errors.Is(err, tt.postErr) && tt.postErr != nil {
				t.Errorf("error = %v, want why each attempt failed", err)
			}
		})
	}
}

func TestCancelledStreamKeepsWhatArrived(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	errStop := errors.New("user pressed stop")
	ctx, cancel := context.WithCancelCause(t.Context())
	// Like a model client called with ctx, chunks stops waiting when it ends.
	chunks := func(yield func(string, error) bool) {
		if yield("Half an ans", nil) {
			cancel(errStop)
			<-ctx.Done()
			yield("", ctx.Err())
		}
	}
	sent, err := thread(t, bot, "test:C1:T1").Stream(ctx, chat.TextChunks(chunks), chat.StreamOptions{})
	if !errors.Is(err, errStop) || sent == nil || sent.Text != "Half an ans" {
		t.Errorf("Stream = %v, %v; want the text so far and why it stopped", sent, err)
	}
}

// The turn is stopped while the platform is busy, and the model client then
// ends its stream without an error. That must not look like a whole reply.
func TestCancelledStreamIsAnErrorWhenItsSourceJustEnds(t *testing.T) {
	bot, _ := newBot(t, chattest.New("test"), chat.Concurrency{})
	th := thread(t, bot, "test:C1:T1")
	for range 20000 { // which of the two ends is noticed first is up to the scheduler
		ctx, cancel := context.WithCancel(t.Context())
		chunks := func(yield func(string, error) bool) {
			for ctx.Err() == nil && yield("Half", nil) {
				cancel()
			}
		}
		if _, err := th.Stream(ctx, chat.TextChunks(chunks), chat.StreamOptions{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("Stream error = %v, want %v", err, context.Canceled)
		}
	}
}

// Many platforms refuse a blank message, so the placeholder of a reply
// without text goes away instead.
func TestEmptyReplyOnAPlatformThatRefusesBlankMessages(t *testing.T) {
	a := newFullAdapter()
	a.noStreaming, a.editErr = true, errPlatform
	a.TraitsValue.PersistThreadHistory = true
	bot, state := newFullBot(t, a, chat.Config{})
	th := thread(t, bot, "test:C1:T1")
	sent, err := th.Stream(t.Context(), chat.TextChunks(text()), chat.StreamOptions{})
	if err != nil || sent == nil || sent.ID != "" || len(a.Deletes()) != 1 {
		t.Errorf("Stream = %+v, %v after deleting %v; want the placeholder deleted", sent, err, a.Deletes())
	}
	if ms, err := chat.ThreadHistory(t.Context(), state, th.ID(), 0); err != nil || len(ms) != 0 {
		t.Errorf("the history has %v, %v; want nothing, as nothing was said", ms, err)
	}
}

// The message a stopped stream returns has the text the adapter was given,
// not what the model produced after the stop.
func TestStoppedStreamLeavesOutWhatWasNotShown(t *testing.T) {
	for _, native := range []bool{true, false} {
		a := newFullAdapter()
		a.noStreaming, a.partial = !native, true
		bot, _ := newFullBot(t, a, chat.Config{})
		ctx, cancel := context.WithCancel(t.Context())
		chunks := func(yield func(string, error) bool) {
			if yield("Shown.", nil) {
				cancel()
				yield(" Unseen.", nil)
			}
		}
		sent, err := thread(t, bot, "test:C1:T1").Stream(ctx, chat.TextChunks(chunks), chat.StreamOptions{})
		if !errors.Is(err, context.Canceled) || sent == nil || sent.Text != "Shown." {
			t.Errorf("native %v: Stream = %+v, %v; want the text that was shown", native, sent, err)
		}
	}
}

// The rate limit hits the only edit, so the thread shows the placeholder.
func TestUnshownStreamIsNotInTheHistory(t *testing.T) {
	a := newFullAdapter()
	a.noStreaming, a.editErr = true, &chat.RateLimitError{}
	a.TraitsValue.PersistThreadHistory = true
	bot, state := newFullBot(t, a, chat.Config{})
	_, err := thread(t, bot, "test:C1:T1").Stream(t.Context(), chat.TextChunks(oneChunk("Hi.")), chat.StreamOptions{UpdateInterval: time.Hour})
	if !errors.Is(err, chat.ErrRateLimited) {
		t.Fatalf("Stream = %v, want the rate limit", err)
	}
	if ms, err := chat.ThreadHistory(t.Context(), state, "test:C1:T1", 0); err != nil || len(ms) != 0 {
		t.Errorf("the history has %v, %v; want nothing", ms, err)
	}
}

// Stop can come while the platform answers the first post.
func TestStreamStoppedDuringItsFirstPostIsOneMessage(t *testing.T) {
	for _, placeholder := range []string{"", "..."} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a := &slowPosts{Adapter: chattest.New("test"), onPost: cancel}
		bot, _ := newBotWith(t, a, chat.Config{})
		chunks := chat.TextChunks(func(yield func(string, error) bool) {
			_ = yield("Hello", nil) && yield("", ctx.Err())
		})
		_, err := thread(t, bot, "test:C1:T1").Stream(ctx, chunks, chat.StreamOptions{Placeholder: &placeholder})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("placeholder %q: error %v, want the cancellation", placeholder, err)
		}
		if left := len(a.Posts()) - len(a.Deletes()); left > 1 || placeholder != "" && len(a.Edits())+len(a.Deletes()) == 0 {
			t.Errorf("placeholder %q: %d messages, %d edits, %d deletions", placeholder, len(a.Posts()), len(a.Edits()), len(a.Deletes()))
		}
	}
}

func TestStreamDoesNotRepeatAPostThatWasCutShort(t *testing.T) {
	a := newFullAdapter()
	a.noStreaming, a.sendErr, a.delivered = true, errPlatform, new("One.")
	bot, _ := newFullBot(t, a, chat.Config{})
	none := ""
	sent, err := thread(t, bot, "test:C1:T1").Stream(t.Context(), chat.TextChunks(oneChunk("One. Two.")), chat.StreamOptions{Placeholder: &none})
	if !errors.Is(err, errPlatform) || sent == nil || sent.Text != "One." || a.postCalls != 1 {
		t.Errorf("Stream = %+v, %v after %d posts; want one post, and what it sent", sent, err, a.postCalls)
	}
}

func TestMissingFeedbackButtonsDoNotFailTheStream(t *testing.T) {
	a := newFullAdapter()
	a.noStreaming, a.editErr = true, errPlatform
	errs := &errorLog{}
	bot, _ := newFullBot(t, a, chat.Config{OnError: errs.add})
	none := ""
	sent, err := thread(t, bot, "test:C1:T1").Stream(t.Context(), chat.TextChunks(oneChunk("Done.")), chat.StreamOptions{Placeholder: &none, FeedbackButtons: true})
	if err != nil || sent == nil || sent.Text != "Done." || !errors.Is(errors.Join(errs.all()...), errPlatform) {
		t.Errorf("Stream = %+v, %v, reported %v; want success, and the failure reported", sent, err, errs.all())
	}
}

// A stream whose first words could not be posted is posted once it is complete.
func TestStreamWhoseFirstPostFailsIsPostedWhole(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	a.FailNext(errors.New("platform is down"))
	none := ""
	chunks := chat.TextChunks(func(yield func(string, error) bool) {
		_ = yield("Let", nil) && yield(" me explain", nil) && yield(" it all.", nil)
	})
	_, err := thread(t, bot, "test:C1:T1").Stream(t.Context(), chunks, chat.StreamOptions{Placeholder: &none})
	if err != nil {
		t.Fatal(err)
	}
	if posts := a.Posts(); len(posts) != 1 || posts[0].Message.Body != chat.MarkdownBody("Let me explain it all.") {
		t.Errorf("posts %+v", posts)
	}
}

// The platform is down for the last edit and for posting the reply instead of it.
func TestStreamWhoseEndMeetsAShortOutageIsWhole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := chattest.New("test")
		bot, _ := newBot(t, a, chat.Concurrency{})
		none := ""
		chunks := chat.TextChunks(func(yield func(string, error) bool) {
			if yield("One.", nil) {
				down := &chat.PlatformError{Adapter: "test", Op: "edit", StatusCode: 503}
				a.FailNext(down, down)
				yield(" Two.", nil)
			}
		})
		sent, err := thread(t, bot, "test:C1:T1").Stream(t.Context(), chunks, chat.StreamOptions{Placeholder: &none})
		if err != nil || sent == nil || sent.Text != "One. Two." {
			t.Errorf("Stream = %+v, %v; want the whole reply", sent, err)
		}
		if posts, edits := a.Posts(), a.Edits(); len(posts) != 1 || len(edits) != 1 || edits[0].Message.Body != chat.MarkdownBody("One. Two.") {
			t.Errorf("posts %+v, edits %+v; want one message, edited to the whole reply", posts, edits)
		}
		shutdown(t, bot)
	})
}

// A placeholder left behind would look like a reply that never comes.
func TestPlaceholderOfAFailedStreamGoesInAShortOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &downForDeletes{Adapter: chattest.New("test"), times: 2}
		bot, _ := newBotWith(t, a, chat.Config{})
		chunks := func(yield func(string, error) bool) { yield("", errModel) }
		_, err := thread(t, bot, "test:C1:T1").Stream(t.Context(), chat.TextChunks(chunks), chat.StreamOptions{})
		if len(a.Deletes()) != 1 || !errors.Is(err, errModel) {
			t.Errorf("%d placeholders deleted, error %v", len(a.Deletes()), err)
		}
		shutdown(t, bot)
	})
}

func TestStreamStopsWhileTheProducerIsBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, native := range []bool{true, false} {
			a := newFullAdapter()
			a.noStreaming, a.partial = !native, true
			bot, _ := newFullBot(t, a, chat.Config{})
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			ended := false
			chunks := func(yield func(string, error) bool) {
				defer func() { ended = true }()
				if yield("Half", nil) {
					time.Sleep(time.Second) // a client that does not know ctx
					if yield(" more", nil) {
						t.Error("the producer was asked for more")
					}
				}
			}
			start := time.Now()
			sent, err := thread(t, bot, "test:C1:T1").Stream(ctx, chat.TextChunks(chunks), chat.StreamOptions{})
			if d := time.Since(start); d != 50*time.Millisecond || !errors.Is(err, context.DeadlineExceeded) || sent == nil || sent.Text != "Half" {
				t.Errorf("native %v: Stream = %+v, %v after %v; want the text so far at the deadline", native, sent, err, d)
			}
			shutdown(t, bot)
			if !ended {
				t.Errorf("native %v: Shutdown did not wait for the producer", native)
			}
		}
	})
}

func TestPanicInAStreamIsItsError(t *testing.T) {
	producer := func(yield func(string, error) bool) {
		if yield("Half", nil) {
			panic("producer")
		}
	}
	slow := func(yield func(string, error) bool) {
		yield("Half", nil)
		time.Sleep(20 * time.Millisecond)
	}
	for name, tt := range map[string]struct {
		chunks    iter.Seq2[string, error]
		editPanic any
	}{
		"producer": {producer, nil},
		"edit":     {slow, "edit"},
	} {
		a := newFullAdapter()
		a.noStreaming, a.editPanic = true, tt.editPanic
		bot, _ := newFullBot(t, a, chat.Config{StreamingUpdateInterval: time.Millisecond})
		sent, err := thread(t, bot, "test:C1:T1").Stream(t.Context(), chat.TextChunks(tt.chunks), chat.StreamOptions{})
		p, ok := errors.AsType[*chat.PanicError](err)
		if !ok || p.Value != name || sent == nil {
			t.Errorf("%s: Stream = %+v, %v; want the message and a *PanicError", name, sent, err)
		}
	}
}

func TestUnsubscribeTakesEffectInTheHandler(t *testing.T) {
	a := chattest.New("test")
	bot, state := newBot(t, a, chat.Concurrency{})
	if err := state.Subscribe(t.Context(), "test:C1:T1"); err != nil {
		t.Fatal(err)
	}
	bot.OnSubscribedMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		before, err1 := th.IsSubscribed(ctx)
		err2 := th.Unsubscribe(ctx)
		after, err3 := th.IsSubscribed(ctx)
		if err := errors.Join(err1, err2, err3); err != nil || !before || after {
			t.Errorf("subscribed %v, then %v (%v)", before, after, err)
		}
		return nil
	})
	a.Receive(t.Context(), "test:C1:T1", "stop")
	shutdown(t, bot)
}

func TestEveryKindOfPostClearsTheTypingIndicator(t *testing.T) {
	a := newFullAdapter()
	bot, _ := newFullBot(t, a, chat.Config{})
	for name, post := range map[string]func(*chat.Thread) error{
		"reply": func(th *chat.Thread) error {
			_, err := th.Reply(t.Context(), &chat.Message{ID: "m1"}, chat.Text("hi"))
			return err
		},
		"ephemeral": func(th *chat.Thread) error {
			_, err := th.PostEphemeral(t.Context(), "U1", chat.Text("hi"), chat.EphemeralOptions{})
			return err
		},
	} {
		a.calls = nil
		th := thread(t, bot, "test:C1:T1")
		if err := errors.Join(th.StartTyping(t.Context(), ""), post(th)); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(a.calls, "stop typing test:C1:T1") {
			t.Errorf("%s: calls = %q, want the indicator cleared", name, a.calls)
		}
	}
}

func TestNativeStream(t *testing.T) {
	a := newFullAdapter()
	bot, _ := newFullBot(t, a, chat.Config{})
	chunks := func(yield func(chat.StreamChunk, error) bool) {
		_ = yield(chat.StreamChunk{Reasoning: "hmm"}, nil) && yield(chat.TextChunk("Hi"), nil)
	}
	for _, reasoning := range []bool{false, true} {
		a.TraitsValue.ReasoningChunks = reasoning
		a.streamed = nil
		sent, err := thread(t, bot, "test:C1:T1").Stream(t.Context(), chunks, chat.StreamOptions{})
		if err != nil || sent.Text != "Hi" {
			t.Fatalf("Stream = %v, %v", sent, err)
		}
		if got := len(a.streamed); got != 1 && !reasoning || got != 2 && reasoning {
			t.Errorf("adapter that shows reasoning=%v got %v", reasoning, a.streamed)
		}
	}
	if len(a.Posts()) != 0 {
		t.Error("a streaming adapter was also asked to post")
	}
}

func TestInvalidMessagesAreRefused(t *testing.T) {
	ctx := t.Context()
	a := newFullAdapter()
	bot, _ := newFullBot(t, a, chat.Config{})
	th := thread(t, bot, "test:C1:T1")
	ch, _ := bot.Channel("test:C1")
	for _, m := range []chat.PostableMessage{
		{}, chat.Text(""), chat.Markdown(""), chat.FromAST(nil), chat.CardMessage(nil), chat.NativeMessage(nil, "text"),
	} {
		_, postErr := th.Post(ctx, m)
		_, replyErr := th.Reply(ctx, &chat.Message{ID: "m1"}, m)
		_, channelErr := ch.Post(ctx, m)
		_, ephemeralErr := th.PostEphemeral(ctx, "U1", m, chat.EphemeralOptions{FallbackToDM: true})
		_, scheduleErr := th.Schedule(ctx, m, time.Now().Add(time.Hour))
		_, editErr := th.Posted(&chat.Message{ID: "m1"}).Edit(ctx, m)
		for _, err := range []error{postErr, replyErr, channelErr, ephemeralErr, scheduleErr, editErr} {
			if err == nil || !strings.Contains(err.Error(), "needs a Body, Files or Attachments") {
				t.Errorf("%+v: error = %v", m, err)
			}
		}
	}
	if len(a.Posts()) != 0 {
		t.Errorf("posted %v", a.Posts())
	}
	if _, err := th.Post(ctx, chat.PostableMessage{Files: []chat.FileUpload{{Filename: "a.txt"}}}); err != nil {
		t.Errorf("a message of files only: %v", err)
	}
	picture := []chat.Attachment{{Type: chat.AttachmentImage, URL: "https://example.com/a.png"}}
	for _, body := range []chat.Body{nil, chat.TextBody(""), chat.MarkdownBody("")} {
		if _, err := th.Post(ctx, chat.PostableMessage{Body: body, Attachments: picture}); err != nil {
			t.Errorf("a message of attachments only, with the body %#v: %v", body, err)
		}
	}
}

func TestReply(t *testing.T) {
	a := newFullAdapter()
	bot, _ := newFullBot(t, a, chat.Config{})
	th := thread(t, bot, "test:C1:T1")
	target := &chat.Message{ID: "m1", ThreadID: "test:C1:T1"}
	sent, err := th.Reply(t.Context(), target, chat.Text("yes"))
	if err != nil || sent.ReplyTo != target || !slices.Equal(a.calls, []string{"reply test:C1:T1 m1"}) {
		t.Errorf("Reply = %+v, %v; calls %q", sent, err, a.calls)
	}
	if _, err := th.Reply(t.Context(), &chat.Message{ID: "m1", ThreadID: "test:C2:T1"}, chat.Text("yes")); err == nil {
		t.Error("replied to a message of another thread")
	}
}

func TestPostedMessage(t *testing.T) {
	ctx := t.Context()
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	sent, err := thread(t, bot, "test:C1:T1").Post(ctx, chat.Text("one"))
	if err != nil {
		t.Fatal(err)
	}
	edited, err := sent.Edit(ctx, chat.Markdown("**two**"))
	if err != nil || edited.Text != "two" || edited.ID != sent.ID || !edited.Metadata.Edited || !edited.Metadata.DateSent.Equal(sent.Metadata.DateSent) {
		t.Errorf("Edit = %+v, %v", edited, err)
	}
	if err := errors.Join(sent.AddReaction(ctx, chat.EmojiPizza), sent.RemoveReaction(ctx, chat.EmojiPizza), sent.Delete(ctx)); err != nil {
		t.Fatal(err)
	}
	if got := a.Reactions(); !slices.Equal(got, []string{"+pizza", "-pizza"}) || !slices.Equal(a.Deletes(), []string{sent.ID}) {
		t.Errorf("reactions %q, deletes %q", got, a.Deletes())
	}
	if !sent.Author.IsMe || sent.Author.IsBot != chat.Bot || sent.Author.UserName != "bot" {
		t.Errorf("author = %+v", sent.Author)
	}
}

// A message without a thread ID, such as one made from an ID that the bot
// kept, is one of the thread.
func TestPostedMessageWithoutAThreadID(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	p := thread(t, bot, "test:C1:T1").Posted(&chat.Message{ID: "m1"})
	if _, err := p.Edit(t.Context(), chat.Text("new")); err != nil {
		t.Fatal(err)
	}
	if got := a.Edits(); len(got) != 1 || got[0].ThreadID != "test:C1:T1" {
		t.Errorf("edits = %+v", got)
	}
}

func TestPostEphemeral(t *testing.T) {
	ctx := t.Context()
	orDM := chat.EphemeralOptions{FallbackToDM: true}
	full := newFullAdapter()
	bot, _ := newFullBot(t, full, chat.Config{})
	ch, _ := bot.Channel("test:C1")
	if sent, err := ch.PostEphemeral(ctx, "U1", chat.Text("psst"), orDM); err != nil || sent.UsedDM || sent.ID != "eph" {
		t.Errorf("PostEphemeral = %v, %v", sent, err)
	}

	a := &dmAdapter{Adapter: chattest.New("test")}
	bot, _ = newBotWithAdapter(t, a)
	th := thread(t, bot, "test:C1:T1")
	if _, err := th.PostEphemeral(ctx, "U1", chat.Text("psst"), chat.EphemeralOptions{}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("without a fallback: %v", err)
	}
	c := chat.CardMessage(&card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", CallbackURL: "https://example.com"}}}})
	sent, err := th.PostEphemeral(ctx, "U1", c, orDM)
	if posts := a.Posts(); err != nil || !sent.UsedDM || sent.ThreadID != "test:DU1:" || len(posts) != 1 || posts[0].ThreadID != "test:DU1:" {
		t.Errorf("fallback: %+v, %v, posts %v", sent, err, posts)
	}
	if _, err := th.PostEphemeral(ctx, "nobody", c, orDM); !errors.Is(err, errPlatform) {
		t.Errorf("unknown user: %v", err)
	}
}

func TestOptionalFeatures(t *testing.T) {
	ctx := t.Context()
	at := time.Now().Add(time.Hour)
	// calls uses every feature an adapter may lack.
	calls := func(bot *chat.Chat) map[string]error {
		th := thread(t, bot, "test:C1:T1")
		ch, _ := bot.Channel("test:C1")
		_, reply := th.Reply(ctx, &chat.Message{ID: "m1"}, chat.Text("x"))
		_, ephemeral := th.PostEphemeral(ctx, "U1", chat.Text("x"), chat.EphemeralOptions{})
		_, schedule := ch.Schedule(ctx, chat.Text("x"), at)
		_, threads := ch.ListThreads(ctx, "", 0)
		_, dm := bot.OpenDM(ctx, "test", "U1")
		return map[string]error{
			"replies": reply, "ephemeral messages": ephemeral, "scheduled messages": schedule,
			"listing threads": threads, "read receipts": th.MarkAsRead(ctx, "m1"), "direct messages": dm,
		}
	}
	plain, _ := newBot(t, chattest.New("test"), chat.Concurrency{})
	for feature, err := range calls(plain) {
		if !errors.Is(err, chat.ErrNotSupported) || !strings.HasPrefix(err.Error(), "test: ") {
			t.Errorf("%s: error = %v, want ErrNotSupported naming the adapter", feature, err)
		}
	}
	a := newFullAdapter()
	full, _ := newFullBot(t, a, chat.Config{})
	for feature, err := range calls(full) {
		if err != nil {
			t.Errorf("%s: %v", feature, err)
		}
	}
	th := thread(t, full, "test:C1:T1")
	if err := th.MarkAsRead(ctx, ""); err == nil {
		t.Error("MarkAsRead without a message succeeded")
	}
	if got := th.MentionUser("U1"); got != "@U1!" {
		t.Errorf("MentionUser = %q", got)
	}
	ch, _ := plain.Channel("test:C1")
	if got := ch.MentionUser("U1"); got != "<@U1>" {
		t.Errorf("default MentionUser = %q", got)
	}
	if err := th.Subscribe(ctx); err != nil || !slices.Contains(a.calls, "subscribed test:C1:T1") {
		t.Errorf("Subscribe = %v, calls %q", err, a.calls)
	}
	if on, err := th.IsSubscribed(ctx); err != nil || !on {
		t.Errorf("IsSubscribed = %v, %v", on, err)
	}
	if err := th.Unsubscribe(ctx); err != nil {
		t.Error(err)
	}
	if on, _ := th.IsSubscribed(ctx); on {
		t.Error("still subscribed")
	}
}

func TestMessagesArePagedInBothDirections(t *testing.T) {
	ctx := t.Context()
	a := newFullAdapter()
	bot, _ := newFullBot(t, a, chat.Config{})
	for i := range 5 {
		a.log = append(a.log, &chat.Message{ID: fmt.Sprint(i), Author: chat.Author{UserID: fmt.Sprintf("U%d", i%2), IsBot: map[bool]chat.BotStatus{true: chat.Bot}[i == 4]}})
	}
	th := thread(t, bot, "test:C1:T1")
	ch := th.Channel()
	ids := func(seq iter.Seq2[*chat.Message, error]) string {
		var out strings.Builder
		for m, err := range seq {
			if err != nil {
				t.Fatal(err)
			}
			out.WriteString(m.ID)
		}
		return out.String()
	}
	if got := ids(th.Messages(ctx)); got != "43210" {
		t.Errorf("Messages = %s", got)
	}
	if got := ids(th.AllMessages(ctx)); got != "01234" {
		t.Errorf("AllMessages = %s", got)
	}
	if got := ids(ch.Messages(ctx)); got != "43210" {
		t.Errorf("Channel.Messages = %s", got)
	}
	a.hidePage = true
	if got := ids(th.AllMessages(ctx)); got != "014" {
		t.Errorf("AllMessages past an empty page = %s", got)
	}
	a.hidePage = false
	for range th.Messages(ctx) {
		break // stopping early must not panic
	}
	people, err := th.Participants(ctx)
	if err != nil || len(people) != 2 || people[0].UserID != "U0" || people[1].UserID != "U1" {
		t.Errorf("Participants = %+v, %v", people, err)
	}
	if err := th.Refresh(ctx); err != nil || len(th.RecentMessages()) != 2 {
		t.Errorf("Refresh = %v with %d messages", err, len(th.RecentMessages()))
	}
	var threads []string
	for s, err := range ch.Threads(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		threads = append(threads, s.ID)
	}
	if !slices.Equal(threads, []string{"T1", "T2", "T3"}) {
		t.Errorf("Threads = %q", threads)
	}
	info, err := ch.Info(ctx)
	if err != nil || info.Name != "general" {
		t.Errorf("Info = %+v, %v", info, err)
	}

	a.fetchErr = errPlatform
	for name, seq := range map[string]iter.Seq2[*chat.Message, error]{"thread": th.Messages(ctx), "channel": ch.Messages(ctx)} {
		n := 0
		for _, err := range seq {
			if n++; !errors.Is(err, errPlatform) {
				t.Errorf("%s: error = %v", name, err)
			}
		}
		if n != 1 {
			t.Errorf("%s: %d iterations, want 1", name, n)
		}
	}
	for _, err := range ch.Threads(ctx) {
		if !errors.Is(err, errPlatform) {
			t.Errorf("threads: %v", err)
		}
	}
	_, pageErr := th.FetchMessages(ctx, chat.FetchOptions{})
	_, channelErr := ch.FetchMessages(ctx, chat.FetchOptions{})
	_, peopleErr := th.Participants(ctx)
	for _, err := range []error{pageErr, channelErr, peopleErr, th.Refresh(ctx)} {
		if !errors.Is(err, errPlatform) {
			t.Errorf("error = %v", err)
		}
	}
}

func TestRecordedHistoryStandsInForThePlatforms(t *testing.T) {
	ctx := t.Context()
	a := newFullAdapter()
	a.TraitsValue.PersistThreadHistory = true
	bot, state := newFullBot(t, a, chat.Config{})
	th := thread(t, bot, "test:C1:T1")
	for i := range 4 {
		if _, err := th.Post(ctx, chat.Text(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	read := func(ms []*chat.Message) string {
		var s string
		for _, m := range ms {
			s += m.Text
		}
		return s
	}
	for _, tt := range []struct {
		opts chat.FetchOptions
		want string
	}{
		{chat.FetchOptions{}, "0123"},
		{chat.FetchOptions{Limit: 2}, "23"},
		{chat.FetchOptions{Limit: 2, Direction: chat.Forward}, "01"},
		{chat.FetchOptions{Cursor: "2"}, ""},
	} {
		page, err := th.FetchMessages(ctx, tt.opts)
		if err != nil || read(page.Messages) != tt.want {
			t.Errorf("%+v: %q, %v; want %q", tt.opts, read(page.Messages), err, tt.want)
		}
	}
	var newest, oldest []*chat.Message
	for m := range th.Messages(ctx) {
		newest = append(newest, m)
	}
	for m := range th.AllMessages(ctx) {
		oldest = append(oldest, m)
	}
	if read(newest) != "3210" || read(oldest) != "0123" {
		t.Errorf("newest first %q, oldest first %q", read(newest), read(oldest))
	}
	if err := th.Refresh(ctx); err != nil || read(th.RecentMessages()) != "0123" {
		t.Errorf("Refresh = %v, %q", err, read(th.RecentMessages()))
	}
	if ms, err := chat.ThreadHistory(ctx, state, th.ID(), 1); err != nil || read(ms) != "3" {
		t.Errorf("ThreadHistory = %q, %v", read(ms), err)
	}
	if err := state.AppendToList(ctx, "msg-history:test:C1:T1", json.RawMessage(`"not a message"`), 100, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := th.FetchMessages(ctx, chat.FetchOptions{}); err == nil {
		t.Error("a corrupt entry was ignored")
	}
	if err := th.Refresh(ctx); err == nil {
		t.Error("Refresh ignored a corrupt entry")
	}
}

func TestMergeStateKeepsConcurrentChanges(t *testing.T) {
	ctx := t.Context()
	bot, _ := newBot(t, chattest.New("test"), chat.Concurrency{})
	th := thread(t, bot, "test:C1:T1")
	ch := th.Channel()
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			if err := errors.Join(
				th.MergeState(ctx, map[string]any{fmt.Sprint(i): i}),
				ch.MergeState(ctx, map[string]any{fmt.Sprint(i): i}),
			); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var ofThread, ofChannel map[string]int
	if _, err := th.State(ctx, &ofThread); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.State(ctx, &ofChannel); err != nil {
		t.Fatal(err)
	}
	if len(ofThread) != 10 || len(ofChannel) != 10 {
		t.Errorf("%d fields in the thread and %d in the channel, want 10 each", len(ofThread), len(ofChannel))
	}
}

func TestStateErrors(t *testing.T) {
	ctx := t.Context()
	bot, state := newBot(t, chattest.New("test"), chat.Concurrency{})
	th := thread(t, bot, "test:C1:T1")
	if err := th.MergeState(ctx, map[string]any{"f": func() {}}); err == nil {
		t.Error("MergeState stored a function")
	}
	if err := th.SetState(ctx, func() {}); err == nil {
		t.Error("SetState stored a function")
	}
	if err := th.Channel().SetState(ctx, "not an object"); err != nil {
		t.Fatal(err)
	}
	if err := th.Channel().MergeState(ctx, map[string]any{"a": 1}); err == nil {
		t.Error("MergeState merged into a string")
	}
	if lock, err := state.AcquireLock(ctx, "merge:thread-state:test:C1:T1", time.Minute); err != nil || lock == nil {
		t.Fatal("no lock", err)
	}
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := th.MergeState(short, map[string]any{"a": 1}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("MergeState while locked = %v", err)
	}
}

// On Google Chat and Gmail only the thread's ID marks a direct conversation.
func TestChannelOfADirectConversation(t *testing.T) {
	bot, err := chat.New(t.Context(), chat.Config{Adapters: []chat.Adapter{&threadDMs{chattest.New("test")}}, State: memory.New()})
	if err != nil {
		t.Fatal(err)
	}
	if th := thread(t, bot, "test:C1:dm"); !th.IsDM() || !th.Channel().IsDM() {
		t.Errorf("IsDM = %v for the thread, %v for its channel; want true", th.IsDM(), th.Channel().IsDM())
	}
}

func TestChannelJSONRoundTrip(t *testing.T) {
	bot, _ := newBot(t, chattest.New("test"), chat.Concurrency{})
	ch, err := bot.Channel("test:D1")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(ch)
	if want := `{"_type":"chat:Channel","adapterName":"test","id":"test:D1","isDM":true}`; err != nil || string(data) != want {
		t.Fatalf("JSON = %s, %v\nwant %s", data, err, want)
	}
	back, err := bot.ChannelFromJSON(data)
	if err != nil || back.ID() != ch.ID() || !back.IsDM() || back.Adapter() != ch.Adapter() {
		t.Errorf("restored %+v, %v", back, err)
	}
	for _, bad := range []string{`{`, `{"adapterName":"other"}`} {
		if _, err := bot.ChannelFromJSON([]byte(bad)); err == nil {
			t.Errorf("ChannelFromJSON(%s) succeeded", bad)
		}
		if _, err := bot.ThreadFromJSON([]byte(bad)); err == nil {
			t.Errorf("ThreadFromJSON(%s) succeeded", bad)
		}
	}
}

func TestLookups(t *testing.T) {
	ctx := t.Context()
	a := newFullAdapter()
	bot, state := newFullBot(t, a, chat.Config{})
	if bot.Adapter("test") != chat.Adapter(a) || bot.Adapter("other") != nil || a.Host().Logger() == nil {
		t.Error("accessors do not return what the Chat was made with")
	}
	if err := state.Set(ctx, "key", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}
	if v, err := a.Host().State().Get(ctx, "key"); err != nil || string(v) != "1" {
		t.Errorf("the host's store has %s, %v; want what the Chat's has", v, err)
	}
	for _, id := range []string{"other:C1", "nonsense", ""} {
		if _, err := bot.Thread(id); err == nil {
			t.Errorf("Thread(%q) succeeded", id)
		}
		if _, err := bot.Channel(id); err == nil {
			t.Errorf("Channel(%q) succeeded", id)
		}
	}
	dm, err := bot.OpenDM(ctx, "test", "U1")
	if err != nil || dm.ID() != "test:DU1:" || !dm.IsDM() {
		t.Errorf("OpenDM = %v, %v", dm, err)
	}
	if _, err := bot.OpenDM(ctx, "other", "U1"); !errors.Is(err, chat.ErrUnknownAdapter) {
		t.Errorf("OpenDM on an unknown adapter = %v", err)
	}
	if _, err := bot.OpenDM(ctx, "test", "nobody"); !errors.Is(err, errPlatform) {
		t.Errorf("OpenDM of an unknown user = %v", err)
	}
	ch, _ := bot.Channel("test:C1")
	if th := ch.Thread("test:C1:T5"); th.ID() != "test:C1:T5" || th.Adapter() != chat.Adapter(a) {
		t.Errorf("Channel.Thread = %v", th.ID())
	}
	if err := ch.StartTyping(ctx, "Working"); err != nil {
		t.Error(err)
	}
	if info, err := thread(t, bot, "test:C1:T1").Channel().Info(ctx); err != nil || info.ID != "test:C1" {
		t.Errorf("Info = %v, %v", info, err)
	}
}

func thread(t *testing.T, bot *chat.Chat, id string) *chat.Thread {
	t.Helper()
	th, err := bot.Thread(id)
	if err != nil {
		t.Fatal(err)
	}
	return th
}

// text returns a stream of the given pieces.
func text(pieces ...string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		for _, p := range pieces {
			if !yield(p, nil) {
				return
			}
		}
	}
}

func contents(posts []chattest.Post) []string {
	var out []string
	for _, p := range posts {
		out = append(out, fmt.Sprint(p.Message.Body))
	}
	return out
}

func newFullBot(t *testing.T, a *fullAdapter, cfg chat.Config) (*chat.Chat, chat.StateStore) {
	t.Helper()
	if cfg.State == nil {
		cfg.State = memory.New()
	}
	if cfg.OnError == nil {
		cfg.OnError = func(_ context.Context, err error) { t.Errorf("handler error: %v", err) }
	}
	cfg.UserName, cfg.Adapters = "bot", []chat.Adapter{a}
	bot, err := chat.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return bot, cfg.State
}

var errPlatform = errors.New("platform is down")

// fullAdapter has every optional feature the Chat asks adapters for.
type fullAdapter struct {
	*chattest.Adapter
	log []*chat.Message // what the platform has, oldest first

	mu            sync.Mutex
	calls         []string
	modals        []openedModal
	streamed      []chat.StreamChunk
	editCalls     int
	noStreaming   bool    // Stream leaves streams to the Chat
	sendErr       error   // from everything that sends
	delivered     *string // with sendErr, what was sent
	nothingSent   bool    // sendErr came before anything was sent
	editErr       error
	fetchErr      error
	receiver      string // where a test's callbacks go
	hidePage      bool   // the second page of messages comes back empty
	stopTypingErr error
	partial       bool // a failed Stream returns what it sent
	postCalls     int
	editPanic     any // EditMessage panics with it
}

// downForDeletes is a platform that fails to delete a message a few times.
type downForDeletes struct {
	*chattest.Adapter
	times int
}

func (a *downForDeletes) DeleteMessage(ctx context.Context, threadID, messageID string) error {
	if a.times--; a.times >= 0 {
		return &chat.PlatformError{Adapter: "test", Op: "delete", StatusCode: 503}
	}
	return a.Adapter.DeleteMessage(ctx, threadID, messageID)
}

// slowPosts is a platform that has a message before it says so, unless the call
// was cut off. onPost runs in between.
type slowPosts struct {
	*chattest.Adapter
	onPost func()
}

func (a *slowPosts) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	sent, err := a.Adapter.PostMessage(ctx, threadID, m)
	a.onPost()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return sent, err
}

// threadDMs is a platform whose channel IDs do not say what is a DM.
type threadDMs struct{ *chattest.Adapter }

func (*threadDMs) IsDM(threadID string) bool { return strings.HasSuffix(threadID, ":dm") }

type openedModal struct {
	triggerID, contextID string
	modal                *card.Modal
}

var (
	_ chat.Streamer             = (*fullAdapter)(nil)
	_ chat.Replier              = (*fullAdapter)(nil)
	_ chat.MessageFetcher       = (*fullAdapter)(nil)
	_ chat.ChannelPoster        = (*fullAdapter)(nil)
	_ chat.ChannelFetcher       = (*fullAdapter)(nil)
	_ chat.ThreadLister         = (*fullAdapter)(nil)
	_ chat.DMOpener             = (*fullAdapter)(nil)
	_ chat.EphemeralPoster      = (*fullAdapter)(nil)
	_ chat.Scheduler            = (*fullAdapter)(nil)
	_ chat.ModalOpener          = (*fullAdapter)(nil)
	_ chat.ReadMarker           = (*fullAdapter)(nil)
	_ chat.TypingStopper        = (*fullAdapter)(nil)
	_ chat.Mentioner            = (*fullAdapter)(nil)
	_ chat.SubscriptionObserver = (*fullAdapter)(nil)
)

// oneChunk is a model that says all of text at once.
func oneChunk(text string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) { yield(text, nil) }
}

func newFullAdapter() *fullAdapter { return &fullAdapter{Adapter: chattest.New("test")} }

func (a *fullAdapter) call(format string, args ...any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, fmt.Sprintf(format, args...))
}

func (a *fullAdapter) sent(id string) (*chat.SentMessage, error) {
	if a.nothingSent {
		return nil, a.sendErr
	}
	return &chat.SentMessage{ID: id, Delivered: a.delivered}, a.sendErr
}

func (a *fullAdapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	a.postCalls++
	if a.sendErr != nil {
		return a.sent("part")
	}
	return a.Adapter.PostMessage(ctx, threadID, m)
}

func (a *fullAdapter) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	a.mu.Lock()
	a.editCalls++
	err := a.editErr
	a.mu.Unlock()
	if a.editPanic != nil {
		panic(a.editPanic)
	}
	if err != nil {
		return nil, err
	}
	return a.Adapter.EditMessage(ctx, threadID, messageID, m)
}

func (a *fullAdapter) Stream(_ context.Context, _ string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	if a.noStreaming {
		return nil, nil
	}
	for c, err := range chunks {
		if err != nil && a.partial {
			return &chat.SentMessage{ID: "streamed"}, err
		}
		if err != nil {
			return nil, err
		}
		a.streamed = append(a.streamed, c)
	}
	return a.sent("streamed")
}

func (a *fullAdapter) Reply(_ context.Context, threadID, messageID string, _ chat.PostableMessage) (*chat.SentMessage, error) {
	a.call("reply %s %s", threadID, messageID)
	return a.sent("reply")
}

func (a *fullAdapter) FetchMessage(_ context.Context, threadID, messageID string) (*chat.Message, error) {
	return &chat.Message{ID: messageID, ThreadID: threadID, Text: "fetched"}, nil
}

func (a *fullAdapter) PostChannelMessage(_ context.Context, channelID string, _ chat.PostableMessage) (*chat.SentMessage, error) {
	a.call("channel post %s", channelID)
	return a.sent("top")
}

func (a *fullAdapter) FetchChannelInfo(_ context.Context, channelID string) (*chat.ChannelInfo, error) {
	return &chat.ChannelInfo{ID: channelID, Name: "general"}, nil
}

func (a *fullAdapter) FetchChannelMessages(ctx context.Context, channelID string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	return a.FetchMessages(ctx, channelID, opts)
}

// FetchMessages pages through log, two messages at a time.
func (a *fullAdapter) FetchMessages(_ context.Context, _ string, opts chat.FetchOptions) (*chat.MessagePage, error) {
	if a.fetchErr != nil {
		return nil, a.fetchErr
	}
	done := 0
	if opts.Cursor != "" {
		fmt.Sscan(opts.Cursor, &done)
	}
	n := min(2, len(a.log)-done)
	if n <= 0 {
		return &chat.MessagePage{}, nil
	}
	page := &chat.MessagePage{Messages: a.log[done : done+n]}
	if opts.Direction == chat.Backward {
		page.Messages = a.log[len(a.log)-done-n : len(a.log)-done]
	}
	if done+n < len(a.log) {
		page.NextCursor = fmt.Sprint(done + n)
	}
	if done == 2 && a.hidePage {
		page.Messages = nil
	}
	return page, nil
}

func (a *fullAdapter) ListThreads(_ context.Context, _, cursor string, _ int) (*chat.ThreadPage, error) {
	if a.fetchErr != nil {
		return nil, a.fetchErr
	}
	if cursor == "" {
		return &chat.ThreadPage{Threads: []chat.ThreadSummary{{ID: "T1"}, {ID: "T2"}}, NextCursor: "2"}, nil
	}
	return &chat.ThreadPage{Threads: []chat.ThreadSummary{{ID: "T1"}, {ID: "T3"}}}, nil
}

func (a *fullAdapter) OpenDM(_ context.Context, userID string) (string, error) { return openDM(userID) }

func (a *fullAdapter) PostEphemeral(_ context.Context, threadID, userID string, _ chat.PostableMessage) (*chat.SentMessage, error) {
	a.call("ephemeral %s %s", threadID, userID)
	return a.sent("eph")
}

func (a *fullAdapter) ScheduleMessage(_ context.Context, threadID string, _ chat.PostableMessage, at time.Time) (*chat.ScheduledMessage, error) {
	return &chat.ScheduledMessage{ID: "s1", ChannelID: threadID, PostAt: at}, nil
}

func (a *fullAdapter) CancelScheduledMessage(context.Context, *chat.ScheduledMessage) error {
	return nil
}

func (a *fullAdapter) OpenModal(_ context.Context, triggerID string, m *card.Modal, contextID string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.modals = append(a.modals, openedModal{triggerID, contextID, m})
	return "view1", nil
}

func (a *fullAdapter) MarkAsRead(_ context.Context, threadID, messageID string) error {
	a.call("read %s %s", threadID, messageID)
	return nil
}

func (a *fullAdapter) StopTyping(_ context.Context, threadID string, _ chat.PlatformOptions) error {
	a.call("stop typing %s", threadID)
	return a.stopTypingErr
}

func (a *fullAdapter) MentionUser(userID string) string { return "@" + userID + "!" }

func (a *fullAdapter) OnThreadSubscribe(_ context.Context, threadID string) error {
	a.call("subscribed %s", threadID)
	return nil
}

// dmAdapter can only open direct conversations.
type dmAdapter struct{ *chattest.Adapter }

func (a *dmAdapter) OpenDM(_ context.Context, userID string) (string, error) { return openDM(userID) }

func openDM(userID string) (string, error) {
	if userID == "nobody" {
		return "", errPlatform
	}
	return "test:D" + userID + ":", nil
}

// brokenHistory is a state store that cannot append to lists.
type brokenHistory struct{ chat.StateStore }

func (brokenHistory) AppendToList(context.Context, string, json.RawMessage, int, time.Duration) error {
	return errStore
}
