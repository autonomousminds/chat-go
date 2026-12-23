package chat

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/once"
)

// A Host is what an adapter sees of the Chat it belongs to. It receives the
// events the adapter decodes from its webhooks. New passes one to
// Adapter.Initialize; tests can supply their own. Code that needs only some of
// it, such as a cache in the state store, takes the smaller interface.
//
// The Process methods return quickly: handlers run in the background, so the
// adapter can acknowledge the webhook within the platform's deadline. An
// adapter that has several events delivers them in the order they happened, and
// the Chat keeps that order for events about the same message.
//
// Those that return an error first record the event in the state store, which
// is how the Chat tells a redelivery. An error means that the Chat did not take
// the event, because the store failed or Shutdown was called. The adapter then
// has the platform send the event again: it answers the webhook with 503
// Service Unavailable, or does not confirm the event. The error has gone to
// Config.OnError already. What handlers return goes there only.
type Host interface {
	MessageReceiver
	InteractionReceiver
	TaskRunner
	Services

	// ProcessEvent delivers any other platform event, such as an assistant
	// thread starting or the app being installed.
	ProcessEvent(ctx context.Context, e Event)
}

// A MessageReceiver takes what happens to messages: the part of a Host that
// every adapter uses.
type MessageReceiver interface {
	// ProcessMessage delivers a new message. The Chat owns m from then on:
	// the adapter must not read or change it.
	ProcessMessage(ctx context.Context, a Adapter, threadID string, m *Message) error
	// HandleMessage is ProcessMessage for platforms whose reply is the
	// response to the request that delivered the message, such as a browser
	// chat. It runs the handlers before returning, under ctx with its values
	// and cancellation, and returns the handlers' error. It does not
	// deduplicate.
	HandleMessage(ctx context.Context, a Adapter, threadID string, m *Message) error
	// ProcessMessageUpdated delivers an edited message. previous is nil when
	// the platform does not send the old version.
	ProcessMessageUpdated(ctx context.Context, a Adapter, threadID string, m, previous *Message)
	// ProcessMessageDeleted delivers a deletion.
	ProcessMessageDeleted(ctx context.Context, e MessageDeletedEvent)
	// ProcessReaction delivers a reaction added or removed.
	ProcessReaction(ctx context.Context, e ReactionEvent) error
}

// An InteractionReceiver takes what users do other than write: press buttons,
// run commands, fill in modals and stop replies.
type InteractionReceiver interface {
	// ProcessAction delivers a button press or select change.
	ProcessAction(ctx context.Context, e ActionEvent) error
	// HandleAction is to ProcessAction what HandleMessage is to
	// ProcessMessage: it runs the handlers before returning, under ctx, and
	// returns their error.
	HandleAction(ctx context.Context, e ActionEvent) error
	// ProcessSlashCommand delivers a slash command.
	ProcessSlashCommand(ctx context.Context, e SlashCommandEvent) error
	// ProcessModalSubmit delivers a modal submission and waits for the
	// handlers' response, which the adapter returns to the platform.
	ProcessModalSubmit(ctx context.Context, e ModalSubmitEvent) (ModalResponse, error)
	// ProcessModalClose delivers a dismissed modal.
	ProcessModalClose(ctx context.Context, e ModalCloseEvent)
	// ProcessOptionsLoad asks the handlers for the options of an external
	// select and waits for them.
	ProcessOptionsLoad(ctx context.Context, e OptionsLoadEvent) ([]OptionGroup, error)
	// AbortTurn cancels the handler running in a thread, as Chat.AbortTurn
	// does, for platforms where the user can stop a reply.
	AbortTurn(ctx context.Context, threadID string) error
}

// A TaskRunner runs an adapter's own work as part of the Chat's, so that
// Shutdown waits for it.
type TaskRunner interface {
	// Go runs task in the background, tied to the Chat's lifetime: Shutdown
	// waits for it, and its error goes to Config.OnError. ctx's values carry
	// over but its cancellation does not, so the task outlives the webhook
	// request that started it.
	Go(ctx context.Context, task func(ctx context.Context) error)
	// Do runs task and returns its error, as work that Shutdown waits for.
	// What task delivers with the Process methods is part of that work, so
	// it is not refused; once Shutdown was called, Do returns ErrShutdown
	// without running task. It is for adapters that fetch events themselves
	// and must know whether the Chat took them.
	Do(ctx context.Context, task func(ctx context.Context) error) error
}

// Services are what a Chat shares with its adapters.
type Services interface {
	// State is the Chat's state store, for adapters that keep their own
	// records such as installation tokens. A call that takes longer than five
	// seconds fails.
	State() StateStore
	// Logger is the Chat's logger.
	Logger() *slog.Logger
}

