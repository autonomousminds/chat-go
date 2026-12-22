package slack

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/httpbody"
	"github.com/autonomousminds/chat-go/internal/once"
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
	body, ok := httpbody.Read(w, r, maxRequestSize)
	if !ok {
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
		if form.Get("ssl_check") == "1" {
			// Slack checking the certificate of a slash command's URL.
			w.WriteHeader(http.StatusOK)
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
	env.raw = body
	retry, _ := strconv.Atoi(r.Header.Get("X-Slack-Retry-Num"))
	if err := a.serveEvent(ctx, host, &env, retry); err != nil {
		host.Logger().ErrorContext(ctx, "slack: handling event", "event", env.EventID, "error", err)
		// A 500 makes Slack send the event again. What the Chat took of it by
		// then is not taken twice.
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
	_, _ = fmt.Fprintf(mac, "v0:%s:", ts)
	mac.Write(body)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return fmt.Errorf("%w: signature mismatch", chat.ErrUnauthorized)
	}
	return nil
}

// eventEnvelope is an Events API request.
type eventEnvelope struct {
	Type                string `json:"type"`
	Challenge           string `json:"challenge"`
	TeamID              string `json:"team_id"`
	EnterpriseID        string `json:"enterprise_id"`
	IsEnterpriseInstall bool   `json:"is_enterprise_install"`
	EventID             string `json:"event_id"`
	// ContextTeamID is the workspace through which the app sees the event's
	// channel, when another organisation hosts it.
	ContextTeamID  string          `json:"context_team_id"`
	Event          json.RawMessage `json:"event"`
	Authorizations []struct {
		TeamID              string `json:"team_id"`
		EnterpriseID        string `json:"enterprise_id"`
		IsEnterpriseInstall bool   `json:"is_enterprise_install"`
	} `json:"authorizations"`

	raw json.RawMessage // the whole request
}

// installation returns the workspace the event is for, which in a shared
// channel is not the one it happened in.
func (env *eventEnvelope) installation() (teamID, enterpriseID string, enterprise bool) {
	if len(env.Authorizations) == 0 {
		return env.TeamID, env.EnterpriseID, env.IsEnterpriseInstall
	}
	auth := env.Authorizations[0]
	return cmp.Or(auth.TeamID, env.TeamID), cmp.Or(auth.EnterpriseID, env.EnterpriseID), auth.IsEnterpriseInstall
}

// serveEvent finds the event's workspace, drops redeliveries of events
// already dispatched, and dispatches the event. An error means that Slack should
// send it again.
func (a *Adapter) serveEvent(ctx context.Context, host chat.Host, env *eventEnvelope, retry int) error {
	var kind struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(env.Event, &kind); err != nil {
		return fmt.Errorf("slack: decoding event: %w", err)
	}
	if kind.Type != "app_uninstalled" && kind.Type != "user_change" && !handlesEvent(kind.Type) {
		return nil
	}
	if retry > 0 && env.EventID != "" {
		seen, err := host.State().Get(ctx, deliveredKey(env.EventID))
		if err != nil {
			return err
		}
		if seen != nil {
			return nil
		}
	}
	teamID, enterpriseID, enterprise := env.installation()
	if kind.Type == "app_uninstalled" {
		// The installation may be gone already, so do not look for it.
		if isNew, err := claimEvent(ctx, host, env.EventID); err != nil || !isNew {
			return err
		}
		a.uninstalled(ctx, host, env)
		return nil
	}
	ctx, ok, err := a.resolveWorkspace(ctx, teamID, enterpriseID, enterprise)
	if err != nil {
		return err
	}
	if !ok {
		host.Logger().WarnContext(ctx, "slack: no installation for event", "team", teamID, "enterprise", enterpriseID)
		return nil
	}
	if kind.Type == "user_change" {
		return a.userChanged(ctx, host, env.Event)
	}
	var ev event
	if err := json.Unmarshal(env.Event, &ev); err != nil {
		return fmt.Errorf("slack: decoding event: %w", err)
	}
	ev.deliveryID = env.EventID
	if w, ok := workspaceFrom(ctx); ok && env.ContextTeamID != "" {
		w.contextTeamID, w.contextChannel = env.ContextTeamID, ev.Channel
		ctx = context.WithValue(ctx, workspaceKey{}, w)
	}
	if ev.TeamID == "" && ev.Team == "" {
		ev.TeamID = env.TeamID
	}
	return beforeDeadline(ctx, host, func(ctx context.Context) error { return a.dispatchEvent(ctx, host, &ev) })
}

// beforeDeadline runs task and returns its error, so that Slack hears whether
// the Chat took an event. A task that is still busy when Slack is about to stop
// waiting, as with a slow lookup, goes on in the background; then the error is
// errNotTaken, and what task returns goes to Config.OnError.
func beforeDeadline(ctx context.Context, host chat.TaskRunner, task func(ctx context.Context) error) error {
	// Slack hanging up does not stop the task.
	ctx = context.WithoutCancel(ctx)
	done, late := make(chan error), make(chan struct{})
	// With Go from the start, so that a serverless platform knows of the task
	// before it has the answer. In a goroutine, since Config.Go may run the
	// task before it returns.
	go host.Go(ctx, func(ctx context.Context) error {
		defer close(done)
		err := task(ctx)
		select {
		case done <- err:
			return nil
		case <-late:
			return err
		}
	})
	timer := time.NewTimer(answerTimeout)
	defer timer.Stop()
	select {
	case err, finished := <-done:
		if !finished { // it panicked, which went to Config.OnError
			return errNotTaken
		}
		return err
	case <-timer.C:
		close(late)
		return errNotTaken
	}
}

// claimEvent records that an event is about to be dispatched and reports
// whether it is the first to do so. It is for events that the Chat does not
// deduplicate, and comes after everything about them that can fail.
func claimEvent(ctx context.Context, host chat.Services, eventID string) (bool, error) {
	if eventID == "" {
		return true, nil
	}
	return once.Record(ctx, host.State(), deliveredKey(eventID), eventDedupeTTL, func(err error) {
		host.Logger().WarnContext(ctx, "slack: the state store failed", "error", err)
	})
}

// markDelivered records that the Chat has taken an event, which spares its
// redeliveries the work. The Chat would drop them too, so a failure is logged.
func markDelivered(ctx context.Context, host chat.Services, eventID string) {
	if eventID == "" {
		return
	}
	if err := host.State().Set(ctx, deliveredKey(eventID), json.RawMessage("true"), eventDedupeTTL); err != nil {
		host.Logger().WarnContext(ctx, "slack: could not record an event", "event", eventID, "error", err)
	}
}

func deliveredKey(eventID string) string { return "slack:event-delivered:" + eventID }

// serveSlashCommand handles a slash command request.
func (a *Adapter) serveSlashCommand(ctx context.Context, w http.ResponseWriter, host chat.Host, form url.Values) {
	enterprise := form.Get("is_enterprise_install") == "true"
	ctx, ok, err := a.resolveWorkspace(ctx, form.Get("team_id"), form.Get("enterprise_id"), enterprise)
	if err != nil {
		host.Logger().ErrorContext(ctx, "slack: handling slash command", "team", form.Get("team_id"), "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError) // Slack tells the user
		return
	}
	if !ok {
		host.Logger().WarnContext(ctx, "slack: no installation for slash command", "team", form.Get("team_id"))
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
		_ = host.ProcessSlashCommand(ctx, e) // a failure went to Config.OnError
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
	_, _ = w.Write(b)
}

var (
	errNoPayload = errors.New("slack: interaction has no payload")
	errNotTaken  = errors.New("slack: the event was not taken before Slack's deadline")
)

const (
	maxRequestSize = 10 << 20
	maxSkew        = 5 * time.Minute
	eventDedupeTTL = 24 * time.Hour
	answerTimeout  = 2500 * time.Millisecond // Slack waits three seconds
)
