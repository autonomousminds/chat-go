package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestThreadIDs(t *testing.T) {
	id, err := DecodeThreadID("web:u-1:conv:with:colons")
	if err != nil || id != (ThreadID{UserID: "u-1", ConversationID: "conv:with:colons"}) {
		t.Errorf("DecodeThreadID = %+v, %v", id, err)
	}
	if got := (ThreadID{UserID: "u", ConversationID: "c"}).String(); got != "web:u:c" {
		t.Errorf("String = %q", got)
	}
	for _, bad := range []string{"", "web:", "web:u", "web:u:", "web::c", "slack:u:c"} {
		if _, err := DecodeThreadID(bad); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("DecodeThreadID(%q) = %v", bad, err)
		}
	}
	a := New(Config{UserName: "bot"})
	if c, _ := a.ChannelID("web:u:c"); c != "web:u:c" || !a.IsDM("web:u:c") {
		t.Errorf("channel %q", c)
	}
}

func TestInitialize(t *testing.T) {
	user := func(*http.Request) (*User, error) { return nil, nil }
	for name, cfg := range map[string]Config{
		"no user name":     {User: user},
		"no user":          {UserName: "bot"},
		"unknown protocol": {UserName: "bot", User: user, Protocol: "graphql"},
	} {
		if err := New(cfg).Initialize(t.Context(), nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	w := httptest.NewRecorder()
	New(Config{UserName: "bot", User: user}).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}")))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("uninitialized: %d", w.Code)
	}
}

func TestDirectMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	var thread *chat.Thread
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got, thread = m, th
		_, err := th.Post(ctx, chat.Markdown("echo: "+m.Text))
		return err
	})
	b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error {
		t.Error("a web message is not a mention")
		return nil
	})
	res := b.send(map[string]any{"id": "conv-1", "messages": []any{userMessage("m1", "hello **world**")}})
	if res.code != http.StatusOK || res.header.Get("X-Vercel-Ai-Ui-Message-Stream") != "v1" || res.header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("response %d %v", res.code, res.header)
	}
	start := res.events[0]
	text := res.events[2]["id"]
	want := []map[string]any{
		{"type": "start", "messageId": start["messageId"]},
		{"type": "start-step"},
		{"type": "text-start", "id": text},
		{"type": "text-delta", "id": text, "delta": "echo: hello **world**"},
		{"type": "text-end", "id": text},
		{"type": "finish-step"},
		{"type": "finish"},
	}
	if !reflect.DeepEqual(res.events, want) || !res.done {
		t.Errorf("events %v, done %v", res.events, res.done)
	}
	if start["messageId"] == "" || start["messageId"] == text {
		t.Errorf("assistant message %v, text part %v", start["messageId"], text)
	}
	if thread.ID() != "web:u-test:conv-1" || got.ID != "m1" || got.Text != "hello **world**" || got.Author.UserID != "u-test" || got.Author.FullName != "Test User" || got.Author.IsMe {
		t.Errorf("message %+v in %s", got, thread.ID())
	}
	if !reflect.DeepEqual(got.Formatted, markdown.Parse("hello **world**")) {
		t.Error("message not parsed as Markdown")
	}
}

func TestRequestsAreChecked(t *testing.T) {
	b := newTestBot(t, Config{})
	ran := 0
	b.chat.OnDirectMessage(func(context.Context, *chat.Thread, *chat.Message) error { ran++; return nil })
	hello := []any{userMessage("m1", "hi")}
	for _, tt := range []struct {
		name string
		body any
		user *User
		want int
		text string
	}{
		{"no messages", map[string]any{"id": "c"}, nil, 400, "messages array"},
		{"empty messages", map[string]any{"messages": []any{}}, nil, 400, "messages array"},
		{"assistant last", map[string]any{"messages": []any{userMessage("m1", "hi"), map[string]any{"id": "a", "role": "assistant", "parts": []any{}}}}, nil, 400, "must be a user message"},
		{"tool result last", map[string]any{"messages": []any{map[string]any{"role": "tool", "content": "42"}}}, nil, 400, "must be a user message"},
		{"numeric id", map[string]any{"id": 7, "messages": hello}, nil, 400, `"id" must be a string`},
		{"null id", map[string]any{"id": nil, "messages": hello}, nil, 400, `"id" must be a string`},
		{"empty id", map[string]any{"id": "", "messages": hello}, nil, 400, "Invalid conversation id"},
		{"colon in id", map[string]any{"id": "a:b", "messages": hello}, nil, 400, "Invalid conversation id"},
		{"AG-UI body", map[string]any{"threadId": "c", "messages": []any{map[string]any{"id": "m", "role": "user", "content": "hi"}}}, nil, 400, `"ag-ui" protocol`},
		{"only tool parts", map[string]any{"messages": []any{map[string]any{"id": "m", "role": "user", "parts": []any{map[string]any{"type": "tool-search", "state": "output-available"}}}}}, nil, 400, "No usable content"},
		{"colon in user ID", map[string]any{"messages": hello}, &User{ID: "a:b"}, 400, "Invalid user id"},
		{"signed out", map[string]any{"messages": hello}, &User{}, 400, "Invalid user id"},
	} {
		if tt.user != nil {
			b.user = *tt.user
		}
		res := b.send(tt.body)
		if res.code != tt.want || !strings.Contains(res.error, tt.text) {
			t.Errorf("%s: %d %q", tt.name, res.code, res.error)
		}
		b.user = testUser
	}
	if ran != 0 {
		t.Errorf("the handler ran %d times", ran)
	}

	b.user = User{}
	b.signedOut = true
	if res := b.send(map[string]any{"messages": hello}); res.code != http.StatusUnauthorized {
		t.Errorf("signed out: %d", res.code)
	}
	b.signedOut, b.userErr = false, errors.New("session store down")
	if res := b.send(map[string]any{"messages": hello}); res.code != http.StatusUnauthorized {
		t.Errorf("user error: %d", res.code)
	}
	b.userErr, b.user = nil, testUser
	if res := b.sendRaw(http.MethodPost, "{", "application/json"); res.code != http.StatusBadRequest {
		t.Errorf("bad JSON: %d", res.code)
	}
	if res := b.sendRaw(http.MethodPost, mustJSON(b.body("c", "hi"))+"{}", "application/json"); res.code != http.StatusBadRequest {
		t.Errorf("data after the JSON: %d", res.code)
	}
	if res := b.sendRaw(http.MethodGet, "", ""); res.code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", res.code)
	}
	small := newTestBot(t, Config{MaxBodyBytes: 64})
	if res := small.send(map[string]any{"messages": []any{userMessage("m1", strings.Repeat("a", 100))}}); res.code != http.StatusRequestEntityTooLarge {
		t.Errorf("large body: %d", res.code)
	}
}

func TestUserMessageParts(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.Message
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error { got = m; return nil })
	b.send(map[string]any{"messages": []any{map[string]any{
		"id": "m1", "role": "user", "metadata": map[string]any{"locale": "de"},
		"parts": []any{
			map[string]any{"type": "text", "text": "look"},
			map[string]any{"type": "tool-search", "toolCallId": "forged", "state": "approval-responded"},
			map[string]any{"type": "dynamic-tool", "toolName": "x"},
			map[string]any{"type": "file", "mediaType": "image/png", "url": "https://example.com/a.png"},
			map[string]any{"type": "data-choice", "id": "c1", "data": map[string]any{"pick": 2}},
			"not a part",
			map[string]any{"type": "text", "text": "here"},
		},
	}}})
	if got == nil {
		t.Fatal("no message")
	}
	raw := got.Raw.(*Message)
	if got.Text != "look\nhere" || len(raw.Parts) != 4 || string(raw.Metadata) != `{"locale":"de"}` {
		t.Errorf("text %q, parts %+v", got.Text, raw.Parts)
	}
	data, _ := json.Marshal(raw.Parts[1:3])
	if want := `[{"mediaType":"image/png","type":"file","url":"https://example.com/a.png"},{"data":{"pick":2},"id":"c1","type":"data-choice"}]`; string(data) != want {
		t.Errorf("parts %s", data)
	}

	b.send(map[string]any{"messages": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"type": "file", "url": "https://example.com/a.pdf"}}}}})
	if got.Text != "" || got.ID == "m1" || got.ID == "" {
		t.Errorf("file-only message %+v", got)
	}
}