// host is the Host of a Chat. It is a type of its own so that its methods,
// which are for adapters, are not part of Chat.
type host struct{ *Chat }

// ProcessMessage implements Host. It deduplicates the message, then applies
// the concurrency strategy and runs the matching handlers in the background.
func (h host) ProcessMessage(ctx context.Context, a Adapter, threadID string, m *Message) error {
	var d delivery
	return h.accept(ctx, h.messageSpan(a, &d),
		func(ctx context.Context) (bool, error) {
			if m.Author.IsMe {
				return false, nil
			}
			if m.ID != "" { // else nothing tells it from the next
				if isNew, err := h.isNewMessage(ctx, a, threadID, m); err != nil || !isNew {
					return false, err
				}
			}
			var err error
			d.arrival, err = h.arrive(a, threadID)
			return err == nil, err
		},
		func(ctx context.Context) error { return h.route(ctx, a, threadID, m, &d) },
	)
}

// HandleMessage implements Host. Unlike ProcessMessage it runs the handlers
// in the caller's goroutine, under ctx, and returns their error. It does
// not deduplicate: a request-response platform never redelivers, so a
// message sent again is the user asking again.
func (h host) HandleMessage(ctx context.Context, a Adapter, threadID string, m *Message) error {
	var d delivery
	span := h.messageSpan(a, &d)
	return h.foreground(ctx, func(ctx context.Context) error {
		return h.trace(ctx, span.name, span.attrs, func(ctx context.Context) error {
			if m.Author.IsMe {
				return nil
			}
			var err error
			if d.arrival, err = h.arrive(a, threadID); err != nil {
				return err
			}
			return h.route(ctx, a, threadID, m, &d)
		}, span.describe)
	})
}

// ProcessMessageUpdated implements Host.
func (h host) ProcessMessageUpdated(ctx context.Context, a Adapter, threadID string, m, previous *Message) {
	if m.Author.IsMe {
		return
	}
	h.background(ctx, h.inOrder(eventKey("change", a, threadID, m.ID, ""), eventTimeout, h.traceEvent("chat.processMessageUpdated", "message_updated", a, func(ctx context.Context) error {
		h.identify(ctx, a, m)
		t := h.newThread(ctx, a, threadID, m)
		for _, handle := range snapshot(h.Chat, &h.handlers.updated) {
			if err := handle(ctx, t, m, previous); err != nil {
				return err
			}
		}
		return nil
	})))
}

// ProcessMessageDeleted implements Host.
func (h host) ProcessMessageDeleted(ctx context.Context, e MessageDeletedEvent) {
	h.background(ctx, h.inOrder(eventKey("change", e.Adapter, e.ThreadID, e.MessageID, ""), eventTimeout, h.traceEvent("chat.processMessageDeleted", "message_deleted", e.Adapter, func(ctx context.Context) error {
		for _, handle := range snapshot(h.Chat, &h.handlers.deleted) {
			if err := handle(ctx, &e); err != nil {
				return err
			}
		}
		return nil
	})))
}

// ProcessReaction implements Host.
func (h host) ProcessReaction(ctx context.Context, e ReactionEvent) error {
	if e.User.IsMe {
		return nil
	}
	key := eventKey("reaction", e.Adapter, e.ThreadID, e.MessageID, e.User.UserID)
	return h.acceptInOrder(ctx, eventSpan("chat.processReaction", "reaction", e.Adapter), e.Adapter, "reaction", e.DeliveryID, key, func(ctx context.Context) error {
		e.Thread = h.newThread(ctx, e.Adapter, e.ThreadID, e.Message)
		hs := matching(h.Chat, &h.handlers.reaction, func(key string) bool {
			return Emoji(key) == e.Emoji || key == e.RawEmoji || key == toneless(e.RawEmoji)
		})
		for _, handle := range hs {
			if err := handle(ctx, &e); err != nil {
				return err
			}
		}
		return nil
	})
}

// ProcessAction implements Host.
func (h host) ProcessAction(ctx context.Context, e ActionEvent) error {
	if e.User.IsMe {
		return nil
	}
	key := eventKey("action", e.Adapter, e.ThreadID, e.MessageID, e.User.UserID)
	return h.acceptInOrder(ctx, eventSpan("chat.processAction", "action", e.Adapter), e.Adapter, "action", e.DeliveryID, key, func(ctx context.Context) error {
		return h.processAction(ctx, e)
	})
}

