package web

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"iter"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/cardmap"
	"github.com/autonomousminds/chat-go/markdown"
)

// PostMessage streams a message into the response of the request being
// served: text as a text part, a card as a data-card part. A message with
// no text sends nothing, so the client shows no empty bubble.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := turnFor(ctx, threadID)
	if err != nil {
		return nil, err
	}
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return nil, chat.NotSupported("web", "files")
	}
	id := newID()
	var text string
	switch b := m.Body.(type) {
	case chat.NativeBody:
		return nil, chat.NotSupported("web", "native messages")
	case chat.CardBody:
		return a.writeCard(ctx, t, id, b.Card)
	case chat.TextBody:
		text = string(b)
	case chat.MarkdownBody:
		text = string(b)
	case chat.ASTBody:
		text = markdown.String(b.Root)
	}
	text = a.unicodeEmoji(text)
	sent := &chat.SentMessage{ID: id, ThreadID: threadID, Raw: assistantText(id, text)}
	if text == "" {
		return sent, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endOpenPart()
	if err := t.emit(event{Type: "text-start", ID: id}, event{Type: "text-delta", ID: id, Delta: text}, event{Type: "text-end", ID: id}); err != nil {
		return nil, err
	}
	return sent, nil
}

// EditMessage replaces a card the bot sent, in the response of the request
// being served: an edit in the request that sent it, or in an action
// request on it. Other edits return an error wrapping chat.ErrNotSupported.
func (a *Adapter) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	b, ok := m.Body.(chat.CardBody)
	if !ok {
		return nil, chat.NotSupported("web", "editing messages other than cards")
	}
	t, err := turnFor(ctx, threadID)
	if err != nil {
		return nil, err
	}
	return a.writeCard(ctx, t, messageID, b.Card)
}

// Stream streams text, reasoning, task and plan updates into the response
// of the request being served. It stops early when the client leaves. When
// chunks fails, the message as far as it was written is returned with the
// error, or nil when it has no text yet.
func (a *Adapter) Stream(ctx context.Context, threadID string, chunks iter.Seq2[chat.StreamChunk, error], _ chat.StreamOptions) (*chat.SentMessage, error) {
	t, err := turnFor(ctx, threadID)
	if err != nil {
		return nil, err
	}
	s := &stream{turn: t, id: newID(), emoji: a.unicodeEmoji, started: map[string]int{}, partial: map[string]string{}}
	for c, err := range chunks {
		if err == nil && ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		if err == nil {
			err = s.add(c)
		}
		if err != nil {
			return s.finish(err)
		}
	}
	return s.finish(nil)
}

// stream is one call of Stream: the parts it has written, as the client
// assembles them.
type stream struct {
	*turn
	id    string
	parts []*Part
	// open is the text or reasoning part being written, or nil. Only one
	// part is open across a response: a post ends it, and the next delta
	// starts a new part after the post.
	open   *Part
	openID string
	// started counts the parts started of each kind, "text" or "reasoning".
	started map[string]int
	// partial holds, for each kind, the start of a character whose other
	// bytes are still to come: JSON cannot carry half of one.
	partial map[string]string
	// emoji replaces the emoji placeholders of a text. held is the end of the
	// open text part that may be the start of one: it is written once more
	// text shows that it is not, or before the part ends.
	emoji func(string) string
	held  string
}

// add writes one chunk.
func (s *stream) add(c chat.StreamChunk) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case c.Markdown != "":
		return s.delta("text", c.Markdown)
	case c.Reasoning != "":
		return s.delta("reasoning", c.Reasoning)
	case c.Task != nil:
		// A client refuses a data part without an ID.
		if c.Task.ID == "" {
			return nil
		}
		return s.data("data-task", c.Task.ID, taskData{c.Task.ID, c.Task.Title, string(c.Task.Status), c.Task.Details, c.Task.Output})
	case c.PlanTitle != "":
		// A response has one plan, keyed by the assistant message.
		return s.data("data-plan", s.run.messageID, planData{c.PlanTitle})
	}
	return nil
}

// taskData and planData are task_update and plan_update chunks without
// their type, as the TypeScript SDK sends them.
type taskData struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Status  string `json:"status"`
	Details string `json:"details,omitempty"`
	Output  string `json:"output,omitempty"`
}

type planData struct {
	Title string `json:"title"`
}

func (s *stream) delta(kind, text string) error {
	text, s.partial[kind] = cutPartialRune(s.partial[kind] + text)
	if text == "" {
		return nil
	}
	if s.open == nil || s.open.Type != kind {
		if err := s.start(kind); err != nil {
			return err
		}
	}
	if kind == "text" {
		text, s.held = cutPartialEmoji(s.held + text)
		text = s.emoji(text)
	}
	return s.write(text)
}

// release writes the text held back, which was no placeholder after all.
func (s *stream) release() error {
	text := s.held
	s.held = ""
	return s.write(text)
}

// write writes text to the open part.
func (s *stream) write(text string) error {
	if text == "" {
		return nil
	}
	if err := s.emit(event{Type: s.open.Type + "-delta", ID: s.openID, Delta: text}); err != nil {
		return err
	}
	s.open.Text += text
	return nil
}

