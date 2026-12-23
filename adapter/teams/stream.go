package teams

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/internal/pause"
)

// StreamOptions are the options of Thread.Stream that only Teams has. Set them
// as chat.StreamOptions.Platform.
type StreamOptions struct {
	// ReplyToID is the message the stream answers. Teams streams into a
	// channel or group chat only as such an answer. Empty means the message
	// being handled, if it is in the same thread.
	ReplyToID string
}

// PlatformOptions implements chat.PlatformOptions.
func (StreamOptions) PlatformOptions() {}

// streamOptions returns Teams' own options in opts.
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

// Stream streams a reply with Teams' streaming protocol: typing activities
// that carry the text so far, at most once per update interval, then a final
// message. In channels and group chats Teams takes a stream only as the answer
// to a message: the one being handled, unless opts.Platform is a StreamOptions
// that names another. Without one, or when Teams refuses to stream, the reply
// is posted once, complete, rather than edited as it grows.
//
// Until the first text arrives, Teams shows the title of the newest task in
// progress, or of the plan while no task is running. Later task chunks, and
// reasoning chunks, are not shown.
//
// An update that fails is skipped: the next one, or the final message,
// carries its text. When chunks ends with an error or ctx is done, the text
// that arrived is still sent, and Stream returns the message together with
// the error.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], opts chat.StreamOptions) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	replyTo := streamOptions(opts.Platform).ReplyToID
	if m := chat.MessageFrom(ctx); replyTo == "" && m != nil && m.ThreadID == threadID {
		replyTo = m.ID
	}
	// Teams takes at most one request a second on a stream.
	// A stream paces and repeats its requests itself.
	ctx = oneshot.Context(ctx)
	s := &teamsStream{
		a:        a,
		thread:   t,
		replyTo:  replyTo,
		native:   t.isPersonal() || replyTo != "",
		interval: max(opts.UpdateInterval, minStreamInterval),
	}
	streamErr := s.consume(ctx, chunks)
	if streamErr == nil {
		// A producer may also end quietly when ctx does.
		streamErr = context.Cause(ctx)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), streamFinishTimeout)
	defer cancel()
	if !s.hasText() {
		if err := errors.Join(streamErr, s.discard(ctx)); err != nil {
			return nil, err
		}
		return &chat.SentMessage{ThreadID: threadID}, nil
	}
	sent, err := s.finish(ctx, threadID, opts)
	if sent != nil {
		delivered := s.text.String()
		if err != nil {
			delivered = s.sent // the last update is what the user sees
		}
		sent.Delivered = new(unicodeEmoji(delivered, a.emoji))
	}
	return sent, errors.Join(streamErr, err)
}

const (
	// minStreamInterval is the shortest time between two requests on a
	// stream.
	minStreamInterval = time.Second
	// streamFinishTimeout limits how long sending the final message may
	// take, retries included, since it goes on after the caller's context.
	streamFinishTimeout = time.Minute
	// finalAttempts is how often the final message of a stream is tried.
	finalAttempts = 4
	// maxProgressSize is the most bytes Teams takes in a progress update.
	maxProgressSize = 1000
)

// teamsStream is one reply streamed into a conversation.
type teamsStream struct {
	a        *Adapter
	thread   ThreadID
	replyTo  string // the message the reply answers, or ""
	interval time.Duration

	mu       sync.Mutex // guards what follows while chunks arrive
	native   bool       // still streaming natively
	text     strings.Builder
	sent     string // the text of the last update
	progress progress
	shown    string // the progress Teams shows
	waiting  bool   // showLater will show what is due
	id       string // the streamed message, once Teams has started it
	sequence int
	next     time.Time // when Teams takes another request
	nextPoll time.Time // when the next update is due
}

