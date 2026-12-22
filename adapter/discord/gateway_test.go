package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestGatewayGivesUpOnASilentHandshake(t *testing.T) {
	gw := newScriptedGateway(t, func(ctx context.Context, conn *websocket.Conn, n int) {
		if n == 1 {
			readUntilClosed(ctx, conn) // never says hello
			return
		}
		serveHello(ctx, conn, time.Minute)
		readUntilClosed(ctx, conn)
	})
	a := newGatewayAdapter(t, Config{GatewayURL: gw.url()})
	a.handshakeTimeout = 50 * time.Millisecond
	stop := runGateway(t, a)
	gw.waitFor(t, 2)
	stop()
}

func TestGatewayReplacesAConnectionThatIgnoresHeartbeats(t *testing.T) {
	gw := newScriptedGateway(t, func(ctx context.Context, conn *websocket.Conn, _ int) {
		serveHello(ctx, conn, 30*time.Millisecond)
		readUntilClosed(ctx, conn) // heartbeats are read and not acknowledged
	})
	stop := runGateway(t, newGatewayAdapter(t, Config{GatewayURL: gw.url()}))
	gw.waitFor(t, 2)
	stop()
}

func TestGatewayHeartbeatOnRequestStartsANewInterval(t *testing.T) {
	// The beat Discord asks for is sent shortly before the next is due and
	// acknowledged shortly after: the connection is not dead.
	const interval = 400 * time.Millisecond
	dropped := make(chan struct{})
	gw := newScriptedGateway(t, func(ctx context.Context, conn *websocket.Conn, n int) {
		if n > 1 {
			return
		}
		defer close(dropped)
		serveHello(ctx, conn, interval)
		for {
			var p payload
			if err := wsjson.Read(ctx, conn, &p); err != nil {
				return
			}
			if p.Op != opHeartbeat {
				continue
			}
			_ = wsjson.Write(ctx, conn, map[string]any{"op": opHeartbeatACK})
			time.Sleep(interval * 3 / 4)
			_ = wsjson.Write(ctx, conn, map[string]any{"op": opHeartbeat})
			if err := wsjson.Read(ctx, conn, &p); err != nil {
				return
			}
			time.Sleep(interval / 2)
			_ = wsjson.Write(ctx, conn, map[string]any{"op": opHeartbeatACK})
		}
	})
	stop := runGateway(t, newGatewayAdapter(t, Config{GatewayURL: gw.url()}))
	select {
	case <-dropped:
		t.Error("the adapter dropped a live connection")
	case <-time.After(4 * interval):
	}
	stop()
}

func TestGatewayClosesTheSessionWhenStopped(t *testing.T) {
	closed := make(chan websocket.StatusCode, 1)
	gw := newScriptedGateway(t, func(ctx context.Context, conn *websocket.Conn, _ int) {
		serveHello(ctx, conn, time.Minute)
		closed <- websocket.CloseStatus(readUntilClosed(ctx, conn))
	})
	stop := runGateway(t, newGatewayAdapter(t, Config{GatewayURL: gw.url()}))
	gw.waitFor(t, 1)
	time.Sleep(50 * time.Millisecond) // let it log in
	started := time.Now()
	stop()
	if d := time.Since(started); d > time.Second {
		t.Errorf("stopping took %v", d)
	}
	if code := <-closed; code != websocket.StatusNormalClosure {
		t.Errorf("closed with code %d, want 1000", code)
	}
}

func TestGatewayResumesElsewhereWhenTheResumeHostIsGone(t *testing.T) {
	logins := make(chan payload, 4)
	gw := newScriptedGateway(t, func(ctx context.Context, conn *websocket.Conn, n int) {
		_ = wsjson.Write(ctx, conn, map[string]any{"op": opHello, "d": map[string]any{"heartbeat_interval": 60000}})
		var login payload
		if err := wsjson.Read(ctx, conn, &login); err != nil {
			return
		}
		logins <- login
		if n == 1 {
			_ = wsjson.Write(ctx, conn, map[string]any{"op": opDispatch, "t": "READY", "s": 1, "d": map[string]any{
				"session_id": "sess-1", "resume_gateway_url": "ws://127.0.0.1:1",
			}})
			_ = wsjson.Write(ctx, conn, map[string]any{"op": opReconnect})
		}
		readUntilClosed(ctx, conn)
	})
	stop := runGateway(t, newGatewayAdapter(t, Config{GatewayURL: gw.url()}))
	gw.waitFor(t, 2)
	if first, second := <-logins, <-logins; first.Op != opIdentify || second.Op != opResume {
		t.Errorf("logins %d then %d, want an identify and a resume", first.Op, second.Op)
	}
	stop()
}