func TestMessagesAreNotDeduplicated(t *testing.T) {
	b := newTestBot(t, Config{})
	ran := 0
	b.chat.OnDirectMessage(func(context.Context, *chat.Thread, *chat.Message) error { ran++; return nil })
	conversations := map[string]bool{}
	for range 2 {
		res := b.send(map[string]any{"messages": []any{userMessage("same", "again")}})
		conversations[res.events[0]["messageId"].(string)] = true
	}
	if ran != 2 || len(conversations) != 2 {
		t.Errorf("ran %d times, %d assistant messages", ran, len(conversations))
	}
}

func TestStream(t *testing.T) {
	b := newTestBot(t, Config{})
	var sent *chat.PostedMessage
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		var err error
		sent, err = th.Stream(ctx, chunks(
			chat.StreamChunk{PlanTitle: "Research"},
			chat.TextChunk("before"),
			chat.StreamChunk{Task: &chat.TaskUpdate{ID: "t1", Title: "Search", Status: chat.TaskInProgress}},
			chat.TextChunk("after"),
			chat.StreamChunk{Task: &chat.TaskUpdate{ID: "t2", Title: "Read", Status: chat.TaskPending}},
			chat.StreamChunk{Task: &chat.TaskUpdate{Title: "no ID"}},
			chat.TextChunk(""),
		), chat.StreamOptions{})
		return err
	})
	res := b.send(map[string]any{"messages": []any{userMessage("m1", "go")}})
	id, plan := sent.ID, res.events[0]["messageId"]
	want := []map[string]any{
		{"type": "data-plan", "id": plan, "data": map[string]any{"title": "Research"}},
		{"type": "text-start", "id": id},
		{"type": "text-delta", "id": id, "delta": "before"},
		{"type": "text-end", "id": id},
		{"type": "data-task", "id": "t1", "data": map[string]any{"id": "t1", "title": "Search", "status": "in_progress"}},
		{"type": "text-start", "id": id + "-1"},
		{"type": "text-delta", "id": id + "-1", "delta": "after"},
		{"type": "text-end", "id": id + "-1"},
		{"type": "data-task", "id": "t2", "data": map[string]any{"id": "t2", "title": "Read", "status": "pending"}},
	}
	if got := res.parts(); !reflect.DeepEqual(got, want) {
		t.Errorf("events\n%v\nwant\n%v", got, want)
	}
	if sent.Text != "beforeafter" {
		t.Errorf("text %q", sent.Text)
	}
	raw := sent.Raw.(*Message)
	if len(raw.Parts) != 5 || raw.Parts[1].Text != "before" || raw.Parts[0].Type != "data-plan" {
		t.Errorf("raw %+v", raw.Parts)
	}
}

func TestStreamReplacesDataParts(t *testing.T) {
	b := newTestBot(t, Config{})
	var ids []string
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		for _, cs := range [][]chat.StreamChunk{
			{{Task: &chat.TaskUpdate{ID: "t1", Status: chat.TaskPending}}, chat.TextChunk("a"), {Task: &chat.TaskUpdate{ID: "t1", Status: chat.TaskComplete}}, {PlanTitle: "P"}, chat.TextChunk("b")},
			{{Task: &chat.TaskUpdate{ID: "t1", Status: chat.TaskError}}, {PlanTitle: "Q"}},
		} {
			sent, err := th.Stream(ctx, chunks(cs...), chat.StreamOptions{})
			if err != nil {
				return err
			}
			ids = append(ids, sent.ID)
		}
		return nil
	})
	res := b.send(map[string]any{"messages": []any{userMessage("m1", "go")}})
	var types []string
	for _, e := range res.parts() {
		types = append(types, fmt.Sprint(e["type"], " ", e["id"]))
	}
	plan := res.events[0]["messageId"]
	want := []string{
		"data-task t1", "text-start " + ids[0], "text-delta " + ids[0], "data-task t1",
		"text-end " + ids[0], fmt.Sprint("data-plan ", plan), "text-start " + ids[0] + "-1", "text-delta " + ids[0] + "-1", "text-end " + ids[0] + "-1",
		"data-task t1", fmt.Sprint("data-plan ", plan),
	}
	if !reflect.DeepEqual(types, want) {
		t.Errorf("events\n%q\nwant\n%q", types, want)
	}
}

func TestReasoning(t *testing.T) {
	b := newTestBot(t, Config{})
	var sent *chat.PostedMessage
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		var err error
		sent, err = th.Stream(ctx, chunks(
			chat.StreamChunk{Reasoning: "Let me "}, chat.StreamChunk{Reasoning: "think."},
			chat.TextChunk("Answer"),
			chat.StreamChunk{Reasoning: "Check a tool."},
			chat.StreamChunk{Task: &chat.TaskUpdate{ID: "t1", Title: "Search", Status: chat.TaskComplete}},
			chat.StreamChunk{Reasoning: "Done."},
		), chat.StreamOptions{})
		return err
	})
	res := b.send(map[string]any{"messages": []any{userMessage("m1", "go")}})
	id := sent.ID
	r := func(n int) string { return fmt.Sprintf("%s-reasoning-%d", id, n) }
	want := []map[string]any{
		{"type": "reasoning-start", "id": r(0)},
		{"type": "reasoning-delta", "id": r(0), "delta": "Let me "},
		{"type": "reasoning-delta", "id": r(0), "delta": "think."},
		{"type": "reasoning-end", "id": r(0)},
		{"type": "text-start", "id": id},
		{"type": "text-delta", "id": id, "delta": "Answer"},
		{"type": "text-end", "id": id},
		{"type": "reasoning-start", "id": r(1)},
		{"type": "reasoning-delta", "id": r(1), "delta": "Check a tool."},
		{"type": "reasoning-end", "id": r(1)},
		{"type": "data-task", "id": "t1", "data": map[string]any{"id": "t1", "title": "Search", "status": "complete"}},
		{"type": "reasoning-start", "id": r(2)},
		{"type": "reasoning-delta", "id": r(2), "delta": "Done."},
		{"type": "reasoning-end", "id": r(2)},
	}
	if got := res.parts(); !reflect.DeepEqual(got, want) {
		t.Errorf("events\n%v\nwant\n%v", got, want)
	}
	if sent.Text != "Answer" {
		t.Errorf("reasoning in the text: %q", sent.Text)
	}
}

func TestEmptyStream(t *testing.T) {
	b := newTestBot(t, Config{})
	var sent *chat.PostedMessage
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		var err error
		sent, err = th.Stream(ctx, chunks(), chat.StreamOptions{})
		return err
	})
	res := b.send(map[string]any{"messages": []any{userMessage("m1", "go")}})
	want := []map[string]any{{"type": "text-start", "id": sent.ID}, {"type": "text-end", "id": sent.ID}}
	if got := res.parts(); !reflect.DeepEqual(got, want) {
		t.Errorf("events %v", got)
	}
	if data, _ := json.Marshal(sent.Raw); string(data) != `{"id":"`+sent.ID+`","role":"assistant","parts":[{"text":"","type":"text"}]}` {
		t.Errorf("raw %s", data)
	}
}

