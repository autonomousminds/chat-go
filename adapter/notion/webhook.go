package notion

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

const (
	// maxWebhookSize caps the body of a webhook request.
	maxWebhookSize = 5 << 20
	// dedupeTTL is how long an event ID is remembered, to drop Notion's
	// retries of an event already handled.
	dedupeTTL = 24 * time.Hour
	// releaseTimeout bounds how long releasing a failed event may take.
	releaseTimeout = 5 * time.Second
)

// ServeHTTP implements http.Handler for the webhook. It answers the
// subscription's one-time verification request, checks every other
// request's X-Notion-Signature, and delivers new comments
// (comment.created). Other events are acknowledged and ignored. An event
// is handled once, even when Notion retries it; when handling fails, the
// response is 500 and Notion's retry is handled again.
//
// See https://developers.notion.com/reference/webhooks.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookSize+1))
	if err != nil {
		http.Error(w, "reading body", http.StatusBadRequest)
		return
	}
	if len(body) > maxWebhookSize {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}
	host, err := a.hostOrErr()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	if token, ok := verificationToken(envelope); ok {
		if a.cfg.OnVerificationToken != nil {
			a.cfg.OnVerificationToken(ctx, token)
		} else {
			host.Logger().WarnContext(ctx, "notion: webhook verification token received; paste it into the connection's Webhooks settings and set Config.VerificationToken", "verification_token", token)
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if a.cfg.VerificationToken == "" {
		http.Error(w, "VerificationToken not configured", http.StatusUnauthorized)
		return
	}
	if !a.validSignature(r.Header.Get("X-Notion-Signature"), body) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	evs, failed := events(envelope, body)
	for _, ev := range evs {
		if err := a.handleEvent(ctx, host, ev); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	if failed != nil {
		host.Logger().ErrorContext(ctx, "notion: handling webhook", "error", failed)
		http.Error(w, "Webhook event handling failed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// verificationToken returns the token of the subscription's verification
// request, which has no event type.
func verificationToken(envelope map[string]json.RawMessage) (string, bool) {
	raw, ok := envelope["verification_token"]
	if _, typed := envelope["type"]; !ok || typed {
		return "", false
	}
	var token string
	err := json.Unmarshal(raw, &token)
	return token, err == nil && token != ""
}

// validSignature checks sig, "sha256=" and the hex HMAC-SHA256 of body
// with the verification token.
func (a *Adapter) validSignature(sig string, body []byte) bool {
	hexSig, ok := strings.CutPrefix(sig, "sha256=")
	if !ok {
		return false
	}
	got, err := hex.DecodeString(hexSig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(a.cfg.VerificationToken))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// events returns the events of a request: one event, or a batch under
// "events". The error is for those that cannot be decoded; the others are
// returned with it. Objects without an ID or a type are not events and are
// left out.
func events(envelope map[string]json.RawMessage, body []byte) ([]*WebhookEvent, error) {
	raws := []json.RawMessage{body}
	if batch, ok := envelope["events"]; ok {
		if err := json.Unmarshal(batch, &raws); err != nil {
			return nil, fmt.Errorf("notion: decoding events: %w", err)
		}
	}
	var out []*WebhookEvent
	var failed error
	for _, raw := range raws {
		var ev WebhookEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			failed = errors.Join(failed, fmt.Errorf("notion: decoding an event: %w", err))
		} else if ev.ID != "" && ev.Type != "" {
			out = append(out, &ev)
		}
	}
	return out, failed
}

// handleEvent handles one event unless it was handled before.
func (a *Adapter) handleEvent(ctx context.Context, host chat.Host, ev *WebhookEvent) error {
	key := "notion:event:" + ev.ID
	claimed, err := host.State().SetIfNotExists(ctx, key, json.RawMessage("true"), dedupeTTL)
	if err != nil {
		return fmt.Errorf("notion: claiming event %s: %w", ev.ID, err)
	}
	if !claimed {
		return nil
	}
	if ev.Type != "comment.created" {
		return nil
	}
	err = a.onCommentCreated(ctx, host, ev)
	if errors.Is(err, ErrNotInThread) {
		host.Logger().InfoContext(ctx, "notion: dropping the event of a comment that is gone or out of reach", "event", ev.ID, "comment", ev.Entity.ID)
		return nil
	}
	if err != nil {
		// Let Notion's retry handle it again, even when this request was
		// cancelled.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
		defer cancel()
		if derr := host.State().Delete(ctx, key); derr != nil {
			err = errors.Join(err, derr)
		}
		return fmt.Errorf("notion: event %s: %w", ev.ID, err)
	}
	return nil
}

// onCommentCreated delivers a new comment. The event names it only, so it
// is fetched, with its discussion.
func (a *Adapter) onCommentCreated(ctx context.Context, host chat.Host, ev *WebhookEvent) error {
	id, err := NormalizeID(ev.Entity.ID)
	if err != nil {
		return ErrNotInThread
	}
	c, err := a.comment(ctx, id)
	if err != nil {
		return err
	}
	page, err := a.commentPage(ctx, c, ev, false)
	if err != nil {
		return err
	}
	if err := a.rememberDiscussion(ctx, c, page); err != nil {
		return err
	}
	thread := ThreadID{PageID: page, DiscussionID: c.DiscussionID}.String()
	host.ProcessMessage(ctx, a, thread, a.message(c, thread, ev))
	return nil
}
