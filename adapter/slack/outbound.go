package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/mention"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

// PostMessage implements chat.Adapter. Text goes as plain text, Markdown
// and trees as markdown_text (Slack renders them), and cards as Block Kit.
// Files are uploaded to the thread first.
//
// Text longer than Slack takes in one message goes out as several, and the
// last one is returned. If one of them fails, the message before it is
// returned with the error.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	m, err = a.resolveMentions(ctx, threadID, m)
	if err != nil {
		return nil, err
	}
	if len(m.Attachments) > 0 {
		return nil, chat.NotSupported("slack", "attachments by URL")
	}
	if len(m.Files) > 0 {
		return a.postWithFiles(ctx, t, threadID, m)
	}
	args, err := a.messageArgs(m)
	if err != nil {
		return nil, err
	}
	pieces := splitArgs(args)
	var sent *chat.SentMessage
	var delivered []string
	for i, args := range pieces {
		next, err := a.post(ctx, t, args)
		if err != nil {
			if len(pieces) > 1 {
				err = fmt.Errorf("slack: posting message %d of %d: %w", i+1, len(pieces), err)
			}
			if sent != nil {
				sent.Delivered = new(strings.Join(delivered, "\n"))
			}
			return sent, err
		}
		sent = next
		if md, ok := args["markdown_text"].(string); ok {
			delivered = append(delivered, md)
		} else if text, ok := args["text"].(string); ok {
			// As typed, like the text of a message that arrives whole.
			root, _ := mrkdwnFallback(text)
			delivered = append(delivered, markdown.String(root))
		}
	}
	return sent, nil
}

// post posts one message with the content args.
func (a *Adapter) post(ctx context.Context, t ThreadID, args Args) (*chat.SentMessage, error) {
	args["channel"] = t.Channel
	if t.ThreadTS != "" {
		args["thread_ts"] = t.ThreadTS
	}
	args["unfurl_links"], args["unfurl_media"] = false, false
	var resp postResponse
	if err := a.client.Call(ctx, "chat.postMessage", args, &resp); err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: resp.TS, ThreadID: t.String(), Raw: resp.raw()}, nil
}

// postWithFiles uploads m's files and shares them in one message with m's
// text or card. When Slack has not reported the message's ts a few seconds
// after the upload, the returned ID is "file-" and the file IDs.
func (a *Adapter) postWithFiles(ctx context.Context, t ThreadID, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	var message Args
	if hasContent(m) {
		payload, err := a.responseURLPayload(m)
		if err != nil {
			return nil, err
		}
		if blocks, ok := payload["blocks"]; ok {
			message = Args{"blocks": blocks}
		} else {
			message = Args{"initial_comment": payload["text"]}
		}
	}
	fileIDs, ts, err := a.client.uploadFiles(ctx, uploads(m.Files), t.Channel, t.ThreadTS, message)
	if err != nil {
		return nil, err
	}
	if ts == "" {
		ts = fileMessagePrefix + strings.Join(fileIDs, ",")
	}
	return &chat.SentMessage{ID: ts, ThreadID: threadID, Raw: map[string]any{"channel": t.Channel, "ts": ts, "files": fileIDs}}, nil
}

// fileMessagePrefix starts the ID of a message with files whose ts Slack has
// not reported.
const fileMessagePrefix = "file-"

// PostChannelMessage implements chat.ChannelPoster: it posts at the top
// level of a channel.
func (a *Adapter) PostChannelMessage(ctx context.Context, channelID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	channel, err := channelOf(channelID)
	if err != nil {
		return nil, err
	}
	sent, err := a.PostMessage(ctx, ThreadID{Channel: channel}.String(), m)
	if sent == nil || strings.HasPrefix(sent.ID, fileMessagePrefix) {
		return sent, err // the ts of files, and so their thread, may not be known
	}
	// The new message starts a thread of its own.
	sent.ThreadID = ThreadID{Channel: channel, ThreadTS: sent.ID}.String()
	return sent, err
}

