// Package pg is a chat.StateStore kept in PostgreSQL.
//
// It shares state between every instance of a bot. It uses the TypeScript
// SDK's PostgresStateAdapter tables (see Schema), so Go and TypeScript bots
// can share one database with the same key prefix.
//
// The store talks to the database through database/sql and works with any
// PostgreSQL driver, such as github.com/jackc/pgx/v5/stdlib. Create the tables
// with CreateSchema, or run Schema from your own migrations. Expired rows are
// ignored by every read; call Cleanup from a scheduled job to delete them.
package pg

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/pause"
)

// DefaultPrefix is the key prefix used when Options.Prefix is empty. It is
// the TypeScript SDK's default.
const DefaultPrefix = "chat-sdk"

// Schema creates the store's tables and indexes. It is idempotent. Table
// names are unqualified and resolve against the connection's search_path.
const Schema = `CREATE TABLE IF NOT EXISTS chat_state_subscriptions (
  key_prefix text NOT NULL,
  thread_id text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (key_prefix, thread_id)
);
CREATE TABLE IF NOT EXISTS chat_state_locks (
  key_prefix text NOT NULL,
  thread_id text NOT NULL,
  token text NOT NULL,
  expires_at timestamptz NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (key_prefix, thread_id)
);
CREATE TABLE IF NOT EXISTS chat_state_cache (
  key_prefix text NOT NULL,
  cache_key text NOT NULL,
  value text NOT NULL,
  expires_at timestamptz,
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (key_prefix, cache_key)
);
CREATE INDEX IF NOT EXISTS chat_state_locks_expires_idx ON chat_state_locks (expires_at);
CREATE INDEX IF NOT EXISTS chat_state_cache_expires_idx ON chat_state_cache (expires_at);
CREATE TABLE IF NOT EXISTS chat_state_lists (
  key_prefix text NOT NULL,
  list_key text NOT NULL,
  seq bigserial NOT NULL,
  value text NOT NULL,
  expires_at timestamptz,
  PRIMARY KEY (key_prefix, list_key, seq)
);
CREATE INDEX IF NOT EXISTS chat_state_lists_expires_idx ON chat_state_lists (expires_at);
CREATE TABLE IF NOT EXISTS chat_state_queues (
  key_prefix text NOT NULL,
  thread_id text NOT NULL,
  seq bigserial NOT NULL,
  value text NOT NULL,
  expires_at timestamptz NOT NULL,
  PRIMARY KEY (key_prefix, thread_id, seq)
);
CREATE INDEX IF NOT EXISTS chat_state_queues_expires_idx ON chat_state_queues (expires_at);
`

// Options configure a Store.
type Options struct {
	// Prefix separates this bot's rows from other bots' in the same tables.
	// Empty means DefaultPrefix.
	Prefix string
}

// Store is a chat.StateStore backed by a PostgreSQL database. Create one
// with New.
type Store struct {
	db     *sql.DB
	prefix string
}

var (
	_ chat.StateStore    = (*Store)(nil)
	_ chat.QueueRestorer = (*Store)(nil)
)

// New returns a Store that uses db. The caller keeps ownership of db and
// closes it when done.
func New(db *sql.DB, opts Options) *Store {
	prefix := opts.Prefix
	if prefix == "" {
		prefix = DefaultPrefix
	}
	return &Store{db: db, prefix: prefix}
}

// CreateSchema runs Schema. Instances that start together may all call it.
func (s *Store) CreateSchema(ctx context.Context) error {
	// CREATE TABLE IF NOT EXISTS fails when another session is creating the
	// same table, so one instance goes at a time.
	return s.inTx(ctx, "chat_state_schema", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, Schema)
		return err
	})
}

// Subscribe implements chat.StateStore.
func (s *Store) Subscribe(ctx context.Context, threadID string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chat_state_subscriptions (key_prefix, thread_id)
		VALUES ($1, $2)
		ON CONFLICT DO NOTHING`, s.prefix, threadID)
	return err
}

// Unsubscribe implements chat.StateStore.
func (s *Store) Unsubscribe(ctx context.Context, threadID string) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM chat_state_subscriptions
		WHERE key_prefix = $1 AND thread_id = $2`, s.prefix, threadID)
	return err
}

