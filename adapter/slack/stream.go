package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/internal/pause"
	"github.com/autonomousminds/chat-go/internal/retry"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

// DefaultStreamSegmentMaxAge is how long one message of a natively streamed
// reply is appended to before the reply continues in a new message.
const DefaultStreamSegmentMaxAge = 4 * time.Minute

// StreamResult is the Raw value of the message Stream returns.
type StreamResult struct {
	// MessageIDs lists every message of the reply, in order. A reply that
	// streams for longer than Config.StreamSegmentMaxAge spans several
	// messages; the returned message is the last of them.
	MessageIDs []string
	// Raw is Slack's response to the call that finished the last message.
	Raw any
}

// StreamOptions are the options of Thread.Stream that only Slack has. Set them
// as chat.StreamOptions.Platform.
type StreamOptions struct {
	// RecipientUserID and RecipientTeamID name the user a stream in a channel
	// is for. Empty means the author of the message being handled, and that
	// message's workspace.
	RecipientUserID string
	RecipientTeamID string
	// EndWith are blocks, such as buttons, added to the message when the
	// stream ends. A stream that falls back to post-and-edit leaves them out.
	EndWith []Block
	// SessionStatus is the state the stream leaves the thread's agent session
	// in, under Config.AgentView. Empty means SessionActive.
	SessionStatus SessionStatus
}

// PlatformOptions implements chat.PlatformOptions.
func (StreamOptions) PlatformOptions() {}

// streamOptions returns Slack's own options in opts.
func streamOptions(opts chat.PlatformOptions) StreamOptions {
	switch o := opts.(type) {
	case StreamOptions:
		return o
	case *StreamOptions:
		if o != nil {
			return *o
		}
	}
	return StreamOptions{}
}

// Stream streams a reply with Slack's streaming API (chat.startStream,
// chat.appendStream and chat.stopStream), which renders text as it arrives
// and draws task updates and plan titles as native task cards.
//
// Slack streams only into a thread, and outside direct messages only to a
// recipient: the author of the message being handled, unless opts.Platform is a
// StreamOptions that names another. Without one, or with
// Config.DisableNativeStreaming, Stream returns a nil message and leaves
// streaming to the Chat. If the workspace rejects the first streaming call,
// the rest of the reply is posted and edited instead.
//
// Slack ends a stream ten minutes after it starts, so a reply that streams
// for longer than Config.StreamSegmentMaxAge, or has more text than Slack
// takes in one message, continues in a new message, preferably at a paragraph
// break. Reasoning chunks are not shown.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], opts chat.StreamOptions) (*chat.SentMessage, error) {
	id, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	own := streamOptions(opts.Platform)
	if m := chat.MessageFrom(ctx); own.RecipientUserID == "" && m != nil && m.ThreadID == threadID {
		own.RecipientUserID = m.Author.UserID
	}
	if own.RecipientTeamID == "" {
		own.RecipientTeamID = recipientTeam(ctx, own.RecipientUserID)
	}
	addressed := strings.HasPrefix(id.Channel, "D") || own.RecipientUserID != "" && own.RecipientTeamID != ""
	_, unavailable := a.noNativeStreaming.Load(cacheScope(ctx))
	if id.ThreadTS == "" || !addressed || a.cfg.DisableNativeStreaming || unavailable {
		return nil, nil
	}
	host, err := a.hostOf()
	if err != nil {
		return nil, err
	}
	s := &nativeStream{
		a:          a,
		log:        host.Logger(),
		threadID:   threadID,
		thread:     id,
		opts:       opts,
		own:        own,
		maxAge:     a.cfg.StreamSegmentMaxAge,
		interval:   opts.UpdateInterval,
		structured: true,
		tasks:      map[string]map[string]any{},
	}
	if s.maxAge <= 0 {
		s.maxAge = DefaultStreamSegmentMaxAge
	}
	if s.interval <= 0 {
		s.interval = time.Second
	}
	return s.run(ctx, chunks)
}

// Stream tuning and the Slack errors it handles.
const (
	// segmentRotationGrace is how long a segment past its max age waits for
	// a paragraph break before it is cut at a line break, and then for a line
	// break, which code may not have yet, before it is cut anyway.
	segmentRotationGrace = 30 * time.Second
	// streamBufferSize is how many characters of text are buffered before
	// they are sent, as in Slack's own SDK.
	streamBufferSize = 256
	// abandonTimeout bounds the calls that end a reply that failed.
	abandonTimeout = 30 * time.Second

	// segmentTextMax is the most text a segment gets, in UTF-16 code units.
	// Slack takes 12,000 characters in all calls of a stream together; this
	// leaves room for what else it may count, such as task cards.
	segmentTextMax = 11_000
	// segmentLineMax is how much more a segment gets to end with a whole line
	// of code, the only text that is sent before its line is complete.
	segmentLineMax = 500
	// segmentTasksMax is the most tasks Slack shows in one message.
	segmentTasksMax = 50

	errStreamExpired = "message_not_in_streaming_state"
	errStreamTooLong = "msg_too_long"
	errStreamStopped = "stopped_by_user"
)

var (
	// streamingUnavailable are the errors of a workspace that will reject
	// every streaming call.
	streamingUnavailable = []string{"feature_not_enabled", "method_deprecated", "unknown_method"}
	// maybeApplied are errors that don't prove a call was rejected, so
	// retrying it could deliver its content twice.
	maybeApplied = []string{"fatal_error", "internal_error", "request_timeout", "service_unavailable"}
)

// nativeStream is one reply streamed with Slack's streaming API.
//
// Text goes through a markdown.StreamRenderer, which commits only text that
// stays valid as more arrives. Committed text has its @name mentions
// resolved, line by line outside code fences, into resolved; appended and
// flushed are offsets into resolved: what was handed to the current segment,
// and what Slack has confirmed.
type nativeStream struct {
	a        *Adapter
	log      *slog.Logger
	threadID string
	thread   ThreadID
	opts     chat.StreamOptions
	own      StreamOptions // Slack's own of opts
	maxAge   time.Duration
	interval time.Duration

	renderer   markdown.StreamRenderer
	resolved   string
	sourceDone int // bytes of committed renderer text resolved so far
	code       fenceTracker
	appended   int
	flushed    int

	seg       segment
	finalized []string        // message IDs of the segments finished so far
	stopped   *streamResponse // Slack's response to finishing the last of them
	posted    []string        // text that postRest delivered outside the stream

	// rendered is set once Slack accepted a streaming call. Until then a
	// failure switches the reply to posting and editing.
	rendered     bool
	down         bool // the last call failed on every try
	fallback     bool
	fallbackMsgs []fallbackMessage
	lastEdit     time.Time

	// structured is cleared when Slack rejects task or plan chunks. The open
	// tasks and the plan title are replayed into every new segment.
	structured bool
	plan       map[string]any
	tasks      map[string]map[string]any
	taskOrder  []string
}

// fallbackMessage is one message of a reply that is posted and edited, which
// is several messages once it is too long for one.
type fallbackMessage struct {
	sent *chat.SentMessage
	text string // what sent shows
}

