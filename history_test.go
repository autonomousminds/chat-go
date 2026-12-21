package chat_test

import (
	"context"
	"io"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/chattest"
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
