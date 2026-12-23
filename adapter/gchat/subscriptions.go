package gchat

import (
	"context"
	"encoding/json"
	"errors"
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
	// subscriptionTimeout limits one attempt to subscribe a space.
	subscriptionTimeout = time.Minute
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
// recorded in the state store or finds through the API, renewing one that is
// about to expire and reactivating one that Google suspended, and creates
// one otherwise. Concurrent calls for the same space share one attempt.
//
// The adapter calls it itself when it is added to a space, when a thread is
// subscribed to and when a message or a push arrives, and renews the subscription when
// Google reminds it that it is about to expire. It does nothing when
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
	subscribed := func(ctx context.Context) (bool, error) {
		cached, err := readSpaceSubscription(ctx, host.State(), key)
		return cached != nil && cached.expires().Sub(a.now()) > subscriptionRefresh, err
	}
	if ok, err := subscribed(ctx); ok || err != nil {
		return err
	}
	return a.subs.do(ctx, space, func(ctx context.Context) error {
		// Another attempt may have ended since the first look.
		if ok, err := subscribed(ctx); ok || err != nil {
			return err
		}
		sub, err := a.subscribeSpace(ctx, space)
		if err != nil {
			return err
		}
		return sub.save(ctx, host.State(), key)
	})
}

// handleLifecycle acts on what Google says of the subscription called name.
// It renews one about to expire, which nothing else does in a space where
// nobody has written for a while. One that is suspended it forgets, so that
// the next EnsureSpaceSubscription looks at it and reactivates it. The event
// has only the subscription's name, so its space is asked for. An error means
// that the event should be sent again; what trying again won't help is logged.
func (a *Adapter) handleLifecycle(ctx context.Context, host chat.Host, eventType, name string) error {
	if a.cfg.PubSubTopic == "" {
		return nil
	}
	if !subscriptionNamePattern.MatchString(name) {
		host.Logger().WarnContext(ctx, "gchat: a lifecycle event names no subscription", "event", eventType, "name", name)
		return nil
	}
	err := a.actOnLifecycle(ctx, host, eventType, name)
	if apiErr := (*APIError)(nil); errors.As(err, &apiErr) && apiErr.StatusCode/100 == 4 && apiErr.StatusCode != http.StatusTooManyRequests {
		host.Logger().ErrorContext(ctx, "gchat: a subscription can't be kept", "event", eventType, "subscription", name, "error", err)
		return nil
	}
	return err
}

func (a *Adapter) actOnLifecycle(ctx context.Context, host chat.Host, eventType, name string) error {
	var sub struct {
		TargetResource string `json:"targetResource"`
	}
	if err := a.call(ctx, asEvents, request{op: "subscriptions.get", method: http.MethodGet, url: a.events + resourcePath(name)}, &sub); err != nil {
		return err
	}
	space := trimTargetResource(sub.TargetResource)
	if !spaceNamePattern.MatchString(space) {
		return nil // a subscription to something else, which the adapter did not make
	}
	key := spaceSubscriptionKey(space)
	if eventType == subscriptionSuspended {
		return host.State().Delete(ctx, key)
	}
	return a.subs.do(ctx, space, func(ctx context.Context) error {
		renewed, err := a.renewSubscription(ctx, name)
		if err != nil {
			return err
		}
		return renewed.save(ctx, host.State(), key)
	})
}

// The lifecycle events of a subscription that the adapter acts on. Google
// sends them to every subscription's topic: a reminder 12 hours and one hour
// before it expires.
//
// See https://developers.google.com/workspace/events/guides/events-lifecycle
const (
	subscriptionReminder  = "google.workspace.events.subscription.v1.expirationReminder"
	subscriptionSuspended = "google.workspace.events.subscription.v1.suspended"
)

// DeleteSpaceSubscription deletes a Workspace Events subscription by its
// name, "subscriptions/{id}".
func (a *Adapter) DeleteSpaceSubscription(ctx context.Context, name string) error {
	if !subscriptionNamePattern.MatchString(name) {
		return fmt.Errorf("gchat: %q is not a subscription name, subscriptions/{id}", name)
	}
	return a.call(ctx, asEvents, request{op: "subscriptions.delete", method: http.MethodDelete, url: a.events + resourcePath(name)}, nil)
}