// IsSubscribed implements chat.StateStore.
func (s *Store) IsSubscribed(ctx context.Context, threadID string) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
		  SELECT 1 FROM chat_state_subscriptions
		  WHERE key_prefix = $1 AND thread_id = $2
		)`, s.prefix, threadID).Scan(&ok)
	return ok, err
}

// AcquireLock implements chat.StateStore. It takes over a lock whose holder
// let it expire.
func (s *Store) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	token := "pg_" + rand.Text()
	// Start the local deadline before the round trip, so it never runs past
	// the one the database keeps.
	expires := time.Now().Add(ttl)
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO chat_state_locks (key_prefix, thread_id, token, expires_at)
		VALUES ($1, $2, $3, now() + $4::double precision * interval '1 millisecond')
		ON CONFLICT (key_prefix, thread_id) DO UPDATE
		  SET token = EXCLUDED.token,
		      expires_at = EXCLUDED.expires_at,
		      updated_at = now()
		  WHERE chat_state_locks.expires_at <= now()
		RETURNING token`, s.prefix, id, token, lockMillis(ttl)).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &chat.Lock{ID: id, Token: token, ExpiresAt: expires}, nil
}

// ExtendLock implements chat.StateStore.
func (s *Store) ExtendLock(ctx context.Context, lock *chat.Lock, ttl time.Duration) (bool, error) {
	expires := time.Now().Add(ttl)
	res, err := s.db.ExecContext(ctx, `
		UPDATE chat_state_locks
		SET expires_at = now() + $4::double precision * interval '1 millisecond',
		    updated_at = now()
		WHERE key_prefix = $1 AND thread_id = $2 AND token = $3
		  AND expires_at > now()`, s.prefix, lock.ID, lock.Token, lockMillis(ttl))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	lock.ExpiresAt = expires
	return true, nil
}

// ReleaseLock implements chat.StateStore.
func (s *Store) ReleaseLock(ctx context.Context, lock *chat.Lock) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM chat_state_locks
		WHERE key_prefix = $1 AND thread_id = $2 AND token = $3`, s.prefix, lock.ID, lock.Token)
	return err
}

// ForceReleaseLock implements chat.StateStore.
func (s *Store) ForceReleaseLock(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM chat_state_locks
		WHERE key_prefix = $1 AND thread_id = $2`, s.prefix, id)
	return err
}

// Get implements chat.StateStore.
func (s *Store) Get(ctx context.Context, key string) (json.RawMessage, error) {
	var v []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT value FROM chat_state_cache
		WHERE key_prefix = $1 AND cache_key = $2
		  AND (expires_at IS NULL OR expires_at > now())`, s.prefix, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return asJSON(v), nil
}

// Set implements chat.StateStore.
func (s *Store) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chat_state_cache (key_prefix, cache_key, value, expires_at)
		VALUES ($1, $2, $3, `+expiry4+`)
		ON CONFLICT (key_prefix, cache_key) DO UPDATE
		  SET value = EXCLUDED.value,
		      expires_at = EXCLUDED.expires_at,
		      updated_at = now()`, s.prefix, key, string(value), millis(ttl))
	return err
}

// SetIfNotExists implements chat.StateStore. An expired value counts as
// absent.
func (s *Store) SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO chat_state_cache (key_prefix, cache_key, value, expires_at)
		VALUES ($1, $2, $3, `+expiry4+`)
		ON CONFLICT (key_prefix, cache_key) DO UPDATE
		  SET value = EXCLUDED.value,
		      expires_at = EXCLUDED.expires_at,
		      updated_at = now()
		  WHERE chat_state_cache.expires_at IS NOT NULL
		    AND chat_state_cache.expires_at <= now()`, s.prefix, key, string(value), millis(ttl))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetMax implements chat.StateStore. It returns an error for NaN and
// infinities, which JSON cannot hold.
func (s *Store) SetMax(ctx context.Context, key string, value float64, ttl time.Duration) error {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("pg: SetMax of %v: value must be finite", value)
	}
	// A current value that is not a number, or has expired, is replaced.
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chat_state_cache (key_prefix, cache_key, value, expires_at)
		VALUES ($1, $2, $3, `+expiry4+`)
		ON CONFLICT (key_prefix, cache_key) DO UPDATE
		  SET value = EXCLUDED.value,
		      expires_at = EXCLUDED.expires_at,
		      updated_at = now()
		  WHERE (chat_state_cache.expires_at IS NOT NULL
		         AND chat_state_cache.expires_at <= now())
		     OR CASE
		          WHEN chat_state_cache.value ~ '^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$'
		          THEN chat_state_cache.value::double precision < $5::double precision
		          ELSE true
		        END`,
		s.prefix, key, strconv.FormatFloat(value, 'f', -1, 64), millis(ttl), value)
	return err
}

