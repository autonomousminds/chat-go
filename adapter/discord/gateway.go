package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	chat "github.com/autonomousminds/chat-go"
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
// session when the connection drops. It returns ctx's error, or an error
// wrapping ErrGatewayClosed when Discord refuses the bot.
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
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff + time.Duration(rand.Int64N(int64(time.Second)))):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

// gateway is one bot's Gateway session, which outlives connections.
type gateway struct {
	a    *Adapter
	host chat.Host

	sessionID string
	resumeURL string
	seq       atomic.Int64

	queues serialQueues
}

// payload is a Gateway message.
type payload struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d,omitempty"`
	S  *int64          `json:"s,omitempty"`
	T  string          `json:"t,omitempty"`
}

// errReconnect ends a connection that should be replaced.
var errReconnect = errors.New("discord: Gateway asked to reconnect")

// connect runs one connection: hello, identify or resume, then events
// until the connection ends.
func (g *gateway) connect(ctx context.Context) error {
	url := g.resumeURL
	if g.sessionID == "" || url == "" {
		var err error
		if url, err = g.a.gatewayURL(ctx); err != nil {
			return err
		}
	}
	// The WebSocket library refuses a client with a timeout: the
	// connection lives on, so only the transport is shared.
	opts := &websocket.DialOptions{HTTPClient: &http.Client{Transport: g.a.http.Transport}}
	conn, _, err := websocket.Dial(ctx, url+"/?v=10&encoding=json", opts)
	if err != nil {
		return fmt.Errorf("discord: Gateway: %w", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(16 << 20)

	var hello payload
	if err := wsjson.Read(ctx, conn, &hello); err != nil {
		return g.closeError(err)
	}
	var h struct {
		HeartbeatInterval int64 `json:"heartbeat_interval"`
	}
	if hello.Op != opHello || json.Unmarshal(hello.D, &h) != nil || h.HeartbeatInterval <= 0 {
		return fmt.Errorf("discord: Gateway: expected hello, got opcode %d", hello.Op)
	}
	if err := g.login(ctx, conn); err != nil {
		return g.closeError(err)
	}

	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var acked atomic.Bool
	acked.Store(true)
	beat := make(chan struct{}, 1)
	go g.heartbeat(connCtx, conn, time.Duration(h.HeartbeatInterval)*time.Millisecond, &acked, beat)

	for {
		var p payload
		if err := wsjson.Read(connCtx, conn, &p); err != nil {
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
			conn.Close(websocket.StatusCode(4000), "reconnect")
			return errReconnect
		case opInvalidSession:
			var resumable bool
			_ = json.Unmarshal(p.D, &resumable)
			if !resumable {
				g.sessionID, g.resumeURL = "", ""
			}
			conn.Close(websocket.StatusCode(4000), "invalid session")
			// Discord asks for a wait of one to five seconds.
			select {
			case <-ctx.Done():
			case <-time.After(time.Second + time.Duration(rand.Int64N(int64(4*time.Second)))):
			}
			return errReconnect
		}
	}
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
// at once when Discord asks. A beat that was not acknowledged by the next
// one means the connection is dead: it is closed, ending the read loop.
func (g *gateway) heartbeat(ctx context.Context, conn *websocket.Conn, interval time.Duration, acked *atomic.Bool, now <-chan struct{}) {
	timer := time.NewTimer(time.Duration(rand.Int64N(int64(interval))))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-now:
		case <-timer.C:
			if !acked.Load() {
				conn.Close(websocket.StatusCode(4000), "heartbeat not acknowledged")
				return
			}
			timer.Reset(interval)
		}
		acked.Store(false)
		var seq any
		if s := g.seq.Load(); s > 0 {
			seq = s
		}
		if err := wsjson.Write(ctx, conn, map[string]any{"op": opHeartbeat, "d": seq}); err != nil {
			return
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
		g.sessionID, g.resumeURL = "", ""
	}
	return err
}

// dispatch handles one Gateway event. Events of one channel are handled in
// the order Discord sent them, in the background, so that the connection
// keeps reading.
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
		if m.Author.Bot {
			return
		}
		g.queues.run(ctx, host, m.ChannelID, func(ctx context.Context) { a.handleMessage(ctx, host, &m) })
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
		g.queues.run(ctx, host, r.ChannelID, func(ctx context.Context) { a.handleReaction(ctx, host, &r, added) })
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
		a.handleComponent(ctx, host, in)
	case InteractionApplicationCommand:
		ev, reply, ok := a.commandEvent(ctx, host, in)
		if !ok {
			return nil
		}
		if err := a.callInteraction(ctx, "POST /interactions/{id}/{token}/callback", http.MethodPost, callback, deferredResponse(reply.flags), nil); err != nil {
			return err
		}
		host.ProcessSlashCommand(context.WithValue(ctx, commandKey{}, reply), ev)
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
// API.
func (a *Adapter) gatewayURL(ctx context.Context) (string, error) {
	if a.cfg.GatewayURL != "" {
		return a.cfg.GatewayURL, nil
	}
	var g struct {
		URL string `json:"url"`
	}
	if err := a.call(ctx, "GET /gateway/bot", http.MethodGet, "/gateway/bot", nil, &g); err != nil {
		return "", err
	}
	if g.URL == "" {
		return "", errors.New("discord: GET /gateway/bot returned no URL")
	}
	return g.URL, nil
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
	if queued, busy := q.pending[key]; busy {
		q.pending[key] = append(queued, task)
		q.mu.Unlock()
		return
	}
	q.pending[key] = nil
	q.mu.Unlock()
	host.Go(ctx, func(ctx context.Context) error {
		for {
			task(ctx)
			q.mu.Lock()
			queued := q.pending[key]
			if len(queued) == 0 {
				delete(q.pending, key)
				q.mu.Unlock()
				return nil
			}
			task, q.pending[key] = queued[0], queued[1:]
			q.mu.Unlock()
		}
	})
}
