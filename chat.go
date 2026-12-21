package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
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

	// Logger receives the Chat's logs. Nil uses slog.Default().
	Logger *slog.Logger
	// OnError receives errors from handlers and background work, which have
	// no caller to return to. Nil logs them at error level.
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
	// QueueEntryTTL is how long a queued message stays relevant. Zero means
	// 90s.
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
	// Debounce waits until messages stop arriving for Debounce, then handles
	// the last one.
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
	wg     sync.WaitGroup

	mu       sync.RWMutex
	handlers handlers

	turnsMu sync.Mutex
	turns   map[string]map[*turn]struct{} // by concurrency key
	slots   map[string]*slot
}

// New returns a Chat for cfg and initialises its adapters.
func New(ctx context.Context, cfg Config) (*Chat, error) {
	if cfg.State == nil {
		return nil, errors.New("chat: Config.State is required")
	}
	if len(cfg.Adapters) == 0 {
		return nil, errors.New("chat: Config.Adapters is empty")
	}
	if cfg.Concurrency.MaxConcurrent < 0 {
		return nil, fmt.Errorf("chat: Concurrency.MaxConcurrent must be >= 0, got %d", cfg.Concurrency.MaxConcurrent)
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
	for _, a := range c.order {
		if err := a.Initialize(ctx, c); err != nil {
			return nil, fmt.Errorf("chat: initialising %s: %w", a.Name(), err)
		}
		if c.strategy(a) != cfg.Concurrency.Strategy {
			c.log.Warn("adapter does not support queued messages; using the concurrent strategy for it",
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
		return c.tracedWebhook(a)
	}
	return a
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

// AbortTurn cancels the context of the handler running in a thread,
// including one running in another process that shares the state store.
func (c *Chat) AbortTurn(ctx context.Context, threadID string) error {
	if _, err := c.adapterFor(threadID); err != nil {
		return err
	}
	key := threadID
	c.turnsMu.Lock()
	for t := range c.turns[key] {
		t.cancel(ErrTurnAborted)
	}
	c.turnsMu.Unlock()
	active, err := c.state.Get(ctx, activeTurnKey(key))
	if err != nil || active == nil {
		return err
	}
	return c.state.Set(ctx, abortTurnKey(key), active, activeTurnTTL)
}

// ErrTurnAborted is the cause of a handler context cancelled by AbortTurn.
var ErrTurnAborted = errors.New("chat: turn aborted")

// Shutdown stops accepting background work, waits for running handlers to
// return or ctx to end, and closes adapters that hold connections.
func (c *Chat) Shutdown(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	var err error
	select {
	case <-done:
	case <-ctx.Done():
		c.cancel()
		err = ctx.Err()
	}
	c.cancel()
	for _, a := range c.order {
		if closer, ok := a.(Closer); ok {
			err = errors.Join(err, closer.Close(ctx))
		}
	}
	return err
}

// State implements Host.
func (c *Chat) State() StateStore { return c.state }

// Go implements Host. It runs task like the Chat's own background work.
func (c *Chat) Go(ctx context.Context, task func(ctx context.Context) error) {
	c.background(ctx, task)
}

// Logger implements Host.
func (c *Chat) Logger() *slog.Logger { return c.log }

// background runs task outside the caller's request, with a context that
// keeps the request's values and ends when the Chat shuts down.
func (c *Chat) background(ctx context.Context, task func(ctx context.Context) error) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(c.ctx, cancel)
	run := func() {
		defer cancel()
		defer stop()
		if err := task(ctx); err != nil {
			c.reportError(ctx, err)
		}
	}
	if c.cfg.Go != nil {
		c.cfg.Go(run)
		return
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		run()
	}()
}

func (c *Chat) reportError(ctx context.Context, err error) {
	if c.cfg.OnError != nil {
		c.cfg.OnError(ctx, err)
		return
	}
	c.log.ErrorContext(ctx, "chat: handler failed", "error", err)
}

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
	return mentionsName(text, botUserID) ||
		regexp.MustCompile(`(?i)<@!?`+regexp.QuoteMeta(botUserID)+`>`).MatchString(text)
}

func mentionsName(text, name string) bool {
	re := regexp.MustCompile(`(?i)@` + regexp.QuoteMeta(name))
	for _, loc := range re.FindAllStringIndex(text, -1) {
		if loc[0] > 0 && isWordByte(text[loc[0]-1]) {
			continue
		}
		if loc[1] < len(text) && (isWordByte(text[loc[1]]) || text[loc[1]] == '-') {
			continue
		}
		return true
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
