package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Config configures a Chat.
type Config struct {
	// UserName is the bot's name, used to detect "@name" mentions on
	// platforms that don't flag them.
	UserName string
	// Adapters are the platforms the bot runs on. Each must have a distinct
	// Name.
	Adapters []Adapter
	// State holds subscriptions, locks and queues. Required; use
	// state/memory.New() for a single process.
	State StateStore

	// Concurrency decides what happens when a message arrives while a
	// handler is still running in the same thread. The zero value drops it.
	Concurrency Concurrency
	// LockScope overrides each adapter's lock scope. Nil uses the adapter's.
	LockScope func(ctx context.Context, a Adapter, threadID, channelID string, isDM bool) (LockScope, error)
	// OnLockConflict decides what to do with a message that finds its thread
	// locked, when Concurrency.Strategy is Drop. Nil drops it.
	OnLockConflict func(ctx context.Context, threadID string, m *Message) LockConflict

	// DedupeTTL is how long a message ID is remembered to drop platform
	// retries. Zero means 10 minutes.
	DedupeTTL time.Duration
	// StreamingUpdateInterval is how often a streamed reply is edited on
	// adapters without native streaming. Zero means 500ms.
	StreamingUpdateInterval time.Duration
	// StreamingPlaceholder is posted before the first streamed text on
	// adapters without native streaming. Nil means "..."; a pointer to ""
	// posts nothing until text arrives.
	StreamingPlaceholder *string

	// Identity resolves a cross-platform user key for each incoming message,
	// stored in Message.UserKey. Optional.
	Identity func(ctx context.Context, adapter string, m *Message) (string, error)

	// Telemetry receives spans and events for traces and metrics; see
	// package otel. Nil records nothing.
	Telemetry Telemetry

	// HTTPClient calls the CallbackURLs of buttons and modals. Nil uses
	// http.DefaultClient; each call is limited to 30 seconds either way.
	HTTPClient *http.Client

	// Logger receives the Chat's logs. Nil uses slog.Default().
	Logger *slog.Logger
	// OnError receives errors that have no caller to return to: those of
	// handlers and background work, including a *PanicError when one panics;
	// ErrLocked for each message the Drop strategy turns away; and failures
	// that follow a successful post, such as recording it in the history.
	// Nil logs them.
	OnError func(ctx context.Context, err error)
	// Go runs background work, such as handlers started by a webhook. Nil
	// starts a goroutine that Shutdown waits for. Serverless hosts pass their
	// own, such as one that extends the request's lifetime.
	Go func(task func())
}

// Concurrency configures how messages in a busy thread are handled.
type Concurrency struct {
	Strategy Strategy
	// Debounce is the wait of the Debounce and Burst strategies. Zero means
	// 1.5s.
	Debounce time.Duration
	// MaxQueueSize is the most messages queued per thread. Zero means 10.
	MaxQueueSize int
	// DropNewestWhenFull drops new messages, instead of the oldest queued
	// ones, when the queue is full.
	DropNewestWhenFull bool
	// QueueEntryTTL is how long a queued message stays relevant, not counting
	// the wait of the Debounce and Burst strategies. Zero means 90s.
	QueueEntryTTL time.Duration
	// MaxConcurrent limits the handlers running at once per thread under the
	// Concurrent strategy. Zero means no limit.
	MaxConcurrent int
	// MaxLockLifetime is how long a running handler keeps its lock alive.
	// Zero means 10 minutes.
	MaxLockLifetime time.Duration
}

// Strategy is a concurrency strategy.
type Strategy string

// Concurrency strategies.
const (
	// Drop discards a message that arrives while its thread is busy.
	Drop Strategy = "drop"
	// Queue handles it after the running handler, with any other queued
	// messages in Thread.Skipped.
	Queue Strategy = "queue"
	// Debounce waits Debounce before each batch of messages, then handles the
	// last one. A message that arrives meanwhile joins the batch; it does not
	// start the wait again.
	Debounce Strategy = "debounce"
	// Burst waits Debounce after the first message, then handles the last
	// one.
	Burst Strategy = "burst"
	// Concurrent runs handlers in parallel, without locks.
	Concurrent Strategy = "concurrent"
)

// LockConflict is what to do with a message whose thread is locked.
type LockConflict int

// Lock conflict resolutions.
const (
	// DropMessage discards the message.
	DropMessage LockConflict = iota
	// ForceLock takes the lock from the running handler, which keeps running.
	ForceLock
)

const (
	lockTTL          = 30 * time.Second
	activeTurnTTL    = time.Hour
	abortPollPeriod  = 250 * time.Millisecond
	modalContextTTL  = 24 * time.Hour
	threadStateTTL   = 30 * 24 * time.Hour
	defaultDedupeTTL = 10 * time.Minute
)

