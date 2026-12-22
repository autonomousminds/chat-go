package gmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// Lock timings of a synchronization: the lock lives a minute and is
// renewed every 15 seconds while the run lasts.
const (
	syncLockTTL   = time.Minute
	syncLockRenew = 15 * time.Second
)

// excludedLabels are never handed off: the bot's own mail, drafts, spam and
// trash.
var excludedLabels = append([]string{sentLabel}, hiddenLabels...)

// hiddenLabels are on the messages Gmail does not show in a conversation, or
// that are not sent yet.
var hiddenLabels = []string{"DRAFT", "TRASH", "SPAM"}

// sentLabel is on the mail the mailbox itself sent.
const sentLabel = "SENT"

// Watch registers or renews the mailbox's push notifications for
// Config.LabelID to Config.TopicName, and returns Google's watch. The
// first Watch saves the mailbox's cursor, so mail labelled before it is
// not handed off; a renewal keeps the saved cursor. Google asks for
// renewal daily and requires it at least every seven days. Watch checks
// that the token belongs to Config.Mailbox.
func (a *Adapter) Watch(ctx context.Context) (*Watch, error) {
	if !topicPattern.MatchString(a.cfg.TopicName) {
		return nil, fmt.Errorf("gmail: Config.TopicName %q is not projects/{project}/topics/{name}", a.cfg.TopicName)
	}
	var w *Watch
	err := a.exclusive(ctx, func(ctx context.Context) error {
		p, err := a.client.Profile(ctx)
		if err != nil {
			return err
		}
		if p.EmailAddress != a.mailbox {
			return fmt.Errorf("gmail: the token is for %s, not the configured mailbox %s", p.EmailAddress, a.mailbox)
		}
		if w, err = a.client.Watch(ctx, a.cfg.TopicName, a.cfg.LabelID); err != nil {
			return err
		}
		if err := a.guard(ctx); err != nil {
			return err
		}
		host, err := a.hostOf()
		if err != nil {
			return err
		}
		if _, err := host.State().SetIfNotExists(ctx, a.syncKey("cursor"), jsonString(w.HistoryID), 0); err != nil {
			return err
		}
		return host.State().Set(ctx, a.syncKey("expiration"), jsonString(w.Expiration), 0)
	})
	return w, err
}

// Sync reads the mailbox's changes since the saved cursor and hands off
// the newly labelled email, then saves the new cursor. Of several selected
// emails in one conversation, only the newest is handed off; the older
// ones stay in its history. Each email is handed off at most once, even
// when its label is removed and added again.
//
// An email over the size limit or that cannot be parsed is recorded as
// failed, logged with its IDs and skipped, and is not fetched again. Any
// other error stops the run without saving the cursor. When the cursor has
// expired, Sync scans the mail that has the label now. Run it after each
// notification, which ServeHTTP does, and periodically.
func (a *Adapter) Sync(ctx context.Context) error {
	return a.exclusive(ctx, func(ctx context.Context) error {
		host, err := a.hostOf()
		if err != nil {
			return err
		}
		var start string
		raw, err := host.State().Get(ctx, a.syncKey("cursor"))
		if err != nil {
			return err
		}
		if raw == nil || json.Unmarshal(raw, &start) != nil || !validHistoryID(start) {
			return ErrNotWatched
		}
		var refs []Reference
		seen := map[string]bool{}
		add := func(r Reference) {
			if !seen[r.ID] {
				seen[r.ID] = true
				refs = append(refs, r)
			}
		}
		var cursor, pageToken string
		pages := map[string]bool{}
		for {
			h, err := a.client.History(ctx, HistoryOptions{StartHistoryID: start, PageToken: pageToken, LabelID: a.cfg.LabelID})
			if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.NotFound() {
				return a.rescan(ctx)
			}
			if err != nil {
				return err
			}
			for _, change := range h.History {
				for _, m := range change.MessagesAdded {
					add(m.Message)
				}
				for _, l := range change.LabelsAdded {
					if slices.Contains(l.LabelIDs, a.cfg.LabelID) {
						add(l.Message)
					}
				}
			}
			cursor, pageToken = h.HistoryID, h.NextPageToken
			if pageToken == "" {
				break
			}
			if pages[pageToken] {
				return errors.New("gmail: history paging repeated a page token")
			}
			pages[pageToken] = true
		}
		if err := a.handoff(ctx, refs); err != nil {
			return err
		}
		if err := a.guard(ctx); err != nil {
			return err
		}
		return host.State().Set(ctx, a.syncKey("cursor"), jsonString(cursor), 0)
	})
}