// segment is one Slack message of a streamed reply.
type segment struct {
	ts        string
	from      int       // where the segment starts in resolved
	buf       string    // text not yet sent
	size      int       // length of the text so far, sent or not, in UTF-16 code units
	startedAt time.Time // when Slack first accepted a call; zero before
	// flushNext sends the next text at once, so a segment opened by
	// rotation shows its first text without waiting for the buffer.
	flushNext bool
	// reopenFence and tableHeader precede the segment's first text when the
	// previous segment was cut inside a code fence or a table.
	reopenFence *openFence
	// before is the state of the reply before the segment's first text; nil
	// once that is written, and in the first segment.
	before *fenceTracker
	// lineStart is the part of the segment's first line that the message
	// before it ends with, or "".
	lineStart   string
	tableHeader string
	tasks       map[string]bool // the IDs of the tasks shown
	// stopped is Slack's response to the call that finished the segment.
	stopped *streamResponse
}

func (g *segment) write(text string) {
	g.buf += text
	g.size += utf16.Len(text)
}

// streamResponse is the response of chat.startStream and chat.stopStream.
type streamResponse struct {
	Response
	Channel string          `json:"channel"`
	TS      string          `json:"ts"`
	Message json.RawMessage `json:"message"`
}

func (s *nativeStream) run(ctx context.Context, chunks iter.Seq2[chat.StreamChunk, error]) (*chat.SentMessage, error) {
	if err := s.consume(ctx, chunks); err != nil {
		return s.abandon(ctx, err)
	}
	s.renderer.Finish()
	if err := s.flushCommitted(ctx, true); err != nil {
		return s.abandon(ctx, err)
	}
	var blocks []Block
	blocks = append(blocks, s.own.EndWith...)
	if len(blocks) == 0 && !s.rendered && len(s.fallbackMsgs) == 0 && strings.TrimSpace(s.renderer.Text()) == "" {
		// There is nothing to show, but the session still ends its turn.
		if s.a.cfg.AgentView {
			if err := s.a.SetSessionStatus(ctx, s.threadID, s.finalStatus(), ""); err != nil {
				return nil, err
			}
		}
		return &chat.SentMessage{ThreadID: s.threadID}, nil
	}
	if s.opts.FeedbackButtons {
		blocks = append(blocks, feedbackButtons())
	}
	sent, err := s.end(ctx, blocks)
	if err != nil {
		return s.shown(), err
	}
	return sent, nil
}

func (s *nativeStream) consume(ctx context.Context, chunks iter.Seq2[chat.StreamChunk, error]) error {
	for c, err := range chunks {
		if err != nil {
			return err
		}
		switch {
		case c.Markdown != "":
			s.renderer.Push(c.Markdown)
			err = s.flushCommitted(ctx, false)
		case c.Task != nil:
			err = s.sendStructured(ctx, taskChunk(*c.Task, c.Task.Status))
		case c.PlanTitle != "":
			err = s.sendStructured(ctx, map[string]any{"type": "plan_update", "title": c.PlanTitle})
		}
		// Reasoning has no Slack chunk type, and a rejected append would
		// disable task cards too, so it is dropped.
		if err != nil {
			return err
		}
	}
	return nil
}

// abandon ends a reply that cause cut short: it shows the text that arrived
// and stops the stream, which Slack would otherwise show as still being
// written. It returns the message, or nil when Slack has none, with cause.
func (s *nativeStream) abandon(ctx context.Context, cause error) (*chat.SentMessage, error) {
	// cause is often that ctx was cancelled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abandonTimeout)
	defer cancel()
	s.renderer.Finish()
	if strings.TrimSpace(s.renderer.Text()) == "" && !s.rendered {
		return nil, cause
	}
	if platformCode(cause) != errStreamStopped {
		// If this fails the text stays buffered, and finish sends it. An edit
		// has no buffer.
		err := s.flushCommitted(ctx, true)
		if err != nil && s.fallback {
			err = s.flushCommitted(ctx, true)
		}
		if err != nil {
			s.log.WarnContext(ctx, "slack: sending the rest of a failed stream", "channel", s.thread.Channel, "error", err)
		}
		if _, err := s.end(ctx, nil); platformCode(err) != errStreamStopped {
			return s.shown(), errors.Join(cause, err)
		}
	}
	// The user stopped the reply, which ended the stream too.
	return s.shown(), cause
}

// shown returns the last message of a failed reply that Slack has, or nil. If
// some of the text did not arrive, Delivered is what did.
func (s *nativeStream) shown() *chat.SentMessage {
	var sent *chat.SentMessage
	switch {
	case s.fallback:
		if sent = s.fallbackReply(); sent != nil {
			texts := make([]string, len(s.fallbackMsgs))
			for i, m := range s.fallbackMsgs {
				texts[i] = m.text
			}
			sent.Delivered = new(strings.Join(texts, "\n"))
		}
		return sent
	case s.seg.ts != "":
		sent = s.result(append(s.finalized, s.seg.ts), s.seg.stopped)
	case len(s.finalized) > 0:
		sent = s.result(s.finalized, s.stopped)
	default:
		return nil
	}
	if s.flushed < len(s.resolved) {
		sent.Delivered = new(strings.Join(append([]string{s.resolved[:s.flushed]}, s.posted...), "\n"))
	}
	return sent
}

// end finishes the reply, with blocks under it. If Slack does not let it, end
// still sees to it that the rest of the text arrives, in a new message if need
// be. Slack may have applied a call that failed, so the last piece may then
// show twice, which is better than not at all.
func (s *nativeStream) end(ctx context.Context, blocks []Block) (*chat.SentMessage, error) {
	sent, err := s.finish(ctx, blocks)
	code := platformCode(err)
	if err == nil || s.fallback || code == errStreamStopped {
		return sent, err
	}
	// err may be that ctx was cancelled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abandonTimeout)
	defer cancel()
	retryErr := err
	if code == "" || slices.Contains(maybeApplied, code) {
		if sent, retryErr = s.finish(ctx, blocks); retryErr == nil {
			return sent, nil
		}
	} else if len(blocks) > 0 {
		if sent, retryErr = s.finish(ctx, nil); retryErr == nil {
			return sent, err
		}
	}
	if platformCode(retryErr) == errStreamStopped {
		return nil, retryErr
	}
	return nil, errors.Join(err, s.postRest(ctx))
}

// postRest posts the text that is not in the stream as a new message.
func (s *nativeStream) postRest(ctx context.Context) error {
	if s.flushed == len(s.resolved) {
		return nil
	}
	s.nextSegment(s.flushed)
	for _, args := range splitArgs(Args{"markdown_text": s.withSegmentPrefix(s.resolved[s.flushed:])}) {
		sent, err := s.a.post(ctx, s.thread, args)
		if err != nil {
			return err
		}
		s.finalized, s.stopped = append(s.finalized, sent.ID), nil
		s.posted = append(s.posted, args["markdown_text"].(string))
	}
	s.flushed, s.appended = len(s.resolved), len(s.resolved)
	return nil
}

