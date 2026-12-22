package pg_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/state/pg"
	"github.com/autonomousminds/chat-go/state/statetest"
)

// The tests use the PostgreSQL at DATABASE_URL and are skipped when it is
// unset. Each store gets its own key prefix.

func TestStore(t *testing.T) {
	db := open(t)
	statetest.Run(t, func(*testing.T) chat.StateStore { return newStore(t, db) })
}

func TestCleanupDeletesExpiredRows(t *testing.T) {
	ctx := context.Background()
	db := open(t)
	s := newStore(t, db)
	for _, key := range []string{"a", "b", "c"} {
		if err := s.Set(ctx, key, json.RawMessage(`1`), time.Millisecond); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Set(ctx, "kept", json.RawMessage(`1`), 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	total := 0
	for {
		n, err := s.Cleanup(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		total += n
	}
	// Other tests share the tables, so more rows may have expired.
	if total < 3 {
		t.Errorf("Cleanup deleted %d rows, want at least 3", total)
	}
	if v, err := s.Get(ctx, "kept"); err != nil || v == nil {
		t.Errorf("Get(kept) = %s, %v after Cleanup", v, err)
	}
}

func TestCreateSchemaFromManyInstances(t *testing.T) {
	ctx := context.Background()
	db := open(t)
	schema := "chat_go_test_" + strings.ToLower(rand.Text())
	if _, err := db.ExecContext(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), `DROP SCHEMA `+schema+` CASCADE`); err != nil {
			t.Error(err)
		}
	})
	cfg, err := pgx.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["search_path"] = schema
	fresh := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { fresh.Close() })
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := pg.New(fresh, pg.Options{}).CreateSchema(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestGetReadsNonJSONAsString(t *testing.T) {
	ctx := context.Background()
	db := open(t)
	s := newStore(t, db)
	if err := s.Set(ctx, "k", json.RawMessage(`not json`), 0); err != nil {
		t.Fatal(err)
	}
	v, err := s.Get(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	if string(v) != `"not json"` {
		t.Errorf("Get = %s, want a JSON string", v)
	}
}

// The connection breaks after PostgreSQL has done what it was asked and before
// the answer arrives, at each step of taking a message out of the queue. The
// message is not lost.
func TestDequeueWhenTheAnswerIsLost(t *testing.T) {
	ctx := t.Context()
	open(t) // creates the tables
	cfg, err := pgx.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	var cut atomic.Int32
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		return &cutConn{Conn: conn, cut: &cut}, err
	}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	for lose := range int32(6) {
		store := newStore(t, db)
		now := time.Now()
		for _, id := range []string{"0", "1", "2"} {
			if _, err := store.Enqueue(ctx, "q", chat.QueueEntry{Message: &chat.Message{ID: id}, EnqueuedAt: now, ExpiresAt: now.Add(time.Minute)}, 10); err != nil {
				t.Fatal(err)
			}
		}
		// The first makes the driver prepare the statement.
		if e, err := store.Dequeue(ctx, "q"); err != nil || e == nil {
			t.Fatalf("Dequeue = %v, %v; want an entry", e, err)
		}
		cut.Store(lose)
		var got []string
		for failed := 0; ; {
			e, err := store.Dequeue(ctx, "q")
			if err != nil && failed < 2 {
				failed++
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if e == nil {
				break
			}
			got = append(got, e.Message.ID)
		}
		if !slices.Equal(got, []string{"1", "2"}) {
			t.Errorf("with answer %d lost: dequeued %q, want 1 and 2", lose, got)
		}
		cut.Store(0)
	}
}

// Shutdown cancels the context while PostgreSQL answers, at each step of taking
// a message out of the queue. The caller gets the message, or it stays there.
func TestDequeueWhenCancelled(t *testing.T) {
	open(t) // creates the tables
	cfg, err := pgx.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	var cut atomic.Int32
	var cancel context.CancelFunc
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		return &cutConn{Conn: conn, cut: &cut, onCut: func() {
			cancel()
			time.Sleep(50 * time.Millisecond) // for the driver to notice
		}}, err
	}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	for step := range int32(5) {
		store := newStore(t, db)
		now := time.Now()
		for _, id := range []string{"0", "1"} {
			if _, err := store.Enqueue(t.Context(), "q", chat.QueueEntry{Message: &chat.Message{ID: id}, EnqueuedAt: now, ExpiresAt: now.Add(time.Minute)}, 10); err != nil {
				t.Fatal(err)
			}
		}
		// The first makes the driver prepare the statement.
		if e, err := store.Dequeue(t.Context(), "q"); err != nil || e == nil {
			t.Fatalf("Dequeue = %v, %v; want an entry", e, err)
		}
		var ctx context.Context
		ctx, cancel = context.WithCancel(t.Context())
		cut.Store(step)
		e, err := store.Dequeue(ctx, "q")
		cut.Store(0)
		cancel()
		left, derr := store.QueueDepth(t.Context(), "q")
		if derr != nil {
			t.Fatal(derr)
		}
		if (e != nil) == (left == 1) {
			t.Errorf("cancelled at answer %d: Dequeue = %v, %v with %d messages left", step, e, err, left)
		}
	}
}

// The connection breaks when the message has arrived but PostgreSQL has not been
// asked to commit, so the message stays in the queue. The caller must not get it
// too, or it is handled twice.
func TestDequeueWhenNotCommitted(t *testing.T) {
	open(t) // creates the tables
	cfg, err := pgx.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	var cut atomic.Bool
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		return &rowConn{Conn: conn, cut: &cut}, err
	}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	store := newStore(t, db)
	now := time.Now()
	if _, err := store.Enqueue(t.Context(), "q", chat.QueueEntry{Message: &chat.Message{ID: "1"}, EnqueuedAt: now, ExpiresAt: now.Add(time.Minute)}, 10); err != nil {
		t.Fatal(err)
	}
	cut.Store(true)
	e, err := store.Dequeue(t.Context(), "q")
	if cut.Load() {
		t.Fatal("the connection did not break")
	}
	if e != nil || err == nil {
		t.Errorf("Dequeue = %v, %v; want an error", e, err)
	}
	if n, err := store.QueueDepth(t.Context(), "q"); err != nil || n != 1 {
		t.Errorf("QueueDepth = %d, %v; want 1", n, err)
	}
}

