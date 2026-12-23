// Package redis is a chat.StateStore kept in Redis.
//
// It shares state between every instance of a bot, and lays its keys out
// like the TypeScript SDK's RedisStateAdapter, so Go and TypeScript bots can
// use one Redis with the same key prefix:
//
//	{prefix}:subscriptions   set of subscribed thread IDs
//	{prefix}:lock:{id}       handler lock, holding the holder's token
//	{prefix}:cache:{key}     JSON value
//	{prefix}:list:{key}      list of JSON values
//	{prefix}:queue:{id}      list of queued messages
//
// Locks, conditional writes, lists and queues run as Lua scripts, so each is
// atomic. A connection can break after Redis has run a script and before the
// answer arrives, and the client then runs it again. So that nothing is done
// twice, the store keeps notes of its last calls, which the TypeScript SDK
// does not know:
//
//	{prefix}:{note}:{{key}}:{store}   token of the store's last call on key
//	{prefix}:{note}:{{key}}:{call}    there is one for each call made lately
//	{prefix}:enqueued:{{key}}:{hash}  there is one for each entry queued lately
//
// The braces are part of the name. They put a note in the hash slot of its
// key, so the store also works with Redis Cluster.
//
// go-redis ends a call that hangs after its ReadTimeout, three seconds unless
// set. If you make that longer or turn it off, set ContextTimeoutEnabled too:
// otherwise the client ignores the time limit that a Chat gives each call.
package redis

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/pause"
)

// DefaultPrefix is the key prefix used when Options.Prefix is empty. It is
// the TypeScript SDK's default.
const DefaultPrefix = "chat-sdk"

// Options configure a Store.
type Options struct {
	// Prefix starts every key the store writes. Empty means DefaultPrefix.
	Prefix string
}

// Store is a chat.StateStore backed by a Redis client. Create one with New.
type Store struct {
	client redis.UniversalClient
	prefix string
	id     string // tells its notes from those of other stores

	mu sync.Mutex
	// unanswered holds, by queue ID, the token of a Dequeue that failed. Redis
	// may have taken an entry out for it.
	unanswered map[string]string
}

var (
	_ chat.StateStore    = (*Store)(nil)
	_ chat.QueueRestorer = (*Store)(nil)
)

// New returns a Store that uses client, which may be a *redis.Client,
// *redis.ClusterClient or *redis.Ring. The caller keeps ownership of client
// and closes it when done.
func New(client redis.UniversalClient, opts Options) *Store {
	prefix := opts.Prefix
	if prefix == "" {
		prefix = DefaultPrefix
	}
	return &Store{client: client, prefix: prefix, id: rand.Text()}
}

// Subscribe implements chat.StateStore.
func (s *Store) Subscribe(ctx context.Context, threadID string) error {
	return s.client.SAdd(ctx, s.subscriptionsKey(), threadID).Err()
}

// Unsubscribe implements chat.StateStore.
func (s *Store) Unsubscribe(ctx context.Context, threadID string) error {
	return s.client.SRem(ctx, s.subscriptionsKey(), threadID).Err()
}

// IsSubscribed implements chat.StateStore.
func (s *Store) IsSubscribed(ctx context.Context, threadID string) (bool, error) {
	return s.client.SIsMember(ctx, s.subscriptionsKey(), threadID).Result()
}

// AcquireLock implements chat.StateStore.
func (s *Store) AcquireLock(ctx context.Context, id string, ttl time.Duration) (*chat.Lock, error) {
	token := "redis_" + rand.Text()
	// Start the local deadline before the round trip, so it never runs past
	// the one Redis keeps.
	expires := time.Now().Add(ttl)
	n, err := acquireScript.Run(ctx, s.client, []string{s.key("lock", id)}, token, lockExpiry(ttl).Milliseconds()).Int()
	if err != nil || n == 0 {
		return nil, err
	}
	return &chat.Lock{ID: id, Token: token, ExpiresAt: expires}, nil
}

// ExtendLock implements chat.StateStore.
func (s *Store) ExtendLock(ctx context.Context, lock *chat.Lock, ttl time.Duration) (bool, error) {
	expires := time.Now().Add(ttl)
	n, err := extendScript.Run(ctx, s.client, []string{s.key("lock", lock.ID)}, lock.Token, lockExpiry(ttl).Milliseconds()).Int()
	if err != nil || n == 0 {
		return false, err
	}
	lock.ExpiresAt = expires
	return true, nil
}