// finish stops the last segment, with blocks under it.
func (s *nativeStream) finish(ctx context.Context, blocks []Block) (*chat.SentMessage, error) {
	if s.fallback {
		return s.fallbackResult(ctx)
	}
	if s.seg.ts == "" && s.seg.buf == "" && len(s.finalized) > 0 && len(blocks) == 0 {
		// The text ended with the last segment, so there is nothing to put in
		// this one. That segment left the session processing.
		if s.a.cfg.AgentView {
			if err := s.a.SetSessionStatus(ctx, s.threadID, s.finalStatus(), ""); err != nil {
				return nil, err
			}
		}
		return s.shown(), nil
	}
	res, err := s.stop(ctx, "", nil, blocks, s.finalStatus())
	if err != nil {
		switch {
		case platformCode(err) == errStreamStopped, ctx.Err() != nil:
			return nil, err
		case !s.rendered:
			// A short stream sits in the buffer until stop, so the first
			// real call, and the workspace's rejection, can come here.
			s.switchToFallback(ctx, err)
			if err := s.flushFallback(ctx, true); err != nil {
				return nil, err
			}
			return s.fallbackResult(ctx)
		case platformCode(err) == errStreamTooLong:
			if err := s.stopWithoutBuffer(ctx); err != nil {
				return nil, err
			}
		case platformCode(err) != errStreamExpired:
			return nil, err
		}
		// The last segment is finished: by Slack, which expired it during an
		// idle gap, or just now.
		unconfirmed := s.resolved[s.flushed:s.appended]
		if unconfirmed == "" {
			if s.seg.ts == "" {
				return nil, err
			}
			s.log.WarnContext(ctx, "slack: stream expired before stop; stream-end blocks skipped", "channel", s.thread.Channel)
			return s.result(append(s.finalized, s.seg.ts), nil), nil
		}
		s.log.WarnContext(ctx, "slack: stream ended before all text was in; delivering the rest in a new message", "channel", s.thread.Channel)
		s.startNextSegment(ctx, s.flushed)
		if res, err = s.stop(ctx, s.withSegmentPrefix(unconfirmed), nil, blocks, s.finalStatus()); err != nil {
			return nil, err
		}
	}
	s.flushed = s.appended
	return s.result(append(s.finalized, cmp.Or(res.TS, s.seg.ts)), res), nil
}

// finalStatus is the agent session state a reply leaves.
func (s *nativeStream) finalStatus() SessionStatus {
	if s.own.SessionStatus == "" {
		return SessionActive
	}
	return s.own.SessionStatus
}

// flushCommitted sends newly committed text: as a delta on the native
// stream, or as a throttled edit once the reply has fallen back. A failure
// before Slack accepted any call switches to the fallback.
func (s *nativeStream) flushCommitted(ctx context.Context, force bool) error {
	if s.fallback {
		return s.flushFallback(ctx, force)
	}
	committed := s.renderer.Committable()
	if !force {
		committed = withoutPartialFence(committed)
	}
	return s.flushText(ctx, committed, force)
}

// flushText is flushCommitted for committed, the text to have sent. If atEnd is
// set, its last line goes out although it is not complete.
func (s *nativeStream) flushText(ctx context.Context, committed string, atEnd bool) error {
	if err := s.resolveCommitted(ctx, committed, atEnd); err != nil {
		return err
	}
	delta := s.resolved[s.appended:]
	if delta == "" {
		return nil
	}
	if err := s.sendDelta(ctx, delta, false); err != nil {
		if s.rendered || ctx.Err() != nil {
			return err
		}
		s.switchToFallback(ctx, err)
		return s.flushFallback(ctx, atEnd)
	}
	return nil
}

// flushLine sends the line being written, which a new card would otherwise end
// up above. It leaves the line for later if more text could change what it
// means, such as by closing its emphasis or finishing a name.
func (s *nativeStream) flushLine(ctx context.Context) error {
	text := s.renderer.Text()
	if len(text) == s.sourceDone || s.renderer.Render() != text || withoutPartialFence(text) != text {
		return nil
	}
	if partialNamePattern.MatchString(text) {
		return nil
	}
	return s.flushText(ctx, text, true)
}

// partialNamePattern matches text that ends in an @name or in one of Slack's
// tokens, which may go on.
var partialNamePattern = regexp.MustCompile(`(?:@[\pL\pM\d_]*|<(?:[@#!]|https?:|mailto:|tel:)[^<>\n]*)$`)

// withoutPartialFence leaves out a last line that may be the start of a code
// block's closing fence: a message that ended in the middle of the fence would
// leave the next one with the block open.
func withoutPartialFence(text string) string {
	line := strings.LastIndexByte(text, '\n') + 1
	if last := strings.TrimLeft(text[line:], " \t>"); last != "" && strings.Trim(last, last[:1]) == "" && (last[0] == '`' || last[0] == '~') {
		return text[:line]
	}
	return text
}

// sendStructured sends a task or plan chunk, after the text before it. A
// rejected chunk turns task cards off for the rest of the reply.
func (s *nativeStream) sendStructured(ctx context.Context, chunk map[string]any) error {
	if err := s.flushCommitted(ctx, false); err != nil {
		return err
	}
	if s.fallback || !s.structured {
		return nil
	}
	if s.opensCard(chunk) {
		if err := s.flushLine(ctx); err != nil || s.fallback {
			return err
		}
	}
	// A task card is a block boundary, so a segment past its max age is
	// rotated here rather than waiting for a paragraph break.
	if err := s.sendDelta(ctx, "", true); err != nil {
		return err
	}
	text := ""
	if id, ok := chunk["id"].(string); ok && !s.seg.tasks[id] && len(s.seg.tasks) >= segmentTasksMax {
		var err error
		if text, err = s.rotate(ctx, "", 0); err != nil {
			return err
		}
		if text != "" {
			text = s.withSegmentPrefix(text)
		}
		s.appended = len(s.resolved)
	}
	_, err := s.append(ctx, text, []map[string]any{chunk}, true)
	if segmentEnded(err) && s.seg.ts != "" {
		err = s.moveOn(ctx, chunk)
	}
	if err != nil {
		if platformCode(err) == errStreamStopped || ctx.Err() != nil {
			return err
		}
		s.disableStructured(ctx, chunk["type"], err)
		return nil
	}
	s.markStarted()
	s.flushed = s.appended
	s.remember(chunk)
	return nil
}

// opensCard reports whether chunk adds a card to the message, rather than
// changing one that is there.
func (s *nativeStream) opensCard(chunk map[string]any) bool {
	if id, ok := chunk["id"].(string); ok {
		return !s.seg.tasks[id]
	}
	return s.plan == nil
}

// sendDelta appends resolved text to the current segment, rotating it first
// when it is too old. Rotation sends the leading part of delta with the old
// segment, so only the rest goes to the new one.
func (s *nativeStream) sendDelta(ctx context.Context, delta string, atBoundary bool) error {
	text := delta
	if s.rotationDue(delta, atBoundary) {
		cut := segmentCutIndex(delta)
		if room, fits := s.fit(delta[:cut]); !fits {
			cut = room
		}
		var err error
		if text, err = s.rotate(ctx, delta, cut); err != nil {
			return err
		}
	}
	for {
		cut, fits := s.fit(text)
		if fits {
			break
		}
		var err error
		if text, err = s.rotate(ctx, text, cut); err != nil {
			return err
		}
	}
	// From here the text is in the segment's buffer, sent or not.
	s.appended = len(s.resolved)
	if text != "" {
		sent, err := s.append(ctx, s.withSegmentPrefix(text), nil, s.seg.flushNext)
		if segmentEnded(err) && s.seg.ts != "" {
			sent, err = true, s.moveOn(ctx)
		}
		if err != nil {
			return err
		}
		if sent {
			s.markStarted()
			s.flushed = len(s.resolved)
		}
	}
	return nil
}

