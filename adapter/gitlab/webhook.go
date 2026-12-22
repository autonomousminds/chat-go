package gitlab

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

const (
	// maxWebhookSize caps the body of a webhook request.
	maxWebhookSize = 25 << 20
	// signatureTolerance is how far a signed request's timestamp may be
	// from now.
	signatureTolerance = 5 * time.Minute
)

// ServeHTTP implements http.Handler for the webhook. It verifies the
// request and delivers new public comments on merge requests and issues
// (Note Hook) and reactions to them (Emoji Hook). Other events are
// acknowledged and ignored.
//
// See https://docs.gitlab.com/user/project/integrations/webhook_events/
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
	if !a.verify(r, body) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	// Other events have fields of other types, and GitLab disables a webhook
	// that keeps refusing them.
	event := r.Header.Get("X-Gitlab-Event")
	if event != "Note Hook" && event != "Emoji Hook" {
		w.WriteHeader(http.StatusOK)
		return
	}
	var p webhookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	host, err := a.hostOrErr()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	switch {
	case event == "Note Hook" && p.ObjectKind == "note":
		err = a.note(ctx, host, &p)
	case event == "Emoji Hook" && p.ObjectKind == "emoji":
		err = a.award(ctx, host, &p, deliveryID(r.Header))
	}
	if err != nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// note delivers a newly created public comment that the bot did not write.
func (a *Adapter) note(ctx context.Context, host chat.Host, p *webhookPayload) error {
	attrs := &p.ObjectAttributes
	if attrs.Action != "" && attrs.Action != "create" || attrs.System {
		return nil
	}
	// A reply to an internal note or a confidential issue could show it
	// to people who cannot see it.
	if attrs.Internal || attrs.Confidential || p.EventType == "confidential_note" || p.Issue != nil && p.Issue.Confidential {
		return nil
	}
	t, ok := noteable(attrs.NoteableType, p)
	if !ok {
		return nil
	}
	if !a.identify(ctx, host) || a.isSelf(p.User) {
		return nil
	}
	t.DiscussionID = attrs.DiscussionID
	raw := &RawMessage{
		Note: Note{
			ID: attrs.ID, Body: attrs.Note, Author: p.User,
			CreatedAt: attrs.CreatedAt, UpdatedAt: attrs.UpdatedAt,
			System: attrs.System, Type: attrs.Type, Internal: attrs.Internal,
			DiscussionID: attrs.DiscussionID, NoteableType: attrs.NoteableType, NoteableIID: t.IID,
		},
		ProjectID: t.ProjectID, NoteableType: t.noteableType(), NoteableIID: t.IID, DiscussionID: t.DiscussionID,
	}
	m := a.ParseRaw(raw)
	return host.ProcessMessage(ctx, a, m.ThreadID, m)
}

// award delivers a reaction given to or taken from a public comment by
// someone other than the bot.
func (a *Adapter) award(ctx context.Context, host chat.Host, p *webhookPayload, deliveryID string) error {
	attrs := &p.ObjectAttributes
	n := p.Note
	if attrs.AwardableType != "Note" || n == nil || n.Internal || n.Confidential || p.Issue != nil && p.Issue.Confidential {
		return nil
	}
	t, ok := noteable(n.NoteableType, p)
	if !ok || !a.identify(ctx, host) || a.isSelf(p.User) {
		return nil
	}
	t.DiscussionID = n.DiscussionID
	return host.ProcessReaction(ctx, chat.ReactionEvent{
		Adapter:    a,
		ThreadID:   t.String(),
		MessageID:  strconv.FormatInt(n.ID, 10),
		Emoji:      a.fromAward(attrs.Name),
		RawEmoji:   attrs.Name,
		Added:      p.EventType == "award",
		User:       a.author(p.User),
		Raw:        p,
		DeliveryID: deliveryID,
	})
}

// deliveryID is the ID that GitLab gives a webhook and each retry of it, or
// "" from GitLab before 17.4. Idempotency-Key is its older name.
//
// See https://docs.gitlab.com/user/project/integrations/webhooks/#delivery-headers
func deliveryID(h http.Header) string {
	return cmp.Or(h.Get("Webhook-Id"), h.Get("Idempotency-Key"))
}

// identify makes sure the bot can tell its own comments before one is
// delivered, retrying GET /user while its ID or username is unknown.
func (a *Adapter) identify(ctx context.Context, host chat.Host) bool {
	if err := a.detectBotUser(ctx); err != nil {
		host.Logger().WarnContext(ctx, "gitlab: could not learn the bot user", "error", err)
	}
	if !a.knowsItself() {
		host.Logger().WarnContext(ctx, "gitlab: ignoring a comment, as the bot cannot tell its own; set Config.BotUserID")
		return false
	}
	return true
}

// noteable is the thread of a merge request or issue note.
func noteable(kind string, p *webhookPayload) (ThreadID, bool) {
	switch {
	case kind == "MergeRequest" && p.MergeRequest != nil:
		return ThreadID{ProjectID: p.projectID(), MergeRequest: true, IID: p.MergeRequest.IID}, true
	case kind == "Issue" && p.Issue != nil:
		return ThreadID{ProjectID: p.projectID(), IID: p.Issue.IID}, true
	}
	return ThreadID{}, false
}

// verify checks a request: by Config.VerifyWebhook, by its Standard
// Webhooks signature, or by its secret token.
func (a *Adapter) verify(r *http.Request, body []byte) bool {
	if a.cfg.VerifyWebhook != nil {
		r.Body = io.NopCloser(bytes.NewReader(body))
		return a.cfg.VerifyWebhook(r, body) == nil
	}
	if sig := r.Header.Get("Webhook-Signature"); a.signingKey != nil && sig != "" {
		return a.verifySignature(body, r.Header.Get("Webhook-Id"), r.Header.Get("Webhook-Timestamp"), sig)
	}
	if a.cfg.SecretToken != "" {
		// Hashing both makes the comparison constant-time whatever their
		// lengths.
		got := sha256.Sum256([]byte(r.Header.Get("X-Gitlab-Token")))
		return r.Header.Get("X-Gitlab-Token") != "" && subtle.ConstantTimeCompare(got[:], a.secretHash[:]) == 1
	}
	return false
}

// verifySignature checks a Standard Webhooks signature: HMAC-SHA256 of
// "{id}.{timestamp}.{body}", with a timestamp within five minutes.
//
// See https://docs.gitlab.com/user/project/integrations/webhooks/#signing-tokens
func (a *Adapter) verifySignature(body []byte, id, timestamp, header string) bool {
	if id == "" || timestamp == "" {
		return false
	}
	secs, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	if d := a.now().Sub(time.Unix(secs, 0)); d > signatureTolerance || d < -signatureTolerance {
		return false
	}
	mac := hmac.New(sha256.New, a.signingKey)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(body)
	want := []byte("v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	for candidate := range strings.SplitSeq(header, " ") {
		if hmac.Equal([]byte(candidate), want) {
			return true
		}
	}
	return false
}
