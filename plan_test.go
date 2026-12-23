package chat_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/chattest"
	"github.com/autonomousminds/chat-go/markdown"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestPlanFallback(t *testing.T) {
	ctx := t.Context()
	a := chattest.New("test")
	th := planThread(t, a)

	p := chat.NewPlan(chat.PlanText("Looking into it"))
	if _, err := p.AddTask(ctx, chat.AddTaskOptions{Title: chat.PlanText("too early")}); !errors.Is(err, chat.ErrPlanNotPosted) {
		t.Fatalf("AddTask before posting: %v", err)
	}
	if err := th.PostPlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	if posts := a.Posts(); len(posts) != 1 || planLines(posts[0].Message) != "📋 Looking into it\n🔄 Looking into it" {
		t.Fatalf("posts %+v", posts)
	}
	if p.ID() != "sent1" || p.ThreadID() != "test:C1:T1" {
		t.Errorf("bound to %q in %q", p.ID(), p.ThreadID())
	}

	fetch, err := p.AddTask(ctx, chat.AddTaskOptions{Title: chat.PlanMarkdown("Fetch **data**")})
	if err != nil {
		t.Fatal(err)
	}
	if fetch.Title != "Fetch data" || fetch.Status != chat.TaskInProgress || p.Title() != "Fetch data" {
		t.Errorf("added %+v, title %q", fetch, p.Title())
	}
	if _, err := p.UpdateTask(ctx, chat.PlanTaskUpdate{Status: chat.TaskError}); err != nil {
		t.Fatal(err)
	}
	if err := p.Complete(ctx, chat.PlanText("Done")); err != nil {
		t.Fatal(err)
	}
	edits := a.Edits()
	want := []string{
		"📋 Fetch data\n✅ Looking into it\n🔄 Fetch data",
		"📋 Fetch data\n✅ Looking into it\n❌ Fetch data",
		"📋 Done\n✅ Looking into it\n❌ Fetch data",
	}
	var got []string
	for _, e := range edits {
		if e.MessageID != "sent1" {
			t.Errorf("edited %q", e.MessageID)
		}
		got = append(got, planLines(e.Message))
	}
	if !slices.Equal(got, want) {
		t.Errorf("edits\n%q\nwant\n%q", got, want)
	}
}

// Markdown takes a line break alone for a space, and the text of a title for
// markup.
func TestPlanFallbackIsMarkdown(t *testing.T) {
	a := chattest.New("test")
	if err := planThread(t, a).PostPlan(t.Context(), chat.NewPlan(chat.PlanText("Read *.go\nand *.md"))); err != nil {
		t.Fatal(err)
	}
	body, ok := a.Posts()[0].Message.Body.(chat.ASTBody)
	if !ok {
		t.Fatalf("posted a %T", a.Posts()[0].Message.Body)
	}
	want := "📋 Read \\*.go\\\nand \\*.md\\\n🔄 Read \\*.go\\\nand \\*.md\n"
	if got := markdown.String(body.Root); got != want {
		t.Errorf("posted\n%s\nwant\n%s", got, want)
	}
}

