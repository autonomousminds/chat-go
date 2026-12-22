package github

import (
	"strconv"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/mdcard"
	"github.com/autonomousminds/chat-go/markdown"
)

// issueOpened is the message of an "issues" opened event, or nil when the
// payload lacks it.
func (a *Adapter) issueOpened(p webhookPayload) *chat.Message {
	if p.Issue == nil || p.Repository == nil || p.Issue.User == nil {
		return nil
	}
	return a.parseIssue(p.Issue, *p.Repository)
}

// issueComment is the message of an issue_comment event: a comment on an
// issue or in a pull request's conversation.
func (a *Adapter) issueComment(p webhookPayload) *chat.Message {
	if p.Issue == nil || p.Comment == nil || p.Repository == nil || p.Comment.User == nil {
		return nil
	}
	t := ThreadID{Owner: p.Repository.Owner.Login, Repo: p.Repository.Name, Number: p.Issue.Number, Issue: p.Issue.PullRequest == nil}
	return a.parseComment(p.Comment, rawIssueComment, *p.Repository, t)
}

// reviewComment is the message of a pull_request_review_comment event. A
// reply belongs to the thread of the comment it replies to; any other
// comment starts a thread.
func (a *Adapter) reviewComment(p webhookPayload) *chat.Message {
	if p.PullRequest == nil || p.Comment == nil || p.Repository == nil || p.Comment.User == nil {
		return nil
	}
	root := p.Comment.InReplyToID
	if root == 0 {
		root = p.Comment.ID
	}
	t := ThreadID{Owner: p.Repository.Owner.Login, Repo: p.Repository.Name, Number: p.PullRequest.Number, ReviewCommentID: root}
	return a.parseComment(p.Comment, rawReviewComment, *p.Repository, t)
}

// parseIssue makes the opening message of an issue thread: its title and
// body, with the thread ID as message ID, as issue and comment IDs can
// coincide.
func (a *Adapter) parseIssue(issue *Issue, repo Repository) *chat.Message {
	threadID := ThreadID{Owner: repo.Owner.Login, Repo: repo.Name, Number: issue.Number, Issue: true}.String()
	body := issue.Title
	if issue.Body != "" {
		body += "\n\n" + issue.Body
	}
	m := a.parseBody(body)
	m.ID, m.ThreadID = threadID, threadID
	m.Author = a.author(issue.User)
	m.Metadata = chat.MessageMetadata{DateSent: issue.CreatedAt}
	m.Raw = &RawMessage{
		Type:  rawIssueComment,
		Issue: issue,
		Comment: Comment{
			ID: issue.ID, Body: body, User: issue.User, HTMLURL: issue.HTMLURL,
			CreatedAt: issue.CreatedAt, UpdatedAt: issue.UpdatedAt,
		},
		Repository: repo,
		Number:     issue.Number,
		ThreadType: "issue",
	}
	return m
}

// parseComment makes the message of an issue or review comment.
func (a *Adapter) parseComment(c *Comment, kind string, repo Repository, t ThreadID) *chat.Message {
	m := a.parseBody(c.Body)
	m.ID = strconv.FormatInt(c.ID, 10)
	m.ThreadID = t.String()
	m.Author = a.author(c.User)
	m.Metadata = chat.MessageMetadata{DateSent: c.CreatedAt}
	if !c.UpdatedAt.Equal(c.CreatedAt) {
		m.Metadata.Edited, m.Metadata.EditedAt = true, c.UpdatedAt
	}
	if repo.FullName == "" {
		repo.FullName = repo.Owner.Login + "/" + repo.Name
	}
	raw := &RawMessage{Type: kind, Comment: *c, Repository: repo, Number: t.Number}
	if kind == rawIssueComment {
		raw.ThreadType = "pr"
		if t.Issue {
			raw.ThreadType = "issue"
		}
	}
	m.Raw = raw
	return m
}

// ParseRaw rebuilds a message from its RawMessage.
func (a *Adapter) ParseRaw(raw *RawMessage) *chat.Message {
	t := ThreadID{Owner: raw.Repository.Owner.Login, Repo: raw.Repository.Name, Number: raw.Number}
	switch {
	case raw.Type == rawIssueComment && raw.Issue != nil:
		return a.parseIssue(raw.Issue, raw.Repository)
	case raw.Type == rawIssueComment:
		t.Issue = raw.ThreadType == "issue"
	default:
		t.ReviewCommentID = raw.Comment.InReplyToID
		if t.ReviewCommentID == 0 {
			t.ReviewCommentID = raw.Comment.ID
		}
	}
	c := raw.Comment
	return a.parseComment(&c, raw.Type, raw.Repository, t)
}

// parseBody makes a message of a comment's Markdown body.
func (a *Adapter) parseBody(body string) *chat.Message {
	formatted := markdown.Parse(body)
	// People mention an App by its name, without the "[bot]" of its login.
	name := strings.TrimSuffix(a.UserName(), "[bot]")
	return &chat.Message{
		Text:           markdown.PlainText(formatted),
		Formatted:      formatted,
		IsMention:      mdcard.MentionsUser(formatted, name, a.BotUserID()),
		MentionChecked: true,
	}
}

// author makes the author of a message; nil is an account GitHub leaves out.
func (a *Adapter) author(u *User) chat.Author {
	if u == nil {
		return chat.Author{IsBot: chat.BotUnknown}
	}
	bot := chat.NotBot
	if u.Type == "Bot" {
		bot = chat.Bot
	}
	return chat.Author{
		UserID:   strconv.FormatInt(u.ID, 10),
		UserName: u.Login,
		FullName: u.Login,
		IsBot:    bot,
		IsMe:     a.isBot(u),
	}
}