// EditMessage implements chat.MessageEditor. An ephemeral message is replaced
// through its interaction's response URL.
func (a *Adapter) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return nil, chat.NotSupported("slack", "files in edits")
	}
	m, err = a.resolveMentions(ctx, threadID, m)
	if err != nil {
		return nil, err
	}
	ref, err := decodeEphemeralID(messageID)
	if err != nil {
		return nil, err
	}
	if ref != nil {
		payload, err := a.responseURLPayload(m)
		if err != nil {
			return nil, err
		}
		payload["replace_original"] = true
		if t.ThreadTS != "" {
			payload["thread_ts"] = t.ThreadTS
		}
		if err := a.client.postResponseURL(ctx, ref.ResponseURL, payload); err != nil {
			return nil, err
		}
		return &chat.SentMessage{ID: messageID, ThreadID: threadID}, nil
	}
	args, err := a.messageArgs(m)
	if err != nil {
		return nil, err
	}
	text, _ := args["text"].(string)
	if _, ok := args["blocks"]; tooLong(args) || !ok && utf16.Len(text) > maxUpdateText {
		return nil, fmt.Errorf("slack: editing %s: %w", messageID, ErrTooLong)
	}
	return a.update(ctx, t, messageID, args)
}

// update replaces a message's content with args.
func (a *Adapter) update(ctx context.Context, t ThreadID, ts string, args Args) (*chat.SentMessage, error) {
	args["channel"], args["ts"] = t.Channel, ts
	if text, ok := args["text"].(string); ok {
		if _, ok := args["blocks"]; ok {
			// Only the notification, for which Slack would refuse the edit.
			args["text"] = truncateMrkdwn(text, maxUpdateText)
		}
	}
	var resp postResponse
	if err := a.client.Call(ctx, "chat.update", args, &resp); err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: cmp.Or(resp.TS, ts), ThreadID: t.String(), Raw: resp.raw()}, nil
}

// DeleteMessage implements chat.MessageDeleter.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, messageID string) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	ref, err := decodeEphemeralID(messageID)
	if err != nil {
		return err
	}
	if ref != nil {
		return a.client.postResponseURL(ctx, ref.ResponseURL, map[string]any{"delete_original": true})
	}
	return a.client.Call(ctx, "chat.delete", Args{"channel": t.Channel, "ts": messageID}, nil)
}

// AddReaction implements chat.Reactor.
func (a *Adapter) AddReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	return a.react(ctx, "reactions.add", threadID, messageID, e)
}

// RemoveReaction implements chat.Reactor.
func (a *Adapter) RemoveReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	return a.react(ctx, "reactions.remove", threadID, messageID, e)
}

func (a *Adapter) react(ctx context.Context, method, threadID, messageID string, e chat.Emoji) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	name := strings.Trim(a.emoji.Slack(e), ":")
	return a.client.Call(ctx, method, Args{"channel": t.Channel, "timestamp": messageID, "name": name}, nil)
}

// PostEphemeral implements chat.EphemeralPoster: a message only userID
// sees, in the thread.
func (a *Adapter) PostEphemeral(ctx context.Context, threadID, userID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return nil, chat.NotSupported("slack", "files in ephemeral messages")
	}
	m, err = a.resolveMentions(ctx, threadID, m)
	if err != nil {
		return nil, err
	}
	args, err := a.messageArgs(m)
	if err != nil {
		return nil, err
	}
	if tooLong(args) {
		return nil, fmt.Errorf("slack: posting an ephemeral message: %w", ErrTooLong)
	}
	args["channel"], args["user"] = t.Channel, userID
	if t.ThreadTS != "" {
		args["thread_ts"] = t.ThreadTS
	}
	var resp struct {
		postResponse
		MessageTS string `json:"message_ts"`
	}
	if err := a.client.Call(ctx, "chat.postEphemeral", args, &resp); err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: resp.MessageTS, ThreadID: threadID, Raw: resp.raw()}, nil
}