func TestPlanTasks(t *testing.T) {
	ctx := t.Context()
	a := chattest.New("test")
	p := chat.NewPlan(chat.PlanContent{})
	if p.Title() != "Plan" {
		t.Errorf("default title %q", p.Title())
	}
	if err := planThread(t, a).PostPlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	first, _ := p.CurrentTask()

	// Side-by-side tasks stay in progress; the current task is the last.
	left, _ := p.AddTask(ctx, chat.AddTaskOptions{Title: chat.PlanItems("left", "side"), KeepPrevious: true})
	right, _ := p.AddTask(ctx, chat.AddTaskOptions{Title: chat.PlanText(""), KeepPrevious: true})
	if left.Title != "left side" || right.Title != "Task" {
		t.Errorf("titles %q %q", left.Title, right.Title)
	}
	if cur, _ := p.CurrentTask(); cur.ID != right.ID {
		t.Errorf("current %+v", cur)
	}
	if _, err := p.UpdateTask(ctx, chat.PlanTaskUpdate{ID: left.ID, Status: chat.TaskComplete, Output: chat.PlanText("ok")}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpdateTask(ctx, chat.PlanTaskUpdate{ID: "nope"}); !errors.Is(err, chat.ErrUnknownTask) {
		t.Errorf("unknown task: %v", err)
	}
	var statuses []chat.TaskStatus
	for _, task := range p.Tasks() {
		statuses = append(statuses, task.Status)
	}
	if !slices.Equal(statuses, []chat.TaskStatus{chat.TaskInProgress, chat.TaskComplete, chat.TaskInProgress}) {
		t.Errorf("statuses %v", statuses)
	}
	if p.Model().Tasks[1].Output.Text != "ok" {
		t.Errorf("output %+v", p.Model().Tasks[1])
	}

	// With nothing in progress, the current task is the last one.
	_ = p.Complete(ctx, chat.PlanContent{})
	if cur, _ := p.CurrentTask(); cur.ID != right.ID || cur.Status != chat.TaskComplete || p.Title() != "Task" {
		t.Errorf("after Complete: %+v, title %q", cur, p.Title())
	}

	reset, err := p.Reset(ctx, chat.PlanText("Again"))
	if err != nil {
		t.Fatal(err)
	}
	if tasks := p.Tasks(); len(tasks) != 1 || tasks[0] != reset || reset.ID == first.ID || reset.Title != "Again" {
		t.Errorf("after Reset: %+v", tasks)
	}
}

func TestPlanNative(t *testing.T) {
	ctx := t.Context()
	a := &planAdapter{Adapter: chattest.New("test")}
	bot, _ := newBotWithAdapter(t, a)
	th, err := bot.Thread("test:C1:T1")
	if err != nil {
		t.Fatal(err)
	}
	p := chat.NewPlan(chat.PlanText("Start"))
	if err := th.PostPlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := p.AddTask(ctx, chat.AddTaskOptions{Title: chat.PlanText("Step"), Details: chat.PlanItems("a", "b")}); err != nil {
		t.Fatal(err)
	}
	if len(a.Posts()) != 0 || len(a.Edits()) != 0 {
		t.Errorf("fell back to text")
	}
	if len(a.posted) != 1 || len(a.edited) != 1 || a.edited[0].messageID != "plan-1" {
		t.Fatalf("posted %+v edited %+v", a.posted, a.edited)
	}
	// The adapter gets a copy: later changes do not reach a model already sent.
	if len(a.posted[0].model.Tasks) != 1 || a.edited[0].model.Tasks[1].Details.Items[1] != "b" {
		t.Errorf("models %+v %+v", a.posted[0].model, a.edited[0].model)
	}

	ch, err := bot.Channel("test:C1")
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.PostPlan(ctx, chat.NewPlan(chat.PlanText("Top"))); err != nil {
		t.Fatal(err)
	}
	if a.posted[1].threadID != "test:C1" {
		t.Errorf("channel plan posted to %q", a.posted[1].threadID)
	}
}

func TestPlanEditsInOrder(t *testing.T) {
	ctx := t.Context()
	a := &planAdapter{Adapter: chattest.New("test")}
	bot, _ := newBotWithAdapter(t, a)
	th, _ := bot.Thread("test:C1:T1")
	p := chat.NewPlan(chat.PlanText("Start"))
	if err := th.PostPlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := p.AddTask(ctx, chat.AddTaskOptions{Title: chat.PlanText("t"), KeepPrevious: true}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	last := a.edited[len(a.edited)-1].model
	if len(a.edited) != 20 || len(last.Tasks) != 21 {
		t.Errorf("%d edits, last with %d tasks", len(a.edited), len(last.Tasks))
	}
}

func TestPlanContentJSON(t *testing.T) {
	tests := []struct {
		content chat.PlanContent
		json    string
	}{
		{chat.PlanText("hi"), `"hi"`},
		{chat.PlanItems("a", "b"), `["a","b"]`},
		{chat.PlanMarkdown("**hi**"), `{"markdown":"**hi**"}`},
		{chat.PlanContent{AST: markdown.Parse("hi")}, `{"ast":{"type":"root","children":[{"type":"paragraph","children":[{"type":"text","value":"hi"}]}]}}`},
	}
	for _, tt := range tests {
		data, err := json.Marshal(tt.content)
		if err != nil || string(data) != tt.json {
			t.Errorf("Marshal(%+v) = %s, %v", tt.content, data, err)
			continue
		}
		var back chat.PlanContent
		if err := json.Unmarshal(data, &back); err != nil || back.PlainText() != tt.content.PlainText() {
			t.Errorf("Unmarshal(%s) = %+v, %v", data, back, err)
		}
	}
	var bad chat.PlanContent
	if err := json.Unmarshal([]byte(`{"other":1}`), &bad); err == nil {
		t.Error("unknown object decoded")
	}

	m := chat.PlanModel{Title: "T", Tasks: []chat.PlanModelTask{{ID: "1", Title: "T", Status: chat.TaskPending}}}
	if data, _ := json.Marshal(m); string(data) != `{"title":"T","tasks":[{"id":"1","title":"T","status":"pending"}]}` {
		t.Errorf("model JSON %s", data)
	}
}

// planThread returns thread test:C1:T1 of a Chat on a.
func planThread(t *testing.T, a *chattest.Adapter) *chat.Thread {
	t.Helper()
	bot, _ := newBot(t, a, chat.Concurrency{})
	th, err := bot.Thread("test:C1:T1")
	if err != nil {
		t.Fatal(err)
	}
	return th
}

func newBotWithAdapter(t *testing.T, a chat.Adapter) (*chat.Chat, chat.StateStore) {
	t.Helper()
	state := memory.New()
	bot, err := chat.New(context.Background(), chat.Config{UserName: "bot", Adapters: []chat.Adapter{a}, State: state})
	if err != nil {
		t.Fatal(err)
	}
	return bot, state
}

// planAdapter is a chattest.Adapter with native plans.
type planAdapter struct {
	*chattest.Adapter
	mu     sync.Mutex
	posted []planCall
	edited []planCall
}

type planCall struct {
	threadID, messageID string
	model               chat.PlanModel
}

func (a *planAdapter) PostPlan(_ context.Context, threadID string, m chat.PlanModel) (*chat.SentMessage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.posted = append(a.posted, planCall{threadID: threadID, model: m})
	return &chat.SentMessage{ID: fmt.Sprintf("plan-%d", len(a.posted))}, nil
}

func (a *planAdapter) EditPlan(_ context.Context, threadID, messageID string, m chat.PlanModel) (*chat.SentMessage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.edited = append(a.edited, planCall{threadID: threadID, messageID: messageID, model: m})
	return &chat.SentMessage{ID: messageID}, nil
}

// planLines returns the text of a plan that was posted as Markdown.
func planLines(m chat.PostableMessage) string {
	if body, ok := m.Body.(chat.ASTBody); ok {
		return markdown.PlainText(body.Root)
	}
	return fmt.Sprintf("%#v", m.Body)
}
