package chat

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/autonomousminds/chat-go/markdown"
)

// A Plan is a task list posted in a thread and kept up to date as an agent
// works through it. Create one with NewPlan, post it with Thread.PostPlan,
// then call AddTask, UpdateTask and Complete. Platforms with native plans
// (Slack) draw it as a plan block; others get a text list that is edited in
// place.
//
// A Plan is safe for concurrent use. Its edits reach the platform in the
// order they were made, and each carries the plan as it is when sent.
//
//	p := chat.NewPlan(chat.PlanText("Looking into it"))
//	if err := th.PostPlan(ctx, p); err != nil { ... }
//	p.AddTask(ctx, chat.AddTaskOptions{Title: chat.PlanText("Fetch data")})
//	p.UpdateTask(ctx, chat.PlanTaskUpdate{Output: chat.PlanText("Got 42 rows")})
//	p.Complete(ctx, chat.PlanText("Done"))
type Plan struct {
	// editMu orders edits; mu guards the fields below and is never held
	// across a call to the platform.
	editMu sync.Mutex
	mu     sync.Mutex
	model  PlanModel
	posted *postedPlan
}

// NewPlan returns a plan titled with initial whose first task, of the same
// title, is in progress. An empty title becomes "Plan".
func NewPlan(initial PlanContent) *Plan {
	p := &Plan{}
	p.model, _ = newPlanModel(initial)
	return p
}

// ID returns the ID of the plan's message, or "" before it is posted.
func (p *Plan) ID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.posted == nil {
		return ""
	}
	return p.posted.messageID
}

// ThreadID returns the thread the plan was posted in, or "" before it is
// posted.
func (p *Plan) ThreadID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.posted == nil {
		return ""
	}
	return p.posted.threadID
}

// Title returns the plan's title.
func (p *Plan) Title() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.model.Title
}

// Tasks returns the plan's tasks in order.
func (p *Plan) Tasks() []PlanTask {
	p.mu.Lock()
	defer p.mu.Unlock()
	tasks := make([]PlanTask, len(p.model.Tasks))
	for i, t := range p.model.Tasks {
		tasks[i] = t.summary()
	}
	return tasks
}

// CurrentTask returns the last task in progress, or the last task when none
// is. It reports false for a plan with no tasks.
func (p *Plan) CurrentTask() (PlanTask, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.model.current()
	if t == nil {
		return PlanTask{}, false
	}
	return t.summary(), true
}

// Model returns a copy of the plan as adapters receive it.
func (p *Plan) Model() PlanModel {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.model.clone()
}

// FallbackText returns the plan as text, for platforms without native
// plans: the title, then a line per task with an icon for its status.
func (p *Plan) FallbackText() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.model.fallbackText()
}

// AddTask adds a task in progress and makes its title the plan's title. By
// default the tasks in progress are completed first; set KeepPrevious for
// tasks that run side by side. It returns ErrPlanNotPosted before the plan
// is posted.
func (p *Plan) AddTask(ctx context.Context, opts AddTaskOptions) (PlanTask, error) {
	return p.mutate(ctx, func(m *PlanModel) (PlanTask, error) {
		title := opts.Title.PlainText()
		if title == "" {
			title = "Task"
		}
		if !opts.KeepPrevious {
			for i := range m.Tasks {
				if m.Tasks[i].Status == TaskInProgress {
					m.Tasks[i].Status = TaskComplete
				}
			}
		}
		t := PlanModelTask{ID: newTaskID(), Title: title, Status: TaskInProgress, Details: opts.Details}
		m.Tasks = append(m.Tasks, t)
		m.Title = title
		return t.summary(), nil
	})
}

