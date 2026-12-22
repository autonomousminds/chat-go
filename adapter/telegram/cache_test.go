package telegram

import (
	"context"
	"net/http"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
)

func TestPagingEndsWhenTheCursorIsForgotten(t *testing.T) {
	msgs := []*chat.Message{{ID: "5"}, {ID: "6"}}
	if page := paginate(msgs, chat.FetchOptions{Cursor: "3"}); len(page.Messages) != 0 || page.NextCursor != "" {
		t.Errorf("older messages than a forgotten one: %+v", page)
	}
	if page := paginate(msgs, chat.FetchOptions{Cursor: "3", Direction: chat.Forward}); len(page.Messages) != 2 {
		t.Errorf("newer messages than a forgotten one: %+v", page)
	}
}

// An edit that changes nothing is confirmed without the message, so its
// content comes from what was sent, not from its MarkdownV2 escapes.
func TestAnUnchangedEditKeepsItsText(t *testing.T) {
	b := newTestBot(t, Config{})
	b.adapter.richOff.Store(true)
	sent, err := b.adapter.PostMessage(t.Context(), "telegram:5", chat.Markdown("Version 1.2!"))
	if err != nil {
		t.Fatal(err)
	}
	b.api.failOnce("editMessageText", http.StatusBadRequest, "Bad Request: message is not modified")
	if _, err := b.adapter.EditMessage(t.Context(), sent.ThreadID, sent.ID, chat.Markdown("Version 1.2!")); err != nil {
		t.Fatal(err)
	}
	if m, _ := b.adapter.FetchMessage(t.Context(), sent.ThreadID, sent.ID); m == nil || m.Text != "Version 1.2!" {
		t.Errorf("remembered %+v", m)
	}
}

func TestAPaidReactionHasAName(t *testing.T) {
	b := newTestBot(t, Config{})
	got := chat.ReactionEvent{}
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		got = *e
		return nil
	})
	b.mustPost([]byte(`{"update_id":1,"message_reaction":{"chat":{"id":-100,"type":"supergroup"},"message_id":7,"user":{"id":5,"first_name":"Ada"},"date":1,"old_reaction":[],"new_reaction":[{"type":"paid"}]}}`))
	if got.RawEmoji != "paid" || got.Emoji != "paid" {
		t.Errorf("reaction %q %q", got.RawEmoji, got.Emoji)
	}
}

func TestFetchUserWhoIsUnknown(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failOnce("getChat", http.StatusBadRequest, "Bad Request: chat not found")
	if u, err := b.adapter.FetchUser(t.Context(), "42"); u != nil || err != nil {
		t.Errorf("FetchUser = %+v, %v", u, err)
	}
	b.api.failOnce("getChat", http.StatusInternalServerError, "Internal Server Error")
	if _, err := b.adapter.FetchUser(t.Context(), "42"); err == nil || !strings.Contains(err.Error(), "Internal") {
		t.Errorf("a failed lookup: %v", err)
	}
}
