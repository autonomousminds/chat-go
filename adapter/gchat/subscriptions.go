package gchat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// Google Chat only sends the app the messages that mention it. To see every
// message of a space, the adapter subscribes the space to Workspace Events,
// which publish to Config.PubSubTopic; a Pub/Sub push subscription then
// delivers them to the webhook.
//
// See https://developers.google.com/workspace/events/guides/create-subscription
const (
	// subscriptionTTL is how long a new subscription lives, the longest
	// Google Chat allows.
	subscriptionTTL = 24 * time.Hour
	// subscriptionRefresh is how long before it expires a subscription is
	// renewed.
	subscriptionRefresh = time.Hour
	// subscriptionCacheTTL outlives any subscription, so an entry is always
	// read back before it is gone.
	subscriptionCacheTTL = 25 * time.Hour
)

// subscriptionEventTypes are the events a space subscription receives.
var subscriptionEventTypes = []string{
	"google.workspace.chat.message.v1.created",
	"google.workspace.chat.message.v1.updated",
	"google.workspace.chat.reaction.v1.created",
	"google.workspace.chat.reaction.v1.deleted",
}

// EnsureSpaceSubscription makes sure the space, "spaces/{id}", has a
// Workspace Events subscription that lives for at least another hour, so the
// webhook receives every message posted in it. It reuses a subscription it
// recorded in the state store or finds through the API, and creates one
// otherwise. Concurrent calls for the same space share one attempt.
//
// The adapter calls it itself when it is added to a space, when a thread is
// subscribed to and when a push arrives. It does nothing when
// Config.PubSubTopic is empty.
func (a *Adapter) EnsureSpaceSubscription(ctx context.Context, space string) error {
	if a.cfg.PubSubTopic == "" {
		return nil
	}
	if !spaceNamePattern.MatchString(space) {
		return fmt.Errorf("gchat: %q is not a space name, spaces/{space}", space)
	}
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	key := spaceSubscriptionKey(space)
	cached, err := readSpaceSubscription(ctx, host.State(), key)
	if err != nil {
		return err
	}
	if cached != nil && cached.expires().Sub(a.now()) > subscriptionRefresh {
		return nil
	}
	return a.subs.do(ctx, space, func(ctx context.Context) error {
		sub, err := a.findSubscription(ctx, space)
		if err != nil {
			return err
		}
		if sub == nil {
			if sub, err = a.createSubscription(ctx, space); err != nil {
				return err
			}
		}
		raw, err := json.Marshal(sub)
		if err != nil {
			return err
		}
		return host.State().Set(ctx, key, raw, subscriptionCacheTTL)
	})
}

// DeleteSpaceSubscription deletes a Workspace Events subscription by its
// name, "subscriptions/{id}".
func (a *Adapter) DeleteSpaceSubscription(ctx context.Context, name string) error {
	if !subscriptionNamePattern.MatchString(name) {
		return fmt.Errorf("gchat: %q is not a subscription name, subscriptions/{id}", name)
	}
	return a.call(ctx, asEvents, "subscriptions.delete", http.MethodDelete, a.events, resourcePath(name), nil, nil, nil)
}

// spaceSubscription is what the state store records for a subscribed space,
// in the TypeScript SDK's format.
type spaceSubscription struct {
	Name     string `json:"subscriptionName"`
	ExpireMS int64  `json:"expireTime"` // Unix milliseconds
}

func (s *spaceSubscription) expires() time.Time { return time.UnixMilli(s.ExpireMS) }

// findSubscription returns a subscription of the space that lives for at
// least another hour, or nil.
func (a *Adapter) findSubscription(ctx context.Context, space string) (*spaceSubscription, error) {
	// subscriptions.list requires an event_types clause, even with a
	// target.
	filter := `event_types:"` + subscriptionEventTypes[0] + `" AND target_resource="` + targetResource(space) + `"`
	query := url.Values{"filter": {filter}}
	var page struct {
		Subscriptions []struct {
			Name       string `json:"name"`
			ExpireTime string `json:"expireTime"`
		} `json:"subscriptions"`
	}
	if err := a.call(ctx, asEvents, "subscriptions.list", http.MethodGet, a.events, "/v1/subscriptions", query, nil, &page); err != nil {
		return nil, err
	}
	for _, s := range page.Subscriptions {
		expires, err := time.Parse(time.RFC3339Nano, s.ExpireTime)
		if err != nil || expires.Sub(a.now()) <= subscriptionRefresh {
			continue
		}
		return &spaceSubscription{Name: s.Name, ExpireMS: expires.UnixMilli()}, nil
	}
	return nil, nil
}

