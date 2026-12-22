package github

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	chat "github.com/autonomousminds/chat-go"
)

// maxWebhookSize caps the body of a webhook request; GitHub sends at most
// 25 MB.
const maxWebhookSize = 25 << 20

// ServeHTTP implements http.Handler for the webhook. It verifies the
// request, answers GitHub's ping, and delivers new issues and new comments
// that the bot did not write. Other events are acknowledged and ignored.
//
// See https://docs.github.com/en/webhooks/webhook-events-and-payloads
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookSize))
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		http.Error(w, "reading body", http.StatusBadRequest)
		return
	}
	if !a.verify(r, body) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	event := r.Header.Get("X-GitHub-Event")
	if event == "ping" {
		_, _ = io.WriteString(w, "pong")
		return
	}
	var p webhookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		http.Error(w, "invalid JSON; set the webhook's content type to application/json", http.StatusBadRequest)
		return
	}
	host, err := a.hostOrErr()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	issueOpened := event == "issues" && p.Action == "opened"
	commentCreated := (event == "issue_comment" || event == "pull_request_review_comment") && p.Action == "created"
	inst, hasInst := installationID(p)
	if a.cfg.InstallationID != 0 && hasInst && inst != a.cfg.InstallationID {
		// Another installation of the same App: not this bot's to answer.
		if issueOpened || commentCreated {
			http.Error(w, "unknown installation", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	ctx := r.Context()
	if inst > 0 && a.multiTenant() && p.Repository != nil {
		if err := a.storeInstallation(ctx, p.Repository.Owner.Login, p.Repository.Name, inst); err != nil {
			host.Logger().WarnContext(ctx, "github: could not record the repository's installation", "error", err)
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		ctx = context.WithValue(ctx, installationContext{}, inst)
	}
	if issueOpened || commentCreated {
		// Learnt before the message is handled, so the bot knows its own.
		if err := a.detectBotUserID(ctx, inst); err != nil {
			host.Logger().WarnContext(ctx, "github: could not learn the bot's user ID; set Config.BotUserID", "error", err)
		}
	}

	var m *chat.Message
	switch {
	case issueOpened:
		m = a.issueOpened(p)
	case commentCreated && event == "issue_comment":
		m = a.issueComment(p)
	case commentCreated:
		m = a.reviewComment(p)
	}
	// The bot's own comments are not delivered, so it never answers itself.
	if m != nil && !a.isBot(p.Sender) {
		if err := host.ProcessMessage(ctx, a, m.ThreadID, m); err != nil {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// verify checks a request's signature, or runs Config.VerifyWebhook.
//
// See https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries
func (a *Adapter) verify(r *http.Request, body []byte) bool {
	if a.cfg.VerifyWebhook != nil {
		r.Body = io.NopCloser(bytes.NewReader(body))
		return a.cfg.VerifyWebhook(r, body) == nil
	}
	if a.cfg.WebhookSecret == "" {
		return false
	}
	got, ok := bytes.CutPrefix([]byte(r.Header.Get("X-Hub-Signature-256")), []byte("sha256="))
	if !ok {
		return false
	}
	sig := make([]byte, hex.DecodedLen(len(got)))
	if _, err := hex.Decode(sig, got); err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(a.cfg.WebhookSecret))
	mac.Write(body)
	return hmac.Equal(sig, mac.Sum(nil))
}

// installationID is the App installation a webhook names, or -1 when it is
// not a valid one. ok is false when the webhook names none.
func installationID(p webhookPayload) (id int64, ok bool) {
	if p.Installation == nil || len(p.Installation.ID) == 0 || string(p.Installation.ID) == "null" {
		return 0, false
	}
	id, err := strconv.ParseInt(string(p.Installation.ID), 10, 64)
	if err != nil || id <= 0 {
		// Named, but not valid: it cannot match the configured one.
		return -1, true
	}
	return id, true
}
