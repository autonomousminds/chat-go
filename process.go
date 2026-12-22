package chat

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/autonomousminds/chat-go/card"
)

// The methods in this file implement the rest of Host: they turn the events
// adapters decode into handler calls.

// ProcessMessageUpdated implements Host.
func (c *Chat) ProcessMessageUpdated(ctx context.Context, a Adapter, threadID string, m, previous *Message) {
	if m.Author.IsMe {
		return
	}
	c.background(ctx, c.traceEvent("chat.processMessageUpdated", "message_updated", a, func(ctx context.Context) error {
		t := c.newThread(ctx, a, threadID, m)
		for _, h := range snapshot(c, &c.handlers.updated) {
			if err := h(ctx, t, m, previous); err != nil {
				return err
			}
		}
		return nil
	}))
}

// ProcessMessageDeleted implements Host.
func (c *Chat) ProcessMessageDeleted(ctx context.Context, e MessageDeletedEvent) {
	c.background(ctx, c.traceEvent("chat.processMessageDeleted", "message_deleted", e.Adapter, func(ctx context.Context) error {
		for _, h := range snapshot(c, &c.handlers.deleted) {
			if err := h(ctx, &e); err != nil {
				return err
			}
		}
		return nil
	}))
}

// ProcessReaction implements Host.
func (c *Chat) ProcessReaction(ctx context.Context, e ReactionEvent) {
	if e.User.IsMe {
		return
	}
	c.background(ctx, c.traceEvent("chat.processReaction", "reaction", e.Adapter, func(ctx context.Context) error {
		if seen, err := c.eventSeen(ctx, e.Adapter, "reaction", e.DeliveryID); err != nil || seen {
			return err
		}
		e.Thread = c.newThread(ctx, e.Adapter, e.ThreadID, e.Message)
		hs := matching(c, &c.handlers.reaction, func(key string) bool {
			return Emoji(key) == e.Emoji || key == e.RawEmoji
		})
		for _, h := range hs {
			if err := h(ctx, &e); err != nil {
				return err
			}
		}
		return nil
	}))
}

// ProcessAction implements Host.
func (c *Chat) ProcessAction(ctx context.Context, e ActionEvent) {
	if e.User.IsMe {
		return
	}
	c.background(ctx, c.traceEvent("chat.processAction", "action", e.Adapter, func(ctx context.Context) error {
		if seen, err := c.eventSeen(ctx, e.Adapter, "action", e.DeliveryID); err != nil || seen {
			return err
		}
		return c.processAction(ctx, e)
	}))
}