// fit reports whether the current segment has room for text and, if not, how
// much of text to put there before going on in the next one.
func (s *nativeStream) fit(text string) (cut int, ok bool) {
	room := segmentTextMax - s.seg.size - utf16.Len(s.seg.tableHeader)
	if f := s.seg.reopenFence; f != nil {
		room -= utf16.Len(f.opening()) + 1
	}
	if utf16.Len(text) <= room {
		return 0, true
	}
	head := utf16.Prefix(text, max(room, 0))
	cut = segmentCutIndex(head)
	if cut == 0 && s.appended > s.seg.from && s.resolved[s.appended-1] != '\n' {
		// The segment ends within a line of code. Finish the line there.
		end := strings.IndexByte(text, '\n') + 1
		if end == 0 {
			end = len(text)
		}
		if utf16.Len(text[:end]) <= room+segmentLineMax {
			return end, end == len(text)
		}
	}
	if start := headerBefore(text, cut); start > 0 || s.seg.size > 0 {
		cut = start
	}
	if cut == 0 && s.seg.size == 0 {
		// One line too long for a whole message.
		_, first := utf8.DecodeRuneInString(text)
		cut = max(len(head), first)
	}
	return cut, false
}

// segmentEnded reports whether err says that a segment takes no more: Slack
// ended it, or it is full.
func segmentEnded(err error) bool {
	code := platformCode(err)
	return code == errStreamExpired || code == errStreamTooLong
}

// moveOn finishes the current segment, which takes no more, and sends the
// buffered text and chunks in the next one.
func (s *nativeStream) moveOn(ctx context.Context, chunks ...map[string]any) error {
	rest := s.resolved[s.flushed:s.appended]
	if err := s.stopWithoutBuffer(ctx); err != nil {
		return err
	}
	s.startNextSegment(ctx, s.flushed)
	if rest != "" {
		rest = s.withSegmentPrefix(rest)
	}
	_, err := s.append(ctx, rest, chunks, true)
	return err
}

// stopWithoutBuffer finishes the current segment, which Slack may have done
// already, without the buffered text, which no longer fits. If Slack does not
// let it, the text stays buffered.
func (s *nativeStream) stopWithoutBuffer(ctx context.Context) error {
	buf := s.seg.buf
	s.seg.buf = ""
	_, err := s.stop(ctx, "", nil, nil, SessionProcessing)
	if err != nil && platformCode(err) != errStreamExpired {
		s.seg.buf = buf
		return err
	}
	return nil
}

// rotate finishes the current segment and opens the next. The first cut bytes
// of delta go with the old segment, and a code fence still open there is
// closed and reopened in the new one. It returns the text for the new
// segment.
func (s *nativeStream) rotate(ctx context.Context, delta string, cut int) (string, error) {
	head, tail := delta[:cut], delta[cut:]
	sent := s.resolved[:s.appended] + head
	fence := openFenceIn(sent)
	if fence != nil && strings.HasSuffix(sent, "\n") && !strings.Contains(tail, "\n") && fence.endsBefore(tail) {
		// The pending line closes the fence: finish the block here.
		head, sent, tail, fence = head+tail, sent+tail, "", nil
	}
	final := ""
	if head != "" {
		final = s.withSegmentPrefix(head)
	}
	if fence != nil {
		if !strings.HasSuffix(sent, "\n") {
			final += "\n"
		}
		final += fence.closing()
	}
	var closing []map[string]any
	if s.structured {
		// The next segment shows these tasks on, so here they are done.
		for _, id := range s.carriedTasks() {
			if s.seg.tasks[id] {
				closing = append(closing, withStatus(s.tasks[id], chat.TaskComplete))
			}
		}
	}
	age := s.segmentAge()
	_, err := s.stop(ctx, final, closing, nil, SessionProcessing)
	if code := platformCode(err); err != nil && closing != nil && code != "" && code != errStreamStopped && !segmentEnded(err) && !slices.Contains(maybeApplied, code) {
		// Slack rejected the task cards; the text is still buffered.
		s.disableStructured(ctx, "task_update", err)
		_, err = s.stop(ctx, "", nil, nil, SessionProcessing)
	}
	if platformCode(err) == errStreamTooLong && s.flushed > s.seg.from {
		// Slack counts more than we do. What it has so far stays, and the
		// rest moves on like that of a segment that expired.
		if stopErr := s.stopWithoutBuffer(ctx); stopErr != nil {
			err = stopErr
		} else {
			err = errSegmentFull
		}
	}
	switch {
	case err == nil:
		s.flushed, s.rendered = len(sent), true
		s.log.DebugContext(ctx, "slack: rotated stream segment", "channel", s.thread.Channel, "age", age)
	case platformCode(err) == errStreamExpired, errors.Is(err, errSegmentFull):
		// Slack ended the segment, most likely during an idle gap. What it
		// never confirmed moves to the new segment.
		s.log.WarnContext(ctx, "slack: stream segment ended before rotation; continuing in a new message", "channel", s.thread.Channel, "age", age, "error", err)
		tail = s.resolved[s.flushed:s.appended] + delta
	default:
		s.appended += len(head) // buffered by stop
		return "", err
	}
	s.appended = len(s.resolved) - len(tail)
	s.startNextSegment(ctx, s.flushed)
	return tail, nil
}

// errSegmentFull is the error of a rotation that found the segment full.
var errSegmentFull = errors.New("slack: message is full")

// startNextSegment opens a new segment that continues resolved from the
// offset from, and replays the plan title and open tasks into it.
func (s *nativeStream) startNextSegment(ctx context.Context, from int) {
	s.nextSegment(from)
	var replay []map[string]any
	if s.plan != nil {
		replay = append(replay, s.plan)
	}
	for _, id := range s.carriedTasks() {
		replay = append(replay, s.tasks[id])
	}
	if len(replay) == 0 || !s.structured {
		return
	}
	if _, err := s.append(ctx, "", replay, true); err != nil {
		s.disableStructured(ctx, "replay", err)
		return
	}
	s.markStarted()
}

// carriedTasks returns the open tasks that a new segment shows again: the
// latest ones, leaving room for tasks to come.
func (s *nativeStream) carriedTasks() []string {
	return s.taskOrder[max(0, len(s.taskOrder)-segmentTasksMax/2):]
}

