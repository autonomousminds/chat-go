package chat

import (
	"context"
	"regexp"
	"slices"
)

// MessageHandler handles a message. ctx is cancelled when the Chat shuts
// down or AbortTurn stops the turn.
type MessageHandler func(ctx context.Context, t *Thread, m *Message) error

// MessageFilter decides whether one handler runs for a message.
type MessageFilter func(ctx context.Context, t *Thread, m *Message) (bool, error)

// A HandlerOption changes when a message handler runs.
type HandlerOption func(*messageRoute)

// WithFilter runs the handler only for messages f accepts.
func WithFilter(f MessageFilter) HandlerOption {
	return func(r *messageRoute) { r.filter = f }
}

// OnMention registers h for messages that @-mention the bot in a thread it
// is not subscribed to. Mentions in direct messages go to OnDirectMessage
// handlers when there are any.
func (c *Chat) OnMention(h MessageHandler, opts ...HandlerOption) {
	c.addRoute(&c.handlers.mention, nil, h, opts)
}

// OnDirectMessage registers h for every message in a direct conversation.
func (c *Chat) OnDirectMessage(h MessageHandler, opts ...HandlerOption) {
	c.addRoute(&c.handlers.direct, nil, h, opts)
}

// OnSubscribedMessage registers h for every message in threads the bot has
// subscribed to with Thread.Subscribe.
func (c *Chat) OnSubscribedMessage(h MessageHandler, opts ...HandlerOption) {
	c.addRoute(&c.handlers.subscribed, nil, h, opts)
}

// OnMessage registers h for messages in unsubscribed threads whose text
// matches pattern. A nil pattern matches every message.
func (c *Chat) OnMessage(pattern *regexp.Regexp, h MessageHandler, opts ...HandlerOption) {
	c.addRoute(&c.handlers.pattern, pattern, h, opts)
}

// OnMessageUpdated registers h for edited messages. previous is nil when the
// platform does not send the old version.
func (c *Chat) OnMessageUpdated(h func(ctx context.Context, t *Thread, m, previous *Message) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handlers.updated = append(c.handlers.updated, h)
}

// OnMessageDeleted registers h for deleted messages.
func (c *Chat) OnMessageDeleted(h func(ctx context.Context, e *MessageDeletedEvent) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handlers.deleted = append(c.handlers.deleted, h)
}

// OnReaction registers h for reactions with emoji e, or for all reactions
// when e is "".
func (c *Chat) OnReaction(e Emoji, h func(ctx context.Context, ev *ReactionEvent) error) {
	addKeyed(c, &c.handlers.reaction, string(e), h)
}

// OnAction registers h for presses of the button or changes of the select
// with ID actionID, or for every action when actionID is "".
func (c *Chat) OnAction(actionID string, h func(ctx context.Context, e *ActionEvent) error) {
	addKeyed(c, &c.handlers.action, actionID, h)
}

// OnOptionsLoad registers h to supply the options of the external select
// with ID actionID, or of every external select when actionID is "". A
// handler for the select's own ID is asked before those for every select.
func (c *Chat) OnOptionsLoad(actionID string, h func(ctx context.Context, e *OptionsLoadEvent) ([]OptionGroup, error)) {
	addKeyed(c, &c.handlers.options, actionID, h)
}

// OnModalSubmit registers h for submissions of modals with callbackID, or
// of every modal when callbackID is "". The first response that is not the
// zero value is returned to the platform.
func (c *Chat) OnModalSubmit(callbackID string, h func(ctx context.Context, e *ModalSubmitEvent) (ModalResponse, error)) {
	addKeyed(c, &c.handlers.modalSubmit, callbackID, h)
}

// OnModalClose registers h for dismissals of modals with callbackID, or of
// every modal when callbackID is "".
func (c *Chat) OnModalClose(callbackID string, h func(ctx context.Context, e *ModalCloseEvent) error) {
	addKeyed(c, &c.handlers.modalClose, callbackID, h)
}

// OnSlashCommand registers h for the slash command, such as "/deploy", or
// for every command when command is "".
func (c *Chat) OnSlashCommand(command string, h func(ctx context.Context, e *SlashCommandEvent) error) {
	addKeyed(c, &c.handlers.slash, command, h)
}

// On registers h for platform events of type E, such as *InstallationEvent.
// Events of one platform are in its adapter's package, such as
// *slack.AppHomeOpenedEvent.
func On[E Event](c *Chat, h func(ctx context.Context, e E) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handlers.events = append(c.handlers.events, func(ctx context.Context, e Event) (bool, error) {
		typed, ok := e.(E)
		if !ok {
			return false, nil
		}
		return true, h(ctx, typed)
	})
}

type handlers struct {
	mention, direct, subscribed, pattern []*messageRoute

	updated     []func(ctx context.Context, t *Thread, m, previous *Message) error
	deleted     []func(ctx context.Context, e *MessageDeletedEvent) error
	reaction    []keyed[func(ctx context.Context, ev *ReactionEvent) error]
	action      []keyed[func(ctx context.Context, e *ActionEvent) error]
	options     []keyed[func(ctx context.Context, e *OptionsLoadEvent) ([]OptionGroup, error)]
	modalSubmit []keyed[func(ctx context.Context, e *ModalSubmitEvent) (ModalResponse, error)]
	modalClose  []keyed[func(ctx context.Context, e *ModalCloseEvent) error]
	slash       []keyed[func(ctx context.Context, e *SlashCommandEvent) error]
	events      []func(ctx context.Context, e Event) (handled bool, err error)
}

type messageRoute struct {
	pattern *regexp.Regexp
	filter  MessageFilter
	handler MessageHandler
}

// keyed is a handler for one key (an action ID, emoji, command…), or for
// all when key is "".
type keyed[H any] struct {
	key     string
	handler H
}

func (c *Chat) addRoute(list *[]*messageRoute, pattern *regexp.Regexp, h MessageHandler, opts []HandlerOption) {
	r := &messageRoute{pattern: pattern, handler: h}
	for _, o := range opts {
		o(r)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	*list = append(*list, r)
}

func addKeyed[H any](c *Chat, list *[]keyed[H], key string, h H) {
	c.mu.Lock()
	defer c.mu.Unlock()
	*list = append(*list, keyed[H]{key, h})
}

// matching returns the handlers in list, one of c.handlers' fields, whose
// key matches, and those registered for all keys. It takes a pointer so that
// the list is read under the lock.
func matching[H any](c *Chat, list *[]keyed[H], match func(key string) bool) []H {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []H
	for _, k := range *list {
		if k.key == "" || match(k.key) {
			out = append(out, k.handler)
		}
	}
	return out
}

// specificFirst returns the handlers in list for key, then those for all
// keys.
func specificFirst[H any](c *Chat, list *[]keyed[H], key string) []H {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var specific, all []H
	for _, k := range *list {
		switch k.key {
		case "":
			all = append(all, k.handler)
		case key:
			specific = append(specific, k.handler)
		}
	}
	return append(specific, all...)
}

// snapshot returns a copy of list, one of c.handlers' fields.
func snapshot[T any](c *Chat, list *[]T) []T {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(*list)
}

func equals(s string) func(string) bool { return func(k string) bool { return k == s } }
