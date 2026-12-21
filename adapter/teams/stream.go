package teams

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// Stream streams a reply. In a one-to-one chat it uses Teams' streaming
// protocol: typing activities that carry the text so far, at most once per
// update interval, then a final message. Teams streams nowhere else, so in
// channels and group chats, or when Teams refuses to stream, the reply is
// posted once, complete, rather than edited as it grows.
//
// Task and reasoning chunks are not shown.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], opts chat.StreamOptions) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	// Teams takes at most one request a second on a stream.
	s := &teamsStream{a: a, thread: t, native: t.isPersonal(), interval: max(opts.UpdateInterval, minStreamInterval)}
	for c, err := range chunks {
		if err != nil {
			return nil, err
		}
		if c.Markdown == "" {
			continue
		}
		s.text.WriteString(c.Markdown)
		if err := s.update(ctx); err != nil {
			return nil, err
		}
	}
	text := s.text.String()
	if text == "" {
		return &chat.SentMessage{ThreadID: threadID}, nil
	}
	if s.id == "" {
		return a.PostMessage(ctx, threadID, chat.PostableMessage{Markdown: text, AIGenerated: opts.AIGenerated, FeedbackButtons: opts.FeedbackButtons})
	}
	if err := s.a.sleep(ctx, s.lastSent.Add(minStreamInterval).Sub(a.now())); err != nil {
		return nil, err
	}
	final := Object{
		"type":        "message",
		"id":          s.id,
		"text":        unicodeEmoji(text, a.emoji),
		"textFormat":  "markdown",
		"channelData": Object{"streamId": s.id, "streamType": "final"},
		"entities":    []Object{{"type": "streaminfo", "streamId": s.id, "streamType": "final"}},
	}
	if opts.AIGenerated {
		final["entities"] = append(final["entities"].([]Object), aiGeneratedEntity())
	}
	if opts.FeedbackButtons {
		final["channelData"].(Object)["feedbackLoop"] = Object{"type": "default"}
	}
	if _, err := a.sendActivity(ctx, t, final); err != nil {
		if !streamTimedOut(err) {
			return nil, err
		}
		// Teams ends a stream ten minutes after it starts; the message is
		// then updated in place instead.
		delete(final, "entities")
		final["channelData"] = Object{}
		if opts.AIGenerated {
			final["entities"] = []Object{aiGeneratedEntity()}
		}
		if opts.FeedbackButtons {
			final["channelData"] = Object{"feedbackLoop": Object{"type": "default"}}
		}
		if err := a.updateActivity(ctx, t, s.id, final); err != nil {
			return nil, err
		}
	}
	return &chat.SentMessage{ID: s.id, ThreadID: threadID, Raw: final}, nil
}

// minStreamInterval is the shortest time between two requests on a stream.
const minStreamInterval = time.Second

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
	lastSent time.Time
}

// update sends the text so far, unless one was sent within the interval.
// Teams refusing the first update turns streaming off for this reply.
func (s *teamsStream) update(ctx context.Context) error {
	now := s.a.now()
	if !s.native || now.Sub(s.lastSent) < s.interval {
		return nil
	}
	// Each update must start with the text Teams accepted before, so an
	// emoji placeholder still arriving is held back rather than sent as
	// text and replaced once it is complete.
	text := withoutOpenPlaceholder(s.text.String())
	if text == s.sent || text == "" {
		return nil
	}
	s.sequence++
	channelData := Object{"streamType": "streaming", "streamSequence": s.sequence}
	info := Object{"type": "streaminfo", "streamType": "streaming", "streamSequence": s.sequence}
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
	switch {
	case err == nil:
		s.lastSent, s.sent = now, text
		if s.id == "" {
			s.id = id
		}
		return nil
	case s.id == "" && streamRefused(err):
		s.native = false
		host, herr := s.a.hostOf()
		if herr == nil {
			host.Logger().WarnContext(ctx, "teams: streaming refused; posting the reply when it is complete", "error", err)
		}
		return nil
	case streamTimedOut(err):
		s.native = false // the final message updates it in place
		return nil
	}
	return err
}

// withoutOpenPlaceholder cuts text before a trailing "{{" that has not been
// closed, or a trailing "{" that may start one.
func withoutOpenPlaceholder(text string) string {
	if i := strings.LastIndex(text, "{{"); i >= 0 && !strings.Contains(text[i:], "}}") {
		return text[:i]
	}
	return strings.TrimSuffix(text, "{")
}

// streamRefused reports whether Teams refused to start a stream: 400 for
// a bad stream, 403 when streaming isn't allowed for the user or bot.
func streamRefused(err error) bool {
	var pe *chat.PlatformError
	return errors.As(err, &pe) && (pe.StatusCode == http.StatusBadRequest || pe.StatusCode == http.StatusForbidden) && !streamTimedOut(err)
}

// streamTimedOut reports whether Teams ended the stream for running longer
// than ten minutes.
func streamTimedOut(err error) bool {
	var pe *chat.PlatformError
	return errors.As(err, &pe) && pe.StatusCode == http.StatusForbidden && pe.Err != nil &&
		strings.Contains(strings.ToLower(pe.Err.Error()), "exceeded streaming time")
}