// A Chat routes platform events to handlers. Create one with New, register
// handlers, and mount each adapter's webhook with Webhook.
//
// A Chat is safe for concurrent use. Handlers may be registered at any time.
type Chat struct {
	cfg      Config
	log      *slog.Logger
	state    StateStore
	adapters map[string]Adapter
	order    []Adapter

	ctx    context.Context // cancelled by Shutdown
	cancel context.CancelFunc
	work   *workload
	// closeOnce guards closing the adapters.
	closeOnce sync.Once

	mu       sync.RWMutex
	handlers handlers

	turnsMu sync.Mutex
	turns   map[string]map[*turn]struct{} // by concurrency key
	slots   map[string]*slot

	arrivals arrivals
}

// New returns a Chat for cfg and initialises its adapters.
func New(ctx context.Context, cfg Config) (*Chat, error) {
	if cfg.State == nil {
		return nil, errors.New("chat: Config.State is required")
	}
	if len(cfg.Adapters) == 0 {
		return nil, errors.New("chat: Config.Adapters is empty")
	}
	if err := cfg.Concurrency.validate(); err != nil {
		return nil, err
	}
	if cfg.DedupeTTL < 0 {
		return nil, errors.New("chat: Config.DedupeTTL is negative")
	}
	if cfg.StreamingUpdateInterval < 0 {
		return nil, errors.New("chat: Config.StreamingUpdateInterval is negative")
	}
	cfg.Concurrency = cfg.Concurrency.withDefaults()
	if cfg.DedupeTTL == 0 {
		cfg.DedupeTTL = defaultDedupeTTL
	}
	if cfg.StreamingUpdateInterval == 0 {
		cfg.StreamingUpdateInterval = 500 * time.Millisecond
	}
	c := &Chat{
		cfg:      cfg,
		log:      cfg.Logger,
		state:    cfg.State,
		adapters: make(map[string]Adapter, len(cfg.Adapters)),
		turns:    make(map[string]map[*turn]struct{}),
		slots:    make(map[string]*slot),
		work:     newWorkload(),
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	c.ctx, c.cancel = context.WithCancel(context.WithoutCancel(ctx))
	for _, a := range cfg.Adapters {
		name := a.Name()
		if _, dup := c.adapters[name]; dup {
			return nil, fmt.Errorf("chat: two adapters are named %q", name)
		}
		c.adapters[name] = a
		c.order = append(c.order, a)
	}
	for i, a := range c.order {
		if err := a.Initialize(ctx, host{c}); err != nil {
			err = fmt.Errorf("chat: initialising %s: %w", a.Name(), err)
			c.cancel()
			return nil, errors.Join(err, closeAll(ctx, c.order[:i]))
		}
		if c.strategy(a) != cfg.Concurrency.Strategy {
			c.log.WarnContext(ctx, "chat: adapter does not support queued messages; using the concurrent strategy for it",
				"adapter", a.Name(), "strategy", cfg.Concurrency.Strategy)
		}
	}
	return c, nil
}

// Webhook returns the HTTP handler for the named adapter's webhooks.
//
//	http.Handle("/webhooks/slack", bot.Webhook("slack"))
func (c *Chat) Webhook(adapter string) http.Handler {
	a, ok := c.adapters[adapter]
	if !ok {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unknown adapter", http.StatusNotFound)
		})
	}
	if c.cfg.Telemetry != nil {
		return c.accepting(c.tracedWebhook(a))
	}
	return c.accepting(a)
}

// Adapter returns the adapter with the given name, or nil.
func (c *Chat) Adapter(name string) Adapter { return c.adapters[name] }

// Thread returns the thread with the given ID, to post in it outside a
// handler.
func (c *Chat) Thread(threadID string) (*Thread, error) {
	a, err := c.adapterFor(threadID)
	if err != nil {
		return nil, err
	}
	return c.newThread(c.ctx, a, threadID, nil), nil
}

// Channel returns the channel with the given ID, in the form
// "<adapter>:<platform IDs>".
func (c *Chat) Channel(channelID string) (*Channel, error) {
	a, err := c.adapterFor(channelID)
	if err != nil {
		return nil, err
	}
	return c.newChannel(a, channelID), nil
}

// OpenDM opens a direct conversation with a user on the named adapter and
// returns its thread.
func (c *Chat) OpenDM(ctx context.Context, adapter, userID string) (*Thread, error) {
	a, ok := c.adapters[adapter]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownAdapter, adapter)
	}
	opener, ok := a.(DMOpener)
	if !ok {
		return nil, NotSupported(adapter, "direct messages")
	}
	threadID, err := opener.OpenDM(ctx, userID)
	if err != nil {
		return nil, err
	}
	return c.newThread(c.ctx, a, threadID, nil), nil
}

