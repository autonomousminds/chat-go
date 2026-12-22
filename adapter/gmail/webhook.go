package gmail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/jwt"
)

// maxNotificationSize caps a Pub/Sub push body.
const maxNotificationSize = 32 << 10

// maxPushSync bounds the Sync a push starts, which outlives the request.
const maxPushSync = 10 * time.Minute

// ServeHTTP receives the Pub/Sub pushes that say the mailbox changed. It
// verifies the push subscription's ID token, or Config.VerifyRequest,
// checks the subscription and mailbox, and runs Sync before answering: 204
// once the changes are accounted for, 503 when Sync fails, so that Pub/Sub
// retries. The Sync goes on when Pub/Sub hangs up at its deadline, so that a
// long one ends. Do not acknowledge a push from a goroutine that may not
// finish.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, err := a.hostOf()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Gmail notifications require POST", http.StatusMethodNotAllowed)
		return
	}
	n, status, err := a.verifyPush(ctx, r)
	if err != nil {
		host.Logger().WarnContext(ctx, "gmail: rejected notification", "error", err)
		http.Error(w, http.StatusText(status), status)
		return
	}
	if n.EmailAddress != a.mailbox {
		http.Error(w, "unexpected Gmail mailbox", http.StatusForbidden)
		return
	}
	syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), maxPushSync)
	defer cancel()
	if err := a.Sync(syncCtx); err != nil {
		host.Logger().ErrorContext(ctx, "gmail: synchronization failed", "error", err)
		http.Error(w, "Gmail synchronization unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Notification is a Gmail push notification, unwrapped from its Pub/Sub
// envelope.
type Notification struct {
	EmailAddress string `json:"emailAddress"`
	// HistoryID is a hint that the mailbox changed, not a cursor to save.
	HistoryID    string            `json:"historyId"`
	MessageID    string            `json:"messageId"`
	Subscription string            `json:"subscription"`
	PublishTime  string            `json:"publishTime,omitempty"`
	OrderingKey  string            `json:"orderingKey,omitempty"`
	Attributes   map[string]string `json:"attributes,omitempty"`
}

// ParseNotification parses a wrapped Pub/Sub push body. It does not
// authenticate the request.
func ParseNotification(body []byte) (*Notification, error) {
	var env struct {
		Subscription string `json:"subscription"`
		Message      struct {
			MessageID   string            `json:"messageId"`
			Data        string            `json:"data"`
			PublishTime string            `json:"publishTime"`
			Attributes  map[string]string `json:"attributes"`
			OrderingKey string            `json:"orderingKey"`
		} `json:"message"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("gmail: invalid Pub/Sub push: %w", err)
	}
	m := env.Message
	if !subscriptionPattern.MatchString(env.Subscription) || m.MessageID == "" || len(m.MessageID) > 256 || len(m.Data) > 16384 || !dataPattern.MatchString(m.Data) {
		return nil, errors.New("gmail: invalid Pub/Sub push envelope")
	}
	data, err := base64.RawStdEncoding.DecodeString(toStdBase64(strings.TrimRight(m.Data, "=")))
	if err != nil {
		return nil, fmt.Errorf("gmail: invalid Pub/Sub push data: %w", err)
	}
	var payload struct {
		EmailAddress string          `json:"emailAddress"`
		HistoryID    json.RawMessage `json:"historyId"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("gmail: invalid Gmail notification: %w", err)
	}
	mailbox, err := normalizeMailbox(payload.EmailAddress)
	if err != nil {
		return nil, err
	}
	historyID := strings.Trim(string(payload.HistoryID), `"`)
	if _, err := strconv.ParseUint(historyID, 10, 63); err != nil || !validHistoryID(historyID) {
		return nil, fmt.Errorf("gmail: invalid notification history ID %s", payload.HistoryID)
	}
	return &Notification{
		EmailAddress: mailbox, HistoryID: historyID, MessageID: m.MessageID,
		Subscription: env.Subscription, PublishTime: m.PublishTime, OrderingKey: m.OrderingKey, Attributes: m.Attributes,
	}, nil
}

var dataPattern = regexp.MustCompile(`^[a-zA-Z0-9+/_-]+={0,2}$`)

// verifyPush authenticates a push and parses it. It returns the HTTP
// status to answer with when it fails.
func (a *Adapter) verifyPush(ctx context.Context, r *http.Request) (*Notification, int, error) {
	if a.cfg.VerifyRequest == nil {
		if err := a.verifyIDToken(ctx, r); err != nil {
			return nil, http.StatusUnauthorized, err
		}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxNotificationSize+1))
	if err != nil || len(body) > maxNotificationSize {
		return nil, http.StatusBadRequest, errors.New("gmail: unreadable or oversized Pub/Sub body")
	}
	if a.cfg.VerifyRequest != nil {
		if err := a.cfg.VerifyRequest(r, body); err != nil {
			return nil, http.StatusUnauthorized, fmt.Errorf("%w: %w", chat.ErrUnauthorized, err)
		}
	}
	n, err := ParseNotification(body)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	if n.Subscription != a.cfg.Subscription {
		return nil, http.StatusForbidden, fmt.Errorf("gmail: push from subscription %s", n.Subscription)
	}
	return n, 0, nil
}

// verifyIDToken checks the push's Google ID token: signed by Google, for
// Config.PubSubAudience, from the verified Config.PubSubServiceAccountEmail.
func (a *Adapter) verifyIDToken(ctx context.Context, r *http.Request) error {
	scheme, raw, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") || raw == "" {
		return fmt.Errorf("%w: no bearer token", chat.ErrUnauthorized)
	}
	var claims struct {
		Iss           string       `json:"iss"`
		Aud           jwt.Audience `json:"aud"`
		Sub           string       `json:"sub"`
		Email         string       `json:"email"`
		EmailVerified bool         `json:"email_verified"`
		Exp           int64        `json:"exp"`
		Iat           int64        `json:"iat"`
		Nbf           int64        `json:"nbf"`
	}
	if _, err := jwt.Verify(ctx, raw, a.keys, &claims); err != nil {
		return err
	}
	switch {
	case claims.Iss != "accounts.google.com" && claims.Iss != "https://accounts.google.com":
		return fmt.Errorf("%w: token issuer %q", chat.ErrUnauthorized, claims.Iss)
	case !slices.Contains(claims.Aud, a.cfg.PubSubAudience):
		return fmt.Errorf("%w: token audience %q", chat.ErrUnauthorized, claims.Aud)
	case claims.Sub == "" || claims.Iat == 0 || claims.Exp == 0:
		return fmt.Errorf("%w: token lacks sub, iat or exp", chat.ErrUnauthorized)
	case !claims.EmailVerified || !strings.EqualFold(claims.Email, a.cfg.PubSubServiceAccountEmail):
		return fmt.Errorf("%w: push from %q, not %s", chat.ErrUnauthorized, claims.Email, a.cfg.PubSubServiceAccountEmail)
	}
	return jwt.CheckLifetime(a.now(), claims.Exp, claims.Nbf)
}

// toStdBase64 turns base64url into standard base64, which Pub/Sub data may
// be either of.
func toStdBase64(s string) string {
	return strings.NewReplacer("-", "+", "_", "/").Replace(s)
}