// createSubscription creates a subscription of the space. Creating one is a
// long-running operation; when it has not finished yet, the subscription is
// recorded under the operation's name with the expiry it will have.
func (a *Adapter) createSubscription(ctx context.Context, space string) (*spaceSubscription, error) {
	body := map[string]any{
		"targetResource":       targetResource(space),
		"eventTypes":           subscriptionEventTypes,
		"notificationEndpoint": map[string]string{"pubsubTopic": a.cfg.PubSubTopic},
		"payloadOptions":       map[string]bool{"includeResource": true},
		"ttl":                  jsonDuration(subscriptionTTL),
	}
	var op struct {
		Name     string `json:"name"`
		Done     bool   `json:"done"`
		Response struct {
			Name       string `json:"name"`
			ExpireTime string `json:"expireTime"`
		} `json:"response"`
	}
	if err := a.call(ctx, asEvents, "subscriptions.create", http.MethodPost, a.events, "/v1/subscriptions", nil, body, &op); err != nil {
		return nil, err
	}
	sub := &spaceSubscription{Name: op.Name, ExpireMS: a.now().Add(subscriptionTTL).UnixMilli()}
	if op.Done && op.Response.Name != "" {
		sub.Name = op.Response.Name
		if expires, err := time.Parse(time.RFC3339Nano, op.Response.ExpireTime); err == nil {
			sub.ExpireMS = expires.UnixMilli()
		}
	}
	return sub, nil
}

// subscriptionGroup runs one subscription attempt per space at a time; calls
// that arrive while one runs wait for it and share its result.
type subscriptionGroup struct {
	mu      sync.Mutex
	running map[string]*attempt
}

type attempt struct {
	done chan struct{}
	err  error
}

// do runs fn for key, unless an attempt for key is running, in which case it
// waits for that attempt. A waiter whose ctx ends stops waiting; the attempt
// goes on.
func (g *subscriptionGroup) do(ctx context.Context, key string, fn func(context.Context) error) error {
	g.mu.Lock()
	if at, ok := g.running[key]; ok {
		g.mu.Unlock()
		select {
		case <-at.done:
			return at.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if g.running == nil {
		g.running = make(map[string]*attempt)
	}
	at := &attempt{done: make(chan struct{})}
	g.running[key] = at
	g.mu.Unlock()

	at.err = fn(ctx)

	g.mu.Lock()
	delete(g.running, key)
	g.mu.Unlock()
	close(at.done)
	return at.err
}

func readSpaceSubscription(ctx context.Context, state chat.StateStore, key string) (*spaceSubscription, error) {
	raw, err := state.Get(ctx, key)
	if err != nil || raw == nil {
		return nil, err
	}
	var s spaceSubscription
	if json.Unmarshal(raw, &s) != nil {
		return nil, nil // unreadable: subscribe again
	}
	return &s, nil
}

func spaceSubscriptionKey(space string) string { return "gchat:space-sub:" + space }

func targetResource(space string) string { return "//chat.googleapis.com/" + space }

// jsonDuration formats d the way Google's JSON APIs write a Duration.
func jsonDuration(d time.Duration) string {
	return strconv.FormatInt(int64(d/time.Second), 10) + "s"
}

// Subscription and space names, checked before they go into a path or a
// filter.
var (
	subscriptionNamePattern = regexp.MustCompile(`^subscriptions/[A-Za-z0-9_-]+$`)
	spaceNamePattern        = regexp.MustCompile(`^spaces/[A-Za-z0-9_-]+$`)
)
