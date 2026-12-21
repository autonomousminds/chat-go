package slack

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// ServeHTTP implements http.Handler for Slack's Events API, interactivity
// and slash command requests. Point all three at the same URL.
//
// Events are acknowledged at once and handled in the background, as Slack
// requires a response within three seconds. Modal submissions and options
// requests wait for their handlers, whose answer Slack needs in the
// response.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	host, err := a.hostOf()
	if err != nil {
		http.Error(w, "not initialized", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestSize))
	if err != nil {
		http.Error(w, "cannot read body", http.StatusBadRequest)
		return
	}
	if err := a.verify(r, body); err != nil {
		host.Logger().WarnContext(ctx, "slack: rejected webhook", "error", err)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == "application/x-www-form-urlencoded" {
		form, err := url.ParseQuery(string(body))
		if err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		if form.Has("command") && !form.Has("payload") {
			a.serveSlashCommand(ctx, w, host, form)
			return
		}
		a.serveInteraction(ctx, w, host, form.Get("payload"))
		return
	}
	var env eventEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if env.Type == "url_verification" {
		writeJSON(w, map[string]string{"challenge": env.Challenge})
		return
	}
	if env.Type != "event_callback" || len(env.Event) == 0 {
		w.WriteHeader(http.StatusOK)
		return
	}
	retry, _ := strconv.Atoi(r.Header.Get("X-Slack-Retry-Num"))
	if err := a.serveEvent(ctx, host, &env, retry); err != nil {
		host.Logger().ErrorContext(ctx, "slack: handling event", "event", env.EventID, "error", err)
		// A 500 makes Slack retry; the retry is deduplicated if the first
		// delivery got as far as dispatch.
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// verify checks that r came from Slack: its signature is the HMAC of its
// body with the signing secret, and its timestamp is within five minutes.
func (a *Adapter) verify(r *http.Request, body []byte) error {
	if a.cfg.VerifyRequest != nil {
		if err := a.cfg.VerifyRequest(r, body); err != nil {
			return fmt.Errorf("%w: %w", chat.ErrUnauthorized, err)
		}
		return nil
	}
	return verifySignature(a.cfg.SigningSecret, r.Header, body, a.now())
}

func verifySignature(signingSecret string, h http.Header, body []byte, now time.Time) error {
	ts, sig := h.Get("X-Slack-Request-Timestamp"), h.Get("X-Slack-Signature")
	if ts == "" || sig == "" {
		return fmt.Errorf("%w: missing signature headers", chat.ErrUnauthorized)
	}
	secs, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: bad timestamp", chat.ErrUnauthorized)
	}
	if d := now.Sub(time.Unix(secs, 0)); d > maxSkew || d < -maxSkew {
		return fmt.Errorf("%w: timestamp too old", chat.ErrUnauthorized)
	}
	hexSig, ok := strings.CutPrefix(sig, "v0=")
	got, err := hex.DecodeString(hexSig)
	if !ok || err != nil {
		return fmt.Errorf("%w: malformed signature", chat.ErrUnauthorized)
	}
	mac := hmac.New(sha256.New, []byte(signingSecret))
	fmt.Fprintf(mac, "v0:%s:", ts)
	mac.Write(body)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return fmt.Errorf("%w: signature mismatch", chat.ErrUnauthorized)
	}
	return nil
}

// eventEnvelope is an Events API request.
type eventEnvelope struct {
	Type                string          `json:"type"`
	Challenge           string          `json:"challenge"`
	TeamID              string          `json:"team_id"`
	EnterpriseID        string          `json:"enterprise_id"`
	IsEnterpriseInstall bool            `json:"is_enterprise_install"`
	EventID             string          `json:"event_id"`
	Event               json.RawMessage `json:"event"`
	Authorizations      []struct {
		TeamID              string `json:"team_id"`
		EnterpriseID        string `json:"enterprise_id"`
		IsEnterpriseInstall bool   `json:"is_enterprise_install"`
	} `json:"authorizations"`
}

// serveEvent finds the event's workspace, drops redeliveries of events
// already dispatched, and dispatches the event.
func (a *Adapter) serveEvent(ctx context.Context, host chat.Host, env *eventEnvelope, retry int) error {
	dedupeKey := "slack:event-delivered:" + env.EventID
	if retry > 0 && env.EventID != "" {
		seen, err := host.State().Get(ctx, dedupeKey)
		if err != nil {
			return err
		}
		if seen != nil {
			return nil
		}
	}
	teamID, enterpriseID, enterprise := env.TeamID, env.EnterpriseID, env.IsEnterpriseInstall
	if len(env.Authorizations) > 0 {
		auth := env.Authorizations[0]
		enterprise = auth.IsEnterpriseInstall
		if auth.TeamID != "" {
			teamID = auth.TeamID
		}
		if auth.EnterpriseID != "" {
			enterpriseID = auth.EnterpriseID
		}
	}
	ctx, ok, err := a.resolveWorkspace(ctx, teamID, enterpriseID, enterprise)
	if err != nil {
		return err
	}
	if !ok {
		host.Logger().WarnContext(ctx, "slack: no installation for event", "team", teamID, "enterprise", enterpriseID)
		return nil
	}
	var ev event
	if err := json.Unmarshal(env.Event, &ev); err != nil {
		return fmt.Errorf("slack: decoding event: %w", err)
	}
	ev.raw = env.Event
	if ev.TeamID == "" && ev.Team == "" {
		ev.TeamID = env.TeamID
	}
	if env.EventID != "" {
		if err := host.State().Set(ctx, dedupeKey, json.RawMessage("true"), eventDedupeTTL); err != nil {
			return err
		}
	}
	a.dispatchEvent(ctx, host, &ev)
	return nil
}

// serveSlashCommand handles a slash command request.
func (a *Adapter) serveSlashCommand(ctx context.Context, w http.ResponseWriter, host chat.Host, form url.Values) {
	enterprise := form.Get("is_enterprise_install") == "true"
	ctx, ok, err := a.resolveWorkspace(ctx, form.Get("team_id"), form.Get("enterprise_id"), enterprise)
	if err != nil || !ok {
		host.Logger().WarnContext(ctx, "slack: no installation for slash command", "team", form.Get("team_id"), "error", err)
		w.WriteHeader(http.StatusOK)
		return
	}
	userID := form.Get("user_id")
	raw := make(map[string]string, len(form))
	for k := range form {
		raw[k] = form.Get(k)
	}
	e := chat.SlashCommandEvent{
		Adapter:   a,
		Command:   form.Get("command"),
		Text:      form.Get("text"),
		TriggerID: form.Get("trigger_id"),
		User:      chat.Author{UserID: userID, UserName: userID, FullName: userID, IsBot: chat.NotBot},
		Raw:       raw,
	}
	if ch := form.Get("channel_id"); ch != "" {
		e.ChannelID = "slack:" + ch
	}
	host.Go(ctx, func(ctx context.Context) error {
		if u := a.lookupUser(ctx, host, userID); u != nil {
			e.User.UserName, e.User.FullName = u.DisplayName, u.RealName
		}
		host.ProcessSlashCommand(ctx, e)
		return nil
	})
	w.WriteHeader(http.StatusOK)
}

// writeJSON writes v as a 200 JSON response.
func writeJSON(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

var errNoPayload = errors.New("slack: interaction has no payload")

const (
	maxRequestSize = 10 << 20
	maxSkew        = 5 * time.Minute
	eventDedupeTTL = 24 * time.Hour
)
