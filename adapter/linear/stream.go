package linear

import (
	"context"
	"errors"
	"iter"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/pause"
	"github.com/autonomousminds/chat-go/markdown"
)

// abandonTimeout bounds sending the text of a stream that failed.
const abandonTimeout = 30 * time.Second

// streamSession streams a reply into an agent session. Activities cannot
// be edited, so text is sent in pieces as each becomes complete Markdown:
// before a task update, as a thought, and at the end, as the response. A task,
// plan title or thought that fails does not end the reply: the text of a
// refused thought goes with the next piece. When chunks or the response fails,
// the text that arrived is still sent, except a piece Linear may already have.
//
// See https://linear.app/developers/agent-interaction.
func (a *Adapter) streamSession(ctx context.Context, t ThreadID, threadID string, chunks iter.Seq2[chat.StreamChunk, error]) (*chat.SentMessage, error) {
	var (
		renderer  markdown.StreamRenderer
		sent      string         // the Markdown already sent, answered or not
		delivered string         // the part of sent that Linear confirmed
		last      *AgentActivity // the activity that ended it
		lost      error          // why a thought went unanswered
	)
	// flush sends the Markdown after what was sent as an activity of type
	// typ, unless it is blank and force is not set.
	flush := func(ctx context.Context, typ, text string, force bool) error {
		piece := strings.TrimPrefix(text, sent)
		body := strings.TrimSpace(piece)
		if body == "" && !force {
			return nil
		}
		var act *AgentActivity
		err := pause.Finish(ctx, func(ctx context.Context) (err error) {
			act, err = a.createActivity(ctx, t.AgentSessionID, bodyContent(typ, body), false)
			return err
		})
		if err != nil {
			if _, ok := errors.AsType[*unansweredError](err); ok {
				// Linear may have it; sending it again could show it twice.
				sent = text
				lost = errors.Join(lost, err)
			}
			return err
		}
		sent, last = text, act
		delivered += piece
		return nil
	}
	// abandon ends a reply that cause cut short.
	abandon := func(cause error) (*chat.SentMessage, error) {
		// cause is often that ctx was cancelled.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abandonTimeout)
		defer cancel()
		err := errors.Join(cause, flush(ctx, "response", renderer.Finish(), false))
		if last == nil {
			return nil, err
		}
		msg := a.sentActivity(ctx, t, threadID, last)
		msg.Delivered = new(delivered)
		return msg, err
	}

	for c, err := range chunks {
		if err != nil {
			return abandon(err)
		}
		var failed error
		switch {
		case c.Markdown != "":
			renderer.Push(c.Markdown)
		case c.Task != nil:
			// Text before an action is shown as a thought, apart from the
			// response.
			failed = errors.Join(flush(ctx, "thought", renderer.Committable(), false), a.sendTask(ctx, t.AgentSessionID, c.Task))
		case c.PlanTitle != "":
			failed = a.updatePlan(ctx, t.AgentSessionID, c.PlanTitle)
		}
		if failed != nil {
			if ctx.Err() != nil {
				return abandon(failed)
			}
			if host, err := a.hostOrErr(); err == nil {
				host.Logger().WarnContext(ctx, "linear: showing the progress of a reply failed", "session", t.AgentSessionID, "error", failed)
			}
		}
	}
	if err := flush(ctx, "response", renderer.Finish(), true); err != nil {
		return abandon(err)
	}
	msg := a.sentActivity(ctx, t, threadID, last)
	if lost != nil {
		msg.Delivered = new(delivered)
	}
	return msg, lost
}

// sendTask shows a task update: an error activity when it failed,
// otherwise an action, ephemeral until the task completes.
func (a *Adapter) sendTask(ctx context.Context, sessionID string, task *chat.TaskUpdate) error {
	if task.Status == chat.TaskError {
		var lines []string
		for _, s := range []string{task.Title, task.Output} {
			if s != "" {
				lines = append(lines, s)
			}
		}
		_, err := a.createActivity(ctx, sessionID, bodyContent("error", strings.Join(lines, "\n")), false)
		return err
	}
	_, err := a.createActivity(ctx, sessionID, actionContent(task.Title, task.Output), task.Status != chat.TaskComplete)
	return err
}

// updatePlan sets the agent session's plan to one completed step.
//
// See https://linear.app/developers/agent-interaction#agent-plans.
func (a *Adapter) updatePlan(ctx context.Context, sessionID, title string) error {
	plan := []map[string]string{{"content": title, "status": "completed"}}
	return a.mutate(ctx, "agentSessionUpdate", `mutation ChatAgentSessionUpdate($id: String!, $input: AgentSessionUpdateInput!) {
  agentSessionUpdate(id: $id, input: $input) { success }
}`, map[string]any{"id": sessionID, "input": map[string]any{"plan": plan}})
}