func TestHandlerErrors(t *testing.T) {
	for _, tt := range []struct {
		protocol Protocol
		cfg      func(error) string
		want     map[string]any
	}{
		{AISDK, nil, map[string]any{"type": "error", "errorText": "Something went wrong."}},
		{AISDK, func(err error) string { return err.Error() }, map[string]any{"type": "error", "errorText": "model unavailable"}},
		{AGUI, nil, map[string]any{"type": "RUN_ERROR", "message": "Something went wrong."}},
	} {
		b := newTestBot(t, Config{Protocol: tt.protocol, ErrorMessage: tt.cfg})
		b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
			if _, err := th.Post(ctx, chat.Text("thinking")); err != nil {
				return err
			}
			return errors.New("model unavailable")
		})
		res := b.send(b.body("conv", "go"))
		if res.code != http.StatusOK || !reflect.DeepEqual(res.events[len(res.events)-1], tt.want) {
			t.Errorf("%s: %d %v", tt.protocol, res.code, res.events)
		}
		if tt.protocol == AGUI && slicesContainType(res.events, "RUN_FINISHED") {
			t.Error("RUN_FINISHED after RUN_ERROR")
		}
	}
}

func TestAGUI(t *testing.T) {
	b := newTestBot(t, Config{Protocol: AGUI})
	var got *chat.Message
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		got = m
		if _, err := th.Post(ctx, chat.Text("hi")); err != nil {
			return err
		}
		_, err := th.Stream(ctx, chunks(
			chat.StreamChunk{Reasoning: "hmm"}, chat.TextChunk("ok"),
			chat.StreamChunk{Task: &chat.TaskUpdate{ID: "t1", Title: "Search", Status: chat.TaskComplete}},
			chat.StreamChunk{PlanTitle: "Plan"},
		), chat.StreamOptions{})
		return err
	})
	res := b.send(map[string]any{"threadId": "support-1", "runId": "run-1", "messages": []any{map[string]any{
		"id": "m1", "role": "user", "content": []any{
			map[string]any{"type": "text", "text": "see"},
			map[string]any{"type": "image", "source": map[string]any{"type": "url", "value": "https://example.com/a.png"}},
			map[string]any{"type": "tool_call", "id": "x"},
		},
	}}})
	if res.done || res.header.Get("X-Vercel-Ai-Ui-Message-Stream") != "" {
		t.Error("AI SDK framing")
	}
	if got.ThreadID != "web:u-test:support-1" || got.Text != "see" || len(got.Raw.(*Message).Parts) != 2 {
		t.Errorf("message %+v", got)
	}
	var types []string
	for _, e := range res.events {
		types = append(types, e["type"].(string))
	}
	want := []string{
		"RUN_STARTED",
		"TEXT_MESSAGE_START", "TEXT_MESSAGE_CONTENT", "TEXT_MESSAGE_END",
		"REASONING_START", "REASONING_MESSAGE_START", "REASONING_MESSAGE_CONTENT", "REASONING_MESSAGE_END", "REASONING_END",
		"TEXT_MESSAGE_START", "TEXT_MESSAGE_CONTENT", "TEXT_MESSAGE_END",
		"CUSTOM", "CUSTOM",
		"RUN_FINISHED",
	}
	if !reflect.DeepEqual(types, want) {
		t.Errorf("events %q", types)
	}
	if e := res.events[0]; e["threadId"] != "support-1" || e["runId"] != "run-1" {
		t.Errorf("start %v", e)
	}
	if e := res.events[2]; e["delta"] != "hi" || e["messageId"] == "" {
		t.Errorf("content %v", e)
	}
	if e := res.events[12]; e["name"] != "task" || !reflect.DeepEqual(e["value"], map[string]any{"id": "t1", "title": "Search", "status": "complete"}) {
		t.Errorf("task %v", e)
	}
	if e := res.events[13]; e["name"] != "plan" || !reflect.DeepEqual(e["value"], map[string]any{"title": "Plan"}) {
		t.Errorf("plan %v", e)
	}
	if e := res.events[14]; e["threadId"] != "support-1" || e["runId"] != "run-1" {
		t.Errorf("finish %v", e)
	}

	for name, tt := range map[string]struct {
		body any
		want string
	}{
		"AI SDK body":   {map[string]any{"id": "c", "messages": []any{userMessage("m", "hi")}}, `"ai-sdk" protocol`},
		"numeric ID":    {map[string]any{"threadId": 3, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}, `"threadId" must be a string`},
		"empty content": {map[string]any{"messages": []any{map[string]any{"role": "user", "content": ""}}}, "No usable content"},
		"numeric text":  {map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": 5}, map[string]any{"type": "text"}}}}}, "No usable content"},
		"tool result":   {map[string]any{"messages": []any{map[string]any{"role": "user", "content": "q"}, map[string]any{"role": "tool", "content": "42"}}}, "must be a user message"},
	} {
		if res := b.send(tt.body); res.code != http.StatusBadRequest || !strings.Contains(res.error, tt.want) {
			t.Errorf("%s: %d %q", name, res.code, res.error)
		}
	}
}

func TestCards(t *testing.T) {
	b := newTestBot(t, Config{})
	approve := &card.Card{Title: "Deploy?", Children: []card.Child{
		card.Text{Content: "Ready"},
		card.Actions{
			card.Button{ID: "approve", Label: "Approve", Value: "yes", CallbackURL: "https://workflow.internal/hook"},
			card.Button{ID: "admin", Label: "Force", VisibleTo: []string{"u-admin"}},
			card.LinkButton{Label: "Logs", URL: "https://example.com/logs", VisibleTo: []string{"u-test"}},
		},
		card.Actions{card.Button{ID: "secret", Label: "Secret", VisibleTo: []string{"u-admin"}}},
	}}
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		if _, err := th.Post(ctx, chat.Text("Here:")); err != nil {
			return err
		}
		sent, err := th.Post(ctx, chat.PostableMessage{Body: chat.CardBody{Card: approve}})
		if err != nil {
			return err
		}
		_, err = sent.Edit(ctx, chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Title: "Deploying"}}})
		return err
	})
	res := b.send(b.body("conv", "deploy"))
	events := res.parts()
	if len(events) != 5 || events[3]["type"] != "data-card" || events[4]["type"] != "data-card" || events[3]["id"] != events[4]["id"] {
		t.Fatalf("events %v", events)
	}
	data, _ := json.Marshal(events[3]["data"])
	if strings.Contains(string(data), "workflow.internal") || strings.Contains(string(data), "visibleTo") || strings.Contains(string(data), "Force") || strings.Contains(string(data), "Secret") {
		t.Errorf("card shows server-only parts: %s", data)
	}
	var shown card.Card
	if err := json.Unmarshal(data, &shown); err != nil {
		t.Fatal(err)
	}
	if len(shown.Children) != 2 || len(shown.Children[1].(card.Actions)) != 2 {
		t.Errorf("card %+v", shown)
	}
	if events[4]["data"].(map[string]any)["title"] != "Deploying" {
		t.Errorf("edit %v", events[4])
	}
	// The edit left a card with no controls, so none are kept.
	if raw, _ := b.adapter.host.State().Get(t.Context(), "web:card-actions:web:u-test:conv:u-test:"+events[3]["id"].(string)); raw != nil {
		t.Errorf("controls %s", raw)
	}
}