// consume streams chunks and returns the error they end with.
func (s *teamsStream) consume(ctx context.Context, chunks iter.Seq2[chat.StreamChunk, error]) error {
	waitCtx, stop := context.WithCancel(ctx)
	var waiting sync.WaitGroup
	defer waiting.Wait()
	defer stop()
	for c, err := range chunks {
		if err != nil {
			return err
		}
		s.mu.Lock()
		switch {
		case c.Markdown != "":
			s.text.WriteString(c.Markdown)
		case c.Task != nil || c.PlanTitle != "":
			s.progress.add(c)
		}
		s.update(ctx)
		if s.due() && !s.waiting {
			s.waiting = true
			wait := s.nextPoll.Sub(s.a.now())
			waiting.Go(func() { s.showLater(ctx, waitCtx, wait) })
		}
		s.mu.Unlock()
	}
	return nil
}

// showLater shows, after wait, what came too soon after the last update, since
// it may be long before the next chunk, such as while a tool runs. It gives up
// when waitCtx is done; an update under way is not cut short, as it may start
// the stream.
func (s *teamsStream) showLater(ctx, waitCtx context.Context, wait time.Duration) {
	for {
		err := s.a.sleep(waitCtx, wait)
		s.mu.Lock()
		if err == nil && waitCtx.Err() == nil {
			s.update(ctx)
			if s.due() {
				wait = s.nextPoll.Sub(s.a.now())
				s.mu.Unlock()
				continue
			}
		}
		s.waiting = false
		s.mu.Unlock()
		return
	}
}

// due reports whether there is something that Teams would show but does not
// yet.
func (s *teamsStream) due() bool { return s.progressDue() || s.textDue() }

// textDue is due for the text.
func (s *teamsStream) textDue() bool {
	text := s.showable()
	return s.native && text != s.sent && strings.TrimSpace(text) != ""
}

// showable is the text so far that an update can carry. Each update must
// start with the text Teams accepted before, so an emoji placeholder still
// arriving is held back rather than sent as text and replaced once it is
// complete.
func (s *teamsStream) showable() string { return withoutOpenPlaceholder(s.text.String()) }

// progressDue is due for the progress, which Teams shows only before any text.
func (s *teamsStream) progressDue() bool {
	title := s.progress.title()
	return s.native && !s.hasText() && title != "" && title != s.shown
}

func (s *teamsStream) hasText() bool { return strings.TrimSpace(s.text.String()) != "" }

// update sends the text so far, or the progress before there is any, unless an
// update was sent within the interval. Teams refusing an update turns
// streaming off for the rest of this reply; any other failure only delays the
// next one.
func (s *teamsStream) update(ctx context.Context) {
	now := s.a.now()
	if !s.native || now.Before(s.nextPoll) {
		return
	}
	text := s.showable()
	streamType, content := "streaming", unicodeEmoji(text, s.a.emoji)
	switch {
	case s.progressDue():
		streamType, content = "informative", s.progressText(s.progress.title())
	case !s.textDue():
		return
	}
	sequence := s.sequence + 1
	channelData := Object{"streamType": streamType, "streamSequence": sequence}
	info := Object{"type": "streaminfo", "streamType": streamType, "streamSequence": sequence}
	activity := Object{
		"type":        "typing",
		"text":        content,
		"channelData": channelData,
		"entities":    []Object{info},
	}
	if s.id != "" {
		activity["id"], channelData["streamId"], info["streamId"] = s.id, s.id, s.id
	}
	var id string
	err := pause.Finish(ctx, func(ctx context.Context) (err error) {
		id, err = s.send(ctx, activity)
		return err
	})
	s.next, s.nextPoll = now.Add(minStreamInterval), now.Add(s.interval)
	if err == nil && s.id == "" && id == "" {
		err = errors.New("teams: the stream has no ID")
		s.native = false
	}
	if err == nil {
		if streamType == "informative" {
			s.shown = s.progress.title()
		} else {
			s.sent = text
		}
		s.sequence = sequence
		s.id = cmp.Or(s.id, id)
		return
	}
	if s.id != "" {
		// Teams may have taken the update even so, and drops a sequence
		// number it has seen. A stream always starts at 1, though.
		s.sequence = sequence
	}
	if isRefused(err) {
		s.native = false
	}
	if limited := (*chat.RateLimitError)(nil); errors.As(err, &limited) {
		s.next = now.Add(max(limited.RetryAfter, minStreamInterval))
		s.nextPoll = now.Add(max(limited.RetryAfter, s.interval))
	}
	if ctx.Err() != nil {
		return // the reply is being stopped
	}
	if host, herr := s.a.hostOf(); herr == nil {
		host.Logger().WarnContext(ctx, "teams: a streamed update failed", "streaming", s.native, "error", err)
	}
}