// spaceSubscription is what the state store records for a subscribed space,
// in the TypeScript SDK's format.
type spaceSubscription struct {
	Name     string `json:"subscriptionName"`
	ExpireMS int64  `json:"expireTime"` // Unix milliseconds
}

func (s *spaceSubscription) expires() time.Time { return time.UnixMilli(s.ExpireMS) }

func (s *spaceSubscription) save(ctx context.Context, state chat.StateStore, key string) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return state.Set(ctx, key, raw, subscriptionCacheTTL)
}

// subscribeSpace returns a subscription of the space that lives for at least
// another hour. Google allows an app one per space, so one that is there is
// brought back to life rather than replaced.
func (a *Adapter) subscribeSpace(ctx context.Context, space string) (*spaceSubscription, error) {
	found, err := a.findSubscription(ctx, space)
	if err != nil {
		return nil, err
	}
	if found == nil {
		sub, err := a.createSubscription(ctx, space)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
			return sub, err
		}
		// Another instance was faster.
		if found, err = a.findSubscription(ctx, space); err != nil {
			return nil, err
		}
		if found == nil {
			return nil, apiErr
		}
	}
	if found.State == "SUSPENDED" {
		sub, err := a.changeSubscription(ctx, "subscriptions.reactivate", http.MethodPost, resourcePath(found.Name)+":reactivate", nil, map[string]any{})
		if err != nil {
			return nil, err
		}
		if sub.expires().Sub(a.now()) > subscriptionRefresh {
			return sub, nil
		}
	} else if sub := found.record(); sub.expires().Sub(a.now()) > subscriptionRefresh {
		return sub, nil
	}
	return a.renewSubscription(ctx, found.Name)
}

// renewSubscription makes a subscription live for subscriptionTTL from now.
func (a *Adapter) renewSubscription(ctx context.Context, name string) (*spaceSubscription, error) {
	return a.changeSubscription(ctx, "subscriptions.patch", http.MethodPatch, resourcePath(name), url.Values{"updateMask": {"ttl"}}, map[string]any{"ttl": jsonDuration(subscriptionTTL)})
}

// eventSubscription is a Workspace Events subscription as the API describes
// it.
//
// See https://developers.google.com/workspace/events/reference/rest/v1/subscriptions
type eventSubscription struct {
	Name       string `json:"name"`
	State      string `json:"state"` // "ACTIVE", "SUSPENDED" or "DELETED"
	ExpireTime string `json:"expireTime"`
}

func (s *eventSubscription) record() *spaceSubscription {
	expires, _ := time.Parse(time.RFC3339Nano, s.ExpireTime) // one that can't be read has expired
	return &spaceSubscription{Name: s.Name, ExpireMS: expires.UnixMilli()}
}

// findSubscription returns the space's subscription, the longest lived if
// there are several, or nil.
func (a *Adapter) findSubscription(ctx context.Context, space string) (*eventSubscription, error) {
	// subscriptions.list requires an event_types clause, even with a
	// target.
	filter := `event_types:"` + subscriptionEventTypes[0] + `" AND target_resource="` + targetResource(space) + `"`
	var page struct {
		Subscriptions []eventSubscription `json:"subscriptions"`
	}
	if err := a.call(ctx, asEvents, request{op: "subscriptions.list", method: http.MethodGet, url: a.events + "/v1/subscriptions", query: url.Values{"filter": {filter}}}, &page); err != nil {
		return nil, err
	}
	var best *eventSubscription
	for i := range page.Subscriptions {
		s := &page.Subscriptions[i]
		if s.State == "DELETED" || !subscriptionNamePattern.MatchString(s.Name) || !s.record().expires().After(a.now()) {
			continue
		}
		if best == nil || s.record().ExpireMS > best.record().ExpireMS {
			best = s
		}
	}
	return best, nil
}