// ScheduleMessage implements chat.Scheduler.
func (a *Adapter) ScheduleMessage(ctx context.Context, threadID string, m chat.PostableMessage, at time.Time) (*chat.ScheduledMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	if at.Unix() <= a.now().Unix() { // Slack counts whole seconds
		return nil, errors.New("slack: a scheduled message must be in the future")
	}
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return nil, chat.NotSupported("slack", "files in scheduled messages")
	}
	m, err = a.resolveMentions(ctx, threadID, m)
	if err != nil {
		return nil, err
	}
	args, err := a.messageArgs(m)
	if err != nil {
		return nil, err
	}
	if tooLong(args) {
		return nil, fmt.Errorf("slack: scheduling a message: %w", ErrTooLong)
	}
	args["channel"], args["post_at"] = t.Channel, at.Unix()
	args["unfurl_links"], args["unfurl_media"] = false, false
	if t.ThreadTS != "" {
		args["thread_ts"] = t.ThreadTS
	}
	var resp struct {
		Response
		ScheduledMessageID string `json:"scheduled_message_id"`
		PostAt             int64  `json:"post_at"`
	}
	if err := a.client.Call(ctx, "chat.scheduleMessage", args, &resp); err != nil {
		return nil, err
	}
	return &chat.ScheduledMessage{
		ID: resp.ScheduledMessageID, ChannelID: "slack:" + t.Channel,
		PostAt: time.Unix(resp.PostAt, 0), Raw: resp,
	}, nil
}

// CancelScheduledMessage implements chat.Scheduler.
func (a *Adapter) CancelScheduledMessage(ctx context.Context, s *chat.ScheduledMessage) error {
	channel := strings.TrimPrefix(s.ChannelID, "slack:")
	return a.client.Call(ctx, "chat.deleteScheduledMessage", Args{"channel": channel, "scheduled_message_id": s.ID}, nil)
}

// OpenModal implements chat.ModalOpener.
func (a *Adapter) OpenModal(ctx context.Context, triggerID string, m *card.Modal, contextID string) (string, error) {
	meta := modalMetadata{ContextID: contextID, PrivateMetadata: m.PrivateMetadata}.encode()
	view, err := ModalToView(m, meta, a.emoji)
	if err != nil {
		return "", err
	}
	var resp struct {
		Response
		View struct {
			ID string `json:"id"`
		} `json:"view"`
	}
	if err := a.client.Call(ctx, "views.open", Args{"trigger_id": triggerID, "view": view}, &resp); err != nil {
		return "", err
	}
	if contextID == "" {
		return resp.View.ID, nil
	}
	return resp.View.ID, a.saveModalContext(ctx, resp.View.ID, contextID)
}

// UpdateModal replaces the content of a modal that ActionEvent.OpenModal or
// SlashCommandEvent.OpenModal opened, given the view ID they return. Its events
// still have the thread, message or channel that it was opened from.
func (a *Adapter) UpdateModal(ctx context.Context, viewID string, m *card.Modal) error {
	contextID, err := a.modalContext(ctx, viewID)
	if err != nil {
		return err
	}
	view, err := ModalToView(m, modalMetadata{ContextID: contextID, PrivateMetadata: m.PrivateMetadata}.encode(), a.emoji)
	if err != nil {
		return err
	}
	return a.client.Call(ctx, "views.update", Args{"view_id": viewID, "view": view}, nil)
}

// OpenDM implements chat.DMOpener. The thread ID it returns is the whole
// conversation, so subscribing to it catches every top-level message.
func (a *Adapter) OpenDM(ctx context.Context, userID string) (string, error) {
	var resp struct {
		Response
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if err := a.client.Call(ctx, "conversations.open", Args{"users": userID}, &resp); err != nil {
		return "", err
	}
	return ThreadID{Channel: resp.Channel.ID}.String(), nil
}

// StartTyping implements chat.TypingStarter with an assistant thread status, the
// "is thinking…" line Slack shows under a thread. It needs a thread and the
// assistant:write scope; outside a thread it does nothing. Under
// Config.AgentView, typing without a status sets the thread's agent session
// to processing instead.
func (a *Adapter) StartTyping(ctx context.Context, threadID string, opts chat.TypingOptions) error {
	status := opts.Status
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	if t.ThreadTS == "" {
		return nil
	}
	if a.cfg.AgentView && status == "" {
		return a.SetSessionStatus(ctx, threadID, SessionProcessing, opts.InitiatorUserID)
	}
	if status == "" {
		status = "Typing..."
	}
	return a.client.Call(ctx, "assistant.threads.setStatus", Args{
		"channel_id": t.Channel, "thread_ts": t.ThreadTS,
		"status": status, "loading_messages": []string{status},
	}, nil)
}

// SetSuggestedPrompts shows prompts a user can click in an assistant
// thread or, for a whole DM conversation under Config.AgentView, at the top
// of it. title may be empty.
func (a *Adapter) SetSuggestedPrompts(ctx context.Context, threadID, title string, prompts []SuggestedPrompt) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	args := Args{"channel_id": t.Channel, "prompts": prompts}
	if t.ThreadTS != "" {
		args["thread_ts"] = t.ThreadTS
	}
	if title != "" {
		args["title"] = title
	}
	return a.client.Call(ctx, "assistant.threads.setSuggestedPrompts", args, nil)
}

