package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/oneshot"
)

// PollingConfig configures RunPolling. The zero value polls with
// Telegram's defaults.
type PollingConfig struct {
	// Timeout is how long one getUpdates call waits for updates, in whole
	// seconds from 1 to 300. Zero means 30 seconds.
	Timeout time.Duration
	// Limit is the most updates per call, 1 to 100. Zero means 100.
	Limit int
	// AllowedUpdates are the update types to receive, such as "message" and
	// "message_reaction". Empty means Telegram's choice, which leaves out
	// reactions.
	AllowedUpdates []string
	// KeepWebhook skips the deleteWebhook call made before polling.
	// Telegram refuses getUpdates while a webhook is set.
	KeepWebhook bool
	// DropPendingUpdates discards the updates waiting when the webhook is
	// deleted.
	DropPendingUpdates bool
	// RetryDelay is the first wait after a failed call; it doubles with
	// each failure in a row, up to 30 seconds. Zero means one second.
	RetryDelay time.Duration
}

// Update types the adapter handles that Telegram sends by default, and
// those of Telegram Business.
var (
	defaultUpdates  = []string{"message", "edited_message", "channel_post", "edited_channel_post", "callback_query"}
	businessUpdates = []string{"business_connection", "business_message", "edited_business_message"}
)

// maxPollingBackoff caps the wait between failed getUpdates calls.
const maxPollingBackoff = 30 * time.Second