// HandleAction implements Host. Like HandleMessage, it runs the handlers
// in the caller's goroutine, under ctx, and returns their error.
func (c *Chat) HandleAction(ctx context.Context, e ActionEvent) error {
	if e.User.IsMe {
		return nil
	}
	return c.foreground(ctx, c.traceEvent("chat.processAction", "action", e.Adapter, func(ctx context.Context) error {
		return c.processAction(ctx, e)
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
	for _, h := range matching(c, &c.handlers.action, equals(e.ActionID)) {
		if err := h(ctx, &e); err != nil {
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
func (c *Chat) ProcessSlashCommand(ctx context.Context, e SlashCommandEvent) {
	if e.User.IsMe {
		return
	}
	c.background(ctx, c.traceEvent("chat.processSlashCommand", "slash_command", e.Adapter, func(ctx context.Context) error {
		if seen, err := c.eventSeen(ctx, e.Adapter, "command", e.DeliveryID); err != nil || seen {
			return err
		}
		e.Channel = c.newChannel(e.Adapter, e.ChannelID)
		e.openModal = func(modal *card.Modal) (string, error) {
			return c.openModal(ctx, e.Adapter, e.TriggerID, modal, nil, "", e.Channel)
		}
		command := e.Command
		if !strings.HasPrefix(command, "/") {
			command = "/" + command
		}
		hs := matching(c, &c.handlers.slash, func(key string) bool {
			return key == command || "/"+key == command
		})
		for _, h := range hs {
			if err := h(ctx, &e); err != nil {
				return err
			}
		}
		return nil
	}))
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
func (c *Chat) ProcessModalSubmit(ctx context.Context, e ModalSubmitEvent) (ModalResponse, error) {
	var resp ModalResponse
	err := c.foreground(ctx, c.traceEvent("chat.processModalSubmit", "modal_submit", e.Adapter, func(ctx context.Context) error {
		var err error
		resp, err = c.modalSubmit(ctx, e)
		return err
	}))
	return resp, err
}

func (c *Chat) modalSubmit(ctx context.Context, e ModalSubmitEvent) (ModalResponse, error) {
	callbackURL, err := c.loadModalContext(ctx, e.Adapter, e.ContextID, &e.RelatedThread, &e.RelatedMessage, &e.RelatedChannel)
	if err != nil {
		return ModalResponse{}, err
	}
	var resp ModalResponse
	for _, h := range matching(c, &c.handlers.modalSubmit, equals(e.CallbackID)) {
		r, err := h(ctx, &e)
		if err != nil {
			return ModalResponse{}, err
		}
		if r.Action != "" {
			resp = r
			break
		}
	}
	if resp.Action != ModalErrors && resp.Action != ModalUpdate && resp.Action != ModalPush {
		c.deleteModalContext(ctx, e.Adapter, e.ContextID)
	}
	if callbackURL != "" && resp.Action != ModalErrors {
		c.background(ctx, func(ctx context.Context) error { return c.callBackModal(ctx, e, callbackURL) })
	}
	return resp, nil
}

// ProcessModalClose implements Host.
func (c *Chat) ProcessModalClose(ctx context.Context, e ModalCloseEvent) {
	c.background(ctx, c.traceEvent("chat.processModalClose", "modal_close", e.Adapter, func(ctx context.Context) error {
		if _, err := c.loadModalContext(ctx, e.Adapter, e.ContextID, &e.RelatedThread, &e.RelatedMessage, &e.RelatedChannel); err != nil {
			return err
		}
		defer c.deleteModalContext(ctx, e.Adapter, e.ContextID)
		for _, h := range matching(c, &c.handlers.modalClose, equals(e.CallbackID)) {
			if err := h(ctx, &e); err != nil {
				return err
			}
		}
		return nil
	}))
}

// ProcessOptionsLoad implements Host. The first handler that returns options
// wins.
func (c *Chat) ProcessOptionsLoad(ctx context.Context, e OptionsLoadEvent) ([]OptionGroup, error) {
	var groups []OptionGroup
	err := c.foreground(ctx, c.traceEvent("chat.processOptionsLoad", "options_load", e.Adapter, func(ctx context.Context) error {
		var err error
		groups, err = c.optionsLoad(ctx, e)
		return err
	}))
	return groups, err
}

func (c *Chat) optionsLoad(ctx context.Context, e OptionsLoadEvent) ([]OptionGroup, error) {
	for _, h := range matching(c, &c.handlers.options, equals(e.ActionID)) {
		groups, err := h(ctx, &e)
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
func (c *Chat) ProcessEvent(ctx context.Context, e Event) {
	c.background(ctx, c.traceEvent("chat.processEvent", "event", e.EventAdapter(), func(ctx context.Context) error {
		for _, h := range snapshot(c, &c.handlers.events) {
			if _, err := h(ctx, e); err != nil {
				return err
			}
		}
		return nil
	}))
}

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

type storedModalContext struct {
	Thread      json.RawMessage `json:"thread,omitempty"`
	Message     json.RawMessage `json:"message,omitempty"`
	Channel     json.RawMessage `json:"channel,omitempty"`
	CallbackURL string          `json:"callbackUrl,omitempty"`
}

// loadModalContext fills in where a modal was opened from and returns the
// modal's CallbackURL.
func (c *Chat) loadModalContext(ctx context.Context, a Adapter, contextID string, thread **Thread, msg **PostedMessage, ch **Channel) (callbackURL string, err error) {
	if contextID == "" {
		return "", nil
	}
	var stored storedModalContext
	found, err := getState(ctx, c.state, modalContextKey(a, contextID), &stored)
	if err != nil || !found {
		return "", err
	}
	if len(stored.Thread) > 0 {
		if *thread, err = c.ThreadFromJSON(stored.Thread); err != nil {
			return "", err
		}
		if len(stored.Message) > 0 {
			var m Message
			if err := json.Unmarshal(stored.Message, &m); err != nil {
				return "", err
			}
			*msg = (*thread).Posted(&m)
		}
	}
	if len(stored.Channel) > 0 {
		if *ch, err = c.ChannelFromJSON(stored.Channel); err != nil {
			return "", err
		}
	}
	return stored.CallbackURL, nil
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