// SuggestedPrompt is a prompt offered in an assistant thread.
type SuggestedPrompt struct {
	Title   string `json:"title"`
	Message string `json:"message"`
}

// SetAssistantTitle sets the title of an assistant thread, or under
// Config.AgentView of its agent session.
func (a *Adapter) SetAssistantTitle(ctx context.Context, threadID, title string) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	if a.cfg.AgentView {
		return a.renameSession(ctx, t.Channel, t.ThreadTS, title)
	}
	return a.client.Call(ctx, "assistant.threads.setTitle", Args{"channel_id": t.Channel, "thread_ts": t.ThreadTS, "title": title}, nil)
}

// PublishHomeView publishes userID's App Home tab.
func (a *Adapter) PublishHomeView(ctx context.Context, userID string, blocks []Block) error {
	return a.client.Call(ctx, "views.publish", Args{"user_id": userID, "view": Block{"type": "home", "blocks": blocks}}, nil)
}

// messageArgs renders a message's content as chat.postMessage arguments.
func (a *Adapter) messageArgs(m chat.PostableMessage) (Args, error) {
	switch b := m.Body.(type) {
	case chat.NativeBody:
		blocks, ok := b.Message.([]Block)
		if !ok {
			return nil, fmt.Errorf("slack: a Native message is %T, not []slack.Block: %w", b.Message, chat.ErrNotSupported)
		}
		return Args{"blocks": blocks, "text": finalize(b.FallbackText, a.emoji)}, nil
	case chat.CardBody:
		blocks, err := CardToBlocks(b.Card, a.emoji)
		if err != nil {
			return nil, err
		}
		fallback := cmp.Or(b.FallbackText, card.FallbackText(b.Card))
		return Args{"blocks": blocks, "text": emojiToSlack(fallback, a.emoji)}, nil
	case chat.MarkdownBody:
		return Args{"markdown_text": finalizeMarkdown(string(b), a.emoji)}, nil
	case chat.ASTBody:
		return Args{"markdown_text": finalizeMarkdown(markdown.String(b.Root), a.emoji)}, nil
	case chat.TextBody:
		return Args{"text": finalize(string(b), a.emoji)}, nil
	}
	return Args{"text": ""}, nil
}

// responseURLPayload renders a message for a response_url, which takes
// mrkdwn text but not markdown_text.
func (a *Adapter) responseURLPayload(m chat.PostableMessage) (map[string]any, error) {
	switch b := m.Body.(type) {
	case chat.MarkdownBody:
		return map[string]any{"text": renderMrkdwn(markdown.Parse(string(b)), a.emoji)}, nil
	case chat.ASTBody:
		return map[string]any{"text": renderMrkdwn(b.Root, a.emoji)}, nil
	default:
		args, err := a.messageArgs(m)
		return map[string]any(args), err
	}
}

// resolveMentions turns bare @name mentions in a message's text into
// Slack mentions of the users of that name the adapter has seen. A name
// shared by several users resolves only if one of them is in the thread.
func (a *Adapter) resolveMentions(ctx context.Context, threadID string, m chat.PostableMessage) (chat.PostableMessage, error) {
	var text string
	var err error
	switch b := m.Body.(type) {
	case chat.TextBody:
		text, err = a.resolveNames(ctx, threadID, string(b), mapText)
		m.Body = chat.TextBody(text)
	case chat.MarkdownBody:
		text, err = a.resolveNames(ctx, threadID, string(b), mapProse)
		m.Body = chat.MarkdownBody(text)
	default: // written in the platform's own mentions
	}
	return m, err
}