// progressText is the title of a task or plan as Teams takes it.
func (s *teamsStream) progressText(title string) string {
	return truncate(unicodeEmoji(title, s.a.emoji), maxProgressSize)
}

// send sends an activity of the stream.
func (s *teamsStream) send(ctx context.Context, activity Object) (string, error) {
	if s.replyTo != "" {
		activity["replyToId"] = s.replyTo
	}
	return s.a.sendActivity(ctx, s.thread, activity)
}

// discard ends a stream that showed progress but got no text. Teams ends a
// stream only with a message that has text, and would otherwise show the
// progress for ten minutes and take no other stream, so discard ends it with
// the progress and deletes that message.
func (s *teamsStream) discard(ctx context.Context) error {
	if s.id == "" {
		return nil
	}
	err := s.retry(ctx, isTemporary, func() error {
		_, err := s.send(ctx, s.message(s.progressText(s.shown), true))
		return err
	})
	// If Teams refused, the stream had ended: ten minutes after it started, or
	// by an earlier attempt that did get through, which left a message.
	ended := isRefused(err)
	if err != nil && !ended {
		return err
	}
	err = s.retry(ctx, isTemporary, func() error { return s.a.deleteActivity(ctx, s.thread, s.id) })
	if ended && isRejected(err) {
		return nil // there is no message
	}
	return err
}

// finish sends the whole reply: as the stream's final message, or as an
// ordinary message when no stream was started.
func (s *teamsStream) finish(ctx context.Context, threadID string, opts chat.StreamOptions) (*chat.SentMessage, error) {
	text := s.text.String()
	if s.id == "" {
		return s.post(ctx, threadID, opts)
	}
	message := func(final bool) Object {
		m := s.message(unicodeEmoji(text, s.a.emoji), final)
		if opts.AIGenerated {
			m["entities"] = append(m["entities"].([]Object), aiGeneratedEntity())
		}
		if opts.FeedbackButtons {
			m["channelData"].(Object)["feedbackLoop"] = Object{"type": "default"}
		}
		return m
	}
	activity := message(true)
	err := s.retry(ctx, isTemporary, func() error {
		_, err := s.send(ctx, activity)
		return err
	})
	if isRefused(err) {
		// Teams ended the stream itself, ten minutes after it started, or an
		// earlier attempt did get through. The message is then updated in
		// place.
		activity = message(false)
		err = s.retry(ctx, isTemporary, func() error { return s.a.updateActivity(ctx, s.thread, s.id, activity) })
		if s.sent == "" && isRejected(err) {
			// The stream ended showing only progress, which left no message.
			return s.post(ctx, threadID, opts)
		}
	}
	return &chat.SentMessage{ID: s.id, ThreadID: threadID, Raw: activity}, err
}

// post sends the whole reply as an ordinary message.
func (s *teamsStream) post(ctx context.Context, threadID string, opts chat.StreamOptions) (*chat.SentMessage, error) {
	var sent *chat.SentMessage
	// Teams may have posted a message whose request failed some other way.
	again := func(err error) bool { return isRateLimited(err) || isToBeRepeated(err) }
	err := s.retry(ctx, again, func() (err error) {
		sent, err = s.a.PostMessage(ctx, threadID, chat.PostableMessage{Body: chat.MarkdownBody(s.text.String()), AIGenerated: opts.AIGenerated, FeedbackButtons: opts.FeedbackButtons})
		return err
	})
	return sent, err
}

