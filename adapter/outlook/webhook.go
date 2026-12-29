package outlook

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/httpbody"
	"github.com/autonomousminds/chat-go/internal/pause"
)

const (
	// maxNotification caps the body of a webhook request.
	maxNotification = 1 << 20
	// subscriptionLife is just under the seven days that Graph allows.
	subscriptionLife = 7*24*time.Hour - time.Hour
	// maxPushSync bounds the Sync that a notification starts.
	maxPushSync = 10 * time.Minute
	// busyWait is the pause before a notification's Sync looks again whether
	// another one has ended.
	busyWait = 5 * time.Second
)

// ServeHTTP receives Graph's change notifications for a subscription made with
// Subscribe. It answers Graph's validation requests, checks that a notification
// carries Config.ClientState, answers 202 and runs Sync in the background. Sync
// also works without webhooks, when it runs often enough.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, err := a.hostOf()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Outlook notifications require POST", http.StatusMethodNotAllowed)
		return
	}
	if token := r.URL.Query().Get("validationToken"); token != "" {
		// Anyone can make this echo what they send, so it must not be shown
		// as a page.
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = io.WriteString(w, token) // a client that hung up asks again
		return
	}
	body, ok := httpbody.Read(w, r, maxNotification)
	if !ok {
		return
	}
	var n struct {
		Value []struct {
			ClientState string `json:"clientState"`
		} `json:"value"`
	}
	if err := json.Unmarshal(body, &n); err != nil || len(n.Value) == 0 {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	for _, v := range n.Value {
		if a.cfg.ClientState == "" || subtle.ConstantTimeCompare([]byte(v.ClientState), []byte(a.cfg.ClientState)) != 1 {
			host.Logger().WarnContext(r.Context(), "outlook: rejected a notification without the right client state")
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
	}
	host.Go(r.Context(), a.syncPushed)
	w.WriteHeader(http.StatusAccepted)
}

// syncPushed runs Sync for a notification. While another Sync runs, which may
// have read the changes already, it waits for its turn; one that waits is
// enough.
func (a *Adapter) syncPushed(ctx context.Context) error {
	if a.waiting.Swap(true) {
		return nil
	}
	defer a.waiting.Store(false)
	ctx, cancel := context.WithTimeout(ctx, maxPushSync)
	defer cancel()
	for {
		err := a.Sync(ctx)
		if !errors.Is(err, ErrSyncRunning) || pause.For(ctx, busyWait) != nil {
			return err
		}
	}
}

// Subscription is a Graph subscription to the inbox.
type Subscription struct {
	ID      string    `json:"id"`
	Expires time.Time `json:"expirationDateTime"`
	// URL is where the notifications go.
	URL string `json:"notificationUrl"`
}

// savedSubscription is a subscription with a digest of its client state, which
// cannot be changed later.
type savedSubscription struct {
	Subscription

	State string `json:"state"`
}

// Subscribe asks Graph to notify Config.NotificationURL of new mail, or renews
// the subscription it made before. A subscription ends after seven days, so
// call it daily. Graph calls the webhook before Subscribe returns, so the
// webhook must be served already.
func (a *Adapter) Subscribe(ctx context.Context) (*Subscription, error) {
	if a.cfg.NotificationURL == "" || a.cfg.ClientState == "" {
		return nil, errors.New("outlook: Subscribe needs Config.NotificationURL and Config.ClientState")
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(a.cfg.ClientState)))
	var sub Subscription
	err := a.exclusive(ctx, func(ctx context.Context, host chat.Host) error {
		// The first notification may be of mail that arrives before the first
		// Sync, which then has to start from now.
		st, err := a.syncState(ctx, host)
		if err != nil {
			return err
		}
		if st.Since.IsZero() {
			if err := a.save(ctx, host, "cursor", syncState{Since: a.now().UTC()}, 0); err != nil {
				return err
			}
		}
		raw, err := host.State().Get(ctx, a.syncKey("subscription"))
		if err != nil {
			return err
		}
		var saved savedSubscription
		if raw == nil || json.Unmarshal(raw, &saved) != nil || saved.ID == "" {
			saved = savedSubscription{} // one that cannot be read is made anew
		}
		sub, err = a.renewOrSubscribe(ctx, saved, digest)
		if err != nil {
			return err
		}
		return a.save(ctx, host, "subscription", savedSubscription{sub, digest}, 0)
	})
	if err != nil {
		return nil, err
	}
	return &sub, nil
}

// renewOrSubscribe renews the saved subscription. One that has ended is made
// anew, and so is one for another address or client state: Graph allows no
// second one for the inbox, so that is deleted first.
func (a *Adapter) renewOrSubscribe(ctx context.Context, saved savedSubscription, digest string) (Subscription, error) {
	if saved.ID == "" {
		return a.subscribe(ctx)
	}
	sub := saved.Subscription
	var err error
	same := sub.URL == a.cfg.NotificationURL && saved.State == digest
	if same {
		err = a.renew(ctx, &sub)
	} else {
		err = a.client.call(ctx, "delete subscription", http.MethodDelete, a.subscriptionPath(sub.ID), asText, nil, nil)
	}
	if apiErr, ok := errors.AsType[*APIError](err); err != nil && !(ok && apiErr.NotFound()) {
		return sub, err
	}
	if same && err == nil {
		return sub, nil
	}
	return a.subscribe(ctx)
}

func (a *Adapter) renew(ctx context.Context, sub *Subscription) error {
	expires := a.now().Add(subscriptionLife).UTC()
	body := map[string]any{"expirationDateTime": expires}
	if err := a.client.call(ctx, "renew subscription", http.MethodPatch, a.subscriptionPath(sub.ID), asText, body, nil); err != nil {
		return err
	}
	sub.Expires = expires
	return nil
}

func (a *Adapter) subscribe(ctx context.Context) (Subscription, error) {
	body := map[string]any{
		"changeType":         "created",
		"notificationUrl":    a.cfg.NotificationURL,
		"resource":           "users/" + a.client.mailbox + "/mailFolders('inbox')/messages",
		"expirationDateTime": a.now().Add(subscriptionLife).UTC(),
		"clientState":        a.cfg.ClientState,
	}
	var sub Subscription
	err := a.client.call(ctx, "subscribe", http.MethodPost, a.client.base+"/subscriptions", asText, body, &sub)
	sub.URL = a.cfg.NotificationURL
	return sub, err
}

func (a *Adapter) subscriptionPath(id string) string {
	return a.client.base + "/subscriptions/" + url.PathEscape(id)
}
