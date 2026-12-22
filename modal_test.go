package chat_test

import (
	"context"
	"io"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/chattest"
)

// Closing a modal that was pushed over another brings the first one back,
// which must still know where it was opened from.
func TestModalUnderAPushedOneKeepsItsContext(t *testing.T) {
	for _, leave := range []string{"submit", "close"} {
		t.Run(leave, func(t *testing.T) {
			ctx := t.Context()
			a := newFullAdapter()
			bot, _ := newFullBot(t, a, chat.Config{})
			bot.OnAction("open", func(_ context.Context, e *chat.ActionEvent) error {
				_, err := e.OpenModal(&card.Modal{CallbackID: "bottom"})
				return err
			})
			known := 0
			bot.OnModalSubmit("bottom", func(_ context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
				if e.RelatedThread != nil {
					known++
				}
				return chat.ModalResponse{Action: chat.ModalPush, Modal: &card.Modal{CallbackID: "top"}}, nil
			})
			host := a.Host()
			if err := host.HandleAction(ctx, chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", ActionID: "open", TriggerID: "tr"}); err != nil {
				t.Fatal(err)
			}
			id := a.modals[0].contextID
			submit := func(callbackID string) {
				t.Helper()
				if _, err := host.ProcessModalSubmit(ctx, chat.ModalSubmitEvent{Adapter: a, CallbackID: callbackID, ContextID: id}); err != nil {
					t.Fatal(err)
				}
			}
			submit("bottom")
			if leave == "submit" {
				submit("top")
			} else {
				closed := make(chan struct{})
				bot.OnModalClose("top", func(context.Context, *chat.ModalCloseEvent) error { close(closed); return nil })
				host.ProcessModalClose(ctx, chat.ModalCloseEvent{Adapter: a, CallbackID: "top", ContextID: id})
				<-closed
			}
			submit("bottom")
			shutdown(t, bot)
			if known != 2 {
				t.Errorf("the first modal knew its thread %d times out of 2", known)
			}
		})
	}
}

func TestMessageAModalWasOpenedFromCanDownloadItsFiles(t *testing.T) {
	a := &pictureAdapter{newFullAdapter()}
	bot, _ := newBotWithAdapter(t, a)
	bot.OnAction("open", func(_ context.Context, e *chat.ActionEvent) error {
		_, err := e.OpenModal(&card.Modal{CallbackID: "form"})
		return err
	})
	bot.OnModalSubmit("form", func(_ context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		if files := e.RelatedMessage.Attachments; len(files) != 1 || files[0].Fetch == nil {
			t.Errorf("attachments = %+v, want one that can be downloaded", files)
		}
		return chat.ModalResponse{}, nil
	})
	if err := a.Host().HandleAction(t.Context(), chat.ActionEvent{Adapter: a, ThreadID: "test:C1:T1", MessageID: "m1", ActionID: "open", TriggerID: "tr"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Host().ProcessModalSubmit(t.Context(), chat.ModalSubmitEvent{Adapter: a, CallbackID: "form", ContextID: a.modals[0].contextID}); err != nil {
		t.Fatal(err)
	}
	shutdown(t, bot)
}

func TestOptionsForOneSelectComeBeforeThoseForAll(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBot(t, a, chat.Concurrency{})
	for _, id := range []string{"", "city"} {
		bot.OnOptionsLoad(id, func(context.Context, *chat.OptionsLoadEvent) ([]chat.OptionGroup, error) {
			return []chat.OptionGroup{{Label: "for " + id}}, nil
		})
	}
	groups, err := a.Host().ProcessOptionsLoad(t.Context(), chat.OptionsLoadEvent{Adapter: a, ActionID: "city"})
	if err != nil || len(groups) != 1 || groups[0].Label != "for city" {
		t.Errorf("options = %v, %v; want those of the select's own handler", groups, err)
	}
}

func TestUpdatedMessageHasAUserKey(t *testing.T) {
	a := chattest.New("test")
	bot, _ := newBotWith(t, a, chat.Config{Identity: func(_ context.Context, _ string, m *chat.Message) (string, error) {
		return "key-" + m.Author.UserID, nil
	}})
	var got string
	bot.OnMessageUpdated(func(_ context.Context, _ *chat.Thread, m, _ *chat.Message) error { got = m.UserKey; return nil })
	a.Host().ProcessMessageUpdated(t.Context(), a, "test:C1:T1", &chat.Message{Author: chat.Author{UserID: "U1"}}, nil)
	shutdown(t, bot)
	if got != "key-U1" {
		t.Errorf("UserKey = %q", got)
	}
}

// pictureAdapter is a platform on which every message has a picture.
type pictureAdapter struct{ *fullAdapter }

func (a *pictureAdapter) FetchMessage(_ context.Context, threadID, messageID string) (*chat.Message, error) {
	return &chat.Message{ID: messageID, ThreadID: threadID, Attachments: []chat.Attachment{{Type: chat.AttachmentImage}}}, nil
}

func (a *pictureAdapter) RehydrateAttachment(att chat.Attachment) chat.Attachment {
	att.Fetch = func(context.Context) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("picture")), nil }
	return att
}