// nextSegment leaves the current segment for one that continues resolved from
// the offset from.
func (s *nativeStream) nextSegment(from int) {
	if s.seg.ts != "" {
		s.finalized, s.stopped = append(s.finalized, s.seg.ts), s.seg.stopped
	}
	sent := s.resolved[:from]
	s.seg = segment{from: from, flushNext: true, lineStart: sent[strings.LastIndexByte(sent, '\n')+1:]}
	before := trackFences(sent)
	s.seg.before = &before
	if before.open != nil {
		s.seg.reopenFence = before.open
	} else if h := tableContinuation(sent); utf16.Len(h) <= segmentTextMax/repeatedPart {
		s.seg.tableHeader = h
	}
}

// withSegmentPrefix puts before text what a rotation queued for the
// segment's first text: a reopened code fence, and a table's header when
// text continues the table. Text from inside a list starts a list item.
//
// If the code block ends with or before the first line, reopening it would
// leave an empty one, so then the fence is neither reopened nor closed.
func (s *nativeStream) withSegmentPrefix(text string) string {
	fence, header, before := s.seg.reopenFence, s.seg.tableHeader, s.seg.before
	s.seg.reopenFence, s.seg.tableHeader, s.seg.before = nil, "", nil
	prose := func(text string) string {
		if before == nil || s.seg.lineStart != "" {
			return text
		}
		return before.startMessage(text)
	}
	first, rest, complete := strings.Cut(text, "\n")
	var code string
	var inside bool
	if fence != nil {
		code, _ = fence.inside(s.seg.lineStart + first)
		// Blank lines do not tell whether the block goes on.
		next, _, _ := strings.Cut(strings.TrimLeft(s.seg.lineStart+text, "\n"), "\n")
		_, inside = fence.inside(next)
	}
	switch {
	case fence != nil && !inside:
		return prose(strings.TrimLeft(text, "\n"))
	case fence != nil && complete && fence.closedBy(code):
		return before.startMessage(strings.TrimLeft(rest, "\n"))
	case fence != nil && s.seg.lineStart != "":
		// The rest of a line needs what stands before the lines of the block.
		return fence.opening() + "\n" + fence.indent + text
	case fence != nil:
		return fence.opening() + "\n" + text
	case tableRowPattern.MatchString(strings.TrimSpace(first)):
		return header + text
	}
	return prose(text)
}

// rotationDue reports whether the segment must be rotated before delta is
// sent: past its max age at a block boundary, then at a line break, and in the
// end regardless. A segment Slack has not started has no age.
func (s *nativeStream) rotationDue(delta string, atBoundary bool) bool {
	if s.seg.startedAt.IsZero() {
		return false
	}
	switch age := s.segmentAge() - s.maxAge; {
	case age < 0:
		return false
	case age < segmentRotationGrace:
		return atBoundary || strings.Contains(delta, "\n\n")
	case age < 2*segmentRotationGrace:
		// Code is sent before its line is complete.
		return atBoundary || strings.Contains(delta, "\n") || strings.HasSuffix(s.resolved[:s.appended], "\n")
	}
	return true
}

func (s *nativeStream) segmentAge() time.Duration {
	if s.seg.startedAt.IsZero() {
		return 0
	}
	return s.a.now().Sub(s.seg.startedAt)
}

// markStarted records that Slack accepted a call on the current segment.
func (s *nativeStream) markStarted() {
	if s.seg.startedAt.IsZero() {
		s.seg.startedAt = s.a.now()
	}
	s.seg.flushNext = false
	s.rendered = true
}

// resolveCommitted extends resolved with newly committed text, resolving
// @name mentions a line at a time. Fence lines and fenced code stay literal.
// A partial line of prose, which the renderer commits where it takes a line for
// code, waits for its end or the end of the stream, so every mention reaches
// the resolver whole.
func (s *nativeStream) resolveCommitted(ctx context.Context, committed string, atEnd bool) error {
	for s.sourceDone < len(committed) {
		lineStart := strings.LastIndexByte(committed[:s.sourceDone], '\n') + 1
		lineEnd, complete := len(committed), false
		if i := strings.IndexByte(committed[s.sourceDone:], '\n'); i >= 0 {
			lineEnd, complete = s.sourceDone+i+1, true
		}
		piece := committed[s.sourceDone:lineEnd]
		line := strings.TrimSuffix(committed[lineStart:lineEnd], "\n")
		switch {
		case s.code.holds(line):
			s.resolved += piece
		case !complete && !atEnd:
			return nil
		default:
			resolved, err := s.resolveRest(ctx, committed[lineStart:lineEnd], s.sourceDone-lineStart)
			if err != nil {
				return err
			}
			s.resolved += resolved
		}
		if complete {
			s.code.feed(line)
		}
		s.sourceDone = lineEnd
	}
	return nil
}

// resolveRest returns line from the offset done on, with its mentions resolved.
// What comes before, which flushLine sent, tells whether an @ there starts a
// mention or goes on with an address.
func (s *nativeStream) resolveRest(ctx context.Context, line string, done int) (string, error) {
	resolve := func(text string) (string, error) {
		resolved, err := s.a.resolveNames(ctx, s.threadID, text, mapProse)
		return finalize(resolved, s.a.emoji), err
	}
	whole, err := resolve(line)
	if done == 0 || err != nil {
		return whole, err
	}
	sent, err := resolve(line[:done])
	if err != nil {
		return "", err
	}
	if rest, ok := strings.CutPrefix(whole, sent); ok {
		return rest, nil
	}
	return resolve(line[done:]) // the rest changed what the start means
}

// append adds text to the segment's buffer and sends the buffer once it is
// full, when chunks are given, or when force is set. It reports whether it
// called Slack.
func (s *nativeStream) append(ctx context.Context, text string, chunks []map[string]any, force bool) (bool, error) {
	s.seg.write(text)
	if !force && len(chunks) == 0 && utf8.RuneCountInString(s.seg.buf) < streamBufferSize {
		return false, nil
	}
	args := s.content(chunks)
	if s.seg.ts == "" {
		if err := s.start(ctx, args); err != nil {
			return false, err
		}
	} else {
		args["channel"], args["ts"] = s.thread.Channel, s.seg.ts
		if err := s.call(ctx, "chat.appendStream", args, nil); err != nil {
			return false, err
		}
	}
	s.seg.buf = ""
	s.noteTasks(chunks)
	return true, nil
}

// noteTasks records the tasks that chunks showed in the segment.
func (s *nativeStream) noteTasks(chunks []map[string]any) {
	for _, c := range chunks {
		if id, ok := c["id"].(string); ok {
			if s.seg.tasks == nil {
				s.seg.tasks = map[string]bool{}
			}
			s.seg.tasks[id] = true
		}
	}
}

// stop finishes the segment with the buffer, text, chunks and blocks. On
// failure the text stays buffered, so a retry sends it.
//
// Under Config.AgentView, status is the state the agent session is left in:
// processing between segments of one reply, as the reply goes on.
func (s *nativeStream) stop(ctx context.Context, text string, chunks []map[string]any, blocks []Block, status SessionStatus) (*streamResponse, error) {
	s.seg.write(text)
	if s.seg.ts == "" {
		if err := s.start(ctx, Args{}); err != nil {
			return nil, err
		}
	}
	args := s.content(chunks)
	args["channel"], args["ts"] = s.thread.Channel, s.seg.ts
	if len(blocks) > 0 {
		args["blocks"] = blocks
	}
	if s.a.cfg.AgentView {
		args["session_status"] = string(status)
	}
	var res streamResponse
	if err := s.call(ctx, "chat.stopStream", args, &res); err != nil {
		return nil, err
	}
	s.seg.buf, s.seg.stopped = "", &res
	return &res, nil
}