// HandleAction implements Host. Like HandleMessage, it runs the handlers
// in the caller's goroutine, under ctx, and returns their error.
func (h host) HandleAction(ctx context.Context, e ActionEvent) error {
	if e.User.IsMe {
		return nil
	}
	return h.foreground(ctx, h.traceEvent("chat.processAction", "action", e.Adapter, func(ctx context.Context) error {
		return h.processAction(ctx, e)
	}))
}

func (c *Chat) processAction(ctx context.Context, e ActionEvent) error {
	cb, err := c.takeCallback(ctx, &e)
	if err != nil {
		return fmt.Errorf("chat: resolving the callback of action %q: %w", e.ActionID, err)
	}
	if cb != nil {
		// Beside the handlers, which may take long or fail.
		press := e
		c.background(ctx, func(ctx context.Context) error { return c.callBack(ctx, press, cb) })
	}
	if e.ThreadID != "" {
		var m *Message
		if e.MessageID != "" {
			m = &Message{ID: e.MessageID, ThreadID: e.ThreadID, Author: e.User, Raw: e.Raw}
		}
		e.Thread = c.newThread(ctx, e.Adapter, e.ThreadID, m)
	}
	e.openModal = func(modal *card.Modal) (string, error) {
		return c.openModal(ctx, e.Adapter, e.TriggerID, modal, e.Thread, e.MessageID, nil)
	}
	for _, handle := range matching(c, &c.handlers.action, equals(e.ActionID)) {
		if err := handle(ctx, &e); err != nil {
			return err
		}
	}
	return nil
}

// OpenModal opens a modal in response to the action. It returns an error
// wrapping ErrNotSupported on platforms without modals.
func (e *ActionEvent) OpenModal(m *card.Modal) (viewID string, err error) {
	if e.openModal == nil {
		return "", NotSupported(adapterName(e.Adapter), "modals")
	}
	return e.openModal(m)
}

// ProcessSlashCommand implements Host.
func (h host) ProcessSlashCommand(ctx context.Context, e SlashCommandEvent) error {
	if e.User.IsMe {
		return nil
	}
	key := eventKey("command", e.Adapter, e.ChannelID, "", e.User.UserID)
	return h.acceptInOrder(ctx, eventSpan("chat.processSlashCommand", "slash_command", e.Adapter), e.Adapter, "command", e.DeliveryID, key, func(ctx context.Context) error {
		if e.Message != nil && h.traits(e.Adapter).PersistThreadHistory {
			if err := h.recordHistory(ctx, e.Adapter, e.Message.ThreadID, e.Message); err != nil {
				h.reportError(ctx, err) // as for a message, it must still be answered
			}
		}
		e.Channel = h.newChannel(e.Adapter, e.ChannelID)
		e.openModal = func(modal *card.Modal) (string, error) {
			return h.openModal(ctx, e.Adapter, e.TriggerID, modal, nil, "", e.Channel)
		}
		command := e.Command
		if !strings.HasPrefix(command, "/") {
			command = "/" + command
		}
		hs := matching(h.Chat, &h.handlers.slash, func(key string) bool {
			return key == command || "/"+key == command
		})
		for _, handle := range hs {
			if err := handle(ctx, &e); err != nil {
				return err
			}
		}
		return nil
	})
}

// OpenModal opens a modal in response to the command.
func (e *SlashCommandEvent) OpenModal(m *card.Modal) (viewID string, err error) {
	if e.openModal == nil {
		return "", NotSupported(adapterName(e.Adapter), "modals")
	}
	return e.openModal(m)
}

// ProcessModalSubmit implements Host. It runs the handlers synchronously,
// since the platform waits for their response.
func (h host) ProcessModalSubmit(ctx context.Context, e ModalSubmitEvent) (ModalResponse, error) {
	var resp ModalResponse
	err := h.foreground(ctx, h.traceEvent("chat.processModalSubmit", "modal_submit", e.Adapter, func(ctx context.Context) error {
		var err error
		resp, err = h.modalSubmit(ctx, e)
		return err
	}))
	return resp, err
}