// message is the streamed message with its whole text. If final is set, it
// ends the stream.
func (s *teamsStream) message(text string, final bool) Object {
	channelData, entities := Object{}, []Object{}
	if final {
		channelData["streamId"], channelData["streamType"] = s.id, "final"
		entities = append(entities, Object{"type": "streaminfo", "streamId": s.id, "streamType": "final"})
	}
	return Object{
		"type":        "message",
		"id":          s.id,
		"text":        text,
		"textFormat":  "markdown",
		"channelData": channelData,
		"entities":    entities,
	}
}

// retry calls send, once Teams takes another request, until it succeeds,
// fails with an error that again does not accept, or has failed
// finalAttempts times.
func (s *teamsStream) retry(ctx context.Context, again func(error) bool, send func() error) error {
	var err error
	for attempt := range finalAttempts {
		if serr := s.a.sleep(ctx, s.next.Sub(s.a.now())); serr != nil {
			return errors.Join(err, serr)
		}
		if err = send(); err == nil || !again(err) {
			return err
		}
		wait := minStreamInterval << attempt
		if limited := (*chat.RateLimitError)(nil); errors.As(err, &limited) {
			wait = max(wait, limited.RetryAfter)
		}
		s.next = s.a.now().Add(wait)
	}
	return err
}

// progress is what an agent is doing, from the task and plan chunks so far.
type progress struct {
	plan    string
	running []chat.TaskUpdate // the tasks in progress, oldest first
}

func (p *progress) add(c chat.StreamChunk) {
	p.plan = cmp.Or(c.PlanTitle, p.plan)
	if c.Task == nil {
		return
	}
	i := slices.IndexFunc(p.running, func(t chat.TaskUpdate) bool { return t.ID == c.Task.ID })
	switch {
	case c.Task.Status != chat.TaskInProgress:
		if i >= 0 {
			p.running = slices.Delete(p.running, i, i+1)
		}
	case i < 0:
		p.running = append(p.running, *c.Task)
	default:
		p.running[i].Title = cmp.Or(c.Task.Title, p.running[i].Title)
	}
}

// title is the title of the newest task in progress that has one, or else the
// plan's.
func (p *progress) title() string {
	for _, t := range slices.Backward(p.running) {
		if title := strings.TrimSpace(t.Title); title != "" {
			return title
		}
	}
	return strings.TrimSpace(p.plan)
}

// truncate cuts s to at most size bytes, between characters.
func truncate(s string, size int) string {
	if len(s) <= size {
		return s
	}
	const ellipsis = "…"
	return strings.ToValidUTF8(s[:size-len(ellipsis)], "") + ellipsis
}

func isRateLimited(err error) bool { return errors.Is(err, chat.ErrRateLimited) }

// isTemporary reports whether an activity that names its message, which is
// safe to send twice, may succeed when it is sent again.
func isTemporary(err error) bool {
	var pe *chat.PlatformError
	return isRateLimited(err) || isToBeRepeated(err) || errors.As(err, &pe) && pe.StatusCode/100 != 4
}

// isRejected reports whether Teams rejected a request, so it had no effect.
func isRejected(err error) bool {
	var pe *chat.PlatformError
	return !isRateLimited(err) && !isToBeRepeated(err) && errors.As(err, &pe) && pe.StatusCode/100 == 4
}

// withoutOpenPlaceholder cuts text before a trailing "{{" that has not been
// closed, or a trailing "{" that may start one.
func withoutOpenPlaceholder(text string) string {
	if i := strings.LastIndex(text, "{{"); i >= 0 && !strings.Contains(text[i:], "}}") {
		return text[:i]
	}
	return strings.TrimSuffix(text, "{")
}

// isRefused reports whether Teams refused a stream's activity for good: 400
// for a bad one, 403 when streaming isn't allowed for the user or bot, or
// when the stream has ended.
//
// See https://learn.microsoft.com/microsoftteams/platform/bots/streaming-ux#error-codes
func isRefused(err error) bool {
	var pe *chat.PlatformError
	return errors.As(err, &pe) && (pe.StatusCode == http.StatusBadRequest || pe.StatusCode == http.StatusForbidden)
}