// resolveNames is resolveMentions for the parts of text that apply gives its
// function: mapText or mapProse.
func (a *Adapter) resolveNames(ctx context.Context, threadID, text string, apply func(text string, f func(string) string) string) (string, error) {
	replace := func(f func(mention, name string) string) string {
		return apply(text, func(s string) string { return mention.ReplaceBare(s, f) })
	}
	names := map[string][]string{}
	replace(func(mention, name string) string {
		if !userIDPattern.MatchString(name) {
			names[strings.ToLower(name)] = nil
		}
		return mention
	})
	if len(names) == 0 {
		return text, nil
	}
	host, err := a.hostOf()
	if err != nil {
		return text, err
	}
	ambiguous := false
	for name := range names {
		ids, err := stringList(ctx, host.State(), "slack:user-by-name:"+cacheScope(ctx)+name)
		if err != nil {
			return text, err
		}
		names[name] = ids
		ambiguous = ambiguous || len(ids) > 1
	}
	var participants []string
	if ambiguous {
		if participants, err = stringList(ctx, host.State(), "slack:thread-participants:"+threadID); err != nil {
			return text, err
		}
	}
	return replace(func(mention, name string) string {
		ids := names[strings.ToLower(name)]
		if len(ids) > 1 {
			var inThread []string
			for _, id := range ids {
				if slices.Contains(participants, id) {
					inThread = append(inThread, id)
				}
			}
			ids = inThread
		}
		if len(ids) == 1 {
			return "<@" + ids[0] + ">"
		}
		return mention
	}), nil
}

// mapText returns text with f applied to all of it.
func mapText(text string, f func(string) string) string { return f(text) }

// userIDPattern matches a Slack user ID, which needs no resolving.
var userIDPattern = regexp.MustCompile(`^[UW][A-Z0-9]+$`)

// The most characters of markdown_text and of text Slack takes in one message.
// It cuts longer text off without an error.
const (
	maxMarkdownText = 12000
	maxPlainText    = 40000
)

// maxUpdateText is the most characters of text in an edit. Slack refuses more.
const maxUpdateText = 4000

// tooLong reports whether args hold more text than Slack takes in one message.
func tooLong(args Args) bool {
	key, limit := messageText(args)
	text, _ := args[key].(string)
	return utf16.Len(text) > limit
}

// splitArgs splits content that is tooLong for one message into the contents
// of several.
func splitArgs(args Args) []Args {
	if !tooLong(args) {
		return []Args{args}
	}
	key, limit := messageText(args)
	split := splitMarkdown
	if key == "text" {
		split = splitText
	}
	var pieces []Args
	for _, piece := range split(args[key].(string), limit) {
		pieces = append(pieces, Args{key: piece})
	}
	return pieces
}

// messageText returns the argument that holds a message's text and the most
// characters it may have. Beside blocks text is only the notification, which
// may be cut off, so then key is "".
func messageText(args Args) (key string, limit int) {
	if _, ok := args["markdown_text"]; ok {
		return "markdown_text", maxMarkdownText
	}
	if _, ok := args["blocks"]; ok {
		return "", 0
	}
	return "text", maxPlainText
}

// splitMarkdown splits Markdown into pieces of at most limit characters,
// counted in UTF-16 code units, at line breaks. A code block cut in two is
// closed at the end of one piece and opened again, with its language tag,
// at the start of the next; the lines inside it keep their indentation. A
// list cut before a line that is indented too far to stand alone goes on in a
// list item. A
// table cut in two repeats its header. A single line too long for a piece is
// cut at the limit.
func splitMarkdown(md string, limit int) []string {
	return (&mdSplitter{limit: limit}).split(md)
}

// splitText is splitMarkdown for plain text, in which Slack knows code blocks
// but no lists or tables: those lines stay as they are.
func splitText(text string, limit int) []string {
	return (&mdSplitter{limit: limit, plain: true}).split(text)
}

// mdSplitter builds the pieces of splitMarkdown and splitText, one line at a time.
type mdSplitter struct {
	limit  int
	plain  bool // no lists or tables
	pieces []string
	cur    strings.Builder
	n      int          // length of cur in UTF-16 code units
	fences fenceTracker // the code block open at the end of cur
}

// split returns the pieces of text.
func (s *mdSplitter) split(text string) []string {
	if utf16.Len(text) <= s.limit {
		return []string{text}
	}
	for line := range strings.Lines(text) {
		s.add(line)
	}
	s.cut()
	return s.pieces
}