// RunPolling receives updates with long polling and delivers them until
// ctx ends, when it returns ctx's error. Failed calls are retried with
// backoff; it returns early only when Telegram refuses the bot token
// or the Chat was shut down.
//
// Telegram keeps the position in the update queue: each call confirms the
// updates before it, and so does RunPolling as it returns, so a restarted
// bot continues where it stopped. Run it in one process only.
//
// See https://core.telegram.org/bots/api#getupdates
func (a *Adapter) RunPolling(ctx context.Context, cfg PollingConfig) error {
	host := a.hostOrNil()
	if host == nil {
		return errNoHost
	}
	p := &poller{a: a, host: host, cfg: a.pollingDefaults(cfg), webhookSet: !cfg.KeepWebhook}
	defer p.confirm(ctx)
	failures := 0
	for {
		err := p.poll(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			failures = 0
			continue
		}
		if tokenRefused(err) || errors.Is(err, chat.ErrShutdown) {
			return err
		}
		failures++
		wait := min(p.cfg.RetryDelay<<min(failures-1, 16), maxPollingBackoff)
		if limited, ok := errors.AsType[*chat.RateLimitError](err); ok {
			wait = max(wait, limited.RetryAfter)
		}
		host.Logger().WarnContext(ctx, "telegram: polling failed; retrying", "error", err, "retry_in", wait)
		if err := a.sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// pollingDefaults fills in cfg's zero values and keeps the others within
// Telegram's limits.
func (a *Adapter) pollingDefaults(cfg PollingConfig) PollingConfig {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	// Telegram counts whole seconds, and zero would poll without a pause.
	cfg.Timeout = min(max(cfg.Timeout.Round(time.Second), time.Second), 300*time.Second)
	if cfg.Limit <= 0 || cfg.Limit > 100 {
		cfg.Limit = 100
	}
	if cfg.RetryDelay <= 0 {
		cfg.RetryDelay = time.Second
	}
	if a.cfg.BusinessMode {
		// Without a list Telegram reuses the last one set, which may leave
		// out the business types.
		allowed := slices.Clone(cfg.AllowedUpdates)
		if len(allowed) == 0 {
			allowed = slices.Clone(defaultUpdates)
		}
		for _, t := range businessUpdates {
			if !slices.Contains(allowed, t) {
				allowed = append(allowed, t)
			}
		}
		cfg.AllowedUpdates = allowed
	}
	return cfg
}

// tokenRefused reports whether err is Telegram refusing the bot token:
// 401 for a revoked one, 404 for one it cannot read.
func tokenRefused(err error) bool {
	e, ok := errors.AsType[*APIError](err)
	return ok && (e.Code == http.StatusUnauthorized || e.Code == http.StatusNotFound)
}

// poller is the state of one RunPolling call.
type poller struct {
	a    *Adapter
	host chat.Host
	cfg  PollingConfig
	// webhookSet is true until the webhook is deleted.
	webhookSet bool
	// offset is the first update still to fetch, and confirmed the one
	// Telegram was last told.
	offset, confirmed int64
}

// poll makes one getUpdates call and delivers its updates.
func (p *poller) poll(ctx context.Context) error {
	once := oneshot.Context(ctx) // RunPolling waits out a rate limit itself
	if p.webhookSet {
		if err := p.a.DeleteWebhook(once, p.cfg.DropPendingUpdates); err != nil {
			return err
		}
		p.webhookSet = false
	}
	// The identity tells mentions apart.
	if err := p.a.ensureIdentity(once); err != nil {
		return err
	}
	// Each update is decoded on its own, so that one the adapter cannot
	// read does not hold up those after it.
	var updates []json.RawMessage
	if err := p.getUpdates(once, p.cfg.Limit, p.cfg.Timeout, &updates); err != nil {
		return err
	}
	for _, raw := range updates {
		var id struct {
			UpdateID int64 `json:"update_id"`
		}
		if err := json.Unmarshal(raw, &id); err != nil {
			return fmt.Errorf("telegram: getUpdates returned an update without an ID: %w", err)
		}
		var u Update
		if err := json.Unmarshal(raw, &u); err != nil {
			p.offset = id.UpdateID + 1
			p.host.Logger().ErrorContext(ctx, "telegram: skipped an undecodable update", "update_id", id.UpdateID, "error", err)
			continue
		}
		if err := p.a.dispatch(ctx, p.host, &u); err != nil {
			return fmt.Errorf("telegram: delivering update %d: %w", id.UpdateID, err) // it is fetched again
		}
		p.offset = id.UpdateID + 1
	}
	return nil
}

// confirmTimeout bounds the last call of RunPolling.
const confirmTimeout = 5 * time.Second

// confirm tells Telegram which updates were delivered since the last call,
// which would otherwise be sent again to the next process. ctx has usually
// ended.
func (p *poller) confirm(ctx context.Context) {
	if p.offset == p.confirmed {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), confirmTimeout)
	defer cancel()
	if err := p.getUpdates(oneshot.Context(ctx), 1, 0, nil); err != nil {
		p.host.Logger().WarnContext(ctx, "telegram: could not confirm the last updates; they will be delivered again", "error", err)
	}
}

func (p *poller) getUpdates(ctx context.Context, limit int, timeout time.Duration, out any) error {
	// The call itself waits up to timeout, so its deadline goes beyond it,
	// and beyond the HTTP client's.
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	client := *p.a.http
	client.Timeout = 0
	params := map[string]any{"offset": p.offset, "limit": limit, "timeout": int(timeout / time.Second)}
	if len(p.cfg.AllowedUpdates) > 0 {
		params["allowed_updates"] = p.cfg.AllowedUpdates
	}
	offset := p.offset
	if err := p.a.callWith(ctx, &client, "getUpdates", params, out); err != nil {
		return err
	}
	p.confirmed = offset
	return nil
}

// DeleteWebhook removes the bot's webhook, as polling needs.
// dropPending discards the updates waiting for delivery.
func (a *Adapter) DeleteWebhook(ctx context.Context, dropPending bool) error {
	return a.call(ctx, "deleteWebhook", map[string]any{"drop_pending_updates": dropPending}, nil)
}

// WebhookInfo returns the bot's webhook registration. Its URL is empty when
// no webhook is set and the bot must poll.
func (a *Adapter) WebhookInfo(ctx context.Context) (*WebhookInfo, error) {
	var info WebhookInfo
	if err := a.call(ctx, "getWebhookInfo", nil, &info); err != nil {
		return nil, err
	}
	return &info, nil
}
