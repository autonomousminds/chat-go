package linear

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

const (
	// maxWebhookSize caps the body of a webhook request.
	maxWebhookSize = 5 << 20
	// timestampTolerance is how far a signed webhook's timestamp may be
	// from now.
	timestampTolerance = time.Minute
)

// ServeHTTP implements http.Handler for the webhook. It verifies the
// request's Linear-Signature and timestamp, or calls Config.VerifyWebhook,
// then delivers:
//
//   - in ModeComments, new comments on issues, their edits and deletions;
//   - in ModeAgentSessions, the first prompt of a new agent session and
//     each later prompt;
//   - reactions to comments;
//   - in multi-tenant mode, the app's revocation, which deletes the
//     organization's installation.
//
// Other events are acknowledged and ignored.
//
// See https://linear.app/developers/webhooks.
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
	if a.cfg.VerifyWebhook != nil {
		r.Body = io.NopCloser(bytes.NewReader(body))
		if err := a.cfg.VerifyWebhook(r, body); err != nil {
			http.Error(w, "Invalid webhook", http.StatusUnauthorized)
			return
		}
	} else if sig := r.Header.Get("Linear-Signature"); sig == "" {
		http.Error(w, "Missing webhook signature", http.StatusBadRequest)
		return
	} else if !a.validSignature(sig, body) {
		http.Error(w, "Invalid webhook", http.StatusBadRequest)
		return
	}
	var env webhookEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		http.Error(w, "Invalid webhook", http.StatusBadRequest)
		return
	}
	if a.cfg.VerifyWebhook == nil && a.now().Sub(time.UnixMilli(env.WebhookTimestamp)).Abs() > timestampTolerance {
		// Also when the timestamp is missing: Linear signs one into every
		// webhook.
		http.Error(w, "Invalid webhook", http.StatusBadRequest)
		return
	}
	host, err := a.hostOrErr()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if err := a.dispatch(r.Context(), host, env, body, r.Header.Get("Linear-Delivery")); err != nil {
		host.Logger().ErrorContext(r.Context(), "linear: handling webhook", "type", env.Type, "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// validSignature checks sig, the hex HMAC-SHA256 of body with the webhook
// secret.
func (a *Adapter) validSignature(sig string, body []byte) bool {
	got, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(a.cfg.WebhookSecret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// dispatch delivers a verified webhook, which deliveryID identifies.
func (a *Adapter) dispatch(ctx context.Context, host chat.Host, env webhookEnvelope, body []byte, deliveryID string) error {
	if env.Type == "OAuthApp" {
		if env.Action == "revoked" && a.multiTenant() {
			return a.DeleteInstallation(ctx, env.OrganizationID)
		}
		return nil
	}
	if env.Type != "Comment" && env.Type != "AgentSessionEvent" && env.Type != "Reaction" {
		return nil
	}
	ctx, ok, err := a.webhookTenant(ctx, host, env.OrganizationID)
	if err != nil || !ok {
		return err
	}
	switch env.Type {
	case "Comment":
		if a.mode != ModeComments {
			return nil
		}
		var e commentEvent
		if err := json.Unmarshal(body, &e); err != nil {
			return fmt.Errorf("decoding comment event: %w", err)
		}
		return a.onComment(ctx, host, &e, json.RawMessage(body))
	case "AgentSessionEvent":
		if a.mode != ModeAgentSessions {
			host.Logger().WarnContext(ctx, "linear: ignoring an agent session event; set Mode to ModeAgentSessions to take part in agent sessions")
			return nil
		}
		var e sessionEvent
		if err := json.Unmarshal(body, &e); err != nil {
			return fmt.Errorf("decoding agent session event: %w", err)
		}
		return a.onSession(ctx, host, &e)
	case "Reaction":
		var e reactionEvent
		if err := json.Unmarshal(body, &e); err != nil {
			return fmt.Errorf("decoding reaction event: %w", err)
		}
		a.onReaction(ctx, host, &e, json.RawMessage(body), deliveryID)
	}
	return nil
}

// webhookTenant returns a context that acts for the organization a webhook
// came from. It reports false, to acknowledge and drop the webhook, when a
// multi-tenant app has no installation there.
func (a *Adapter) webhookTenant(ctx context.Context, host chat.Host, orgID string) (context.Context, bool, error) {
	if !a.multiTenant() {
		if a.BotUserID() == "" {
			// Learning the bot failed at Initialize. Without it the bot
			// would answer its own comments, so the webhook fails and
			// Linear retries it.
			if err := a.learnIdentity(ctx); err != nil {
				return ctx, false, fmt.Errorf("learning the bot user: %w", err)
			}
		}
		ctx, err := a.ForOrganization(ctx, orgID)
		return ctx, true, err
	}
	ctx, err := a.ForOrganization(ctx, orgID)
	if err == nil {
		return ctx, true, nil
	}
	if !errors.Is(err, ErrNoInstallation) {
		return ctx, false, err
	}
	host.Logger().WarnContext(ctx, "linear: no installation for the organization; ignoring its webhook", "organization", orgID)
	return ctx, false, nil
}

// onComment delivers a comment's creation, edit or deletion.
func (a *Adapter) onComment(ctx context.Context, host chat.Host, e *commentEvent, raw json.RawMessage) error {
	switch e.Action {
	case "create":
		if e.Data.User == nil {
			return nil
		}
		if m := a.commentEventMessage(ctx, e); m != nil {
			return host.ProcessMessage(ctx, a, m.ThreadID, m)
		}
	case "update":
		var before *string
		if json.Unmarshal(e.UpdatedFrom["body"], &before) != nil || before == nil || e.Data.Body == nil || *before == *e.Data.Body {
			// Resolving or reacting to a comment also updates it.
			return nil //nolint:nilerr // no text before means no edit
		}
		m := a.commentEventMessage(ctx, e)
		if m == nil {
			return nil
		}
		old := *m.Raw.(*RawMessage)
		old.Comment.Body = *before
		old.Comment.UpdatedAt = previousEdit(e)
		host.ProcessMessageUpdated(ctx, a, m.ThreadID, m, a.message(ctx, &old))
	case "remove":
		if e.Data.IssueID == "" || e.Data.ID == "" {
			return nil
		}
		t := ThreadID{IssueID: e.Data.IssueID, CommentID: cmp.Or(e.Data.ParentID, e.Data.ID)}
		host.ProcessMessageDeleted(ctx, chat.MessageDeletedEvent{
			Adapter:         a,
			ThreadID:        t.String(),
			ChannelID:       ThreadID{IssueID: t.IssueID}.String(),
			MessageID:       e.Data.ID,
			DeletedAt:       e.CreatedAt,
			PreviousMessage: a.commentEventMessage(ctx, e),
			Raw:             raw,
		})
	}
	return nil
}

// previousEdit is when the text an update replaced was last edited.
func previousEdit(e *commentEvent) time.Time {
	raw, ok := e.UpdatedFrom["editedAt"]
	if ok && string(raw) == "null" {
		// It had never been edited.
		return e.Data.CreatedAt
	}
	for _, field := range []string{"editedAt", "updatedAt"} {
		var t time.Time
		if json.Unmarshal(e.UpdatedFrom[field], &t) == nil && !t.IsZero() {
			return t
		}
	}
	return e.Data.CreatedAt
}

// commentEventMessage is the message of a comment webhook, or nil when it
// is not an issue comment with an author and a body.
func (a *Adapter) commentEventMessage(ctx context.Context, e *commentEvent) *chat.Message {
	d := &e.Data
	userID := d.UserID
	if d.User != nil {
		userID = d.User.ID
	}
	if d.IssueID == "" || userID == "" || d.Body == nil {
		return nil
	}
	actor := Actor{Type: "user", ID: userID, DisplayName: userID, FullName: userID}
	if d.User != nil {
		actor = webhookActor(*d.User)
	}
	updated := d.UpdatedAt
	if d.EditedAt != nil {
		updated = *d.EditedAt
	}
	return a.message(ctx, &RawMessage{
		Kind:           kindComment,
		OrganizationID: e.OrganizationID,
		Comment: CommentData{
			ID: d.ID, Body: *d.Body, IssueID: d.IssueID, ParentID: d.ParentID,
			User: actor, CreatedAt: d.CreatedAt, UpdatedAt: updated, URL: e.URL,
		},
	})
}

// onSession delivers the prompt that opened an agent session, or a later
// one.
func (a *Adapter) onSession(ctx context.Context, host chat.Host, e *sessionEvent) error {
	s := &e.AgentSession
	issueID := cmp.Or(s.IssueID, s.Issue.id())
	if issueID == "" {
		return nil
	}
	raw := &RawMessage{
		Kind:                      kindSessionEntry,
		OrganizationID:            e.OrganizationID,
		AgentSessionID:            s.ID,
		AgentSessionPromptContext: e.PromptContext,
	}
	switch e.Action {
	case "created":
		if bot := a.identityOf(ctx).botUserID; s.AppUserID != bot {
			host.Logger().WarnContext(ctx, "linear: ignoring an agent session of another app", "session", s.ID, "app_user", s.AppUserID)
			return nil
		}
		c := CommentData{ID: "agent-session-" + s.ID, Body: e.PromptContext}
		if s.Comment != nil {
			c.ID, c.Body = s.Comment.ID, s.Comment.Body
		}
		c.User = Actor{Type: "bot", ID: "linear-automation", DisplayName: "Linear automation", FullName: "Linear automation"}
		if s.Creator != nil {
			c.User = webhookActor(*s.Creator)
		}
		c.IssueID, c.CreatedAt, c.UpdatedAt, c.URL = issueID, e.CreatedAt, e.CreatedAt, s.URL
		raw.Comment = c
	case "prompted":
		act := e.AgentActivity
		if act == nil {
			host.Logger().WarnContext(ctx, "linear: prompted agent session event has no activity", "session", s.ID)
			return nil
		}
		if act.Signal == "stop" {
			host.Go(ctx, func(ctx context.Context) error { return a.stopSession(ctx, host, issueID, s.ID) })
			return nil
		}
		raw.Comment = CommentData{
			ID: cmp.Or(act.SourceCommentID, act.ID), Body: act.Content.Body, IssueID: issueID,
			User: webhookActor(act.User), CreatedAt: act.CreatedAt, UpdatedAt: act.CreatedAt, URL: s.URL,
		}
		if s.Comment != nil {
			raw.Comment.ParentID = s.Comment.ID
		}
	default:
		return nil
	}
	m := a.message(ctx, raw)
	return host.ProcessMessage(ctx, a, m.ThreadID, m)
}

// stopSession cancels the reply running in an agent session and confirms
// it, as Linear asks of agents.
//
// See https://linear.app/developers/agent-signals.
func (a *Adapter) stopSession(ctx context.Context, host chat.Host, issueID, sessionID string) error {
	threadID := ThreadID{IssueID: issueID, AgentSessionID: sessionID}.String()
	if err := host.AbortTurn(ctx, threadID); err != nil {
		return fmt.Errorf("linear: stopping agent session %s: %w", sessionID, err)
	}
	_, err := a.createActivity(ctx, sessionID, bodyContent("response", "Stopped."), false)
	return err
}

// onReaction delivers a reaction to a comment. The webhook does not say
// which issue the comment is on, so it is looked up in the background.
func (a *Adapter) onReaction(ctx context.Context, host chat.Host, e *reactionEvent, raw json.RawMessage, deliveryID string) {
	d := &e.Data
	if d.CommentID == "" || (e.Action != "create" && e.Action != "remove") {
		return
	}
	id := cmp.Or(d.UserID, d.ExternalUserID)
	user := chat.Author{UserID: id, UserName: id, FullName: id, IsBot: chat.BotUnknown}
	if d.User != nil {
		actor := webhookActor(*d.User)
		user = chat.Author{UserID: actor.ID, UserName: actor.DisplayName, FullName: actor.FullName, Email: actor.Email, IsBot: chat.NotBot}
	}
	user.IsMe = user.UserID != "" && user.UserID == a.identityOf(ctx).botUserID
	host.Go(ctx, func(ctx context.Context) error {
		c, err := a.comment(ctx, d.CommentID)
		if errors.Is(err, ErrNotInThread) {
			// The comment has been deleted since.
			return nil
		}
		if err != nil {
			return fmt.Errorf("linear: looking up the comment of a reaction: %w", err)
		}
		if c.issueID() == "" {
			return nil
		}
		t := ThreadID{IssueID: c.issueID(), CommentID: cmp.Or(c.parentID(), c.ID)}
		_ = host.ProcessReaction(ctx, chat.ReactionEvent{
			Adapter:    a,
			ThreadID:   t.String(),
			MessageID:  c.ID,
			Emoji:      a.fromReaction(d.Emoji),
			RawEmoji:   d.Emoji,
			Added:      e.Action == "create",
			User:       user,
			Raw:        raw,
			DeliveryID: deliveryID,
		}) // a failure went to Config.OnError
		return nil
	})
}

// webhookActor is the author of a comment from its webhook user.
func webhookActor(u webhookUser) Actor {
	name := userNameFromProfile(u.URL)
	if name == "" {
		name = u.ID
	}
	return Actor{Type: "user", ID: u.ID, DisplayName: name, FullName: cmp.Or(u.Name, u.ID), Email: u.Email, AvatarURL: u.AvatarURL}
}
