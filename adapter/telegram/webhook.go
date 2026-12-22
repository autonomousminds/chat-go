package telegram

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/autonomousminds/chat-go/internal/httpbody"
)

const (
	// maxUpdateSize caps the body of a webhook request.
	maxUpdateSize = 4 << 20
	// updateTTL is how long a delivered update ID is remembered, so a
	// redelivered update is not handled twice.
	updateTTL = 24 * time.Hour
)

// ServeHTTP implements http.Handler for the bot's webhook. It checks the
// secret token, skips updates already handled (Telegram redelivers an
// update until it gets a 200), and hands the rest to the Chat.
//
// See https://core.telegram.org/bots/api#setwebhook
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch {
	case a.cfg.SecretToken != "":
		got := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(a.cfg.SecretToken)) != 1 {
			http.Error(w, "invalid secret token", http.StatusUnauthorized)
			return
		}
	case !a.cfg.AllowUnverifiedWebhooks:
		http.Error(w, "webhook verification is not configured", http.StatusUnauthorized)
		return
	}
	body, ok := httpbody.Read(w, r, maxUpdateSize)
	if !ok {
		return
	}
	var id struct {
		UpdateID *int64 `json:"update_id"`
	}
	var u Update
	if json.Unmarshal(body, &id) != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	host := a.hostOrNil()
	if host == nil {
		http.Error(w, errNoHost.Error(), http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	if err := json.Unmarshal(body, &u); err != nil {
		// Refusing an update the adapter cannot read would have Telegram
		// send it again and hold up those after it.
		host.Logger().ErrorContext(ctx, "telegram: skipped an undecodable update", "update_id", id.UpdateID, "error", err)
		w.WriteHeader(http.StatusOK)
		return
	}
	var key string
	if id.UpdateID != nil {
		if a.webhookScope() == "" {
			if err := a.ensureIdentity(ctx); err != nil {
				host.Logger().Warn("telegram: webhook update could not resolve the bot's identity", "error", err)
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		key = "telegram:webhook-update:" + a.webhookScope() + ":" + strconv.FormatInt(*id.UpdateID, 10)
		seen, err := host.State().Get(ctx, key)
		if err != nil {
			host.Logger().WarnContext(ctx, "telegram: could not look up a webhook update", "update_id", *id.UpdateID, "error", err)
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		if seen != nil {
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	if err := a.dispatch(ctx, host, &u); err != nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	// Only now: were the update recorded before it is delivered, one that
	// fails while the store is down would count as delivered on Telegram's
	// next try. Two deliveries at the same time are told apart by the Chat,
	// and by isNewEdit.
	if key != "" {
		if err := host.State().Set(ctx, key, json.RawMessage("true"), updateTTL); err != nil {
			host.Logger().WarnContext(ctx, "telegram: could not record a webhook update", "update_id", *id.UpdateID, "error", err)
		}
	}
	w.WriteHeader(http.StatusOK)
}
