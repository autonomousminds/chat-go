package slack

import (
	"context"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// PostPlan implements chat.PlanPoster: the plan is a Block Kit plan block
// with a task card per task. threadID may also be a channel ID, to post at
// the top level.
func (a *Adapter) PostPlan(ctx context.Context, threadID string, p chat.PlanModel) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	args := planArgs(p)
	args["channel"] = t.Channel
	if t.ThreadTS != "" {
		args["thread_ts"] = t.ThreadTS
	}
	args["unfurl_links"], args["unfurl_media"] = false, false
	var resp postResponse
	if err := a.client.Call(ctx, "chat.postMessage", args, &resp); err != nil {
		return nil, err
	}
	if t.ThreadTS == "" {
		// A plan posted in a channel starts a thread of its own.
		threadID = ThreadID{Channel: t.Channel, ThreadTS: resp.TS}.String()
	}
	return &chat.SentMessage{ID: resp.TS, ThreadID: threadID, Raw: resp.raw()}, nil
}

// EditPlan implements chat.PlanPoster.
func (a *Adapter) EditPlan(ctx context.Context, threadID, messageID string, p chat.PlanModel) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	args := planArgs(p)
	args["channel"], args["ts"] = t.Channel, messageID
	var resp postResponse
	if err := a.client.Call(ctx, "chat.update", args, &resp); err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: firstNonEmpty(resp.TS, messageID), ThreadID: threadID, Raw: resp.raw()}, nil
}

// planArgs returns a plan's blocks and its notification text.
func planArgs(p chat.PlanModel) Args {
	title := p.Title
	if title == "" {
		title = "Plan"
	}
	text := []string{title}
	tasks := make([]Block, 0, len(p.Tasks))
	for _, t := range p.Tasks {
		text = append(text, "- ("+string(t.Status)+") "+t.Title)
		task := Block{"type": "task_card", "task_id": t.ID, "title": t.Title, "status": string(t.Status)}
		if details := planRichText(t.Details); details != nil {
			task["details"] = details
		}
		if output := planRichText(t.Output); output != nil {
			task["output"] = output
		}
		tasks = append(tasks, task)
	}
	return Args{
		"text":   strings.Join(text, "\n"),
		"blocks": []Block{{"type": "plan", "title": title, "tasks": tasks}},
	}
}

// planRichText renders plan content as a rich text block: a bullet list
// for items, otherwise a section of plain text. It is nil for no content.
func planRichText(c chat.PlanContent) Block {
	textElement := func(s string) Block {
		return Block{"type": "rich_text_section", "elements": []Block{{"type": "text", "text": s}}}
	}
	if c.Items != nil {
		items := make([]Block, len(c.Items))
		for i, item := range c.Items {
			items[i] = textElement(item)
		}
		return Block{"type": "rich_text", "elements": []Block{{"type": "rich_text_list", "style": "bullet", "elements": items}}}
	}
	var text string
	switch {
	case c.Text != "":
		text = c.Text
	case c.Markdown != "":
		text = markdown.PlainText(markdown.Parse(c.Markdown))
	case c.AST != nil:
		text = markdown.PlainText(c.AST)
	}
	if text == "" {
		return nil
	}
	return Block{"type": "rich_text", "elements": []Block{textElement(text)}}
}