// start opens the segment's message with chat.startStream.
func (s *nativeStream) start(ctx context.Context, args Args) error {
	args["channel"], args["thread_ts"] = s.thread.Channel, s.thread.ThreadTS
	if s.own.RecipientUserID != "" {
		args["recipient_user_id"] = s.own.RecipientUserID
	}
	if s.own.RecipientTeamID != "" {
		args["recipient_team_id"] = s.own.RecipientTeamID
	}
	if s.opts.TaskDisplay != "" {
		args["task_display_mode"] = string(s.opts.TaskDisplay)
	}
	var res streamResponse
	if err := s.call(ctx, "chat.startStream", args, &res); err != nil {
		return err
	}
	s.seg.ts = res.TS
	return nil
}

// call calls Slack, again if the call failed in passing. Before Slack has shown
// anything there is the fallback instead.
func (s *nativeStream) call(ctx context.Context, method string, args Args, out any) error {
	call := func(ctx context.Context) error { return s.a.client.Call(ctx, method, args, out) }
	if !s.rendered {
		return pause.Finish(ctx, call)
	}
	return s.persist(ctx, call)
}

// persist makes a call to Slack again while it fails in passing: the rest of
// the reply would be lost with it. Slack may have applied a call that failed,
// and then a piece shows twice. Once Slack has stayed down for all the tries of
// a call, the next one is only repeated once, without a wait.
func (s *nativeStream) persist(ctx context.Context, call func(context.Context) error) error {
	try := func() error { return pause.Finish(ctx, call) }
	inPassing := func(err error) bool {
		code := platformCode(err)
		return code == "" || slices.Contains(maybeApplied, code)
	}
	again := func(err error) bool {
		if !inPassing(err) {
			return false
		}
		s.log.WarnContext(ctx, "slack: repeating a call of a streamed reply", "channel", s.thread.Channel, "error", err)
		return true
	}
	var err error
	if s.down {
		if err = try(); err != nil && again(err) && ctx.Err() == nil {
			err = try()
		}
	} else {
		err = retry.Persist(ctx, s.a.sleep, again, try)
	}
	s.down = err != nil && inPassing(err) && ctx.Err() == nil
	return err
}

// content returns the buffered text and chunks as call arguments. The text is
// a chunk too, never markdown_text: Slack rejects a call that does not use
// the form the stream started with, and task cards are always chunks.
func (s *nativeStream) content(chunks []map[string]any) Args {
	if s.seg.buf == "" && len(chunks) == 0 {
		return Args{}
	}
	all := make([]map[string]any, 0, len(chunks)+1)
	if s.seg.buf != "" {
		all = append(all, map[string]any{"type": "markdown_text", "text": s.seg.buf})
	}
	return Args{"chunks": append(all, chunks...)}
}

// flushFallback posts or edits the reply with the committed text, at most
// once per update interval unless force is set. Only then does a failed edit
// matter, as otherwise the next one makes up for it.
func (s *nativeStream) flushFallback(ctx context.Context, force bool) error {
	text := s.renderer.Committable()
	now := s.a.now()
	if strings.TrimSpace(text) == "" || !force && now.Sub(s.lastEdit) < s.interval {
		return nil
	}
	m, err := s.a.resolveMentions(ctx, s.threadID, chat.Markdown(text))
	if err != nil {
		return err
	}
	args, err := s.a.messageArgs(m)
	if err != nil {
		return err
	}
	for i, args := range splitArgs(args) {
		text := args["markdown_text"].(string)
		switch {
		case i == len(s.fallbackMsgs):
			var sent *chat.SentMessage
			err := s.persist(ctx, func(ctx context.Context) (err error) {
				sent, err = s.a.post(ctx, s.thread, args)
				return err
			})
			if err != nil {
				return err
			}
			s.fallbackMsgs = append(s.fallbackMsgs, fallbackMessage{sent, text})
		case s.fallbackMsgs[i].text != text:
			edit := func(ctx context.Context) error {
				_, err := s.a.update(ctx, s.thread, s.fallbackMsgs[i].sent.ID, args)
				return err
			}
			var err error
			if force {
				err = s.persist(ctx, edit)
			} else {
				err = pause.Finish(oneshot.Context(ctx), edit) // do not hold up the model
			}
			if err != nil {
				if force || ctx.Err() != nil {
					return err
				}
				s.log.WarnContext(ctx, "slack: streaming edit failed", "channel", s.thread.Channel, "error", err)
				s.lastEdit = now
				if limited, ok := errors.AsType[*chat.RateLimitError](err); ok {
					s.lastEdit = now.Add(limited.RetryAfter)
				}
				return nil
			}
			s.fallbackMsgs[i].text = text
		}
	}
	s.lastEdit = now
	return nil
}

// fallbackResult returns the posted-and-edited reply. A reply with no text
// returns nil, so the Chat posts its own fallback.
func (s *nativeStream) fallbackResult(ctx context.Context) (*chat.SentMessage, error) {
	if len(s.fallbackMsgs) > 0 && (s.opts.FeedbackButtons || s.own.EndWith != nil) {
		s.log.WarnContext(ctx, "slack: stream-end blocks skipped; the stream fell back to post-and-edit", "channel", s.thread.Channel)
	}
	return s.fallbackReply(), nil
}

func (s *nativeStream) fallbackReply() *chat.SentMessage {
	if len(s.fallbackMsgs) == 0 {
		return nil
	}
	ids := make([]string, len(s.fallbackMsgs))
	for i, m := range s.fallbackMsgs {
		ids[i] = m.sent.ID
	}
	last := s.fallbackMsgs[len(s.fallbackMsgs)-1].sent
	return &chat.SentMessage{ID: last.ID, ThreadID: s.threadID, Raw: &StreamResult{MessageIDs: ids, Raw: last.Raw}}
}

// switchToFallback goes on with posting and editing, as Slack refused the
// stream with err before it showed any text.
func (s *nativeStream) switchToFallback(ctx context.Context, err error) {
	s.fallback = true
	if s.seg.ts != "" {
		// Slack accepted the start of the stream, so there is an empty
		// message that would look as if it were still being written.
		if err := s.persist(ctx, func(ctx context.Context) error { return s.a.DeleteMessage(ctx, s.threadID, s.seg.ts) }); err != nil {
			s.log.WarnContext(ctx, "slack: deleting an empty stream", "channel", s.thread.Channel, "error", err)
		}
	}
	if slices.Contains(streamingUnavailable, platformCode(err)) {
		s.a.noNativeStreaming.Store(cacheScope(ctx), true)
	}
	s.log.WarnContext(ctx, "slack: native streaming unavailable; falling back to post-and-edit", "channel", s.thread.Channel, "error", err)
}