// UpdateTask sets the output or status of a task: the one with u.ID, or the
// current task when u.ID is empty. A zero update sends the plan again
// unchanged. It returns ErrUnknownTask when no task has u.ID, and
// ErrPlanNotPosted before the plan is posted.
func (p *Plan) UpdateTask(ctx context.Context, u PlanTaskUpdate) (PlanTask, error) {
	return p.mutate(ctx, func(m *PlanModel) (PlanTask, error) {
		var t *PlanModelTask
		if u.ID != "" {
			for i := range m.Tasks {
				if m.Tasks[i].ID == u.ID {
					t = &m.Tasks[i]
				}
			}
			if t == nil {
				return PlanTask{}, fmt.Errorf("chat: task %q: %w", u.ID, ErrUnknownTask)
			}
		} else if t = m.current(); t == nil {
			return PlanTask{}, ErrUnknownTask
		}
		if !u.Output.IsZero() {
			t.Output = u.Output
		}
		if u.Status != "" {
			t.Status = u.Status
		}
		return t.summary(), nil
	})
}

// Reset replaces every task with one in progress titled initial, as
// NewPlan does, and returns it. It returns ErrPlanNotPosted before the plan
// is posted.
func (p *Plan) Reset(ctx context.Context, initial PlanContent) (PlanTask, error) {
	return p.mutate(ctx, func(m *PlanModel) (PlanTask, error) {
		var first PlanTask
		*m, first = newPlanModel(initial)
		return first, nil
	})
}

// Complete completes the tasks in progress and sets the plan's final title;
// an empty message keeps the current one. It returns ErrPlanNotPosted
// before the plan is posted.
func (p *Plan) Complete(ctx context.Context, message PlanContent) error {
	_, err := p.mutate(ctx, func(m *PlanModel) (PlanTask, error) {
		for i := range m.Tasks {
			if m.Tasks[i].Status == TaskInProgress {
				m.Tasks[i].Status = TaskComplete
			}
		}
		if title := message.PlainText(); title != "" {
			m.Title = title
		}
		return PlanTask{}, nil
	})
	return err
}

// mutate changes the model with change and sends the plan.
func (p *Plan) mutate(ctx context.Context, change func(*PlanModel) (PlanTask, error)) (PlanTask, error) {
	p.mu.Lock()
	if p.posted == nil {
		p.mu.Unlock()
		return PlanTask{}, ErrPlanNotPosted
	}
	t, err := change(&p.model)
	p.mu.Unlock()
	if err != nil {
		return PlanTask{}, err
	}
	return t, p.edit(ctx)
}

// edit sends the plan as it is now. Edits are made one at a time, so the
// last one sent carries the latest plan.
func (p *Plan) edit(ctx context.Context) error {
	p.editMu.Lock()
	defer p.editMu.Unlock()
	p.mu.Lock()
	at, model := *p.posted, p.model.clone()
	p.mu.Unlock()
	if pp, ok := at.adapter.(PlanPoster); ok {
		_, err := pp.EditPlan(ctx, at.threadID, at.messageID, model)
		return err
	}
	sent, err := editMessage(ctx, at.adapter, at.threadID, at.messageID, model.message())
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.posted.threadID, p.posted.messageID = afterEdit(sent, at.threadID, at.messageID)
	return nil
}

// post sends the plan with send, natively when the adapter has plans, and
// binds it to the message.
func (p *Plan) post(a Adapter, threadID string, native func(PlanPoster, PlanModel) (*SentMessage, error), fallback func(PostableMessage) (*SentMessage, error)) error {
	p.editMu.Lock()
	defer p.editMu.Unlock()
	model := p.Model()
	var sent *SentMessage
	var err error
	if pp, ok := a.(PlanPoster); ok {
		sent, err = native(pp, model)
	} else {
		sent, err = fallback(model.message())
	}
	if sent == nil {
		return err
	}
	at := &postedPlan{adapter: a, threadID: threadID, messageID: sent.ID}
	if sent.ThreadID != "" {
		at.threadID = sent.ThreadID
	}
	p.mu.Lock()
	p.posted = at
	p.mu.Unlock()
	return err // not nil when only part of a long plan was sent
}

