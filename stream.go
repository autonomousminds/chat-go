package chat

import "time"

// A StreamChunk is a piece of a streamed reply: text, a reasoning delta, a
// task update or a plan title. Exactly one of the chunk kinds is set; Text
// returns a text chunk.
type StreamChunk struct {
	// Markdown is reply text, in Markdown.
	Markdown string
	// Reasoning is a delta of the model's reasoning. Consecutive reasoning
	// chunks form one block; text ends it.
	Reasoning string
	// Task is an update to one task of an agent's plan.
	Task *TaskUpdate
	// PlanTitle sets the title of the agent's plan.
	PlanTitle string
}

// TextChunk returns a chunk of reply text.
func TextChunk(markdown string) StreamChunk { return StreamChunk{Markdown: markdown} }

// TaskUpdate is the state of one task in a streamed plan.
type TaskUpdate struct {
	ID      string
	Title   string
	Status  TaskStatus
	Details string
	Output  string
}

// TaskStatus is the state of a task.
type TaskStatus string

// Task statuses.
const (
	TaskPending    TaskStatus = "pending"
	TaskInProgress TaskStatus = "in_progress"
	TaskComplete   TaskStatus = "complete"
	TaskError      TaskStatus = "error"
)

// StreamOptions changes how a reply is streamed.
type StreamOptions struct {
	// UpdateInterval is how often the post-and-edit fallback edits the
	// message; zero means the Chat's default.
	UpdateInterval time.Duration
	// Placeholder is posted before the first text arrives, on adapters
	// without native streaming. Nil means the Chat's default; a pointer to ""
	// posts nothing until there is text.
	Placeholder *string
	// AIGenerated and FeedbackButtons are as in PostableMessage.
	AIGenerated     bool
	FeedbackButtons bool
	// RecipientUserID and RecipientTeamID address the stream to a user, on
	// platforms whose streaming API needs one (Slack).
	RecipientUserID string
	RecipientTeamID string
	// TaskDisplay chooses how task updates are drawn, on platforms that draw
	// them.
	TaskDisplay TaskDisplay
}

// TaskDisplay chooses how task updates are drawn.
type TaskDisplay string

// Task displays.
const (
	// TaskTimeline draws each task inline with the text.
	TaskTimeline TaskDisplay = "timeline"
	// TaskPlan groups all tasks in one plan block.
	TaskPlan TaskDisplay = "plan"
)
