package outlook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/insist"
	"github.com/autonomousminds/chat-go/internal/lease"
)

const (
	// receiptTTL is how long an email that was handed off is remembered. Graph
	// may report one again.
	receiptTTL = 30 * 24 * time.Hour
	// giveUpAfter is how long Sync tries an email that it cannot load, while
	// others can be.
	giveUpAfter = 24 * time.Hour
	// rescanMargin is how far before the last Sync the inbox is read again when
	// Graph has forgotten the saved place.
	rescanMargin = time.Hour
	// maxFiltered is how many emails Graph gives at most when it is asked for
	// those since a time.
	maxFiltered = 5000
)

// syncState is the saved place in the inbox's changes.
type syncState struct {
	// Link is Graph's link to the changes after the last Sync. It is empty
	// until the first Sync ends.
	Link string `json:"link,omitempty"`
	// Since is when the last Sync started.
	Since time.Time `json:"since"`
}

// Sync hands the emails that have arrived in the inbox since the last Sync to
// the Chat, oldest first, each once. The first Sync only saves its place, so
// mail from before it is not handed off. Run it every minute or so, and with
// webhooks at least now and then, so that a lost notification is caught up.
//
// Drafts and the mailbox's own emails are skipped. An email that Graph does not
// give, while it gives others, is tried again for a day, then logged and
// skipped. Any other error stops Sync, and the next one goes on from there.
func (a *Adapter) Sync(ctx context.Context) error {
	return a.exclusive(ctx, func(ctx context.Context, host chat.Host) error {
		a.waiting.Store(false) // what is notified from now on may not be in this run
		started := a.now().UTC()
		st, err := a.syncState(ctx, host)
		if err != nil {
			return err
		}
		if st.Since.IsZero() {
			// Saved first, so that mail which arrives before a Sync succeeds is
			// not missed.
			st.Since = started
			if err := a.save(ctx, host, "cursor", st, 0); err != nil {
				return err
			}
		}
		refs, link, err := a.changes(ctx, st)
		if err != nil {
			return err
		}
		complete := true
		for _, r := range refs {
			done, err := a.deliver(ctx, host, r.ID)
			if err != nil {
				return err
			}
			complete = complete && done
		}
		if !complete {
			return nil // the next run sees the same changes again
		}
		if err := lease.Check(ctx); err != nil {
			return err
		}
		return a.save(ctx, host, "cursor", syncState{Link: link, Since: started}, 0)
	})
}

// reference is an email in a list.
type reference struct {
	ID       string    `json:"id"`
	Received time.Time `json:"receivedDateTime"`
	IsDraft  bool      `json:"isDraft"`
	FolderID string    `json:"parentFolderId"`
	Removed  any       `json:"@removed"`
}

// changes returns the emails that arrived in the inbox after st, oldest first,
// and the link to what comes later.
func (a *Adapter) changes(ctx context.Context, st syncState) ([]reference, string, error) {
	if st.Link == "" {
		return a.readChanges(ctx, arrivedSince(st.Since))
	}
	refs, link, err := a.readChanges(ctx, st.Link)
	if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.placeForgotten() {
		since := st.Since.Add(-rescanMargin)
		refs, link, err = a.readChanges(ctx, arrivedSince(since))
		if err == nil && len(refs) >= maxFiltered { // there may be more
			refs, link, err = a.readChanges(ctx, wholeInbox)
			refs = slices.DeleteFunc(refs, func(r reference) bool { return r.Received.Before(since) })
		}
	}
	return refs, link, err
}

const wholeInbox = "/mailFolders/inbox/messages/delta?$select=id,receivedDateTime,isDraft&changeType=created"

func arrivedSince(t time.Time) string {
	return wholeInbox + "&$filter=" + url.QueryEscape("receivedDateTime ge "+t.UTC().Format(time.RFC3339))
}

func (a *Adapter) readChanges(ctx context.Context, path string) (refs []reference, link string, err error) {
	seen := map[string]bool{}
	link, err = each(ctx, a.client, "list changes", path, func(r reference) {
		if r.Removed == nil && !r.IsDraft && !seen[r.ID] {
			seen[r.ID] = true
			refs = append(refs, r)
		}
	})
	if err != nil {
		return nil, "", err
	}
	if link == "" {
		return nil, "", &chat.PlatformError{Adapter: "outlook", Op: "list changes", Err: errors.New("the answer has no link to later changes")}
	}
	sortByTime(refs)
	return refs, link, nil
}

// placeForgotten reports whether Graph no longer knows the place in the
// changes that it was asked to go on from.
func (e *APIError) placeForgotten() bool {
	return e.StatusCode == http.StatusGone || e.StatusCode >= 400 && e.StatusCode < 500 &&
		slices.ContainsFunc([]string{"syncStateNotFound", "syncStateInvalid", "resyncRequired"}, func(code string) bool { return strings.EqualFold(code, e.Code) })
}