func (c *Chat) modalSubmit(ctx context.Context, e ModalSubmitEvent) (ModalResponse, error) {
	stored, err := c.loadModalContext(ctx, e.Adapter, e.ContextID, &e.RelatedThread, &e.RelatedMessage, &e.RelatedChannel)
	if err != nil {
		return ModalResponse{}, err
	}
	var resp ModalResponse
	for _, handle := range matching(c, &c.handlers.modalSubmit, equals(e.CallbackID)) {
		r, err := handle(ctx, &e)
		if err != nil {
			return ModalResponse{}, err
		}
		if r.Action != "" {
			resp = r
			break
		}
	}
	if resp.Action == ModalErrors {
		return resp, nil
	}
	if callbackURL, claim := stored.callback(e); callbackURL != "" {
		// The platform may send a submission twice; only one calls back.
		first, err := once.Record(ctx, c.state, claim, modalContextTTL, c.reporting(ctx))
		if err != nil {
			return ModalResponse{}, fmt.Errorf("chat: claiming the callback of modal %q: %w", e.CallbackID, err)
		}
		if first {
			c.background(ctx, func(ctx context.Context) error { return c.callBackModal(ctx, e, callbackURL) })
		}
	}
	switch {
	case resp.Action == ModalUpdate, resp.Action == ModalPush:
		return resp, c.followUp(ctx, e, resp, stored)
	case resp.Action == ModalClear || !stored.Pushed:
		c.deleteModalContext(ctx, e.Adapter, e.ContextID)
	}
	return resp, nil
}

// ProcessModalClose implements Host.
func (h host) ProcessModalClose(ctx context.Context, e ModalCloseEvent) {
	h.background(ctx, h.traceEvent("chat.processModalClose", "modal_close", e.Adapter, func(ctx context.Context) error {
		stored, err := h.loadModalContext(ctx, e.Adapter, e.ContextID, &e.RelatedThread, &e.RelatedMessage, &e.RelatedChannel)
		if err != nil {
			return err
		}
		if !stored.Pushed {
			defer h.deleteModalContext(ctx, e.Adapter, e.ContextID)
		}
		for _, handle := range matching(h.Chat, &h.handlers.modalClose, equals(e.CallbackID)) {
			if err := handle(ctx, &e); err != nil {
				return err
			}
		}
		return nil
	}))
}

// ProcessOptionsLoad implements Host. The first handler that returns options
// wins; those for every select are asked last.
func (h host) ProcessOptionsLoad(ctx context.Context, e OptionsLoadEvent) ([]OptionGroup, error) {
	var groups []OptionGroup
	err := h.foreground(ctx, h.traceEvent("chat.processOptionsLoad", "options_load", e.Adapter, func(ctx context.Context) error {
		var err error
		groups, err = h.optionsLoad(ctx, e)
		return err
	}))
	return groups, err
}

func (c *Chat) optionsLoad(ctx context.Context, e OptionsLoadEvent) ([]OptionGroup, error) {
	for _, handle := range specificFirst(c, &c.handlers.options, e.ActionID) {
		groups, err := handle(ctx, &e)
		if err != nil {
			return nil, err
		}
		if groups != nil {
			return groups, nil
		}
	}
	return nil, nil
}

// ProcessEvent implements Host.
func (h host) ProcessEvent(ctx context.Context, e Event) {
	h.background(ctx, h.inOrder(eventKey("event", e.EventAdapter(), "", "", ""), headStart, h.traceEvent("chat.processEvent", "event", e.EventAdapter(), func(ctx context.Context) error {
		for _, handle := range snapshot(h.Chat, &h.handlers.events) {
			if _, err := handle(ctx, e); err != nil {
				return err
			}
		}
		return nil
	})))
}

// Go implements Host. It runs task like the Chat's own background work.
func (h host) Go(ctx context.Context, task func(ctx context.Context) error) {
	h.background(ctx, task)
}

// Do implements Host.
func (h host) Do(ctx context.Context, task func(ctx context.Context) error) error {
	return h.foreground(ctx, task)
}

// State implements Host.
func (h host) State() StateStore { return h.state }

// Logger implements Host.
func (h host) Logger() *slog.Logger { return h.log }

// openModal stores where a modal was opened from, so that its submission can
// find the thread, message or channel again, and opens it.
func (c *Chat) openModal(ctx context.Context, a Adapter, triggerID string, m *card.Modal, t *Thread, messageID string, ch *Channel) (string, error) {
	opener, ok := a.(ModalOpener)
	if !ok {
		return "", NotSupported(a.Name(), "modals")
	}
	if triggerID == "" {
		return "", fmt.Errorf("chat: %s: opening a modal needs a trigger ID, which this event lacks", a.Name())
	}
	stored := storedModalContext{CallbackURL: m.CallbackURL}
	if t != nil {
		stored.Thread = mustJSON(t)
		if ch == nil {
			ch = t.Channel()
		}
		if messageID != "" {
			if f, ok := a.(MessageFetcher); ok {
				if msg, err := f.FetchMessage(ctx, t.id, messageID); err == nil && msg != nil {
					stored.Message = mustJSON(msg)
				}
			}
		}
	}
	if ch != nil {
		stored.Channel = mustJSON(ch)
	}
	contextID := rand.Text()
	if err := c.state.Set(ctx, modalContextKey(a, contextID), mustJSON(stored), modalContextTTL); err != nil {
		return "", fmt.Errorf("chat: storing modal context: %w", err)
	}
	return opener.OpenModal(ctx, triggerID, m, contextID)
}

