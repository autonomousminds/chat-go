package telegram

import (
	"context"
	"net/http"
	"reflect"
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

func TestTheLastPageHasNoCursor(t *testing.T) {
	msgs := []*chat.Message{{ID: "5"}, {ID: "6"}}
	if page := paginate(msgs, chat.FetchOptions{Limit: 2}); len(page.Messages) != 2 || page.NextCursor != "" {
		t.Errorf("a page with every message: %+v", page)
	}
	if page := paginate(msgs, chat.FetchOptions{Limit: 1}); len(page.Messages) != 1 || page.NextCursor != "6" {
		t.Errorf("a page with the newest message: %+v", page)
	}
}

// A full cache drops the oldest message of the thread that has the most.
func TestFullCacheDropsTheOldestMessage(t *testing.T) {
	c := newMessageCache(10, 3)
	for _, m := range []*chat.Message{{ID: "1:1", ThreadID: "quiet"}, {ID: "2:1", ThreadID: "busy"}, {ID: "2:2", ThreadID: "busy"}, {ID: "2:3", ThreadID: "busy"}} {
		c.put(m)
	}
	if quiet, busy := c.threads["quiet"], c.threads["busy"]; len(quiet) != 1 || len(busy) != 2 || busy[0].ID != "2:2" || c.size != 3 {
		t.Errorf("kept %v and %v, size %d", quiet, busy, c.size)
	}
}

func TestPagingContinuesWhenTheCursorIsDeleted(t *testing.T) {
	msgs := []*chat.Message{{ID: "-1:8"}, {ID: "-1:9"}, {ID: "-1:11"}, {ID: "-1:12"}}
	for direction, want := range map[chat.FetchDirection]string{chat.Backward: "-1:9", chat.Forward: "-1:11"} {
		page := paginate(msgs, chat.FetchOptions{Cursor: "-1:10", Direction: direction, Limit: 1})
		if len(page.Messages) != 1 || page.Messages[0].ID != want {
			t.Errorf("%v from a deleted message: %+v, want %s", direction, page.Messages, want)
		}
	}
	if page := paginate(msgs, chat.FetchOptions{Cursor: "-1:13", Direction: chat.Forward}); len(page.Messages) != 0 {
		t.Errorf("newer messages than the last: %+v", page.Messages)
	}
}

func TestFetchMessageTakesABareID(t *testing.T) {
	b := newTestBot(t, Config{})
	b.adapter.cache.put(&chat.Message{ID: "5:7", ThreadID: "telegram:5"})
	if m, err := b.adapter.FetchMessage(t.Context(), "telegram:5", "7"); err != nil || m == nil || m.ID != "5:7" {
		t.Errorf("got %+v, %v", m, err)
	}
}

func TestAnUnchangedEditLeavesTheMessageAlone(t *testing.T) {
	b := newTestBot(t, Config{})
	b.adapter.richOff.Store(true)
	sent, err := b.adapter.PostMessage(t.Context(), "telegram:5", chat.Markdown("**Approved**"))
	if err != nil {
		t.Fatal(err)
	}
	before, _ := b.adapter.FetchMessage(t.Context(), sent.ThreadID, sent.ID)
	b.api.failOnce("editMessageText", http.StatusBadRequest, "Bad Request: message is not modified")
	if _, err := b.adapter.EditMessage(t.Context(), sent.ThreadID, sent.ID, chat.Markdown("**Approved**")); err != nil {
		t.Fatal(err)
	}
	if m, _ := b.adapter.FetchMessage(t.Context(), sent.ThreadID, sent.ID); !reflect.DeepEqual(m, before) {
		t.Errorf("remembered %+v, want %+v", m, before)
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