// Delete implements chat.StateStore.
func (s *Store) Delete(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM chat_state_cache
		WHERE key_prefix = $1 AND cache_key = $2`, s.prefix, key)
	return err
}

// AppendToList implements chat.StateStore.
func (s *Store) AppendToList(ctx context.Context, key string, value json.RawMessage, maxLength int, ttl time.Duration) error {
	// Without the lock, two appends would each miss the other's entry when
	// trimming, and could deadlock renewing the same rows.
	return s.inTx(ctx, s.prefix+":list:"+key, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chat_state_lists (key_prefix, list_key, value, expires_at)
			VALUES ($1, $2, $3, `+expiry4+`)`, s.prefix, key, string(value), millis(ttl)); err != nil {
			return err
		}
		if maxLength > 0 {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM chat_state_lists
				WHERE key_prefix = $1 AND list_key = $2 AND seq IN (
				  SELECT seq FROM chat_state_lists
				  WHERE key_prefix = $1 AND list_key = $2
				  ORDER BY seq DESC
				  OFFSET $3
				)`, s.prefix, key, maxLength); err != nil {
				return err
			}
		}
		// Renew the entries List still returns. Expired ones stay expired:
		// Cleanup may already have deleted some of them.
		_, err := tx.ExecContext(ctx, `
			UPDATE chat_state_lists
			SET expires_at = now() + nullif($3::double precision, 0) * interval '1 millisecond'
			WHERE key_prefix = $1 AND list_key = $2
			  AND (expires_at IS NULL OR expires_at > now())`, s.prefix, key, millis(ttl))
		return err
	})
}

// List implements chat.StateStore.
func (s *Store) List(ctx context.Context, key string) ([]json.RawMessage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT value FROM chat_state_lists
		WHERE key_prefix = $1 AND list_key = $2
		  AND (expires_at IS NULL OR expires_at > now())
		ORDER BY seq`, s.prefix, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []json.RawMessage
	for rows.Next() {
		var v []byte
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		list = append(list, asJSON(v))
	}
	return list, rows.Err()
}

// Enqueue implements chat.StateStore. Entries that expired are dropped
// first, so they never count against maxSize.
func (s *Store) Enqueue(ctx context.Context, id string, entry chat.QueueEntry, maxSize int) (int, error) {
	data, err := json.Marshal(entry)
	if err != nil {
		return 0, err
	}
	var depth int
	err = s.inTx(ctx, s.prefix+":queue:"+id, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM chat_state_queues
			WHERE key_prefix = $1 AND thread_id = $2 AND expires_at <= now()`, s.prefix, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chat_state_queues (key_prefix, thread_id, value, expires_at)
			VALUES ($1, $2, $3, $4)`, s.prefix, id, string(data), entry.ExpiresAt); err != nil {
			return err
		}
		if maxSize > 0 {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM chat_state_queues
				WHERE key_prefix = $1 AND thread_id = $2 AND seq IN (
				  SELECT seq FROM chat_state_queues
				  WHERE key_prefix = $1 AND thread_id = $2
				  ORDER BY seq DESC
				  OFFSET $3
				)`, s.prefix, id, maxSize); err != nil {
				return err
			}
		}
		return tx.QueryRowContext(ctx, queueDepthQuery, s.prefix, id).Scan(&depth)
	})
	return depth, err
}

// RestoreQueue implements chat.QueueRestorer.
func (s *Store) RestoreQueue(ctx context.Context, id string, entries []chat.QueueEntry) error {
	return s.inTx(ctx, s.prefix+":queue:"+id, func(tx *sql.Tx) error {
		// The sequence that numbers new entries starts at 1, so zero and
		// below come before all of them.
		var first int64
		if err := tx.QueryRowContext(ctx, `
			SELECT least(min(seq), 1) FROM chat_state_queues
			WHERE key_prefix = $1 AND thread_id = $2`, s.prefix, id).Scan(&first); err != nil {
			return err
		}
		for i, e := range entries {
			data, err := json.Marshal(e)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO chat_state_queues (key_prefix, thread_id, seq, value, expires_at)
				VALUES ($1, $2, $3, $4, $5)`, s.prefix, id, first-int64(len(entries)-i), string(data), e.ExpiresAt); err != nil {
				return err
			}
		}
		return nil
	})
}

