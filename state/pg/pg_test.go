package pg_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"sync"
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