// add appends line, starting a new piece first if it does not fit.
func (s *mdSplitter) add(line string) {
	if s.fences.open != nil {
		if _, ok := s.fences.open.inside(line); !ok {
			s.fences.open = nil // the quote or list item around the code block ended
		}
	}
	next := s.fences
	next.feed(strings.TrimRight(line, "\r\n"))
	if s.n > 0 && !s.fits(line, next.open) {
		header, cur := "", s.cur.String()
		if !s.plain && s.fences.open == nil && tableRowPattern.MatchString(strings.TrimSpace(line)) {
			header = tableContinuation(cur)
			if start := headerBefore(cur+line, len(cur)); start > 0 && start < len(cur) && utf16.Len(cur[start:]) <= s.limit/repeatedPart {
				// The header row moves on with its separator.
				header = cur[start:]
				s.cur.Reset()
				s.cur.WriteString(cur[:start])
			}
		}
		s.cut()
		if utf16.Len(header) <= s.limit/repeatedPart {
			s.write(header)
		}
	}
	if s.n == 0 && s.fences.open == nil && strings.TrimSpace(line) == "" {
		return // no piece starts with a blank line
	}
	if !s.plain && s.n == 0 && s.fences.open == nil && len(s.pieces) > 0 {
		line = s.fences.startMessage(line)
	}
	for !s.fits(line, next.open) {
		// Too long even for an empty piece: cut the line itself.
		head := utf16.Prefix(line, s.limit-s.n-closerLen(next.open))
		if head == "" {
			_, size := utf8.DecodeRuneInString(line)
			head = line[:size] // never loop forever
		}
		s.write(head)
		line = line[len(head):]
		s.cut()
		if open := s.fences.open; open != nil {
			// The rest needs what stands before the lines of the block.
			s.write(open.indent)
		}
	}
	s.write(line)
	s.fences = next
}

// fits reports whether line fits in the current piece, leaving room to
// close open, the code block that is open after it.
func (s *mdSplitter) fits(line string, open *openFence) bool {
	return s.n+utf16.Len(line)+closerLen(open) <= s.limit
}

// cut ends the current piece and starts the next, reopening the code block
// that is open.
func (s *mdSplitter) cut() {
	piece := s.cur.String()
	open := s.fences.open
	if open != nil {
		piece = strings.TrimSuffix(piece, "\n") + "\n" + open.closing()
	} else {
		piece = strings.TrimRight(piece, " \t\r\n")
	}
	if piece != "" {
		s.pieces = append(s.pieces, piece)
	}
	s.cur.Reset()
	s.n = 0
	switch {
	case open == nil:
	case utf16.Len(open.opening()) <= s.limit/repeatedPart:
		s.write(open.opening() + "\n")
	default:
		s.write(open.reopenedIndent() + open.marker + "\n")
	}
}

func (s *mdSplitter) write(text string) {
	s.cur.WriteString(text)
	s.n += utf16.Len(text)
}

// repeatedPart bounds what a piece repeats from the one before it, a table's
// header or a code block's opening line, to one part in this many.
const repeatedPart = 4

// closerLen is the length of the line that closes f.
func closerLen(f *openFence) int {
	if f == nil {
		return 0
	}
	return len("\n") + len(f.closing())
}

// postResponse is the response of chat.postMessage and chat.update.
type postResponse struct {
	Response
	Channel string          `json:"channel"`
	TS      string          `json:"ts"`
	Message json.RawMessage `json:"message"`
}

func (r *postResponse) raw() map[string]any {
	return map[string]any{"channel": r.Channel, "ts": r.TS, "message": r.Message}
}

func hasContent(m chat.PostableMessage) bool {
	return m.Body != nil && m.Body != chat.Body(chat.TextBody(""))
}

func uploads(files []chat.FileUpload) []uploadFile {
	out := make([]uploadFile, len(files))
	for i, f := range files {
		out[i] = uploadFile{name: f.Filename, data: f.Data}
	}
	return out
}

// stringList reads a state list of JSON strings, without repeats.
func stringList(ctx context.Context, s chat.ListStore, key string) ([]string, error) {
	raw, err := s.List(ctx, key)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range raw {
		var v string
		if json.Unmarshal(r, &v) == nil && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out, nil
}
