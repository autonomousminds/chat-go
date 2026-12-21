package telegram

import (
	"context"
	"errors"
	"slices"
	"time"
)

// PollingConfig configures RunPolling. The zero value polls with
// Telegram's defaults.
type PollingConfig struct {
	// Timeout is how long one getUpdates call waits for updates. Zero means
	// 30 seconds; at most 300.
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
// backoff; it returns early only when Telegram refuses the bot token.
//
// Telegram keeps the position in the update queue: each call confirms the
// updates before it, so a restarted bot continues where it stopped. Run it
// in one process only.
//
// See https://core.telegram.org/bots/api#getupdates
func (a *Adapter) RunPolling(ctx context.Context, cfg PollingConfig) error {
	host := a.hostOrNil()
	if host == nil {
		return errNoHost
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	timeout = min(timeout, 300*time.Second)
	limit := cfg.Limit
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	retry := cfg.RetryDelay
	if retry <= 0 {
		retry = time.Second
	}
	allowed := slices.Clone(cfg.AllowedUpdates)
	if a.cfg.BusinessMode {
		// Without a list Telegram reuses the last one set, which may leave
		// out the business types.
		if len(allowed) == 0 {
			allowed = slices.Clone(defaultUpdates)
		}
		for _, t := range businessUpdates {
			if !slices.Contains(allowed, t) {
				allowed = append(allowed, t)
			}
		}
	}
	if !cfg.KeepWebhook {
		if err := a.DeleteWebhook(ctx, cfg.DropPendingUpdates); err != nil {
			return err
		}
	}

	var offset int64
	failures := 0
	for {
		updates, err := a.getUpdates(ctx, offset, limit, timeout, allowed)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			var api *APIError
			if errors.As(err, &api) && api.Code == 401 {
				return err
			}
			failures++
			wait := min(retry<<min(failures-1, 16), maxPollingBackoff)
			host.Logger().WarnContext(ctx, "telegram: getUpdates failed; retrying", "error", err, "retry_in", wait)
			if err := a.sleep(ctx, wait); err != nil {
				return err
			}
			continue
		}
		failures = 0
		for i := range updates {
			a.dispatch(ctx, host, &updates[i])
			offset = updates[i].UpdateID + 1
		}
	}
}

func (a *Adapter) getUpdates(ctx context.Context, offset int64, limit int, timeout time.Duration, allowed []string) ([]Update, error) {
	// The call itself waits up to timeout, so its deadline goes beyond it.
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	// The identity tells mentions apart; a failure here is retried with the
	// call.
	if err := a.ensureIdentity(ctx); err != nil {
		return nil, err
	}
	p := map[string]any{"offset": offset, "limit": limit, "timeout": int(timeout / time.Second)}
	if len(allowed) > 0 {
		p["allowed_updates"] = allowed
	}
	var updates []Update
	return updates, a.call(ctx, "getUpdates", p, &updates)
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