// followUp remembers the modal that a submission was answered with, and its
// CallbackURL. The platform gives it the context ID of the first one.
func (c *Chat) followUp(ctx context.Context, e ModalSubmitEvent, resp ModalResponse, stored *storedModalContext) error {
	m := resp.Modal
	if m == nil {
		return nil
	}
	pushes := resp.Action == ModalPush && !stored.Pushed && e.ContextID != ""
	if !pushes && m.CallbackURL == "" && stored.CallbackURL == "" && len(stored.CallbackURLs) == 0 {
		return nil
	}
	stored.Pushed = stored.Pushed || pushes
	if e.ContextID == "" {
		return fmt.Errorf("chat: modal %q cannot have a CallbackURL: the modal before it was not opened by this Chat", m.CallbackID)
	}
	if stored.CallbackURLs == nil {
		stored.CallbackURLs = map[string]string{}
	}
	stored.CallbackURLs[m.CallbackID] = m.CallbackURL
	next := e
	next.CallbackID = m.CallbackID
	_, claim := stored.callback(next)
	return errors.Join(
		// Of an earlier modal with the same CallbackID.
		insistOn(ctx, c, func() error { return c.state.Delete(ctx, claim) }),
		insistOn(ctx, c, func() error {
			return c.state.Set(ctx, modalContextKey(e.Adapter, e.ContextID), mustJSON(stored), modalContextTTL)
		}),
	)
}

// storedModalContext is where a modal was opened from, and the CallbackURLs
// of it and of the modals that followed it.
type storedModalContext struct {
	Thread      json.RawMessage `json:"thread,omitempty"`
	Message     json.RawMessage `json:"message,omitempty"`
	Channel     json.RawMessage `json:"channel,omitempty"`
	CallbackURL string          `json:"callbackUrl,omitempty"`
	// CallbackURLs holds those of the modals that followed, by CallbackID.
	// The TypeScript SDK does not call them.
	CallbackURLs map[string]string `json:"callbackUrls,omitempty"`
	// Pushed reports that a modal was shown over another. Nothing tells
	// when the last of them closes, so the context is then left to expire.
	Pushed bool `json:"pushed,omitempty"`
}

// callback returns the CallbackURL of the submitted modal, or "", and the
// state key that marks it as called.
func (s *storedModalContext) callback(e ModalSubmitEvent) (callbackURL, claim string) {
	claim = "modal-callback:" + e.Adapter.Name() + ":" + e.ContextID
	if u, ok := s.CallbackURLs[e.CallbackID]; ok {
		return u, claim + ":" + e.CallbackID
	}
	return s.CallbackURL, claim
}

// loadModalContext fills in where a modal was opened from and returns what
// was stored about it, which is empty when nothing was.
func (c *Chat) loadModalContext(ctx context.Context, a Adapter, contextID string, thread **Thread, msg **PostedMessage, ch **Channel) (*storedModalContext, error) {
	stored := &storedModalContext{}
	if contextID == "" {
		return stored, nil
	}
	_, err := insistState(ctx, c, modalContextKey(a, contextID), stored)
	if err != nil {
		return nil, err
	}
	if len(stored.Thread) > 0 {
		if *thread, err = c.ThreadFromJSON(stored.Thread); err != nil {
			return nil, err
		}
		if len(stored.Message) > 0 {
			var m Message
			if err := json.Unmarshal(stored.Message, &m); err != nil {
				return nil, err
			}
			*msg = (*thread).Posted(c.rehydrate(a, &m))
		}
	}
	if len(stored.Channel) > 0 {
		if *ch, err = c.ChannelFromJSON(stored.Channel); err != nil {
			return nil, err
		}
	}
	return stored, nil
}

func (c *Chat) deleteModalContext(ctx context.Context, a Adapter, contextID string) {
	if contextID == "" {
		return
	}
	if err := c.state.Delete(context.WithoutCancel(ctx), modalContextKey(a, contextID)); err != nil {
		c.log.WarnContext(ctx, "chat: could not delete modal context", "error", err)
	}
}

func modalContextKey(a Adapter, contextID string) string {
	return "modal-context:" + a.Name() + ":" + contextID
}

func adapterName(a Adapter) string {
	if a == nil {
		return "chat"
	}
	return a.Name()
}