// rescan hands off every message that has the label now, for a cursor
// Gmail's history no longer reaches, and saves the cursor from before the
// scan.
func (a *Adapter) rescan(ctx context.Context) error {
	p, err := a.client.Profile(ctx)
	if err != nil {
		return err
	}
	var refs []Reference
	pageToken := ""
	pages := map[string]bool{}
	for {
		l, err := a.client.ListMessages(ctx, ListOptions{LabelID: a.cfg.LabelID, PageToken: pageToken})
		if err != nil {
			return err
		}
		refs = append(refs, l.Messages...)
		if pageToken = l.NextPageToken; pageToken == "" {
			break
		}
		if pages[pageToken] {
			return errors.New("gmail: message paging repeated a page token")
		}
		pages[pageToken] = true
	}
	if err := a.handoff(ctx, refs); err != nil {
		return err
	}
	if err := a.guard(ctx); err != nil {
		return err
	}
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	return host.State().Set(ctx, a.syncKey("cursor"), jsonString(p.HistoryID), 0)
}

// handoff delivers the newest deliverable message of each conversation
// among refs, and marks the older selected ones as delivered.
func (a *Adapter) handoff(ctx context.Context, refs []Reference) error {
	var order []string
	selected := map[string]map[string]bool{}
	for _, r := range refs {
		if err := a.guard(ctx); err != nil {
			return err
		}
		handled, err := a.handled(ctx, r.ID)
		if err != nil {
			return err
		}
		if handled {
			continue
		}
		if selected[r.ThreadID] == nil {
			selected[r.ThreadID] = map[string]bool{}
			order = append(order, r.ThreadID)
		}
		selected[r.ThreadID][r.ID] = true
	}
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	for _, threadID := range order {
		ids := make([]string, 0, len(selected[threadID]))
		for id := range selected[threadID] {
			ids = append(ids, id)
		}
		if len(ids) > 1 {
			// History is in the order of mailbox changes, not of the
			// conversation, so read the thread's order.
			th, err := a.client.Thread(ctx, threadID)
			if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.NotFound() {
				continue
			}
			if err != nil {
				return err
			}
			ids = ids[:0]
			for _, m := range th.Messages {
				if selected[threadID][m.ID] {
					ids = append(ids, m.ID)
				}
			}
		}
		for i := len(ids) - 1; i >= 0; i-- {
			done, err := a.deliver(ctx, Reference{ID: ids[i], ThreadID: threadID})
			if err != nil {
				return err
			}
			if !done {
				continue
			}
			for _, older := range ids[:i] {
				if err := a.guard(ctx); err != nil {
					return err
				}
				if err := host.State().Set(ctx, a.syncKey("delivered:"+older), json.RawMessage("true"), 0); err != nil {
					return err
				}
			}
			break
		}
	}
	return nil
}