// Dequeue implements chat.StateStore.
func (s *Store) Dequeue(ctx context.Context, id string) (*chat.QueueEntry, error) {
	// FOR UPDATE makes a concurrent Dequeue that chose the same entry move
	// on to the next one, instead of finding its entry gone and reporting an
	// empty queue. Expired entries are left to Enqueue and Cleanup.
	//
	// The transaction puts the entry back when the connection breaks before
	// it has arrived. Shutdown cancels ctx, and may do so while PostgreSQL
	// commits: give the entry the time to arrive, as nobody else has it.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, stop := pause.Linger(ctx, time.Second)
	defer stop()
	var data []byte // stays nil unless only the commit is left to fail
	err := s.inTx(ctx, "", func(tx *sql.Tx) error {
		var value []byte
		err := tx.QueryRowContext(ctx, `
			DELETE FROM chat_state_queues
			WHERE key_prefix = $1 AND thread_id = $2
			  AND seq = (
			    SELECT seq FROM chat_state_queues
			    WHERE key_prefix = $1 AND thread_id = $2 AND expires_at > now()
			    ORDER BY seq
			    LIMIT 1
			    FOR UPDATE
			  )
			RETURNING value`, s.prefix, id).Scan(&value)
		if err == nil {
			err = ctx.Err() // with which Commit would not even try
		}
		if err != nil {
			return err
		}
		data = value
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil && (data == nil || !unanswered(err)) {
		return nil, err
	}
	// If the answer to the commit was lost, the entry is most likely out of the
	// queue. To handle it twice is better than not at all.
	var entry chat.QueueEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return nil, fmt.Errorf("pg: decoding queue entry for %s: %w", id, err)
	}
	return &entry, nil
}

// QueueDepth implements chat.StateStore.
func (s *Store) QueueDepth(ctx context.Context, id string) (int, error) {
	var depth int
	err := s.db.QueryRowContext(ctx, queueDepthQuery, s.prefix, id).Scan(&depth)
	return depth, err
}

// Cleanup deletes expired rows, at most limit from each table, for every key
// prefix, and returns how many it deleted. A backlog larger than limit takes
// several calls: call again until it returns 0. Prefer more calls to a larger
// limit, because each batch holds its row locks until it ends.
//
// A table whose delete waits more than 100ms for a lock is skipped for this
// call and counts as 0.
func (s *Store) Cleanup(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		return 0, fmt.Errorf("pg: Cleanup limit must be positive, got %d", limit)
	}
	deleted := 0
	for _, t := range expiringTables {
		var n int64
		err := s.inTx(ctx, "", func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '100ms'`); err != nil {
				return err
			}
			// The table and key names are constants. The outer expires_at
			// check skips a row renewed after the subquery chose it.
			res, err := tx.ExecContext(ctx, `
				DELETE FROM `+t.name+`
				WHERE (`+t.key+`) IN (
				  SELECT `+t.key+` FROM `+t.name+`
				  WHERE expires_at <= now()
				  LIMIT $1
				)
				  AND expires_at <= now()`, limit)
			if err != nil {
				return err
			}
			n, err = res.RowsAffected()
			return err
		})
		if isLockContention(err) {
			continue
		}
		if err != nil {
			return deleted, fmt.Errorf("pg: cleaning up %s: %w", t.name, err)
		}
		deleted += int(n)
	}
	return deleted, nil
}

// expiringTables are the tables whose rows carry expires_at, with their
// primary keys.
var expiringTables = [...]struct{ name, key string }{
	{"chat_state_locks", "key_prefix, thread_id"},
	{"chat_state_cache", "key_prefix, cache_key"},
	{"chat_state_lists", "key_prefix, list_key, seq"},
	{"chat_state_queues", "key_prefix, thread_id, seq"},
}

// expiry4 is the expires_at for a TTL in milliseconds passed as $4: NULL,
// meaning never, when the TTL is zero. It uses the database's clock, like
// every expiry check.
const expiry4 = `now() + nullif($4::double precision, 0) * interval '1 millisecond'`

const queueDepthQuery = `
	SELECT count(*) FROM chat_state_queues
	WHERE key_prefix = $1 AND thread_id = $2 AND expires_at > now()`

// inTx runs fn in a transaction, committing when it returns nil. Unless name
// is empty, transactions with the same name run one after the other.
func (s *Store) inTx(ctx context.Context, name string, fn func(*sql.Tx) error) error {
	// Each statement must see what the previous holder of the name
	// committed, so the database's default isolation level will not do.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // does nothing after Commit
	if name != "" {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, name); err != nil {
			return err
		}
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// millis returns ttl in whole milliseconds. Anything but zero stays at least
// one, so that a short or already past ttl is not taken for zero, which
// keeps a row until it is deleted.
func millis(ttl time.Duration) int64 {
	if ttl == 0 {
		return 0
	}
	return max(ttl.Milliseconds(), 1)
}

// lockMillis is millis for a lock, which always expires.
func lockMillis(ttl time.Duration) int64 { return max(millis(ttl), 1) }

// unanswered reports whether err, of a commit, leaves open what became of it.
// PostgreSQL's own errors do not.
func unanswered(err error) bool {
	_, answered := errors.AsType[interface {
		error
		SQLState() string
	}](err)
	return !answered
}

// isLockContention reports whether err is PostgreSQL's lock_not_available
// or deadlock_detected, whichever driver returned it.
func isLockContention(err error) bool {
	var e interface{ SQLState() string }
	return errors.As(err, &e) && (e.SQLState() == "55P03" || e.SQLState() == "40P01")
}

// asJSON returns v, or v as a JSON string when it is not JSON. The
// TypeScript SDK reads values the same way.
func asJSON(v []byte) json.RawMessage {
	if json.Valid(v) {
		return v
	}
	s, _ := json.Marshal(string(v)) // a string always encodes
	return s
}