// rowConn is a connection that breaks, once cut is set, after the row that a
// DELETE returns and before the rest of the answer.
type rowConn struct {
	net.Conn
	cut    *atomic.Bool
	broken bool
}

func (c *rowConn) Read(b []byte) (int, error) {
	if c.broken {
		c.Close()
		return 0, io.EOF
	}
	n, err := c.Conn.Read(b)
	if end := bytes.Index(b[:n], []byte("C\x00\x00\x00\rDELETE 1")); end > 0 && c.cut.CompareAndSwap(true, false) {
		c.broken = true
		return end, nil
	}
	return n, err
}

// cutConn is a connection that counts cut down with each answer, and loses the
// one that brings it to zero and ends. If onCut is set it calls that instead.
type cutConn struct {
	net.Conn
	cut     *atomic.Int32
	onCut   func()
	expired atomic.Bool // the deadline
}

func (c *cutConn) SetDeadline(t time.Time) error {
	c.expired.Store(!t.IsZero() && t.Before(time.Now()))
	return c.Conn.SetDeadline(t)
}

func (c *cutConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && c.cut.Load() > 0 && c.cut.Add(-1) == 0 {
		if c.onCut != nil {
			c.onCut()
			if c.expired.Load() { // the driver gave up before the answer came
				return 0, os.ErrDeadlineExceeded
			}
			return n, err
		}
		c.Close()
		return 0, io.EOF
	}
	return n, err
}

func BenchmarkStore(b *testing.B) {
	db := open(b)
	statetest.Benchmark(b, func(b *testing.B) chat.StateStore { return newStore(b, db) })
}

func open(t testing.TB) *sql.DB {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL is not set")
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := pg.New(db, pg.Options{}).CreateSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db
}

func newStore(t testing.TB, db *sql.DB) *pg.Store {
	t.Helper()
	return pg.New(db, pg.Options{Prefix: "chat-go-test-" + rand.Text()})
}
