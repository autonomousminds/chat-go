package chat_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestStoredHistoryCanDownloadAttachments(t *testing.T) {
	ctx := context.Background()
	a := &noHistoryAPI{Adapter: chattest.New("test")}
	a.TraitsValue = chat.Traits{PersistThreadHistory: true}
	bot, _ := newBotWithAdapter(t, a)
	m := &chat.Message{
		ID: "m1", ThreadID: "test:C1:T1", Text: "a picture",
		Author:      chat.Author{UserID: "U1"},
		Attachments: []chat.Attachment{{Type: chat.AttachmentImage, FetchMetadata: map[string]string{"mediaID": "media-1"}}},
	}
	a.Host().ProcessMessage(ctx, a, m.ThreadID, m)
	shutdown(t, bot)

	th, err := bot.Thread(m.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	for got, err := range th.Messages(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		fetch := got.Attachments[0].Fetch
		if fetch == nil {
			t.Fatal("attachment read back from history has no Fetch")
		}
		body, err := fetch(ctx)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(body)
		if string(data) != "media-1" {
			t.Errorf("downloaded %q, want media-1", data)
		}
		return
	}
	t.Fatal("no messages in history")
}

// The platform does not send the message again, so it must be answered even
// though it cannot be recorded.
func TestMessageIsHandledWhenItsHistoryCannotBeWritten(t *testing.T) {
	a := chattest.New("test")
	a.TraitsValue.PersistThreadHistory = true
	errs := &errorLog{}
	bot, _ := newBotWith(t, a, chat.Config{State: brokenHistory{memory.New()}, OnError: errs.add})
	turns := recordTurns(bot)
	a.Receive(t.Context(), "test:C1:T1", "hi")
	shutdown(t, bot)
	if got := turns.all(); len(got) != 1 {
		t.Errorf("turns = %q", got)
	}
	if got := errs.all(); len(got) != 3 || !errors.Is(got[2], errStore) {
		t.Errorf("OnError got %v, want the history failure, of three tries", got)
	}
}

// On the web a user can send a message again, for another answer. One failed
// call must not make the first time pass for the second.
func TestMessageSentAgainIsRecordedAgain(t *testing.T) {
	for _, lost := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			a := chattest.New("test")
			a.TraitsValue.PersistThreadHistory = true
			state := &oneFailure{StateStore: memory.New(), lost: lost}
			bot, _ := newBotWith(t, a, chat.Config{State: state, OnError: (&errorLog{}).add})
			send := func() {
				m := &chat.Message{ID: "m1", ThreadID: "test:C1:T1", Text: "hi", Metadata: chat.MessageMetadata{DateSent: time.Now()}}
				if err := a.Host().HandleMessage(t.Context(), a, m.ThreadID, m); err != nil {
					t.Error(err)
				}
			}
			send()
			time.Sleep(time.Second)
			state.arm(1)
			send()
			shutdown(t, bot)
			if failed := state.failedCall(); !strings.HasPrefix(failed, "AppendToList ") {
				t.Fatalf("the call that failed is %q", failed)
			}
			history, err := chat.ThreadHistory(t.Context(), state, "test:C1:T1", 0)
			if err != nil || len(history) != 2 {
				t.Errorf("answer lost %t: %d messages in the history, want 2; %v", lost, len(history), err)
			}
		})
	}
}

// What the bot deletes, or edits into a message with another ID as on X, is
// not in the history any more, on any server.
func TestHistoryLeavesOutWhatIsGone(t *testing.T) {
	state := memory.New()
	newServer := func() *chat.Thread {
		a := chattest.New("test")
		a.TraitsValue.PersistThreadHistory = true
		bot, _ := newBotWith(t, &renumbering{&noHistoryAPI{Adapter: a}}, chat.Config{State: state})
		th, err := bot.Thread("test:C1:T1")
		if err != nil {
			t.Fatal(err)
		}
		return th
	}
	th := newServer()
	posted, err := th.Post(t.Context(), chat.Text("Meeting at 3"))
	if err != nil {
		t.Fatal(err)
	}
	edited, err := posted.Edit(t.Context(), chat.Text("Meeting at 4"))
	if err != nil {
		t.Fatal(err)
	}
	read := func(want ...string) {
		t.Helper()
		other := newServer()
		for name, th := range map[string]*chat.Thread{"this server": th, "another server": other} {
			var got []string
			for m, err := range th.Messages(t.Context()) {
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, m.Text)
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s reads %q, want %q", name, got, want)
			}
		}
		if ms, err := chat.ThreadHistory(t.Context(), state, "test:C1", 0); err != nil || len(ms) != len(want) {
			t.Errorf("the channel has %d messages, want %d; %v", len(ms), len(want), err)
		}
	}
	read("Meeting at 4")
	if err := edited.Delete(t.Context()); err != nil {
		t.Fatal(err)
	}
	read()
}

// renumbering gives an edited message another ID, as X does.
type renumbering struct{ *noHistoryAPI }

func (a *renumbering) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	if _, err := a.noHistoryAPI.EditMessage(ctx, threadID, messageID, m); err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: messageID + "-edited", ThreadID: threadID}, nil
}

// noHistoryAPI is an adapter whose platform has no history API but can
// rebuild an attachment's download from its metadata, as WhatsApp's can.
type noHistoryAPI struct{ *chattest.Adapter }

func (a *noHistoryAPI) FetchMessages(context.Context, string, chat.FetchOptions) (*chat.MessagePage, error) {
	return &chat.MessagePage{}, nil
}

func (a *noHistoryAPI) RehydrateAttachment(att chat.Attachment) chat.Attachment {
	id := att.FetchMetadata["mediaID"]
	att.Fetch = func(context.Context) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(id)), nil }
	return att
}