// ReleaseLock implements chat.StateStore.
func (s *Store) ReleaseLock(ctx context.Context, lock *chat.Lock) error {
	return releaseScript.Run(ctx, s.client, []string{s.key("lock", lock.ID)}, lock.Token).Err()
}

// ForceReleaseLock implements chat.StateStore.
func (s *Store) ForceReleaseLock(ctx context.Context, id string) error {
	return s.client.Del(ctx, s.key("lock", id)).Err()
}

// Get implements chat.StateStore.
func (s *Store) Get(ctx context.Context, key string) (json.RawMessage, error) {
	v, err := s.client.Get(ctx, s.key("cache", key)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return asJSON(v), nil
}

// Set implements chat.StateStore.
func (s *Store) Set(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) error {
	return s.client.Set(ctx, s.key("cache", key), []byte(value), expiry(ttl)).Err()
}

// SetIfNotExists implements chat.StateStore.
func (s *Store) SetIfNotExists(ctx context.Context, key string, value json.RawMessage, ttl time.Duration) (bool, error) {
	k := s.key("cache", key)
	return setIfNotExistsScript.Run(ctx, s.client, s.withNote(k, "set", s.id), rand.Text(), []byte(value), expiry(ttl).Milliseconds()).Bool()
}

// SetMax implements chat.StateStore. It returns an error for NaN and
// infinities, which JSON cannot hold.
func (s *Store) SetMax(ctx context.Context, key string, value float64, ttl time.Duration) error {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("redis: SetMax of %v: value must be finite", value)
	}
	v := strconv.FormatFloat(value, 'f', -1, 64)
	return setMaxScript.Run(ctx, s.client, []string{s.key("cache", key)}, v, expiry(ttl).Milliseconds()).Err()
}

// Delete implements chat.StateStore.
func (s *Store) Delete(ctx context.Context, key string) error {
	return s.client.Del(ctx, s.key("cache", key)).Err()
}

// AppendToList implements chat.StateStore.
func (s *Store) AppendToList(ctx context.Context, key string, value json.RawMessage, maxLength int, ttl time.Duration) error {
	return appendScript.Run(ctx, s.client, s.withNote(s.listKey(key), "appended", rand.Text()), []byte(value), maxLength, expiry(ttl).Milliseconds()).Err()
}

// List implements chat.StateStore.
func (s *Store) List(ctx context.Context, key string) ([]json.RawMessage, error) {
	values, err := s.client.LRange(ctx, s.listKey(key), 0, -1).Result()
	if err != nil {
		return nil, err
	}
	list := make([]json.RawMessage, len(values))
	for i, v := range values {
		list[i] = asJSON([]byte(v))
	}
	return list, nil
}

// Enqueue implements chat.StateStore. The queue expires when its newest
// entry does, and lives at least a minute. An entry that was queued before, and
// has not expired, is not queued again.
func (s *Store) Enqueue(ctx context.Context, id string, entry chat.QueueEntry, maxSize int) (int, error) {
	data, err := json.Marshal(entry)
	if err != nil {
		return 0, err
	}
	ttl := max(time.Until(entry.ExpiresAt), time.Minute)
	hash := sha256.Sum256(data)
	return enqueueScript.Run(ctx, s.client, s.withNote(s.key("queue", id), "enqueued", hex.EncodeToString(hash[:16])), data, maxSize, ttl.Milliseconds()).Int()
}

// RestoreQueue implements chat.QueueRestorer. The queue lives at least as long
// as the entries.
func (s *Store) RestoreQueue(ctx context.Context, id string, entries []chat.QueueEntry) error {
	if len(entries) == 0 {
		return nil
	}
	ttl := time.Minute
	args := []any{nil} // the ttl
	for _, e := range slices.Backward(entries) {
		data, err := json.Marshal(e)
		if err != nil {
			return err
		}
		ttl = max(ttl, time.Until(e.ExpiresAt))
		args = append(args, data)
	}
	args[0] = ttl.Milliseconds()
	return restoreScript.Run(ctx, s.client, s.withNote(s.key("queue", id), "restored", rand.Text()), args...).Err()
}

