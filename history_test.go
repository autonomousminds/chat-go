package chat_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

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