func TestCardInterruptsStream(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		_, err := th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
			if !yield(chat.TextChunk("one {"), nil) {
				return
			}
			if _, err := th.Post(ctx, chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Title: "Mid"}}}); err != nil {
				yield(chat.StreamChunk{}, err)
				return
			}
			yield(chat.TextChunk("two"), nil)
		}, chat.StreamOptions{})
		return err
	})
	var types []string
	for _, e := range b.send(b.body("conv", "go")).parts() {
		typ := e["type"].(string)
		if d, ok := e["delta"]; ok {
			typ += fmt.Sprint(" ", d)
		}
		types = append(types, typ)
	}
	// The brace may start an emoji placeholder, but must not follow the card.
	want := []string{"text-start", "text-delta one ", "text-delta {", "text-end", "data-card", "text-start", "text-delta two", "text-end"}
	if !reflect.DeepEqual(types, want) {
		t.Errorf("events %q", types)
	}
}

func TestOutsideTheRequest(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx := t.Context()
	if _, err := b.adapter.PostMessage(ctx, "web:u-test:conv", chat.Text("hi")); !errors.Is(err, ErrNoRequest) {
		t.Errorf("no request: %v", err)
	}
	var later context.Context
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		later = ctx
		var other *OtherThreadError
		if _, err := b.adapter.PostMessage(ctx, "web:u-test:elsewhere", chat.Text("hi")); !errors.As(err, &other) || other.Target != "web:u-test:elsewhere" {
			t.Errorf("other thread: %v", err)
		}
		if _, err := b.adapter.EditMessage(ctx, th.ID(), "m", chat.Text("x")); !errors.Is(err, chat.ErrNotSupported) {
			t.Errorf("text edit: %v", err)
		}
		if _, err := b.adapter.PostMessage(ctx, th.ID(), chat.PostableMessage{Body: chat.TextBody("x"), Files: []chat.FileUpload{{Filename: "a.txt"}}}); !errors.Is(err, chat.ErrNotSupported) {
			t.Errorf("file: %v", err)
		}
		if sent, err := b.adapter.PostMessage(ctx, th.ID(), chat.Text("")); err != nil || sent.ID == "" {
			t.Errorf("empty: %v", err)
		}
		return nil
	})
	res := b.send(b.body("conv", "go"))
	if len(res.parts()) != 0 {
		t.Errorf("wrote %v", res.parts())
	}
	if _, err := b.adapter.EditMessage(later, "web:u-test:conv", "m", chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Title: "late"}}}); !errors.Is(err, ErrNoRequest) {
		t.Errorf("after the request: %v", err)
	}
	if _, err := b.adapter.PostMessage(later, "web:u-test:conv", chat.Text("late")); !errors.Is(err, ErrNoRequest) {
		t.Errorf("post after the request: %v", err)
	}
}

func TestCardActions(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		_, err := th.Post(ctx, chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Title: "Order", Children: []card.Child{
			card.TextInput{ID: "notes", Label: "Notes"},
			card.Section{card.Actions{
				card.Button{ID: "approve", Label: "Approve", Value: "yes"},
				card.Button{ID: "off", Label: "Off", Disabled: true},
				card.Button{ID: "admin", Label: "Admin", VisibleTo: []string{"u-admin"}},
				card.Select{ID: "size", Label: "Size", Options: []card.Option{{Label: "S", Value: "s"}, {Label: "M", Value: "m"}}},
			}},
		}}}})
		return err
	})
	var got []*chat.ActionEvent
	handle := func(ctx context.Context, e *chat.ActionEvent) error {
		got = append(got, e)
		if _, err := e.Thread.Post(ctx, chat.Text("Approved")); err != nil {
			return err
		}
		_, err := e.Thread.Posted(&chat.Message{ID: e.MessageID, ThreadID: e.ThreadID}).Edit(ctx, chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Title: "Done"}}})
		return err
	}
	b.chat.OnAction("approve", handle)
	b.chat.OnAction("size", handle)
	cardID := b.send(b.body("conv", "order")).parts()[0]["id"].(string)

	action := func(fields map[string]any) map[string]any {
		body := map[string]any{"type": "action", "conversationId": "conv", "messageId": cardID, "actionId": "approve", "value": "yes"}
		for k, v := range fields {
			if v == nil {
				delete(body, k)
			} else {
				body[k] = v
			}
		}
		return body
	}
	for _, tt := range []struct {
		name   string
		fields map[string]any
		user   string
		want   int
	}{
		{"unknown card", map[string]any{"messageId": "nope"}, "", 403},
		{"unknown action", map[string]any{"actionId": "delete"}, "", 403},
		{"wrong value", map[string]any{"value": "no"}, "", 403},
		{"disabled", map[string]any{"actionId": "off", "value": nil}, "", 403},
		{"hidden", map[string]any{"actionId": "admin", "value": nil}, "", 403},
		{"unknown option", map[string]any{"actionId": "size", "value": "xl"}, "", 403},
		{"unexpected input", map[string]any{"values": map[string]any{"role": "admin"}}, "", 403},
		{"bad option input", map[string]any{"values": map[string]any{"size": "xl"}}, "", 403},
		{"another user", nil, "u-attacker", 403},
		{"no conversation", map[string]any{"conversationId": nil}, "", 400},
		{"empty action", map[string]any{"actionId": ""}, "", 400},
		{"numeric value", map[string]any{"value": 1}, "", 400},
		{"non-string input", map[string]any{"values": map[string]any{"notes": 1}}, "", 400},
		{"colon in conversation", map[string]any{"conversationId": "a:b"}, "", 400},
	} {
		if tt.user != "" {
			b.user = User{ID: tt.user}
		}
		if res := b.send(action(tt.fields)); res.code != tt.want {
			t.Errorf("%s: %d %s", tt.name, res.code, res.error)
		}
		b.user = testUser
	}
	if res := b.sendRaw(http.MethodPost, mustJSON(action(nil)), "text/plain"); res.code != http.StatusUnsupportedMediaType {
		t.Errorf("form post: %d", res.code)
	}
	if len(got) != 0 {
		t.Fatalf("%d actions ran", len(got))
	}

	res := b.send(action(map[string]any{"values": map[string]any{"notes": "lgtm", "size": "m"}, "runId": "r1"}))
	if res.code != http.StatusOK || len(got) != 1 {
		t.Fatalf("action %d %s", res.code, res.error)
	}
	e := got[0]
	if e.ThreadID != "web:u-test:conv" || e.MessageID != cardID || e.Value != "yes" || e.Values["notes"] != "lgtm" || e.User.FullName != "Test User" || e.Raw.(*ActionRequest).RunID != "r1" {
		t.Errorf("event %+v", e)
	}
	parts := res.parts()
	if len(parts) != 4 || parts[1]["delta"] != "Approved" || parts[3]["id"] != cardID {
		t.Errorf("events %v", parts)
	}
	// The card is replaced by one with no controls: its old ones are gone.
	if res := b.send(action(nil)); res.code != http.StatusForbidden {
		t.Errorf("action on the edited card: %d", res.code)
	}
}

