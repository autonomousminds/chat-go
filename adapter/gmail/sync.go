package gmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/insist"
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
		refs, cursor, err := a.changed(ctx, start)
		if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.NotFound() {
			refs, cursor, err = a.labelled(ctx)
		}
		if err != nil {
			return err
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

// changed returns the messages that got the label since start, each once, and
// the cursor after them.
func (a *Adapter) changed(ctx context.Context, start string) (refs []Reference, cursor string, err error) {
	seen := map[string]bool{}
	add := func(r Reference) {
		if !seen[r.ID] {
			seen[r.ID] = true
			refs = append(refs, r)
		}
	}
	err = eachPage(func(token string) (string, error) {
		h, err := a.client.History(ctx, HistoryOptions{StartHistoryID: start, PageToken: token, LabelID: a.cfg.LabelID})
		if err != nil {
			return "", err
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
		cursor = h.HistoryID
		return h.NextPageToken, nil
	})
	return refs, cursor, err
}

// labelled returns every message that has the label now, for a cursor that
// Gmail's history no longer reaches, and the cursor from before it looked.
func (a *Adapter) labelled(ctx context.Context) (refs []Reference, cursor string, err error) {
	p, err := a.client.Profile(ctx)
	if err != nil {
		return nil, "", err
	}
	err = eachPage(func(token string) (string, error) {
		l, err := a.client.ListMessages(ctx, ListOptions{LabelID: a.cfg.LabelID, PageToken: token})
		if err != nil {
			return "", err
		}
		refs = append(refs, l.Messages...)
		return l.NextPageToken, nil
	})
	return refs, p.HistoryID, err
}

// eachPage calls fetch for each page of a list, with the token of that page,
// until fetch returns no token for a next one.
func eachPage(fetch func(token string) (next string, err error)) error {
	seen := map[string]bool{}
	token := ""
	for {
		next, err := fetch(token)
		if err != nil || next == "" {
			return err
		}
		if seen[next] {
			return errors.New("gmail: paging repeated a page token")
		}
		seen[next] = true
		token = next
	}
}

// handoff delivers the newest deliverable message of each conversation
// among refs, and marks the older selected ones as delivered.
func (a *Adapter) handoff(ctx context.Context, refs []Reference) error {
	var threads []string
	selected := map[string][]string{} // message IDs by thread
	for _, r := range refs {
		if err := a.guard(ctx); err != nil {
			return err
		}
		handled, err := a.handled(ctx, r.ID)
		if err != nil {
			return err
		}
		if handled || slices.Contains(selected[r.ThreadID], r.ID) {
			continue
		}
		if selected[r.ThreadID] == nil {
			threads = append(threads, r.ThreadID)
		}
		selected[r.ThreadID] = append(selected[r.ThreadID], r.ID)
	}
	for _, threadID := range threads {
		ids, err := a.oldestFirst(ctx, threadID, selected[threadID])
		if err != nil {
			return err
		}
		if err := a.deliverNewest(ctx, threadID, ids); err != nil {
			return err
		}
	}
	return nil
}

// oldestFirst puts the messages ids of a thread in the order of the
// conversation: history has them in the order of mailbox changes. Messages
// that are gone are left out.
func (a *Adapter) oldestFirst(ctx context.Context, threadID string, ids []string) ([]string, error) {
	if len(ids) < 2 {
		return ids, nil
	}
	th, err := a.client.Thread(ctx, threadID)
	if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.NotFound() {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ordered []string
	for _, m := range th.Messages {
		if slices.Contains(ids, m.ID) {
			ordered = append(ordered, m.ID)
		}
	}
	return ordered, nil
}

// deliverNewest delivers the last of a thread's messages ids that can be
// delivered, and marks those before it as delivered.
func (a *Adapter) deliverNewest(ctx context.Context, threadID string, ids []string) error {
	for i, id := range slices.Backward(ids) {
		done, err := a.deliver(ctx, Reference{ID: id, ThreadID: threadID}, ids[:i])
		if err != nil || done {
			return err
		}
	}
	return nil
}

// deliver hands one message to the Chat, in place of the older ones of its
// thread. It reports false, so that the next older message is tried, when the
// message is gone, no longer selected or already handled; and true once it is
// delivered or recorded as failed.
func (a *Adapter) deliver(ctx context.Context, ref Reference, older []string) (bool, error) {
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
		return true, a.fail(ctx, ref, older, "size")
	case err != nil:
		return false, err
	}
	if !a.selected(m.LabelIDs) {
		return false, nil
	}
	e, err := ParseMessage(m)
	switch {
	case errors.Is(err, ErrTooLarge):
		return true, a.fail(ctx, ref, older, "size")
	case errors.Is(err, ErrFormat):
		return true, a.fail(ctx, ref, older, "format")
	case err != nil:
		return false, err
	}
	if err := a.pass(ctx, older); err != nil {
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
	if err := host.ProcessMessage(ctx, a, msg.ThreadID, msg); err != nil {
		return false, err
	}
	return true, a.record(ctx, "delivered:"+ref.ID, json.RawMessage("true"))
}

// fail records that a message cannot be handed off, and logs its IDs and
// the reason without its content.
func (a *Adapter) fail(ctx context.Context, ref Reference, older []string, reason string) error {
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	if err := a.pass(ctx, older); err != nil {
		return err
	}
	if err := a.record(ctx, "failed:"+ref.ID, jsonString(reason)); err != nil {
		return err
	}
	host.Logger().ErrorContext(ctx, "gmail: message not handed off; it will not be retried",
		"messageId", ref.ID, "threadId", ref.ThreadID, "reason", reason)
	return nil
}

// pass marks the messages ids as delivered, for a newer one of their thread
// that stands for them. It comes before the newer one is handed off: a run that
// stops in between has done nothing that the next one would repeat, and leaves
// none of ids for it to hand off instead.
func (a *Adapter) pass(ctx context.Context, ids []string) error {
	for _, id := range ids {
		if err := a.record(ctx, "delivered:"+id, json.RawMessage("true")); err != nil {
			return err
		}
	}
	return nil
}

// record saves a receipt, with several tries. The next run may start long after
// this one, when the Chat has forgotten the message and would handle it again.
func (a *Adapter) record(ctx context.Context, receipt string, value json.RawMessage) error {
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	_, err = insist.On(ctx, func(err error) {
		host.Logger().WarnContext(ctx, "gmail: trying to save a receipt again", "error", err)
	}, func() (struct{}, error) {
		if err := a.guard(ctx); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, host.State().Set(ctx, a.syncKey(receipt), value, 0)
	})
	return err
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