// start opens a text or reasoning part. The first text part has the
// message's ID.
func (s *stream) start(kind string) error {
	s.endOpenPart()
	n := s.started[kind]
	s.started[kind]++
	id := fmt.Sprintf("%s-reasoning-%d", s.id, n)
	if kind == "text" {
		id = s.id
		if n > 0 {
			id = fmt.Sprintf("%s-%d", s.id, n)
		}
	}
	if err := s.emit(event{Type: kind + "-start", ID: id}); err != nil {
		return err
	}
	s.open, s.openID = &Part{Type: kind}, id
	s.parts = append(s.parts, s.open)
	s.closeOpen = s.end
	return nil
}

// end closes the open part.
func (s *stream) end() {
	if s.open == nil {
		return
	}
	_ = s.release()                                             // a client that left fails the next event too
	_ = s.emit(event{Type: s.open.Type + "-end", ID: s.openID}) // the turn is open while its stream is
	s.open, s.closeOpen = nil, nil
}

// data writes a data part.
func (s *stream) data(kind, id string, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.beginData(kind, id)
	if err := s.emit(event{Type: kind, ID: id, Data: payload}); err != nil {
		return err
	}
	p := &Part{Type: kind, ID: id, Data: payload}
	if i := slices.IndexFunc(s.parts, func(q *Part) bool { return q.Type == kind && q.ID == id }); i >= 0 {
		s.parts[i] = p
	} else {
		s.parts = append(s.parts, p)
	}
	return nil
}

// finish closes the open part, after sending one empty text part for a
// stream that wrote nothing. It returns the message and err; the message
// is nil when err left it without text.
func (s *stream) finish(err error) (*chat.SentMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if releaseErr := s.release(); err == nil {
		err = releaseErr
	}
	if len(s.parts) == 0 && !s.closed {
		if startErr := s.start("text"); err == nil {
			err = startErr
		}
	}
	s.end()
	sent := &chat.SentMessage{ID: s.id, ThreadID: s.threadID, Raw: &Message{ID: s.id, Role: "assistant", Parts: s.result()}}
	if err != nil {
		text := s.text()
		if text == "" {
			return nil, err
		}
		sent.Delivered = &text
	}
	return sent, err
}

// text is the text written, without reasoning.
func (s *stream) text() string {
	var b strings.Builder
	for _, p := range s.parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func (s *stream) result() []Part {
	out := make([]Part, len(s.parts))
	for i, p := range s.parts {
		out[i] = *p
	}
	return out
}

// beginData prepares for a data part; t.mu must be held. The client replaces
// a part it already holds in place, so only a new one ends the open text.
func (t *turn) beginData(kind, id string) {
	if key := kind + ":" + id; !t.dataParts[key] {
		t.dataParts[key] = true
		t.endOpenPart()
	}
}

// endOpenPart ends the text or reasoning part being streamed, if any; t.mu
// must be held.
func (t *turn) endOpenPart() {
	if t.closeOpen != nil {
		t.closeOpen()
	}
}

// writeCard sends c as a data-card part with the given ID, after removing
// what the user may not see, and records its controls so that an action
// on it can be checked.
func (a *Adapter) writeCard(ctx context.Context, t *turn, id string, c *card.Card) (*chat.SentMessage, error) {
	c = cardmap.Text(cardFor(c, t.userID), a.unicodeEmoji)
	data, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("web: encoding a card: %w", err)
	}
	t.cardMu.Lock()
	defer t.cardMu.Unlock()
	if err := a.saveControls(ctx, t.threadID, t.userID, id, c); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.beginData("data-card", id)
	e := event{Type: "data-card", ID: id, Data: data}
	if err := t.emit(e); err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: id, ThreadID: t.threadID, Raw: &Message{ID: id, Role: "assistant", Parts: []Part{{Type: e.Type, ID: id, Data: data}}}}, nil
}

// unicodeEmoji replaces the emoji placeholders in s.
func (a *Adapter) unicodeEmoji(s string) string {
	return chat.ReplaceEmojiPlaceholders(s, a.emoji.Unicode)
}

// cutPartialEmoji splits s before an emoji placeholder it ends in the middle
// of.
func cutPartialEmoji(s string) (whole, partial string) {
	if i := partialEmoji.FindStringIndex(s); i != nil {
		return s[:i[0]], s[i[0]:]
	}
	return s, ""
}

// partialEmoji matches the start of "{{emoji:name}}" at the end of a text.
var partialEmoji = regexp.MustCompile(`(?i)\{(\{(e(m(o(j(i(:([^{}\s]{1,64}\}?)?)?)?)?)?)?)?)?$`)

// cutPartialRune splits s before a character it ends in the middle of.
func cutPartialRune(s string) (whole, partial string) {
	for i := len(s) - 1; i >= 0 && i > len(s)-utf8.UTFMax; i-- {
		if utf8.RuneStart(s[i]) {
			if !utf8.FullRuneInString(s[i:]) {
				return s[:i], s[i:]
			}
			break
		}
	}
	return s, ""
}

// newID returns a random UUID.
func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func orNewID(id string) string {
	if id == "" {
		return newID()
	}
	return id
}

// cardActionsTTL is how long a card's controls are kept for checking
// actions on it.
const cardActionsTTL = 7 * 24 * time.Hour