func TestSelectAction(t *testing.T) {
	b := newTestBot(t, Config{Protocol: AGUI})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		_, err := th.Post(ctx, chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Children: []card.Child{card.Actions{
			card.RadioSelect{ID: "size", Options: []card.Option{{Label: "S", Value: "s"}}},
		}}}}})
		return err
	})
	var value string
	b.chat.OnAction("size", func(_ context.Context, e *chat.ActionEvent) error { value = e.Value; return nil })
	res := b.send(b.body("conv", "pick"))
	c := res.events[1]
	if c["type"] != "CUSTOM" || c["name"] != "card" {
		t.Fatalf("card event %v", c)
	}
	id := c["value"].(map[string]any)["id"].(string)
	res = b.send(map[string]any{"type": "action", "conversationId": "conv", "messageId": id, "actionId": "size", "value": "s", "runId": "r2"})
	if res.code != http.StatusOK || value != "s" || res.events[0]["runId"] != "r2" || res.events[len(res.events)-1]["type"] != "RUN_FINISHED" {
		t.Errorf("action %d %v", res.code, res.events)
	}
}

func TestClientLeaves(t *testing.T) {
	b := newTestBot(t, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	var yielded atomic.Int32 // the stream may end before its source does
	var streamErr error
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		_, streamErr = th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
			for i := range 10 {
				if i == 2 {
					cancel()
				}
				yielded.Add(1)
				if !yield(chat.TextChunk("x"), nil) {
					return
				}
			}
		}, chat.StreamOptions{})
		return streamErr
	})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(mustJSON(b.body("conv", "go"))))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	b.chat.Webhook("web").ServeHTTP(w, r)
	if yielded.Load() > 3 || !errors.Is(streamErr, context.Canceled) {
		t.Errorf("yielded %d, error %v", yielded.Load(), streamErr)
	}
}

func TestOverlappingTurns(t *testing.T) {
	for _, s := range []chat.Strategy{chat.Queue, chat.Debounce, chat.Burst, chat.Concurrent} {
		b := newTestBotWith(t, Config{}, chat.Concurrency{Strategy: s})
		started, release := make(chan struct{}), make(chan struct{})
		b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
			if m.Text == "A" {
				close(started)
				<-release
			}
			_, err := th.Post(ctx, chat.Text("reply:"+m.Text))
			return err
		})
		var first response
		var wg sync.WaitGroup
		wg.Go(func() { first = b.send(b.body("same", "A")) })
		<-started
		second := b.send(b.body("same", "B"))
		close(release)
		wg.Wait()
		if first.parts()[1]["delta"] != "reply:A" || second.parts()[1]["delta"] != "reply:B" {
			t.Errorf("%s: %v / %v", s, first.parts(), second.parts())
		}
	}
}

func TestTurnCloses(t *testing.T) {
	b := newTestBot(t, Config{})
	const thread, cardID = "web:u-test:conv", "card-1"
	card1 := chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", Label: "OK"}}}}}}
	var later context.Context
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		later = ctx
		if _, err := b.adapter.EditMessage(ctx, th.ID(), cardID, card1); err != nil {
			return err
		}
		if m.Text == "panic" {
			panic("handler bug")
		}
		return nil
	})
	for _, how := range []string{"return", "panic"} {
		func() {
			defer func() { _ = recover() }()
			b.send(b.body("conv", how))
		}()
		if _, err := b.adapter.PostMessage(later, thread, chat.Text("late")); !errors.Is(err, ErrNoRequest) {
			t.Errorf("%s: post: %v", how, err)
		}
		if _, err := b.adapter.PostMessage(later, thread, chat.Text("")); !errors.Is(err, ErrNoRequest) {
			t.Errorf("%s: empty post: %v", how, err)
		}
		if _, err := b.adapter.EditMessage(later, thread, cardID, chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Title: "late"}}}); !errors.Is(err, ErrNoRequest) {
			t.Errorf("%s: edit: %v", how, err)
		}
		pulled := false
		_, err := b.adapter.Stream(later, thread, func(func(chat.StreamChunk, error) bool) { pulled = true }, chat.StreamOptions{})
		if !errors.Is(err, ErrNoRequest) || pulled {
			t.Errorf("%s: stream: %v, model called %v", how, err, pulled)
		}
		// The late edit was not shown, so the card on the client still works.
		if raw, _ := b.adapter.host.State().Get(t.Context(), controlsKey(thread, "u-test", cardID)); raw == nil {
			t.Errorf("%s: a late edit removed the card's controls", how)
		}
	}
}

func TestStreamOutlivesHandler(t *testing.T) {
	for _, p := range []Protocol{AISDK, AGUI} {
		b := newTestBot(t, Config{Protocol: p})
		release, done := make(chan struct{}), make(chan error, 1)
		b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
			started := make(chan struct{})
			go func() {
				_, err := th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
					if !yield(chat.TextChunk("one"), nil) {
						return
					}
					close(started)
					<-release
					yield(chat.TextChunk("two"), nil)
				}, chat.StreamOptions{})
				done <- err
			}()
			<-started
			return nil
		})
		res := b.send(b.body("conv", "go"))
		close(release)
		if err := <-done; err == nil {
			t.Errorf("%s: the stream did not fail", p)
		}
		end := map[Protocol]string{AISDK: "text-end", AGUI: "TEXT_MESSAGE_END"}[p]
		if !slicesContainType(res.events, end) {
			t.Errorf("%s: the open text was not ended: %v", p, res.events)
		}
	}
}

func TestStreamKeepsRunesWhole(t *testing.T) {
	b := newTestBot(t, Config{})
	var sent *chat.PostedMessage
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		var cs []chat.StreamChunk
		for _, c := range []byte("aé€😀") {
			cs = append(cs, chat.TextChunk(string([]byte{c})))
		}
		cs = append(cs, chat.TextChunk("b\xff\xe2"))
		var err error
		sent, err = th.Stream(ctx, chunks(cs...), chat.StreamOptions{})
		return err
	})
	var text string
	for _, e := range b.send(b.body("conv", "go")).parts() {
		if d, ok := e["delta"].(string); ok {
			text += d
		}
	}
	if want := "aé€😀b\ufffd"; text != want {
		t.Errorf("client text %q, want %q", text, want)
	}
	if got := sent.Raw.(*Message).Text(); got != "aé€😀b\xff" {
		t.Errorf("raw text %q", got)
	}
}

func TestAbortedTurn(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		_, err := th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
			if !yield(chat.TextChunk("one"), nil) {
				return
			}
			if err := b.chat.AbortTurn(ctx, th.ID()); err != nil {
				t.Error(err)
			}
			yield(chat.TextChunk("two"), nil)
		}, chat.StreamOptions{})
		return err
	})
	res := b.send(b.body("conv", "go"))
	if last := res.events[len(res.events)-1]; last["type"] != "finish" || len(res.parts()) != 3 {
		t.Errorf("events %v", res.events)
	}
}

func TestAbortedHandlerFinishes(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		if err := b.chat.AbortTurn(ctx, th.ID()); err != nil {
			t.Error(err)
		}
		<-ctx.Done()
		return context.Cause(ctx)
	})
	res := b.send(b.body("conv", "go"))
	if last := res.events[len(res.events)-1]; last["type"] != "finish" {
		t.Errorf("events %v", res.events)
	}
}

func TestFailedStreamReturnsWhatWasWritten(t *testing.T) {
	b := newTestBot(t, Config{ErrorMessage: func(error) string { return "Sorry" }})
	failed := errors.New("model failed")
	var texts []string
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		for _, text := range []string{"half", ""} {
			sent, err := th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
				_ = yield(chat.TextChunk(text), nil) && yield(chat.StreamChunk{}, failed)
			}, chat.StreamOptions{})
			if !errors.Is(err, failed) {
				t.Errorf("error %v", err)
			}
			if sent == nil {
				texts = append(texts, "none")
				continue
			}
			texts = append(texts, sent.Text)
		}
		return nil
	})
	b.send(b.body("conv", "go"))
	if !slices.Equal(texts, []string{"half", "none"}) {
		t.Errorf("messages %q", texts)
	}
}