// deliver hands one email to the Chat, unless that was done. It reports false
// when the email could not be loaded and should be tried again.
func (a *Adapter) deliver(ctx context.Context, host chat.Host, id string) (bool, error) {
	if err := lease.Check(ctx); err != nil {
		return false, err
	}
	for _, kind := range []string{"delivered:", "failed:"} {
		if v, err := host.State().Get(ctx, a.syncKey(kind+id)); err != nil || v != nil {
			return v != nil, err
		}
	}
	e, err := a.load(ctx, id)
	if err != nil {
		return a.failed(ctx, host, id, err)
	}
	m := a.parse(e)
	if e.IsDraft || m.Author.IsMe {
		return true, nil
	}
	if err := lease.Check(ctx); err != nil {
		return false, err
	}
	if err := host.ProcessMessage(ctx, a, m.ThreadID, m); err != nil {
		return false, err
	}
	return true, a.record(ctx, host, "delivered:"+id)
}

// failed decides what becomes of an email that could not be loaded because of
// err. It returns err when that is not about this email, so that Sync stops.
func (a *Adapter) failed(ctx context.Context, host chat.Host, id string, err error) (bool, error) {
	apiErr, ok := errors.AsType[*APIError](err)
	tooLarge := errors.Is(err, ErrTooLarge)
	switch {
	case ok && apiErr.NotFound():
		return true, nil // deleted, or moved out of the mailbox
	case !tooLarge && (!ok || slices.Contains([]int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable}, apiErr.StatusCode)):
		return false, err
	}
	first := a.now().UTC()
	isNew, serr := host.State().SetIfNotExists(ctx, a.syncKey("failing:"+id), jsonOf(first), receiptTTL)
	if serr != nil {
		return false, serr
	}
	if !isNew {
		raw, serr := host.State().Get(ctx, a.syncKey("failing:"+id))
		if serr != nil {
			return false, serr
		}
		if raw != nil {
			if serr := json.Unmarshal(raw, &first); serr != nil {
				return false, fmt.Errorf("outlook: reading when a message first failed: %w", serr)
			}
		}
	}
	if !tooLarge && a.now().Sub(first) < giveUpAfter {
		host.Logger().WarnContext(ctx, "outlook: message not loaded; trying again later", "messageId", id, "error", err)
		return false, nil
	}
	if err := a.record(ctx, host, "failed:"+id); err != nil {
		return false, err
	}
	host.Logger().ErrorContext(ctx, "outlook: message not handed off; it will not be tried again", "messageId", id, "error", err)
	return true, nil
}

// record saves a receipt, with several tries. The next run may start when the
// Chat has forgotten the message, and would handle it again.
func (a *Adapter) record(ctx context.Context, host chat.Host, receipt string) error {
	_, err := insist.On(ctx, func(err error) {
		host.Logger().WarnContext(ctx, "outlook: trying to save a receipt again", "error", err)
	}, func() (struct{}, error) {
		if err := lease.Check(ctx); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, a.save(ctx, host, receipt, true, receiptTTL)
	})
	return err
}

// exclusive runs work holding the mailbox's lock.
func (a *Adapter) exclusive(ctx context.Context, work func(ctx context.Context, host chat.Host) error) error {
	host, err := a.hostOf()
	if err != nil {
		return err
	}
	return host.Do(ctx, func(ctx context.Context) error {
		l := lease.Lease{Store: host.State(), ID: a.channel() + ":sync", ErrHeld: ErrSyncRunning, ErrLost: ErrLeaseLost}
		return l.Run(ctx, func(ctx context.Context) error { return work(ctx, host) })
	})
}

func (a *Adapter) syncState(ctx context.Context, host chat.Host) (syncState, error) {
	var st syncState
	raw, err := host.State().Get(ctx, a.syncKey("cursor"))
	if err != nil || raw == nil {
		return st, err
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return st, fmt.Errorf("outlook: reading the saved place in the inbox: %w", err)
	}
	return st, nil
}

func (a *Adapter) save(ctx context.Context, host chat.Host, name string, v any, ttl time.Duration) error {
	return host.State().Set(ctx, a.syncKey(name), jsonOf(v), ttl)
}

func (a *Adapter) syncKey(name string) string { return a.channel() + ":sync:" + name }

func sortByTime(refs []reference) {
	slices.SortStableFunc(refs, func(x, y reference) int { return x.Received.Compare(y.Received) })
}

// jsonOf is for values that always marshal: times, strings and booleans.
func jsonOf(v any) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
}