// AbortTurn cancels the contexts of the handlers running in a thread,
// including those in other processes that share the state store. Messages
// that wait in the thread's queue are still handled.
func (c *Chat) AbortTurn(ctx context.Context, threadID string) error {
	if _, err := c.adapterFor(threadID); err != nil {
		return err
	}
	c.turnsMu.Lock()
	local := slices.Collect(maps.Keys(c.turns[threadID]))
	c.turnsMu.Unlock()
	// Mark the stop first: once a turn here is cancelled the next one may
	// start, and it must find the marker already there to outlive it.
	// That matters less than stopping, so a slow state store does not hold
	// the stop up for long.
	cancel := sync.OnceFunc(func() {
		for _, t := range local {
			t.cancel(ErrTurnAborted)
		}
	})
	defer time.AfterFunc(time.Second, cancel).Stop()
	defer cancel()
	return c.publishAbort(ctx, threadID)
}

// ErrTurnAborted is the cause of a handler context cancelled by AbortTurn.
// The error of a handler that returns the cancellation wraps it.
var ErrTurnAborted = errors.New("chat: turn aborted")

func (c *Chat) adapterFor(id string) (Adapter, error) {
	name, _, ok := cutPrefix(id)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrInvalidThreadID, id)
	}
	a, ok := c.adapters[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownAdapter, name)
	}
	return a, nil
}

func (c *Chat) traits(a Adapter) Traits {
	if r, ok := a.(TraitsReporter); ok {
		return r.Traits()
	}
	return Traits{}
}

func (c *Chat) strategy(a Adapter) Strategy {
	s := c.cfg.Concurrency.Strategy
	if c.traits(a).NoQueuedMessages && s.queued() {
		return Concurrent
	}
	return s
}

func (s Strategy) queued() bool { return s == Queue || s == Debounce || s == Burst }

func (cc Concurrency) validate() error {
	switch cc.Strategy {
	case "", Drop, Queue, Debounce, Burst, Concurrent:
	default:
		return fmt.Errorf("chat: unknown Concurrency.Strategy %q", cc.Strategy)
	}
	for _, f := range []struct {
		name     string
		negative bool
	}{
		{"Debounce", cc.Debounce < 0},
		{"MaxQueueSize", cc.MaxQueueSize < 0},
		{"QueueEntryTTL", cc.QueueEntryTTL < 0},
		{"MaxConcurrent", cc.MaxConcurrent < 0},
		{"MaxLockLifetime", cc.MaxLockLifetime < 0},
	} {
		if f.negative {
			return fmt.Errorf("chat: Concurrency.%s is negative", f.name)
		}
	}
	return nil
}

// queueTTL is how long a message may stay in the queue. The wait of Debounce
// and Burst must not make it stale; a message that had no wait has only
// QueueEntryTTL.
func (cc Concurrency) queueTTL() time.Duration {
	if cc.Strategy == Queue {
		return cc.QueueEntryTTL
	}
	return cc.QueueEntryTTL + cc.Debounce
}

func (cc Concurrency) withDefaults() Concurrency {
	if cc.Strategy == "" {
		cc.Strategy = Drop
	}
	if cc.Debounce == 0 {
		cc.Debounce = 1500 * time.Millisecond
	}
	if cc.MaxQueueSize == 0 {
		cc.MaxQueueSize = 10
	}
	if cc.QueueEntryTTL == 0 {
		cc.QueueEntryTTL = 90 * time.Second
	}
	if cc.MaxLockLifetime == 0 {
		cc.MaxLockLifetime = 10 * time.Minute
	}
	return cc
}

// cutPrefix splits "<adapter>:<rest>".
func cutPrefix(id string) (adapter, rest string, ok bool) {
	for i := 0; i < len(id); i++ {
		if id[i] == ':' {
			return id[:i], id[i+1:], i > 0
		}
	}
	return "", "", false
}

func activeTurnKey(key string) string { return "active-turn:" + key }
func abortTurnKey(key string) string  { return "abort-turn:" + key }

// mentions reports whether text @-mentions the bot by name or user ID, or in
// Discord's <@ID> form. Email addresses and longer handles don't count.
func mentions(text, userName, botUserID string) bool {
	if userName != "" && mentionsName(text, userName) {
		return true
	}
	if botUserID == "" {
		return false
	}
	return mentionsName(text, botUserID) || strings.Contains(text, "<@") &&
		(containsFold(text, "<@"+botUserID+">") || containsFold(text, "<@!"+botUserID+">"))
}

// mentionsName reports whether text holds "@name", in any case, as a whole
// handle.
func mentionsName(text, name string) bool {
	for i := 0; ; i++ {
		at := strings.IndexByte(text[i:], '@')
		if at < 0 {
			return false
		}
		i += at
		end := i + 1 + len(name)
		if end > len(text) {
			return false
		}
		if i > 0 && isWordByte(text[i-1]) || !strings.EqualFold(text[i+1:end], name) {
			continue
		}
		if end == len(text) || !isWordByte(text[end]) && text[end] != '-' {
			return true
		}
	}
}

func containsFold(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if strings.EqualFold(s[i:i+len(sub)], sub) {
			return true
		}
	}
	return false
}

func isWordByte(b byte) bool {
	return b == '_' || '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("chat: encoding %T: %v", v, err))
	}
	return b
}