func (s *nativeStream) disableStructured(ctx context.Context, chunkType any, err error) {
	s.structured = false
	s.log.WarnContext(ctx, "slack: task and plan chunks failed; streaming text only. "+
		"The app needs the agent or assistant feature and the assistant:write scope",
		"chunk", chunkType, "error", err)
}

// remember keeps the plan title and the open tasks for replay.
func (s *nativeStream) remember(chunk map[string]any) {
	switch chunk["type"] {
	case "plan_update":
		s.plan = chunk
	case "task_update":
		id, _ := chunk["id"].(string)
		switch chunk["status"] {
		case string(chat.TaskComplete), string(chat.TaskError):
			delete(s.tasks, id)
			s.taskOrder = slices.DeleteFunc(s.taskOrder, func(t string) bool { return t == id })
		default:
			if _, ok := s.tasks[id]; !ok {
				s.taskOrder = append(s.taskOrder, id)
			}
			s.tasks[id] = chunk
		}
	}
}

// result returns the reply made of the messages ids, the last of which Slack
// finished with res, or nil if it did not.
func (s *nativeStream) result(ids []string, res *streamResponse) *chat.SentMessage {
	raw := &StreamResult{MessageIDs: slices.Clone(ids)}
	if res != nil {
		raw.Raw = res
	}
	return &chat.SentMessage{ID: ids[len(ids)-1], ThreadID: s.threadID, Raw: raw}
}

// recipientTeam returns the workspace of userID, whom a stream is for: the
// one their message names, which in a channel shared between organisations
// may not be the app's, or else the one ctx acts for.
func recipientTeam(ctx context.Context, userID string) string {
	m := chat.MessageFrom(ctx)
	if m != nil && m.Author.UserID == userID {
		if raw, ok := m.Raw.(json.RawMessage); ok {
			var ev struct {
				Team   string `json:"team"`
				TeamID string `json:"team_id"`
			}
			// Without a team in this form, ctx's is the best guess.
			if json.Unmarshal(raw, &ev) == nil && cmp.Or(ev.TeamID, ev.Team) != "" {
				return cmp.Or(ev.TeamID, ev.Team)
			}
		}
	}
	team, _ := TeamFrom(ctx)
	return team
}

// taskChunk returns a task_update chunk for t with the given status.
func taskChunk(t chat.TaskUpdate, status chat.TaskStatus) map[string]any {
	c := map[string]any{"type": "task_update", "id": t.ID, "title": t.Title, "status": string(status)}
	if t.Details != "" {
		c["details"] = t.Details
	}
	if t.Output != "" {
		c["output"] = t.Output
	}
	return c
}

// withStatus returns a copy of a task_update chunk with another status.
func withStatus(chunk map[string]any, status chat.TaskStatus) map[string]any {
	c := make(map[string]any, len(chunk))
	for k, v := range chunk {
		c[k] = v
	}
	c["status"] = string(status)
	return c
}

// feedbackButtons is the block of thumbs-up and thumbs-down buttons that
// ends a reply.
func feedbackButtons() Block {
	button := func(text, value string) Block {
		return Block{"text": plainText(text, false), "value": value}
	}
	return Block{
		"type": "context_actions",
		"elements": []Block{{
			"type":            "feedback_buttons",
			"action_id":       "message_feedback",
			"positive_button": button("Good response", "positive"),
			"negative_button": button("Bad response", "negative"),
		}},
	}
}

// platformCode returns the Slack error code of err, or "".
func platformCode(err error) string {
	if pe, ok := errors.AsType[*chat.PlatformError](err); ok {
		return pe.Code
	}
	return ""
}

// Fence and table tracking, for cutting a streamed reply between messages.

var (
	containerPattern      = regexp.MustCompile("^(?:[ \t>]|(?:[-+*]|\\d{1,9}[.)])[ \t])*")
	itemPattern           = regexp.MustCompile("[^ \t]+[ \t]+")
	fencePattern          = regexp.MustCompile("^(`{3,}|~{3,})(.*)$")
	breakPattern          = regexp.MustCompile("^(?:(?:-[ \t]*){3,}|(?:\\*[ \t]*){3,})\r?$")
	tableRowPattern       = regexp.MustCompile(`^\|.*\|$`)
	tableSeparatorPattern = regexp.MustCompile(`^\|[\s:]*-+[\s:]*(\|[\s:]*-+[\s:]*)*\|$`)
)

// fenceTracker follows fenced code blocks line by line wherever they are, also
// in list items and quotes, to tell code from prose.
type fenceTracker struct {
	open *openFence // the code block that has not been closed, or nil

	// quotes is how many block quotes the last line of prose is in, and items
	// are the columns at which the text of the list items around it starts,
	// counted from the innermost quote.
	quotes int
	items  []int
}

// holds reports whether line, the next one, is code or a fence.
func (t *fenceTracker) holds(line string) bool {
	if t.open != nil {
		if _, ok := t.open.inside(line); ok {
			return true
		}
	}
	return t.after(line).open != nil
}

// feed takes one complete line, without its newline.
func (t *fenceTracker) feed(line string) { *t = t.after(line) }

// after returns the tracker for what follows line.
func (t *fenceTracker) after(line string) fenceTracker {
	next := *t
	if t.open != nil {
		if text, ok := t.open.inside(line); ok {
			if t.open.closedBy(text) {
				next.open = nil
			}
			return next
		}
		next.open = nil
	}
	if strings.TrimSpace(line) == "" {
		return next
	}
	line = expandTabs(line)
	containers := containerPattern.FindString(line)
	quotes := strings.Count(containers, ">")
	lists := containers[strings.LastIndexByte(containers, '>')+1:]
	if quotes > 0 {
		lists = strings.TrimPrefix(lists, " ")
	}
	if quotes != t.quotes {
		next.quotes, next.items = quotes, nil
	}
	// The line is in the items whose text starts no further right, and in
	// those it starts itself.
	indent := indentation(lists)
	next.items = slices.DeleteFunc(slices.Clone(next.items), func(column int) bool { return column > indent })
	text := line[len(containers)-len(lists):]
	for _, item := range itemPattern.FindAllStringIndex(lists, -1) {
		if breakPattern.MatchString(text[item[0]:]) {
			break // a horizontal rule such as "- - -" starts no items
		}
		next.items = append(next.items, item[1])
	}

	m := fencePattern.FindStringSubmatch(line[len(containers):])
	if m == nil || m[1][0] == '`' && strings.Contains(m[2], "`") {
		return next // a backtick fence's info string has no backticks
	}
	next.open = &openFence{
		marker: m[1],
		info:   strings.TrimRight(m[2], " \t\r"),
		quotes: quotes,
		indent: strings.Map(func(r rune) rune {
			if r == '>' {
				return r
			}
			return ' '
		}, containers),
	}
	if n := len(next.items); n > 0 {
		next.open.items, next.open.column = next.items, next.items[n-1]
	}
	next.open.maxIndent = max(3, len(lists)-next.open.column)
	if len(next.open.closing()) > maxFence {
		next.open = nil
	}
	return next
}

// maxFence is the longest line that closes a code block. A longer one leaves
// no room for text in the messages that a block is split over, where it stands
// at both ends, so what it opens is not treated as code.
const maxFence = 1000

