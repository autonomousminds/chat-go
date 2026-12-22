package linear

import (
	"context"
	"iter"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// streamSession streams a reply into an agent session. Activities cannot
// be edited, so text is sent in pieces as each becomes complete Markdown:
// before a task update, as a thought, and at the end, as the response.
//
// See https://linear.app/developers/agent-interaction.
func (a *Adapter) streamSession(ctx context.Context, t ThreadID, threadID string, chunks iter.Seq2[chat.StreamChunk, error]) (*chat.SentMessage, error) {
	var (
		renderer markdown.StreamRenderer
		sent     string // the Markdown already sent
	)
	// flush sends the Markdown after what was sent as an activity of type
	// typ, unless it is blank and force is not set.
	flush := func(typ, text string, force bool) (*AgentActivity, error) {
		delta := strings.TrimSpace(strings.TrimPrefix(text, sent))
		if delta == "" && !force {
			return nil, nil
		}
		sent = text
		return a.createActivity(ctx, t.AgentSessionID, bodyContent(typ, delta), false)
	}

	for c, err := range chunks {
		if err != nil {
			return nil, err
		}
		switch {
		case c.Markdown != "":
			renderer.Push(c.Markdown)
		case c.Task != nil:
			// Text before an action is shown as a thought, apart from the
			// response.
			if _, err := flush("thought", renderer.Committable(), false); err != nil {
				return nil, err
			}
			if err := a.sendTask(ctx, t.AgentSessionID, c.Task); err != nil {
				return nil, err
			}
		case c.PlanTitle != "":
			if err := a.updatePlan(ctx, t.AgentSessionID, c.PlanTitle); err != nil {
				return nil, err
			}
		}
	}
	text := renderer.Finish()
	if !strings.HasPrefix(text, sent) {
		// Closing the Markdown left open changed text that was already sent.
		text = renderer.Text()
	}
	final, err := flush("response", text, true)
	if err != nil {
		return nil, err
	}
	return a.sentActivity(ctx, t, threadID, final), nil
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