// Dequeue implements chat.StateStore. When it fails, an entry that Redis took
// out of the queue is not lost: the store's next Dequeue of that queue returns
// it, and QueueDepth counts it until then.
func (s *Store) Dequeue(ctx context.Context, id string) (*chat.QueueEntry, error) {
	// Shutdown cancels ctx, after which there may be no next Dequeue. Give the
	// client the time to ask again for an answer that was lost.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, stop := pause.Linger(ctx, time.Second)
	defer stop()
	token := s.takeUnanswered(id)
	if token == "" {
		token = rand.Text()
	}
	data, err := dequeueScript.Run(ctx, s.client, s.withNote(s.key("queue", id), "dequeued", s.id), token).Text()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		s.keepUnanswered(id, token)
		return nil, err
	}
	var entry chat.QueueEntry
	if err := json.Unmarshal([]byte(data), &entry); err != nil {
		return nil, fmt.Errorf("redis: decoding queue entry for %s: %w", id, err)
	}
	return &entry, nil
}

// QueueDepth implements chat.StateStore.
func (s *Store) QueueDepth(ctx context.Context, id string) (int, error) {
	k := s.key("queue", id)
	s.mu.Lock()
	token := s.unanswered[id]
	s.mu.Unlock()
	if token != "" {
		return depthScript.Run(ctx, s.client, s.withNote(k, "dequeued", s.id), token).Int()
	}
	n, err := s.client.LLen(ctx, k).Result()
	return int(n), err
}

// takeUnanswered returns the token of the Dequeue of id that failed, and
// forgets it, or "" if there is none.
func (s *Store) takeUnanswered(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := s.unanswered[id]
	delete(s.unanswered, id)
	return token
}

func (s *Store) keepUnanswered(id, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unanswered == nil {
		s.unanswered = make(map[string]string)
	}
	s.unanswered[id] = token
}

// withNote returns the keys of a script that changes key: key and the one of a
// note about it. The note is left out when no name puts it in the
// hash slot of key, which takes a stray brace in key.
func (s *Store) withNote(key, kind, name string) []string {
	for _, k := range []string{"{" + key + "}", key} {
		note := s.prefix + ":" + kind + ":" + k + ":" + name
		if hashTag(note) == hashTag(key) {
			return []string{key, note}
		}
	}
	return []string{key}
}

// hashTag returns the part of key that decides its slot in Redis Cluster.
func hashTag(key string) string {
	if _, after, ok := strings.Cut(key, "{"); ok {
		if tag, _, ok := strings.Cut(after, "}"); ok && tag != "" {
			return tag
		}
	}
	return key
}

func (s *Store) key(kind, id string) string { return s.prefix + ":" + kind + ":" + id }

func (s *Store) listKey(key string) string { return s.prefix + ":list:" + key }

func (s *Store) subscriptionsKey() string { return s.prefix + ":subscriptions" }

// expiry returns ttl in the whole milliseconds Redis counts in. Anything but
// zero stays at least one, so that a short or already past ttl is not taken
// for zero, which keeps a key until it is deleted.
func expiry(ttl time.Duration) time.Duration {
	if ttl == 0 {
		return 0
	}
	return max(ttl.Truncate(time.Millisecond), time.Millisecond)
}

// lockExpiry is expiry for a lock, which always expires.
func lockExpiry(ttl time.Duration) time.Duration { return max(expiry(ttl), time.Millisecond) }