// postedPlan is where a plan was posted.
type postedPlan struct {
	adapter   Adapter
	threadID  string
	messageID string
}

// PostPlan posts p in the thread and binds it to the message, so that its
// later changes edit it. Adapters that implement PlanPoster draw it
// natively; others post its FallbackText, a line for each task.
func (t *Thread) PostPlan(ctx context.Context, p *Plan) error {
	err := p.post(t.adapter, t.id,
		func(pp PlanPoster, m PlanModel) (*SentMessage, error) { return pp.PostPlan(ctx, t.id, m) },
		func(m PostableMessage) (*SentMessage, error) { return t.adapter.PostMessage(ctx, t.id, m) })
	t.finishTyping(ctx, nil)
	return err
}

// PostPlan posts p at the top level of the channel; see Thread.PostPlan.
func (ch *Channel) PostPlan(ctx context.Context, p *Plan) error {
	return p.post(ch.adapter, ch.id,
		func(pp PlanPoster, m PlanModel) (*SentMessage, error) { return pp.PostPlan(ctx, ch.id, m) },
		func(m PostableMessage) (*SentMessage, error) {
			if cp, ok := ch.adapter.(ChannelPoster); ok {
				return cp.PostChannelMessage(ctx, ch.id, m)
			}
			return ch.adapter.PostMessage(ctx, ch.id, m)
		})
}

// PlanPoster is implemented by adapters whose platform draws plans
// natively. PostPlan may receive a channel ID, from Channel.PostPlan, in
// place of a thread ID.
type PlanPoster interface {
	PostPlan(ctx context.Context, threadID string, p PlanModel) (*SentMessage, error)
	EditPlan(ctx context.Context, threadID, messageID string, p PlanModel) (*SentMessage, error)
}

// PlanModel is a plan as adapters draw it. Its JSON form is the TypeScript
// SDK's.
type PlanModel struct {
	Title string          `json:"title"`
	Tasks []PlanModelTask `json:"tasks"`
}

// PlanModelTask is one task of a PlanModel.
type PlanModelTask struct {
	ID     string     `json:"id"`
	Title  string     `json:"title"`
	Status TaskStatus `json:"status"`
	// Details are the task's substeps; Output is its result.
	Details PlanContent `json:"details,omitzero"`
	Output  PlanContent `json:"output,omitzero"`
}

// PlanTask is a task's ID, title and status.
type PlanTask struct {
	ID     string
	Title  string
	Status TaskStatus
}

// AddTaskOptions describes a task for Plan.AddTask.
type AddTaskOptions struct {
	Title PlanContent
	// Details are the task's substeps.
	Details PlanContent
	// KeepPrevious leaves the tasks in progress as they are, for tasks
	// that run side by side. By default they are completed.
	KeepPrevious bool
}

// PlanTaskUpdate changes a task with Plan.UpdateTask. Zero fields are left
// as they are.
type PlanTaskUpdate struct {
	// ID is the task to update; empty means the current task.
	ID     string
	Output PlanContent
	Status TaskStatus
}

// PlanContent is a title, details or output in a plan: plain text, a list
// of items, Markdown, or a Markdown tree. Set one field; PlanText,
// PlanItems and PlanMarkdown build each kind.
type PlanContent struct {
	Text     string
	Items    []string
	Markdown string
	AST      *markdown.Root
}

// PlanText returns plain-text plan content.
func PlanText(s string) PlanContent { return PlanContent{Text: s} }

// PlanItems returns plan content that is a list of items.
func PlanItems(items ...string) PlanContent { return PlanContent{Items: items} }

// PlanMarkdown returns plan content in Markdown.
func PlanMarkdown(md string) PlanContent { return PlanContent{Markdown: md} }

// IsZero reports whether c holds no content.
func (c PlanContent) IsZero() bool {
	return c.Text == "" && c.Items == nil && c.Markdown == "" && c.AST == nil
}

