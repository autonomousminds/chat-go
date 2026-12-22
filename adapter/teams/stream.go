package teams

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/oneshot"
)

// Stream streams a reply. In a one-to-one chat it uses Teams' streaming
// protocol: typing activities that carry the text so far, at most once per
// update interval, then a final message. Teams streams nowhere else, so in
// channels and group chats, or when Teams refuses to stream, the reply is
// posted once, complete, rather than edited as it grows.
//
// An update that fails is skipped: the next one, or the final message,
// carries its text. When chunks ends with an error or ctx is done, the text
// that arrived is still sent, and Stream returns the message together with
// the error.
//
// Task and reasoning chunks are not shown.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], opts chat.StreamOptions) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	// Teams takes at most one request a second on a stream.
	// A stream paces and repeats its requests itself.
	ctx = oneshot.Context(ctx)
	s := &teamsStream{a: a, thread: t, native: t.isPersonal(), interval: max(opts.UpdateInterval, minStreamInterval)}
	var streamErr error
	for c, err := range chunks {
		if err != nil {
			streamErr = err
			break
		}
		if c.Markdown == "" {
			continue
		}
		s.text.WriteString(c.Markdown)
		s.update(ctx)
	}
	if streamErr == nil {
		// A producer may also end quietly when ctx does.
		streamErr = context.Cause(ctx)
	}
	if strings.TrimSpace(s.text.String()) == "" {
		if streamErr != nil {
			return nil, streamErr
		}
		return &chat.SentMessage{ThreadID: threadID}, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), streamFinishTimeout)
	defer cancel()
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
)

// teamsStream is one reply streamed into a one-to-one chat.
type teamsStream struct {
	a        *Adapter
	thread   ThreadID
	native   bool // still streaming natively
	interval time.Duration

	text     strings.Builder
	sent     string // the text of the last update
	id       string // the streamed message, once Teams has started it
	sequence int
	next     time.Time // when Teams takes another request
	nextPoll time.Time // when the next update is due
}

// update sends the text so far, unless one was sent within the interval.
// Teams refusing an update turns streaming off for the rest of this reply;
// any other failure only delays the next one.
func (s *teamsStream) update(ctx context.Context) {
	now := s.a.now()
	if !s.native || now.Before(s.nextPoll) {
		return
	}
	// Each update must start with the text Teams accepted before, so an
	// emoji placeholder still arriving is held back rather than sent as
	// text and replaced once it is complete.
	text := withoutOpenPlaceholder(s.text.String())
	if text == s.sent || strings.TrimSpace(text) == "" {
		return
	}
	sequence := s.sequence + 1
	channelData := Object{"streamType": "streaming", "streamSequence": sequence}
	info := Object{"type": "streaminfo", "streamType": "streaming", "streamSequence": sequence}
	activity := Object{
		"type":        "typing",
		"text":        unicodeEmoji(text, s.a.emoji),
		"channelData": channelData,
		"entities":    []Object{info},
	}
	if s.id != "" {
		activity["id"], channelData["streamId"], info["streamId"] = s.id, s.id, s.id
	}
	id, err := s.a.sendActivity(ctx, s.thread, activity)
	s.next, s.nextPoll = now.Add(minStreamInterval), now.Add(s.interval)
	if err == nil && s.id == "" && id == "" {
		err = errors.New("teams: the stream has no ID")
		s.native = false
	}
	if err == nil {
		s.sent, s.sequence = text, sequence
		s.id = firstNonEmpty(s.id, id)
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

// finish sends the whole reply: as the stream's final message, or as an
// ordinary message when no stream was started.
func (s *teamsStream) finish(ctx context.Context, threadID string, opts chat.StreamOptions) (*chat.SentMessage, error) {
	text := s.text.String()
	if s.id == "" {
		var sent *chat.SentMessage
		// Teams may have posted a message whose request failed some other
		// way, so only a rate limit makes it safe to post again.
		err := s.retry(ctx, isRateLimited, func() (err error) {
			sent, err = s.a.PostMessage(ctx, threadID, chat.PostableMessage{Body: chat.MarkdownBody(text), AIGenerated: opts.AIGenerated, FeedbackButtons: opts.FeedbackButtons})
			return err
		})
		return sent, err
	}
	message := func(final bool) Object {
		channelData, entities := Object{}, []Object{}
		if final {
			channelData["streamId"], channelData["streamType"] = s.id, "final"
			entities = append(entities, Object{"type": "streaminfo", "streamId": s.id, "streamType": "final"})
		}
		if opts.AIGenerated {
			entities = append(entities, aiGeneratedEntity())
		}
		if opts.FeedbackButtons {
			channelData["feedbackLoop"] = Object{"type": "default"}
		}
		return Object{
			"type":        "message",
			"id":          s.id,
			"text":        unicodeEmoji(text, s.a.emoji),
			"textFormat":  "markdown",
			"channelData": channelData,
			"entities":    entities,
		}
	}
	activity := message(true)
	err := s.retry(ctx, isTemporary, func() error {
		_, err := s.a.sendActivity(ctx, s.thread, activity)
		return err
	})
	if isRefused(err) {
		// Teams ended the stream itself, ten minutes after it started, or an
		// earlier attempt did get through. The message is then updated in
		// place.
		activity = message(false)
		err = s.retry(ctx, isTemporary, func() error { return s.a.updateActivity(ctx, s.thread, s.id, activity) })
	}
	return &chat.SentMessage{ID: s.id, ThreadID: threadID, Raw: activity}, err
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

func isRateLimited(err error) bool { return errors.Is(err, chat.ErrRateLimited) }

// isTemporary reports whether an activity that names its message, which is
// safe to send twice, may succeed when it is sent again.
func isTemporary(err error) bool {
	var pe *chat.PlatformError
	return isRateLimited(err) || errors.As(err, &pe) && pe.StatusCode/100 != 4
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