// Most scripts are the TypeScript SDK's, so both SDKs agree on what a lock or
// a trimmed list is. Unlike there, appending without a TTL clears the list's
// expiry, and scripts that would do harm when they run twice leave a note in
// KEYS[2], if there is one. It lasts for longer than the client tries.
var (
	releaseScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
  return redis.call("del", KEYS[1])
end
return 0`)

	// acquireScript has no counterpart in the TypeScript SDK. The client runs
	// it again when the answer is lost, and then finds its own token.
	acquireScript = redis.NewScript(`
if redis.call("set", KEYS[1], ARGV[1], "NX", "PX", ARGV[2]) then
  return 1
end
if redis.call("get", KEYS[1]) == ARGV[1] then
  return 1
end
return 0`)

	extendScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
  return redis.call("pexpire", KEYS[1], ARGV[2])
end
return 0`)

	setMaxScript = redis.NewScript(`
local current = redis.call("get", KEYS[1])
local next_val = tonumber(ARGV[1])
if current ~= false then
  local cur_val = tonumber(current)
  if cur_val ~= nil and cur_val >= next_val then
    return 0
  end
end
local ttl = tonumber(ARGV[2])
if ttl > 0 then
  redis.call("set", KEYS[1], ARGV[1], "PX", ttl)
else
  redis.call("set", KEYS[1], ARGV[1])
end
return 1`)

	setIfNotExistsScript = redis.NewScript(`
local set
if tonumber(ARGV[3]) > 0 then
  set = redis.call("set", KEYS[1], ARGV[2], "NX", "PX", ARGV[3])
else
  set = redis.call("set", KEYS[1], ARGV[2], "NX")
end
if not set then
  return KEYS[2] and redis.call("get", KEYS[2]) == ARGV[1] and 1 or 0
end
if KEYS[2] then
  redis.call("set", KEYS[2], ARGV[1], "PX", 60000)
end
return 1`)

	appendScript = redis.NewScript(`
if KEYS[2] and not redis.call("set", KEYS[2], 1, "NX", "PX", 60000) then
  return 1
end
redis.call("rpush", KEYS[1], ARGV[1])
if tonumber(ARGV[2]) > 0 then
  redis.call("ltrim", KEYS[1], -tonumber(ARGV[2]), -1)
end
if tonumber(ARGV[3]) > 0 then
  redis.call("pexpire", KEYS[1], tonumber(ARGV[3]))
else
  redis.call("persist", KEYS[1])
end
return 1`)

	enqueueScript = redis.NewScript(`
if KEYS[2] and not redis.call("set", KEYS[2], 1, "NX", "PX", ARGV[3]) then
  return redis.call("llen", KEYS[1])
end
local depth = redis.call("rpush", KEYS[1], ARGV[1])
local maxSize = tonumber(ARGV[2])
if maxSize > 0 and depth > maxSize then
  redis.call("ltrim", KEYS[1], -maxSize, -1)
  depth = maxSize
end
redis.call("pexpire", KEYS[1], ARGV[3])
return depth`)

	// dequeueScript keeps the entry in its note for as long as the queue would
	// have kept it.
	dequeueScript = redis.NewScript(`
if KEYS[2] then
  local note = redis.call("get", KEYS[2])
  if note and string.sub(note, 1, #ARGV[1]) == ARGV[1] then
    return string.sub(note, #ARGV[1] + 1)
  end
end
local ttl = redis.call("pttl", KEYS[1])
local entry = redis.call("lpop", KEYS[1])
if KEYS[2] then
  if entry then
    redis.call("set", KEYS[2], ARGV[1] .. entry, "PX", ttl > 0 and ttl or 60000)
  else
    redis.call("del", KEYS[2])
  end
end
return entry`)

	// depthScript also counts the entry of the Dequeue with the token ARGV[1].
	depthScript = redis.NewScript(`
local depth = redis.call("llen", KEYS[1])
local note = KEYS[2] and redis.call("get", KEYS[2])
if note and string.sub(note, 1, #ARGV[1]) == ARGV[1] then
  depth = depth + 1
end
return depth`)

	// restoreScript has no counterpart in the TypeScript SDK.
	restoreScript = redis.NewScript(`
if KEYS[2] and not redis.call("set", KEYS[2], 1, "NX", "PX", 60000) then
  return 1
end
local ttl = math.max(redis.call("pttl", KEYS[1]), tonumber(ARGV[1]))
for i = 2, #ARGV do
  redis.call("lpush", KEYS[1], ARGV[i])
end
return redis.call("pexpire", KEYS[1], ttl)`)
)

// asJSON returns v, or v as a JSON string when it is not JSON. The
// TypeScript SDK reads values the same way.
func asJSON(v []byte) json.RawMessage {
	if json.Valid(v) {
		return v
	}
	s, _ := json.Marshal(string(v)) // a string always encodes
	return s
}