// PlainText returns c as one line of plain text, with list items joined by
// spaces.
func (c PlanContent) PlainText() string {
	switch {
	case c.Items != nil:
		return strings.TrimSpace(strings.Join(c.Items, " "))
	case c.Text != "":
		return c.Text
	case c.Markdown != "":
		return markdown.PlainText(markdown.Parse(c.Markdown))
	case c.AST != nil:
		return markdown.PlainText(c.AST)
	}
	return ""
}

// MarshalJSON encodes c as the TypeScript SDK does: a string, an array of
// strings, {"markdown": ...} or {"ast": ...}.
func (c PlanContent) MarshalJSON() ([]byte, error) {
	switch {
	case c.Items != nil:
		return json.Marshal(c.Items)
	case c.Markdown != "":
		return json.Marshal(map[string]string{"markdown": c.Markdown})
	case c.AST != nil:
		return json.Marshal(map[string]*markdown.Root{"ast": c.AST})
	}
	return json.Marshal(c.Text)
}

// UnmarshalJSON decodes any of the forms MarshalJSON writes.
func (c *PlanContent) UnmarshalJSON(data []byte) error {
	*c = PlanContent{}
	if err := json.Unmarshal(data, &c.Text); err == nil {
		return nil
	}
	if err := json.Unmarshal(data, &c.Items); err == nil {
		return nil
	}
	var obj struct {
		Markdown *string        `json:"markdown"`
		AST      *markdown.Root `json:"ast"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("chat: plan content: %w", err)
	}
	switch {
	case obj.Markdown != nil:
		c.Markdown = *obj.Markdown
	case obj.AST != nil:
		c.AST = obj.AST
	default:
		return errors.New("chat: plan content: want a string, a list, markdown or ast")
	}
	return nil
}

// newPlanModel returns a plan whose only task, titled initial, is in
// progress, and that task.
func newPlanModel(initial PlanContent) (PlanModel, PlanTask) {
	title := initial.PlainText()
	if title == "" {
		title = "Plan"
	}
	t := PlanModelTask{ID: newTaskID(), Title: title, Status: TaskInProgress}
	return PlanModel{Title: title, Tasks: []PlanModelTask{t}}, t.summary()
}

// current returns the last task in progress, or else the last task.
func (m *PlanModel) current() *PlanModelTask {
	for i := len(m.Tasks) - 1; i >= 0; i-- {
		if m.Tasks[i].Status == TaskInProgress {
			return &m.Tasks[i]
		}
	}
	if len(m.Tasks) == 0 {
		return nil
	}
	return &m.Tasks[len(m.Tasks)-1]
}

func (m PlanModel) clone() PlanModel {
	m.Tasks = append([]PlanModelTask(nil), m.Tasks...)
	return m
}

func (m PlanModel) fallbackText() string {
	var b strings.Builder
	title := m.Title
	if title == "" {
		title = "Plan"
	}
	b.WriteString("📋 " + title)
	for _, t := range m.Tasks {
		icon := "⬜"
		switch t.Status {
		case TaskComplete:
			icon = "✅"
		case TaskInProgress:
			icon = "🔄"
		case TaskError:
			icon = "❌"
		}
		b.WriteString("\n" + icon + " " + t.Title)
	}
	return b.String()
}

// message is the fallback text as Markdown, in which a line break alone would be
// a space and a title could hold markup.
func (m PlanModel) message() PostableMessage {
	p := markdown.P()
	for line := range strings.Lines(m.fallbackText()) {
		if len(p.Children) > 0 {
			p.Children = append(p.Children, &markdown.Break{})
		}
		p.Children = append(p.Children, markdown.T(strings.TrimRight(line, "\r\n")))
	}
	return FromAST(markdown.Doc(p))
}

func (t PlanModelTask) summary() PlanTask {
	return PlanTask{ID: t.ID, Title: t.Title, Status: t.Status}
}

func newTaskID() string { return rand.Text() }