// The client leaves while the bot is still reasoning: the answer that
// arrives next was never shown, so it is not part of the conversation.
func TestFailedStreamWithoutTextIsNotRecorded(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		ctx, leave := context.WithCancel(ctx)
		defer leave()
		sent, err := th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
			if yield(chat.StreamChunk{Reasoning: "hmm"}, nil) {
				leave()
				yield(chat.TextChunk("never shown"), nil)
			}
		}, chat.StreamOptions{})
		if sent != nil || !errors.Is(err, context.Canceled) {
			t.Errorf("returned %+v, %v", sent, err)
		}
		return nil
	})
	b.send(b.body("conv", "go"))
	th, err := b.chat.Thread("web:u-test:conv")
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for m, err := range th.AllMessages(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, m.Text)
	}
	if !slices.Equal(texts, []string{"go"}) {
		t.Errorf("history %q", texts)
	}
}

func TestConcurrentCardEdits(t *testing.T) {
	store := &slowStore{Store: memory.New(), blocked: make(chan struct{}), release: make(chan struct{})}
	b := newTestBotWithState(t, Config{}, chat.Concurrency{}, store)
	button := func(id string) chat.PostableMessage {
		return chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Title: id, Children: []card.Child{card.Actions{card.Button{ID: id, Label: id}}}}}}
	}
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := b.adapter.EditMessage(ctx, th.ID(), "card-1", button("slow")); err != nil {
				t.Error(err)
			}
		})
		<-store.blocked
		wg.Go(func() {
			if _, err := b.adapter.EditMessage(ctx, th.ID(), "card-1", button("fast")); err != nil {
				t.Error(err)
			}
		})
		time.Sleep(20 * time.Millisecond) // let the second edit overtake, if it can
		close(store.release)
		wg.Wait()
		return nil
	})
	parts := b.send(b.body("conv", "go")).parts()
	shown := parts[len(parts)-1]["data"].(map[string]any)["title"].(string)
	b.chat.OnAction(shown, func(context.Context, *chat.ActionEvent) error { return nil })
	res := b.send(map[string]any{"type": "action", "conversationId": "conv", "messageId": "card-1", "actionId": shown})
	if res.code != http.StatusOK {
		t.Errorf("the button shown, %q, is refused: %d %s", shown, res.code, res.error)
	}
}

// A control without an ID or options cannot be used, and must not stop the
// card's others working.
func TestIncompleteControls(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		_, err := th.Post(ctx, chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Children: []card.Child{card.Actions{
			card.Button{Label: "No ID"},
			card.Select{ID: "empty"},
			card.Button{ID: "ok", Label: "OK"},
		}}}}})
		return err
	})
	id := b.send(b.body("conv", "go")).parts()[0]["id"].(string)
	raw, err := b.adapter.host.State().Get(t.Context(), controlsKey("web:u-test:conv", "u-test", id))
	want := `{"controls":[{"kind":"button","actionId":""},{"kind":"select","actionId":"empty","allowedValues":[]},{"kind":"button","actionId":"ok"}],"inputIds":["empty"]}`
	if err != nil || string(raw) != want {
		t.Errorf("stored %s, %v\nwant %s", raw, err, want) // the TypeScript SDK needs allowedValues
	}
	if res := b.send(map[string]any{"type": "action", "conversationId": "conv", "messageId": id, "actionId": "ok"}); res.code != http.StatusOK {
		t.Errorf("OK: %d %s", res.code, res.error)
	}
}

func TestUnencodableCard(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		sent, err := th.Post(ctx, chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", Label: "OK"}}}}}})
		if err != nil {
			return err
		}
		bad := &card.Card{Children: []card.Child{card.Actions{&card.Button{ID: "ptr", CallbackURL: "https://internal"}}}}
		if _, err := sent.Edit(ctx, chat.PostableMessage{Body: chat.CardBody{Card: bad}}); err == nil {
			t.Error("a pointer element was accepted")
		}
		return nil
	})
	parts := b.send(b.body("conv", "go")).parts()
	if raw, _ := b.adapter.host.State().Get(t.Context(), controlsKey("web:u-test:conv", "u-test", parts[0]["id"].(string))); raw == nil {
		t.Error("a failed edit removed the card's controls")
	}
}

func TestCrossOriginRequests(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(context.Context, *chat.Thread, *chat.Message) error { return nil })
	for _, tt := range []struct {
		site, contentType string
		want              int
	}{
		{"cross-site", "text/plain", http.StatusUnsupportedMediaType}, // what a form can send
		{"cross-site", "", http.StatusUnsupportedMediaType},
		{"same-site", "text/plain", http.StatusUnsupportedMediaType},
		{"cross-site", "application/json; charset=utf-8", http.StatusOK}, // allowed by a CORS preflight
		{"same-origin", "text/plain", http.StatusOK},
		{"", "", http.StatusOK}, // not a browser
	} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(mustJSON(b.body("conv", "hi"))))
		if tt.site != "" {
			r.Header.Set("Sec-Fetch-Site", tt.site)
		}
		if tt.contentType != "" {
			r.Header.Set("Content-Type", tt.contentType)
		}
		w := httptest.NewRecorder()
		b.chat.Webhook("web").ServeHTTP(w, r)
		if w.Code != tt.want {
			t.Errorf("%s %q: %d, want %d", tt.site, tt.contentType, w.Code, tt.want)
		}
	}
}

// TestDisconnect checks, over a real connection, that deltas arrive as they
// are streamed and that a client leaving cancels only its own request.
func TestDisconnect(t *testing.T) {
	b := newTestBotWith(t, Config{}, chat.Concurrency{Strategy: chat.Concurrent})
	cancelled, release := make(chan error, 1), make(chan struct{})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		_, err := th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
			if !yield(chat.TextChunk("first"), nil) {
				return
			}
			if m.Text == "leave" {
				<-ctx.Done()
				yield(chat.StreamChunk{}, ctx.Err())
				return
			}
			<-release
			yield(chat.TextChunk(" second"), nil)
		}, chat.StreamOptions{})
		if m.Text == "leave" {
			cancelled <- err
		}
		return err
	})
	srv := httptest.NewServer(b.chat.Webhook("web"))
	defer srv.Close()
	open := func(text string) (*http.Response, *bufio.Reader) {
		// A body of unknown length is sent in chunks.
		body := io.MultiReader(strings.NewReader(mustJSON(b.body("conv", text))))
		res, err := http.Post(srv.URL, "application/json", body)
		if err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReader(res.Body)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(line, "first") {
				return res, r
			}
		}
	}
	stays, rest := open("stay")
	defer stays.Body.Close()
	leaves, _ := open("leave")
	leaves.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler was not cancelled")
	}
	close(release)
	tail, err := io.ReadAll(rest)
	if err != nil || !strings.Contains(string(tail), " second") {
		t.Errorf("the other request got %q, %v", tail, err)
	}
	var texts []string
	th, err := b.chat.Thread("web:u-test:conv")
	if err != nil {
		t.Fatal(err)
	}
	for m, err := range th.AllMessages(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, m.Text)
	}
	// What reached the client that left is part of the conversation.
	if want := []string{"stay", "leave", "first", "first second"}; !reflect.DeepEqual(texts, want) {
		t.Errorf("history %q, want %q", texts, want)
	}
}