// deliver hands one message to the Chat. It reports false, so that the
// next older message is tried, when the message is gone, no longer
// selected or already handled; and true once it is delivered or recorded
// as failed.
func (a *Adapter) deliver(ctx context.Context, ref Reference) (bool, error) {
	if err := a.guard(ctx); err != nil {
		return false, err
	}
	if handled, err := a.handled(ctx, ref.ID); err != nil || handled {
		return false, err
	}
	labels, err := a.client.MessageLabels(ctx, ref.ID)
	if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.NotFound() {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !a.selected(labels.LabelIDs) {
		return false, nil
	}
	if err := a.guard(ctx); err != nil {
		return false, err
	}
	m, err := a.client.Message(ctx, ref.ID)
	switch apiErr, ok := errors.AsType[*APIError](err); {
	case ok && apiErr.NotFound():
		return false, nil
	case errors.Is(err, ErrTooLarge):
		return true, a.fail(ctx, ref, "size")
	case err != nil:
		return false, err
	}
	if !a.selected(m.LabelIDs) {
		return false, nil
	}
	e, err := ParseMessage(m)
	switch {
	case errors.Is(err, ErrTooLarge):
		return true, a.fail(ctx, ref, "size")
	case errors.Is(err, ErrFormat):
		return true, a.fail(ctx, ref, "format")
	case err != nil:
		return false, err
	}
	if err := a.guard(ctx); err != nil {
		return false, err
	}
	host, err := a.hostOf()
	if err != nil {
		return false, err
	}
	msg := a.parseMessage(e)
	msg.IsMention, msg.MentionChecked = true, true
	host.ProcessMessage(ctx, a, msg.ThreadID, msg)
	if err := a.guard(ctx); err != nil {
		return false, err
	}
	return true, host.State().Set(ctx, a.syncKey("delivered:"+ref.ID), json.RawMessage("true"), 0)
}

// fail records that a message cannot be handed off, and logs its IDs and
// the reason without its content.
func (a *Adapter) fail(ctx context.Context, ref Reference, reason string) error {
	if err := a.guard(ctx); err != nil {
		return err
	}
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	if err := host.State().Set(ctx, a.syncKey("failed:"+ref.ID), jsonString(reason), 0); err != nil {
		return err
	}
	host.Logger().ErrorContext(ctx, "gmail: message not handed off; it will not be retried",
		"messageId", ref.ID, "threadId", ref.ThreadID, "reason", reason)
	return nil
}

func (a *Adapter) handled(ctx context.Context, id string) (bool, error) {
	host, err := a.hostOf()
	if err != nil {
		return false, err
	}
	for _, kind := range []string{"delivered:", "failed:"} {
		v, err := host.State().Get(ctx, a.syncKey(kind+id))
		if err != nil {
			return false, err
		}
		if v != nil && string(v) != "null" && string(v) != "false" && string(v) != `""` {
			return true, nil
		}
	}
	return false, nil
}

func (a *Adapter) selected(labels []string) bool {
	r := Reference{LabelIDs: labels}
	return r.hasLabel([]string{a.cfg.LabelID}) && !r.hasLabel(excludedLabels)
}

// hasLabel reports whether r has any of labels.
func (r Reference) hasLabel(labels []string) bool {
	return slices.ContainsFunc(labels, func(l string) bool { return slices.Contains(r.LabelIDs, l) })
}

// exclusive runs fn holding the mailbox's synchronization lock, renewed
// while fn runs. If a renewal fails, fn's context is canceled and the error
// wraps ErrLeaseLost.
func (a *Adapter) exclusive(ctx context.Context, fn func(ctx context.Context) error) error {
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	return host.Do(ctx, func(ctx context.Context) error { return a.locked(ctx, host.State(), fn) })
}

// locked runs fn while it holds the mailbox's lock.
func (a *Adapter) locked(ctx context.Context, state chat.LockStore, fn func(ctx context.Context) error) (err error) {
	lock, err := state.AcquireLock(ctx, a.syncKey(""), syncLockTTL)
	if err != nil {
		return err
	}
	if lock == nil {
		return ErrSyncRunning
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	// Deferred so that a panic does not leave the lock renewed forever.
	defer func() {
		cancel(nil)
		<-done
		if cause := context.Cause(runCtx); err != nil && errors.Is(cause, ErrLeaseLost) && !errors.Is(err, ErrLeaseLost) {
			err = fmt.Errorf("%w: %w", cause, err)
		}
		// Release even when ctx is done, so the next run need not wait out
		// the lock.
		if rerr := state.ReleaseLock(context.WithoutCancel(ctx), lock); err == nil {
			err = rerr
		}
	}()
	go func() {
		defer close(done)
		t := time.NewTicker(syncLockRenew)
		defer t.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-t.C:
				// A store that does not answer must not hide that the lock
				// has lapsed.
				extendCtx, stop := context.WithTimeout(runCtx, syncLockRenew)
				ok, err := state.ExtendLock(extendCtx, lock, syncLockTTL)
				stop()
				if err != nil || !ok {
					cancel(errors.Join(ErrLeaseLost, err))
					return
				}
			}
		}
	}()
	return fn(runCtx)
}

// guard returns the reason a run must stop: its lock was lost or its
// context ended.
func (a *Adapter) guard(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	return context.Cause(ctx)
}

// syncKey is a state key of the mailbox's synchronization for the label,
// "gmail:{mailbox}:sync:{label}" and ":suffix". The keys match the
// TypeScript SDK's.
func (a *Adapter) syncKey(suffix string) string {
	k := a.channel() + ":sync:" + a.cfg.LabelID
	if suffix != "" {
		k += ":" + suffix
	}
	return k
}

func jsonString(s string) json.RawMessage {
	data, _ := json.Marshal(s) // a string always marshals
	return data
}
