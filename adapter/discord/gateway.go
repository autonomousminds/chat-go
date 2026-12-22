package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/oneshot"
)

// The Gateway is the WebSocket over which Discord sends a bot its messages
// and reactions.
//
// See https://discord.com/developers/docs/events/gateway

// gatewayIntents are the events the bot asks for: guilds (for thread
// parents), guild and direct messages with their content, and reactions.
// Message content is a privileged intent to enable in the Developer Portal.
const gatewayIntents = 1<<0 | 1<<9 | 1<<10 | 1<<12 | 1<<13 | 1<<15

// Gateway opcodes.
const (
	opDispatch       = 0
	opHeartbeat      = 1
	opIdentify       = 2
	opResume         = 6
	opReconnect      = 7
	opInvalidSession = 9
	opHello          = 10
	opHeartbeatACK   = 11
)

// ErrGatewayClosed is wrapped by the error RunGateway returns when Discord
// closes the connection for good, such as for a bad token or intents the
// app may not use. websocket.CloseStatus gives the close code.
var ErrGatewayClosed = errors.New("discord: Gateway closed the connection")

// RunGateway connects to the Discord Gateway and delivers messages,
// reactions and interactions until ctx ends, reconnecting and resuming the
// session when the connection drops. When ctx ends it closes the session, so
// that the bot goes offline at once, and returns ctx's error. It returns an
// error wrapping ErrGatewayClosed when Discord refuses the bot.
//
// Run it in one process only: every connection receives every event.
func (a *Adapter) RunGateway(ctx context.Context) error {
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	g := &gateway{a: a, host: host}
	backoff := time.Second
	for {
		started := a.now()
		err := g.connect(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrGatewayClosed) {
			return err
		}
		host.Logger().WarnContext(ctx, "discord: Gateway connection ended; reconnecting", "error", err, "resume", g.sessionID != "")
		if a.now().Sub(started) > time.Minute {
			backoff = time.Second
		}
		wait := backoff + rand.N(time.Second)
		if limited, ok := errors.AsType[*chat.RateLimitError](err); ok {
			wait = max(wait, limited.RetryAfter)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

// gateway is one bot's Gateway session, which outlives connections.
type gateway struct {
	a    *Adapter
	host chat.Host

	// sessionID is empty until READY and after Discord ended the session.
	sessionID string
	// resumeURL is where to resume the session, or empty for the usual URL.
	resumeURL string
	// seq is the number of the session's last event, or zero.
	seq atomic.Int64

	queues serialQueues
}

// payload is a Gateway message.
type payload struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d,omitempty"`
	S  *int64          `json:"s,omitempty"`
	T  string          `json:"t,omitempty"`
}

// Why a connection that should be replaced ended.
var (
	errReconnect  = errors.New("discord: Gateway asked to reconnect")
	errUnanswered = errors.New("discord: Gateway did not acknowledge a heartbeat")
)

const (
	// heartbeatTimeout bounds the writing of one heartbeat.
	heartbeatTimeout = 10 * time.Second
	// closeTimeout is how long RunGateway waits for Discord to confirm the
	// end of the session.
	closeTimeout = 2 * time.Second
)

// connect runs one connection: hello, identify or resume, then events
// until the connection ends.
func (g *gateway) connect(ctx context.Context) error {
	conn, interval, err := g.open(ctx)
	if err != nil {
		return g.closeError(err)
	}
	defer func() { _ = conn.CloseNow() }()

	// The connection outlives ctx for as long as it takes to close it.
	connCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	defer context.AfterFunc(ctx, func() {
		defer time.AfterFunc(closeTimeout, func() { cancel(ctx.Err()) }).Stop()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	})()

	var acked atomic.Bool
	acked.Store(true)
	beat := make(chan struct{}, 1)
	var beating sync.WaitGroup
	defer beating.Wait()
	defer cancel(nil)
	beating.Go(func() {
		if err := g.heartbeat(connCtx, conn, interval, &acked, beat); err != nil {
			cancel(err)
		}
	})

	for {
		var p payload
		if err := wsjson.Read(connCtx, conn, &p); err != nil {
			if cause := context.Cause(connCtx); cause != nil {
				return cause
			}
			return g.closeError(err)
		}
		if p.S != nil {
			g.seq.Store(*p.S)
		}
		switch p.Op {
		case opDispatch:
			g.dispatch(ctx, p.T, p.D)
		case opHeartbeat:
			select {
			case beat <- struct{}{}:
			default:
			}
		case opHeartbeatACK:
			acked.Store(true)
		case opReconnect:
			_ = conn.Close(websocket.StatusCode(4000), "reconnect")
			return errReconnect
		case opInvalidSession:
			var resumable bool
			_ = json.Unmarshal(p.D, &resumable)
			if !resumable {
				g.forgetSession()
			}
			_ = conn.Close(websocket.StatusCode(4000), "invalid session")
			// Discord asks for a wait of one to five seconds.
			select {
			case <-ctx.Done():
			case <-time.After(time.Second + rand.N(4*time.Second)):
			}
			return errReconnect
		}
	}
}

// open dials the Gateway, reads its hello and logs in. It returns the
// connection and how often to send heartbeats.
func (g *gateway) open(ctx context.Context) (_ *websocket.Conn, heartbeat time.Duration, err error) {
	url, resuming := g.resumeURL, g.resumeURL != ""
	if !resuming {
		if url, err = g.gatewayURL(ctx); err != nil {
			return nil, 0, err
		}
	}
	defer func() {
		if err != nil && resuming {
			// The host may be gone for good. The session can be resumed
			// at the usual URL too.
			g.resumeURL = ""
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, g.a.handshakeTimeout)
	defer cancel()
	// Only the transport is shared: the client's timeout is for API calls.
	opts := &websocket.DialOptions{HTTPClient: &http.Client{Transport: g.a.http.Transport}}
	conn, _, err := websocket.Dial(ctx, strings.TrimRight(url, "/")+"/?v=10&encoding=json", opts) //nolint:bodyclose // Dial says never to close it
	if err != nil {
		return nil, 0, fmt.Errorf("discord: Gateway: %w", err)
	}
	defer func() {
		if err != nil {
			_ = conn.CloseNow()
		}
	}()
	conn.SetReadLimit(16 << 20)

	var hello payload
	if err := wsjson.Read(ctx, conn, &hello); err != nil {
		return nil, 0, err
	}
	var h struct {
		HeartbeatInterval int64 `json:"heartbeat_interval"`
	}
	if hello.Op != opHello || json.Unmarshal(hello.D, &h) != nil || h.HeartbeatInterval <= 0 {
		return nil, 0, fmt.Errorf("discord: Gateway: expected hello, got opcode %d", hello.Op)
	}
	if err := g.login(ctx, conn); err != nil {
		return nil, 0, err
	}
	return conn, time.Duration(h.HeartbeatInterval) * time.Millisecond, nil
}

// login identifies the bot, or resumes the session when there is one.
func (g *gateway) login(ctx context.Context, conn *websocket.Conn) error {
	if g.sessionID != "" {
		return wsjson.Write(ctx, conn, map[string]any{"op": opResume, "d": map[string]any{
			"token": g.a.cfg.BotToken, "session_id": g.sessionID, "seq": g.seq.Load(),
		}})
	}
	return wsjson.Write(ctx, conn, map[string]any{"op": opIdentify, "d": map[string]any{
		"token":      g.a.cfg.BotToken,
		"intents":    gatewayIntents,
		"properties": map[string]string{"os": runtime.GOOS, "browser": "chat-go", "device": "chat-go"},
	}})
}

// heartbeat beats every interval, the first after a random part of it, and
// at once when Discord asks. It returns nil when ctx ends, and an error when
// the connection is dead: a beat cannot be written, or was not acknowledged
// by the time the next is due.
func (g *gateway) heartbeat(ctx context.Context, conn *websocket.Conn, interval time.Duration, acked *atomic.Bool, now <-chan struct{}) error {
	timer := time.NewTimer(rand.N(interval))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-now:
		case <-timer.C:
			if !acked.Load() {
				return errUnanswered
			}
		}
		// A beat Discord asked for also starts a new interval: its
		// acknowledgement has that long to arrive.
		timer.Reset(interval)
		acked.Store(false)
		var seq any
		if s := g.seq.Load(); s > 0 {
			seq = s
		}
		writeCtx, cancel := context.WithTimeout(ctx, heartbeatTimeout)
		err := wsjson.Write(writeCtx, conn, map[string]any{"op": opHeartbeat, "d": seq})
		cancel()
		if err != nil && ctx.Err() == nil {
			return fmt.Errorf("discord: Gateway heartbeat: %w", err)
		}
	}
}

// closeError classifies why a connection ended. Close codes that a new
// connection cannot fix wrap ErrGatewayClosed; those that end the session
// clear it.
//
// See https://discord.com/developers/docs/topics/opcodes-and-status-codes#gateway-gateway-close-event-codes
func (g *gateway) closeError(err error) error {
	switch code := websocket.CloseStatus(err); code {
	case 4004, 4010, 4011, 4012, 4013, 4014:
		return fmt.Errorf("%w: code %d: %w", ErrGatewayClosed, code, err)
	case 4007, 4009:
		g.forgetSession()
	}
	return err
}

// forgetSession makes the next connection start a new session.
func (g *gateway) forgetSession() {
	g.sessionID, g.resumeURL = "", ""
	g.seq.Store(0)
}

// dispatch handles one Gateway event. Events of one channel are handled in
// the order Discord sent them, in the background, so that the connection
// keeps reading. Discord does not send them again, so what the Chat could not
// take is lost; the errors ignored here went to Config.OnError.
func (g *gateway) dispatch(ctx context.Context, event string, d json.RawMessage) {
	a, host := g.a, g.host
	switch event {
	case "READY":
		var ready struct {
			SessionID string `json:"session_id"`
			ResumeURL string `json:"resume_gateway_url"`
		}
		if err := json.Unmarshal(d, &ready); err == nil {
			g.sessionID, g.resumeURL = ready.SessionID, ready.ResumeURL
		}
	case "MESSAGE_CREATE":
		var m Message
		if err := json.Unmarshal(d, &m); err != nil {
			host.Logger().WarnContext(ctx, "discord: undecodable message", "error", err)
			return
		}
		if m.Author.Bot || !m.isWritten() {
			return
		}
		g.queues.run(ctx, host, m.ChannelID, func(ctx context.Context) { _ = a.handleMessage(ctx, host, &m) })
	case "MESSAGE_REACTION_ADD", "MESSAGE_REACTION_REMOVE":
		var r Reaction
		if err := json.Unmarshal(d, &r); err != nil {
			host.Logger().WarnContext(ctx, "discord: undecodable reaction", "error", err)
			return
		}
		if r.UserID == a.cfg.ApplicationID || r.Member != nil && r.Member.User != nil && r.Member.User.Bot {
			return
		}
		added := event == "MESSAGE_REACTION_ADD"
		g.queues.run(ctx, host, r.ChannelID, func(ctx context.Context) { _ = a.handleReaction(ctx, host, &r, added) })
	case "INTERACTION_CREATE":
		var in Interaction
		if err := json.Unmarshal(d, &in); err != nil {
			host.Logger().WarnContext(ctx, "discord: undecodable interaction", "error", err)
			return
		}
		host.Go(ctx, func(ctx context.Context) error { return a.handleGatewayInteraction(ctx, host, &in) })
	case "GUILD_CREATE":
		var guild struct {
			Channels []Channel `json:"channels"`
			Threads  []Channel `json:"threads"`
		}
		if err := json.Unmarshal(d, &guild); err == nil {
			a.rememberChannels(guild.Channels)
			a.rememberChannels(guild.Threads)
		}
	case "THREAD_LIST_SYNC":
		var sync struct {
			Threads []Channel `json:"threads"`
		}
		if err := json.Unmarshal(d, &sync); err == nil {
			a.rememberChannels(sync.Threads)
		}
	case "THREAD_CREATE", "THREAD_UPDATE", "CHANNEL_CREATE", "CHANNEL_UPDATE":
		var c Channel
		if err := json.Unmarshal(d, &c); err == nil {
			a.rememberChannels([]Channel{c})
		}
	}
}

// handleGatewayInteraction acknowledges an interaction that came over the
// Gateway, as the webhook's response would, then delivers it.
func (a *Adapter) handleGatewayInteraction(ctx context.Context, host chat.Host, in *Interaction) error {
	if !isSnowflake(in.ID) {
		return fmt.Errorf("discord: interaction ID %q", in.ID)
	}
	callback := "/interactions/" + in.ID + "/" + in.Token + "/callback"
	switch in.Type {
	case InteractionMessageComponent:
		if err := a.callInteraction(ctx, "POST /interactions/{id}/{token}/callback", http.MethodPost, callback, map[string]int{"type": responseDeferredUpdateMessage}, nil); err != nil {
			return err
		}
		_ = a.handleComponent(ctx, host, in)
	case InteractionApplicationCommand:
		ev, reply, ok := a.commandEvent(ctx, host, in)
		if !ok {
			return nil
		}
		if err := a.callInteraction(ctx, "POST /interactions/{id}/{token}/callback", http.MethodPost, callback, deferredResponse(reply.flags), nil); err != nil {
			return err
		}
		_ = host.ProcessSlashCommand(context.WithValue(ctx, commandKey{}, reply), ev)
	}
	return nil
}

// rememberChannels caches which channels are threads, and their parents.
func (a *Adapter) rememberChannels(channels []Channel) {
	for _, c := range channels {
		if c.ID == "" {
			continue
		}
		if isThread(c.Type) {
			a.channels.remember(c.ID, c.ParentID)
		} else {
			a.channels.remember(c.ID, "")
		}
	}
}

// gatewayURL returns the Gateway's address, from the configuration or the
// API. It returns a *chat.RateLimitError when the bot has no session starts
// left: Discord resets the token of a bot that goes on identifying.
//
// See https://discord.com/developers/docs/events/gateway#get-gateway-bot
func (g *gateway) gatewayURL(ctx context.Context) (string, error) {
	if g.a.cfg.GatewayURL != "" {
		return g.a.cfg.GatewayURL, nil
	}
	const op = "GET /gateway/bot"
	var info struct {
		URL    string `json:"url"`
		Starts *struct {
			Remaining  int   `json:"remaining"`
			ResetAfter int64 `json:"reset_after"` // milliseconds
		} `json:"session_start_limit"`
	}
	// RunGateway waits out a rate limit itself.
	err := g.a.call(oneshot.Context(ctx), op, http.MethodGet, "/gateway/bot", nil, &info)
	if hasStatus(err, http.StatusUnauthorized) {
		return "", fmt.Errorf("%w: %w", ErrGatewayClosed, err)
	}
	if err != nil {
		return "", err
	}
	if info.URL == "" {
		return "", fmt.Errorf("discord: %s returned no URL", op)
	}
	if g.sessionID == "" && info.Starts != nil && info.Starts.Remaining <= 0 {
		return "", &chat.RateLimitError{
			RetryAfter: time.Duration(info.Starts.ResetAfter) * time.Millisecond,
			Err:        errors.New("discord: no Gateway session starts left"),
		}
	}
	return info.URL, nil
}

// serialQueues runs tasks with the same key one after another, in the
// order they were added, and tasks with different keys side by side. Each
// busy key has one worker, run with Host.Go.
type serialQueues struct {
	mu      sync.Mutex
	pending map[string][]func(context.Context)
}

func (q *serialQueues) run(ctx context.Context, host chat.Host, key string, task func(context.Context)) {
	q.mu.Lock()
	if q.pending == nil {
		q.pending = map[string][]func(context.Context){}
	}
	queued, busy := q.pending[key]
	q.pending[key] = append(queued, task)
	q.mu.Unlock()
	if !busy {
		q.work(ctx, host, key)
	}
}

// work starts the worker of key, which runs until key has no tasks.
func (q *serialQueues) work(ctx context.Context, host chat.Host, key string) {
	host.Go(ctx, func(ctx context.Context) error {
		finished := false
		defer func() {
			if !finished {
				// A task panicked. The host deals with the panic; a new
				// worker takes the tasks after it.
				q.work(ctx, host, key)
			}
		}()
		for {
			task := q.next(key)
			if task == nil {
				finished = true
				return nil
			}
			task(ctx)
		}
	})
}

// next takes key's next task, or returns nil and marks key idle.
func (q *serialQueues) next(key string) func(context.Context) {
	q.mu.Lock()
	defer q.mu.Unlock()
	queued := q.pending[key]
	if len(queued) == 0 {
		delete(q.pending, key)
		return nil
	}
	q.pending[key] = queued[1:]
	return queued[0]
}