// The client replaces an edited card in place, so the text goes on as one part.
func TestCardEditKeepsTheStreamWhole(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		sent, err := th.Post(ctx, chat.CardMessage(&card.Card{Title: "Working"}))
		if err != nil {
			return err
		}
		_, err = th.Stream(ctx, func(yield func(chat.StreamChunk, error) bool) {
			if !yield(chat.TextChunk("Hel"), nil) {
				return
			}
			if _, err := sent.Edit(ctx, chat.CardMessage(&card.Card{Title: "Done"})); err != nil {
				yield(chat.StreamChunk{}, err)
				return
			}
			yield(chat.TextChunk("lo"), nil)
		}, chat.StreamOptions{})
		return err
	})
	var types []string
	for _, e := range b.send(b.body("conv", "go")).parts() {
		types = append(types, e["type"].(string))
	}
	if want := []string{"data-card", "text-start", "text-delta", "data-card", "text-delta", "text-end"}; !slices.Equal(types, want) {
		t.Errorf("events %q, want %q", types, want)
	}
}

func TestEmojiPlaceholders(t *testing.T) {
	const text = "Hi {{emoji:wave}}"
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		for _, m := range []chat.PostableMessage{chat.Text(text), chat.Markdown(text), chat.CardMessage(&card.Card{Title: text})} {
			if _, err := th.Post(ctx, m); err != nil {
				return err
			}
		}
		return nil
	})
	parts := b.send(b.body("conv", "go")).parts()
	if parts[1]["delta"] != "Hi 👋" || parts[4]["delta"] != "Hi 👋" || parts[6]["data"].(map[string]any)["title"] != "Hi 👋" {
		t.Errorf("parts %v", parts)
	}
}

// A placeholder may arrive in pieces. Text that only looks like the start of
// one is not lost, and keeps its place.
func TestStreamedEmojiPlaceholders(t *testing.T) {
	task := chat.StreamChunk{Task: &chat.TaskUpdate{ID: "t1", Status: chat.TaskPending}}
	for _, tt := range []struct {
		name   string
		chunks []chat.StreamChunk
		want   string
	}{
		{"whole", []chat.StreamChunk{chat.TextChunk("a {{emoji:wave}} b")}, "a 👋 b"},
		{"byte by byte", bytewise("a {{emoji:wave}}{{{emoji:fire}}} b"), "a 👋{🔥} b"},
		{"other braces", bytewise("{{name}} {x} {{emoji:no good}} {{emo"), "{{name}} {x} {{emoji:no good}} {{emo"},
		{"around an empty chunk", []chat.StreamChunk{chat.TextChunk("{{emoji:"), {}, {Task: &chat.TaskUpdate{Title: "no ID"}}, chat.TextChunk("wave}}")}, "👋"},
		{"around a task's update", []chat.StreamChunk{task, chat.TextChunk("{{emoji:"), task, chat.TextChunk("wave}}")}, "||👋"},
		{"held back only", []chat.StreamChunk{chat.TextChunk("{"), task, chat.TextChunk("{")}, "{|{"},
		{"before a task", []chat.StreamChunk{chat.TextChunk("if x {"), task, chat.TextChunk("y")}, "if x {|y"},
	} {
		b := newTestBot(t, Config{})
		var sent *chat.PostedMessage
		b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
			var err error
			sent, err = th.Stream(ctx, chunks(tt.chunks...), chat.StreamOptions{})
			return err
		})
		var got strings.Builder
		for _, e := range b.send(b.body("conv", "go")).parts() {
			if d, ok := e["delta"].(string); ok {
				got.WriteString(d)
			}
			if e["type"] == "data-task" {
				got.WriteString("|")
			}
		}
		if got.String() != tt.want {
			t.Errorf("%s: client text %q, want %q", tt.name, got.String(), tt.want)
		}
		if raw := sent.Raw.(*Message).Text(); strings.ReplaceAll(raw, "\n", "") != strings.ReplaceAll(tt.want, "|", "") {
			t.Errorf("%s: raw text %q", tt.name, raw)
		}
	}
}

func bytewise(s string) []chat.StreamChunk {
	var out []chat.StreamChunk
	for _, c := range []byte(s) {
		out = append(out, chat.TextChunk(string([]byte{c})))
	}
	return out
}

func TestTextTheClientDidNotGetIsNotRecorded(t *testing.T) {
	b := newTestBot(t, Config{})
	var sent *chat.PostedMessage
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		var err error
		sent, err = th.Stream(ctx, chunks(chat.TextChunk("first"), chat.TextChunk(" second")), chat.StreamOptions{})
		return err
	})
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(mustJSON(b.body("conv", "go"))))
	r.Header.Set("Content-Type", "application/json")
	b.adapter.ServeHTTP(leavingWriter{httptest.NewRecorder(), " second"}, r)
	if sent == nil || sent.Text != "first" {
		t.Errorf("sent %+v", sent)
	}
}

// leavingWriter is the response to a client that leaves when until is
// written.
type leavingWriter struct {
	*httptest.ResponseRecorder
	until string
}

func (w leavingWriter) Write(p []byte) (int, error) { return w.WriteString(string(p)) }

func (w leavingWriter) WriteString(s string) (int, error) {
	if strings.Contains(s, w.until) {
		return 0, errors.New("broken pipe")
	}
	return w.ResponseRecorder.WriteString(s)
}

func TestErrorAfterClientLeft(t *testing.T) {
	for _, tt := range []struct {
		err   error
		level string
	}{
		{context.Canceled, "level=DEBUG"},
		{errors.New("could not save the order"), "level=ERROR"},
	} {
		var log strings.Builder
		b := newTestBot(t, Config{})
		b.adapter.host = loggingHost{b.adapter.host, slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))}
		ctx, cancel := context.WithCancel(t.Context())
		b.chat.OnDirectMessage(func(context.Context, *chat.Thread, *chat.Message) error {
			cancel()
			return tt.err
		})
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(mustJSON(b.body("conv", "go"))))
		b.adapter.ServeHTTP(httptest.NewRecorder(), r)
		if !strings.Contains(log.String(), tt.level) {
			t.Errorf("%v: log %q", tt.err, log.String())
		}
	}
}

// Users who share a thread cannot use each other's cards.
func TestSharedThreadActions(t *testing.T) {
	b := newTestBot(t, Config{ThreadID: func(_ User, conversationID string) string { return "web:shared:" + conversationID }})
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		_, err := th.Post(ctx, chat.PostableMessage{Body: chat.CardBody{Card: &card.Card{Children: []card.Child{card.Actions{card.Button{ID: "ok", Label: "OK"}}}}}})
		return err
	})
	ran := 0
	b.chat.OnAction("ok", func(context.Context, *chat.ActionEvent) error { ran++; return nil })
	id := b.send(b.body("room", "go")).parts()[0]["id"]
	press := map[string]any{"type": "action", "conversationId": "room", "messageId": id, "actionId": "ok"}
	b.user = User{ID: "u-guest"}
	if res := b.send(press); res.code != http.StatusForbidden || ran != 0 {
		t.Errorf("guest: %d, ran %d", res.code, ran)
	}
	b.user = testUser
	if res := b.send(press); res.code != http.StatusOK || ran != 1 {
		t.Errorf("owner: %d, ran %d", res.code, ran)
	}
}

func TestHistory(t *testing.T) {
	b := newTestBot(t, Config{})
	var seen []string
	b.chat.OnDirectMessage(func(ctx context.Context, th *chat.Thread, m *chat.Message) error {
		seen = nil
		for m, err := range th.Messages(ctx) {
			if err != nil {
				return err
			}
			seen = append(seen, m.Text)
		}
		_, err := th.Post(ctx, chat.Text("reply to "+m.Text))
		return err
	})
	b.send(b.body("conv", "one"))
	b.send(b.body("conv", "two"))
	if !reflect.DeepEqual(seen, []string{"two", "reply to one", "one"}) {
		t.Errorf("history %q", seen)
	}
	if New(Config{NoHistory: true}).Traits().PersistThreadHistory {
		t.Error("NoHistory ignored")
	}
}

