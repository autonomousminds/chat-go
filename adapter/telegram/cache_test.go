package telegram

import (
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