// startMessage returns text, which comes after a line break outside code, as
// the start of a message. Without the list around it, a line indented by four
// columns or more would be code, so then it starts a list item of its own.
func (t *fenceTracker) startMessage(text string) string {
	first, _, _ := strings.Cut(text, "\n")
	line := expandTabs(first)
	indent := indentation(line)
	if t.quotes > 0 || indent <= maxBlockIndent || indent == len(line) {
		return text
	}
	for _, column := range slices.Backward(t.items) {
		if column <= indent {
			if indent-column > maxBlockIndent {
				break // code after all
			}
			return itemIndent(indent, t.items) + line[indent:] + text[len(first):]
		}
	}
	return text
}

// openFence is a fenced code block that has not been closed.
type openFence struct {
	marker string // the fence run that opened it, such as "```"
	info   string // what follows the marker, such as the language
	// indent is what stands before the lines of the block, with list markers
	// as blanks, such as "> " or "   ".
	indent string
	quotes int   // the block quotes around it, with which it ends
	items  []int // the columns of the list items around it, as in fenceTracker
	column int   // the last of items, or 0
	// maxIndent is how far from column a closing fence may be: further right
	// it is code.
	maxIndent int
}

// inside returns line without the markers of the quotes around f and with the
// tabs of its indentation as blanks, and whether line is still in the quotes
// and in the list item around f.
func (f *openFence) inside(line string) (string, bool) {
	line = expandTabs(line)
	for range f.quotes {
		rest, ok := strings.CutPrefix(strings.TrimLeft(line, " \t"), ">")
		if !ok {
			return "", false
		}
		line = strings.TrimPrefix(rest, " ")
	}
	if strings.TrimSpace(line) != "" && indentation(line) < f.column {
		return "", false
	}
	return line, true
}

// closedBy reports whether text, a line from inside, closes the block.
func (f *openFence) closedBy(text string) bool {
	run := strings.Trim(text, " \t\r")
	return indentation(text)-f.column <= f.maxIndent &&
		len(run) >= len(f.marker) && strings.Trim(run, f.marker[:1]) == ""
}

// endsBefore reports whether the block ends with or before line, which comes
// after a line break.
func (f *openFence) endsBefore(line string) bool {
	text, ok := f.inside(line)
	return !ok || f.closedBy(text)
}

// expandTabs returns line with the tabs before its text, and between the
// markers of quotes and list items there, as blanks up to the next multiple of
// four columns.
func expandTabs(line string) string {
	containers := containerPattern.FindString(line)
	if !strings.Contains(containers, "\t") {
		return line
	}
	var out strings.Builder
	for _, r := range containers {
		if r == '\t' {
			out.WriteString("    "[out.Len()%4:])
		} else {
			out.WriteRune(r)
		}
	}
	return out.String() + line[len(containers):]
}

// indentation returns how many blanks line starts with.
func indentation(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

// closing returns the line that closes the block.
func (f *openFence) closing() string { return f.indent + f.marker }

// opening returns the line that opens the block again in a new message. The
// lines that follow keep their indentation.
func (f *openFence) opening() string { return f.reopenedIndent() + f.marker + f.info }

// reopenedIndent is what stands before the block's fence in a new message.
// Without its list, a fence indented by four columns or more would be a line
// of code, so then it starts a list item of its own.
func (f *openFence) reopenedIndent() string {
	i := strings.LastIndexByte(f.indent, '>') + 1
	quote, blanks := f.indent[:i], f.indent[i:]
	if quote != "" {
		if blanks == "" {
			return quote
		}
		quote, blanks = quote+" ", blanks[1:]
	}
	return quote + itemIndent(len(blanks), f.items)
}

// maxBlockIndent is how many blanks may stand before a block, such as a fence
// or a list marker. With more, the line is code.
const maxBlockIndent = 3

// itemIndent returns what indents a line by the given number of columns at the
// start of a message: blanks, or where so many blanks would make the line code,
// markers for the list items around it. items are the columns at which their
// text starts. Outer items are left out as long as the first marker can stand
// at its column.
func itemIndent(columns int, items []int) string {
	if columns <= maxBlockIndent {
		return strings.Repeat(" ", columns)
	}
	var out strings.Builder
	for i, column := range items {
		if column > columns || i+1 < len(items) && out.Len() == 0 && items[i+1] <= min(columns, maxBlockIndent+len("- ")) {
			continue
		}
		width := column - out.Len()
		before := max(0, min(width-len("- "), maxBlockIndent))
		out.WriteString(strings.Repeat(" ", before) + "-" + strings.Repeat(" ", width-before-len("-")))
	}
	return out.String() + strings.Repeat(" ", columns-out.Len())
}

// openFenceIn returns the code fence left open at the end of text, or nil.
func openFenceIn(text string) *openFence { return trackFences(text).open }

// trackFences returns the state at the end of text.
func trackFences(text string) fenceTracker {
	var t fenceTracker
	for line := range strings.Lines(text) {
		t.feed(strings.TrimSuffix(line, "\n"))
	}
	return t
}

// mapProse returns md with f applied to each run of lines outside fenced code
// blocks.
func mapProse(md string, f func(string) string) string {
	var out, prose strings.Builder
	flush := func() {
		if prose.Len() > 0 {
			out.WriteString(f(prose.String()))
			prose.Reset()
		}
	}
	var t fenceTracker
	for line := range strings.Lines(md) {
		bare := strings.TrimSuffix(line, "\n")
		if t.holds(bare) {
			flush()
			out.WriteString(line)
		} else {
			prose.WriteString(line)
		}
		t.feed(bare)
	}
	flush()
	return out.String()
}

// segmentCutIndex returns where to cut text between two messages: after
// its last paragraph break, or else after its last line break, or 0.
func segmentCutIndex(text string) int {
	if i := strings.LastIndex(text, "\n\n"); i >= 0 {
		return i + 2
	}
	return strings.LastIndexByte(text, '\n') + 1
}

// headerBefore returns where the line before cut starts if it is the header
// row of a table whose separator row comes next, as the two only make a table
// together. Otherwise it returns cut.
func headerBefore(text string, cut int) int {
	next, _, _ := strings.Cut(text[cut:], "\n")
	start := strings.LastIndexByte(strings.TrimSuffix(text[:cut], "\n"), '\n') + 1
	if tableSeparatorPattern.MatchString(strings.TrimSpace(next)) && tableRowPattern.MatchString(strings.TrimSpace(text[start:cut])) {
		return start
	}
	return cut
}

// tableContinuation returns the header and separator rows of the table
// text ends in, so rows in the next message still render as a table, or ""
// when text does not end in a table.
func tableContinuation(text string) string {
	if !strings.HasSuffix(text, "\n") {
		return ""
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	start := len(lines)
	for start > 0 && tableRowPattern.MatchString(strings.TrimSpace(lines[start-1])) {
		start--
	}
	rows := lines[start:]
	for i, row := range rows {
		if tableSeparatorPattern.MatchString(strings.TrimSpace(row)) {
			if i == 0 {
				return ""
			}
			return rows[i-1] + "\n" + row + "\n"
		}
	}
	return ""
}