func TestParseMessage(t *testing.T) {
	a := New(Config{UserName: "bot"})
	var raw Message
	if err := json.Unmarshal([]byte(`{"id":"a1","role":"assistant","parts":[{"type":"text","text":"**hi**"},{"type":"data-card","id":"c","data":{"type":"card"}}]}`), &raw); err != nil {
		t.Fatal(err)
	}
	m := a.ParseMessage(&raw)
	if m.ID != "a1" || m.Text != "**hi**" || !m.Author.IsMe || m.Author.UserName != "bot" || m.Author.IsBot != chat.Bot {
		t.Errorf("assistant %+v", m)
	}
	raw.Role = "user"
	if m := a.ParseMessage(&raw); m.Author.UserID != "unknown" || m.Author.IsMe {
		t.Errorf("user %+v", m.Author)
	}
	data, _ := json.Marshal(raw)
	if string(data) != `{"id":"a1","role":"user","parts":[{"text":"**hi**","type":"text"},{"data":{"type":"card"},"id":"c","type":"data-card"}]}` {
		t.Errorf("JSON %s", data)
	}
	if err := json.Unmarshal([]byte(`{"text":"no type"}`), new(Part)); err == nil {
		t.Error("a part without a type")
	}
}

var testUser = User{ID: "u-test", Name: "Test User"}

// testBot is a Chat with the web adapter. Requests come from user, unless
// signedOut or userErr is set.
type testBot struct {
	t         *testing.T
	chat      *chat.Chat
	adapter   *Adapter
	user      User
	signedOut bool
	userErr   error
}

func newTestBot(t *testing.T, cfg Config) *testBot {
	return newTestBotWith(t, cfg, chat.Concurrency{})
}

func newTestBotWith(t *testing.T, cfg Config, cc chat.Concurrency) *testBot {
	return newTestBotWithState(t, cfg, cc, memory.New())
}

func newTestBotWithState(t *testing.T, cfg Config, cc chat.Concurrency, state chat.StateStore) *testBot {
	t.Helper()
	b := &testBot{t: t, user: testUser}
	cfg.UserName = "testbot"
	cfg.User = func(*http.Request) (*User, error) {
		if b.signedOut || b.userErr != nil {
			return nil, b.userErr
		}
		u := b.user
		return &u, nil
	}
	b.adapter = New(cfg)
	c, err := chat.New(t.Context(), chat.Config{
		UserName:    "testbot",
		Adapters:    []chat.Adapter{b.adapter},
		State:       state,
		Concurrency: cc,
		Go:          func(task func()) { task() },
		Logger:      slog.New(slog.DiscardHandler),
		OnError:     func(_ context.Context, err error) { t.Errorf("chat error: %v", err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	b.chat = c
	return b
}

// slowStore is a state store whose first save of a card's controls is
// slow to return.
type slowStore struct {
	*memory.Store
	saves            atomic.Int32
	blocked, release chan struct{}
}

func (s *slowStore) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	err := s.Store.Set(ctx, key, value, ttl)
	if strings.HasPrefix(key, "web:card-actions:") && s.saves.Add(1) == 1 {
		close(s.blocked)
		<-s.release
	}
	return err
}

// loggingHost is a chat.Host with its own logger.
type loggingHost struct {
	chat.Host
	log *slog.Logger
}

func (h loggingHost) Logger() *slog.Logger { return h.log }

// body is a request with one user message in the adapter's protocol.
func (b *testBot) body(conversation, text string) map[string]any {
	if b.adapter.cfg.Protocol == AGUI {
		return map[string]any{"threadId": conversation, "messages": []any{map[string]any{"id": "m-" + text, "role": "user", "content": text}}}
	}
	return map[string]any{"id": conversation, "messages": []any{userMessage("m-"+text, text)}}
}

func userMessage(id, text string) map[string]any {
	return map[string]any{"id": id, "role": "user", "parts": []any{map[string]any{"type": "text", "text": text}}}
}

// response is a response, with its server-sent events decoded.
type response struct {
	code   int
	header http.Header
	events []map[string]any
	done   bool   // ended with "data: [DONE]"
	error  string // of a JSON error response
}

// parts returns the events of text, reasoning and data parts.
func (r response) parts() []map[string]any {
	var out []map[string]any
	for _, e := range r.events {
		if typ, _ := e["type"].(string); strings.HasPrefix(typ, "text-") || strings.HasPrefix(typ, "reasoning-") || strings.HasPrefix(typ, "data-") {
			out = append(out, e)
		}
	}
	return out
}

func (b *testBot) send(body any) response {
	return b.sendRaw(http.MethodPost, mustJSON(body), "application/json")
}

func (b *testBot) sendRaw(method, body, contentType string) response {
	b.t.Helper()
	r := httptest.NewRequest(method, "/api/chat", strings.NewReader(body))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	b.chat.Webhook("web").ServeHTTP(w, r)
	res := response{code: w.Code, header: w.Header()}
	if w.Header().Get("Content-Type") == "application/json" {
		var e struct{ Error string }
		_ = json.Unmarshal(w.Body.Bytes(), &e)
		res.error = e.Error
		return res
	}
	sc := bufio.NewScanner(w.Body)
	for sc.Scan() {
		line, ok := strings.CutPrefix(sc.Text(), "data: ")
		switch {
		case !ok:
		case line == "[DONE]":
			res.done = true
		default:
			var e map[string]any
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				b.t.Fatalf("frame %q: %v", line, err)
			}
			res.events = append(res.events, e)
		}
	}
	b.checkParts(res.events)
	return res
}

// checkParts fails the test for text and reasoning events a client refuses:
// a delta or an end needs a part that is open, and a part ID is used once.
func (b *testBot) checkParts(events []map[string]any) {
	b.t.Helper()
	open, used := map[any]bool{}, map[any]bool{}
	for _, e := range events {
		typ, _ := e["type"].(string)
		id := e["id"]
		switch {
		case typ == "TEXT_MESSAGE_START" || typ == "TEXT_MESSAGE_CONTENT" || typ == "TEXT_MESSAGE_END":
			id = e["messageId"]
			typ = map[string]string{"START": "text-start", "CONTENT": "text-delta", "END": "text-end"}[strings.TrimPrefix(typ, "TEXT_MESSAGE_")]
		case !strings.HasPrefix(typ, "text-") && !strings.HasPrefix(typ, "reasoning-"):
			continue
		}
		_, kind, _ := strings.Cut(typ, "-")
		if kind == "start" && used[id] || kind != "start" && !open[id] {
			b.t.Errorf("event %v does not fit the parts before it", e)
		}
		open[id], used[id] = kind != "end", true
	}
	for id, isOpen := range open {
		if isOpen {
			b.t.Errorf("part %v is never ended", id)
		}
	}
}

func chunks(cs ...chat.StreamChunk) iter.Seq2[chat.StreamChunk, error] {
	return func(yield func(chat.StreamChunk, error) bool) {
		for _, c := range cs {
			if !yield(c, nil) {
				return
			}
		}
	}
}

func slicesContainType(events []map[string]any, typ string) bool {
	for _, e := range events {
		if e["type"] == typ {
			return true
		}
	}
	return false
}

func mustJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}