// createSubscription creates a subscription of the space.
func (a *Adapter) createSubscription(ctx context.Context, space string) (*spaceSubscription, error) {
	return a.changeSubscription(ctx, "subscriptions.create", http.MethodPost, "/v1/subscriptions", nil, map[string]any{
		"targetResource":       targetResource(space),
		"eventTypes":           subscriptionEventTypes,
		"notificationEndpoint": map[string]string{"pubsubTopic": a.cfg.PubSubTopic},
		"payloadOptions":       map[string]bool{"includeResource": true},
		"ttl":                  jsonDuration(subscriptionTTL),
	})
}

// changeSubscription makes a call that creates or changes a subscription,
// and waits a few seconds for the operation it starts. One that takes longer
// is an error: nothing is recorded, so the next call looks at the
// subscription as it then is.
func (a *Adapter) changeSubscription(ctx context.Context, op, method, path string, query url.Values, body any) (*spaceSubscription, error) {
	var o operation
	if err := a.call(ctx, asEvents, request{op: op, method: method, url: a.events + path, query: query, body: body}, &o); err != nil {
		return nil, err
	}
	for wait := 250 * time.Millisecond; !o.Done && wait <= 4*time.Second; wait *= 2 {
		if !operationNamePattern.MatchString(o.Name) {
			break
		}
		if err := a.sleep(ctx, wait); err != nil {
			return nil, err
		}
		name := o.Name
		o = operation{}
		if err := a.call(ctx, asEvents, request{op: "operations.get", method: http.MethodGet, url: a.events + resourcePath(name)}, &o); err != nil {
			return nil, err
		}
	}
	fail := &chat.PlatformError{Adapter: "gchat", Op: op}
	switch {
	case o.Error != nil:
		fail.Code, fail.Err = strconv.Itoa(o.Error.Code), errors.New(o.Error.Message)
		return nil, fail
	case !o.Done:
		fail.Err = errors.New("the operation has not finished yet")
		return nil, fail
	case o.Response.Name == "" || o.Response.ExpireTime == "":
		fail.Err = errors.New("the operation returned no subscription")
		return nil, fail
	}
	return o.Response.record(), nil
}

// operation is a long-running operation on a subscription.
//
// See https://developers.google.com/workspace/events/reference/rest/v1/operations
type operation struct {
	Name  string `json:"name"`
	Done  bool   `json:"done"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Response eventSubscription `json:"response"`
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
// waits for that attempt. A waiter whose ctx ends stops waiting. The attempt
// does not end with the ctx of the caller that happened to start it, since
// others wait for it.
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
	at := &attempt{done: make(chan struct{}), err: errAttemptPanicked}
	g.running[key] = at
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.running, key)
		g.mu.Unlock()
		close(at.done)
	}()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), subscriptionTimeout)
	defer cancel()
	at.err = fn(ctx)
	return at.err
}

// errAttemptPanicked is what waiters get when the attempt they waited for
// panicked.
var errAttemptPanicked = errors.New("gchat: subscribing the space panicked")

func readSpaceSubscription(ctx context.Context, state chat.ValueStore, key string) (*spaceSubscription, error) {
	raw, err := state.Get(ctx, key)
	if err != nil || raw == nil {
		return nil, err
	}
	var s spaceSubscription
	if err := json.Unmarshal(raw, &s); err != nil {
		s = spaceSubscription{} // as good as expired: subscribe again
	}
	return &s, nil
}

func spaceSubscriptionKey(space string) string { return "gchat:space-sub:" + space }

func targetResource(space string) string { return "//chat.googleapis.com/" + space }

// jsonDuration formats d the way Google's JSON APIs write a Duration.
func jsonDuration(d time.Duration) string {
	return strconv.FormatInt(int64(d/time.Second), 10) + "s"
}

// Subscription, operation and space names, checked before they go into a
// path or a filter.
var (
	operationNamePattern    = regexp.MustCompile(`^operations(/[A-Za-z0-9_-]+)+$`)
	subscriptionNamePattern = regexp.MustCompile(`^subscriptions/[A-Za-z0-9_-]+$`)
	spaceNamePattern        = regexp.MustCompile(`^spaces/[A-Za-z0-9_-]+$`)
)