func TestGatewayURLRefusals(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		check  func(error) bool
	}{
		{"bad token", http.StatusUnauthorized, `{"message":"401: Unauthorized","code":0}`,
			func(err error) bool { return errors.Is(err, ErrGatewayClosed) }},
		{"no session starts left", http.StatusOK, `{"url":"wss://gateway.discord.gg","session_start_limit":{"total":1000,"remaining":0,"reset_after":90000}}`,
			func(err error) bool {
				var rl *chat.RateLimitError
				return errors.As(err, &rl) && rl.RetryAfter == 90*time.Second
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer api.Close()
			g := &gateway{a: newGatewayAdapter(t, Config{APIURL: api.URL})}
			if _, err := g.gatewayURL(t.Context()); !tt.check(err) {
				t.Errorf("error %v", err)
			}
		})
	}
}

func TestSerialQueuesSurviveAPanic(t *testing.T) {
	var q serialQueues
	host := recoveringHost{done: make(chan struct{}, 8)}
	ran := make(chan string, 2)
	release := make(chan struct{})
	q.run(t.Context(), host, "c", func(context.Context) { <-release; panic("handler bug") })
	q.run(t.Context(), host, "c", func(context.Context) { ran <- "queued" })
	close(release)
	expect := func(want string) {
		t.Helper()
		select {
		case got := <-ran:
			if got != want {
				t.Errorf("ran %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%q never ran", want)
		}
	}
	expect("queued")
	q.run(t.Context(), host, "c", func(context.Context) { ran <- "later" })
	expect("later")
}

// newGatewayAdapter returns an adapter in a Chat of its own.
func newGatewayAdapter(t *testing.T, cfg Config) *Adapter {
	t.Helper()
	cfg.BotToken, cfg.ApplicationID = "bot-token", testAppID
	cfg.VerifyRequest = func(*http.Request, []byte) error { return nil }
	a := New(cfg)
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "Bot", Adapters: []chat.Adapter{a}, State: memory.New(), Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return a
}

// runGateway runs the Gateway until stop is called, which waits for it.
func runGateway(t *testing.T, a *Adapter) (stop func()) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.RunGateway(ctx) }()
	return func() {
		t.Helper()
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("RunGateway returned %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("RunGateway did not stop")
		}
	}
}

// scriptedGateway is a Gateway whose connections a test scripts.
type scriptedGateway struct {
	srv *httptest.Server

	mu sync.Mutex
	n  int
}

// newScriptedGateway runs script for each connection, numbered from one.
func newScriptedGateway(t *testing.T, script func(ctx context.Context, conn *websocket.Conn, n int)) *scriptedGateway {
	g := &scriptedGateway{}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		g.mu.Lock()
		g.n++
		n := g.n
		g.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		script(ctx, conn, n)
	}))
	t.Cleanup(g.srv.CloseClientConnections)
	return g
}

func (g *scriptedGateway) url() string { return "ws" + strings.TrimPrefix(g.srv.URL, "http") }

func (g *scriptedGateway) connections() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.n
}

// waitFor waits for the nth connection.
func (g *scriptedGateway) waitFor(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(9 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if g.connections() >= n {
			return
		}
	}
	t.Fatalf("%d connections, want %d", g.connections(), n)
}

func serveHello(ctx context.Context, conn *websocket.Conn, heartbeat time.Duration) {
	d := json.RawMessage(fmt.Sprintf(`{"heartbeat_interval":%d}`, heartbeat.Milliseconds()))
	_ = wsjson.Write(ctx, conn, payload{Op: opHello, D: d})
}

func readUntilClosed(ctx context.Context, conn *websocket.Conn) error {
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			return err
		}
	}
}

// recoveringHost is a Host whose Go recovers a task's panic.
type recoveringHost struct {
	chat.Host
	done chan struct{}
}

func (h recoveringHost) Go(ctx context.Context, task func(context.Context) error) {
	go func() {
		defer func() { _ = recover(); h.done <- struct{}{} }()
		_ = task(ctx)
	}()
}
