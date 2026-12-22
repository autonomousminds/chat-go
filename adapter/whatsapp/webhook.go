package whatsapp

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/callback"
	"github.com/autonomousminds/chat-go/internal/httpbody"
	"github.com/autonomousminds/chat-go/internal/meta"
	"github.com/autonomousminds/chat-go/internal/wamarkup"
)

// maxRequestSize caps the size of a webhook body.
const maxRequestSize = 4 << 20

// ServeHTTP receives Meta's webhooks. It answers the GET Meta sends to
// subscribe the webhook, checks the signature of every POST, and hands
// messages, reactions and button presses to the Chat.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, err := a.hostOf()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		challenge, ok := meta.Challenge(r.URL.Query(), a.cfg.VerifyToken)
		if !ok {
			host.Logger().WarnContext(ctx, "whatsapp: webhook verification failed", "mode", r.URL.Query().Get("hub.mode"))
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, challenge) // the status is sent; a failed write has no one to tell
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, ok := httpbody.Read(w, r, maxRequestSize)
	if !ok {
		return
	}
	if !meta.VerifySignature(body, r.Header.Get("X-Hub-Signature-256"), a.cfg.AppSecret) {
		host.Logger().WarnContext(ctx, "whatsapp: rejected webhook", "error", chat.ErrUnauthorized)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	var payload webhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if err := a.dispatch(ctx, host, &payload); err != nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = io.WriteString(w, "ok") // the status is sent; a failed write has no one to tell
}

// dispatch hands the changes of a webhook to the Chat, and the delivery
// statuses to Config.OnStatus in the background. When it returns an error,
// WhatsApp should send the whole webhook again.
func (a *Adapter) dispatch(ctx context.Context, host chat.Host, p *webhookPayload) error {
	type statusUpdate struct {
		phoneNumberID string
		status        Status
	}
	var statuses []statusUpdate
	var failed error
	for _, entry := range p.Entry {
		for _, change := range entry.Changes {
			v := &change.Value
			phoneNumberID := v.Metadata.PhoneNumberID
			switch change.Field {
			case "user_id_update":
				failed = errors.Join(failed, a.applyUserIDUpdates(ctx, host, phoneNumberID, v.UserIDUpdate))
			case "messages":
				for i := range v.Messages {
					failed = errors.Join(failed, a.receive(ctx, host, phoneNumberID, &v.Messages[i], findContact(v, &v.Messages[i])))
				}
				for _, s := range v.Statuses {
					statuses = append(statuses, statusUpdate{phoneNumberID, s})
				}
			}
		}
	}
	if failed != nil {
		return failed // with the statuses, which come again too
	}
	if len(statuses) == 0 || a.cfg.OnStatus == nil {
		return nil
	}
	host.Go(ctx, func(ctx context.Context) error {
		var errs []error
		for _, s := range statuses {
			if err := a.cfg.OnStatus(ctx, s.phoneNumberID, s.status); err != nil {
				errs = append(errs, fmt.Errorf("whatsapp: status %s of message %s: %w", s.status.Status, s.status.ID, err))
			}
		}
		return errors.Join(errs...)
	})
	return nil
}

// receive delivers one inbound message: a reaction, a button press or a
// message.
func (a *Adapter) receive(ctx context.Context, host chat.Host, phoneNumberID string, in *InboundMessage, contact *Contact) error {
	sender, ok := identityOf(in, contact)
	if !ok {
		host.Logger().WarnContext(ctx, "whatsapp: message has no user identifier", "messageId", in.ID)
		return nil
	}
	user, err := a.resolve(ctx, host, phoneNumberID, in, sender)
	if err != nil {
		host.Logger().WarnContext(ctx, "whatsapp: resolving user identity", "messageId", in.ID, "error", err)
		return fmt.Errorf("whatsapp: resolving the user of message %s: %w", in.ID, err)
	}
	if in.Type == "system" {
		return nil // resolve has linked the user's new identifiers
	}
	threadID := ThreadID{PhoneNumberID: phoneNumberID, UserID: user.userID}.String()
	author := a.author(user, contact)

	switch {
	case in.Type == "reaction" && in.Reaction != nil:
		added := in.Reaction.Emoji != ""
		return host.ProcessReaction(ctx, chat.ReactionEvent{
			Adapter:    a,
			ThreadID:   threadID,
			MessageID:  in.Reaction.MessageID,
			Emoji:      a.emoji.FromUnicode(in.Reaction.Emoji),
			RawEmoji:   in.Reaction.Emoji,
			Added:      added,
			User:       author,
			Raw:        in,
			DeliveryID: in.ID + ":" + in.Reaction.Emoji,
		})
	case in.Type == "interactive" && in.Interactive != nil:
		var data, title string
		switch {
		case in.Interactive.ButtonReply != nil:
			data, title = in.Interactive.ButtonReply.ID, in.Interactive.ButtonReply.Title
		case in.Interactive.ListReply != nil:
			data, title = in.Interactive.ListReply.ID, in.Interactive.ListReply.Title
		default:
			return nil
		}
		actionID, value, ok := callback.Decode(data, "whatsapp_callback")
		if !ok {
			value = title
		}
		if err := a.rememberPress(ctx, host, in); err != nil {
			return err
		}
		return host.ProcessAction(ctx, chat.ActionEvent{
			Adapter: a, ThreadID: threadID, MessageID: repliedTo(in),
			ActionID: actionID, Value: value, User: author, Raw: in, DeliveryID: in.ID,
		})
	case in.Type == "button" && in.Button != nil:
		if err := a.rememberPress(ctx, host, in); err != nil {
			return err
		}
		return host.ProcessAction(ctx, chat.ActionEvent{
			Adapter: a, ThreadID: threadID, MessageID: repliedTo(in),
			ActionID: in.Button.Payload, Value: in.Button.Text, User: author, Raw: in, DeliveryID: in.ID,
		})
	}

	text, ok := messageText(in)
	if !ok {
		host.Logger().DebugContext(ctx, "whatsapp: ignoring unsupported message", "type", in.Type, "messageId", in.ID)
		return nil
	}
	return host.ProcessMessage(ctx, a, threadID, &chat.Message{
		ID:          in.ID,
		ThreadID:    threadID,
		Text:        wamarkup.PlainText(text),
		Formatted:   ParseMessage(text),
		Raw:         &RawMessage{Message: *in, Contact: contact, PhoneNumberID: phoneNumberID, UserID: user.userID},
		Author:      author,
		Metadata:    chat.MessageMetadata{DateSent: unixTime(in.Timestamp)},
		Attachments: a.attachments(in),
	})
}

// messageText returns the text of a message, or a placeholder such as
// "[Image]" for media without a caption. It reports false for kinds of
// message the adapter does not deliver.
func messageText(in *InboundMessage) (string, bool) {
	caption := func(m *Media, placeholder string) string {
		if m != nil && m.Caption != "" {
			return m.Caption
		}
		return placeholder
	}
	switch in.Type {
	case "text":
		if in.Text == nil {
			return "", false
		}
		return in.Text.Body, true
	case "image":
		return caption(in.Image, "[Image]"), true
	case "document":
		name := "file"
		if in.Document != nil && in.Document.Filename != "" {
			name = in.Document.Filename
		}
		return caption(in.Document, "[Document: "+name+"]"), true
	case "audio":
		return "[Audio message]", true
	case "voice":
		return "[Voice message]", true
	case "video":
		return caption(in.Video, "[Video]"), true
	case "sticker":
		return "[Sticker]", true
	case "location":
		l := in.Location
		if l == nil {
			return "[Location]", true
		}
		head := "[Location: " + formatCoordinate(l.Latitude) + ", " + formatCoordinate(l.Longitude)
		if l.Name != "" {
			head = "[Location: " + l.Name
		}
		if l.Address != "" {
			head += " - " + l.Address
		}
		return head + "]", true
	}
	return "", false
}

// attachments returns the media of a message, downloaded on demand, and a
// shared location as a map link.
func (a *Adapter) attachments(in *InboundMessage) []chat.Attachment {
	var out []chat.Attachment
	add := func(m *Media, kind chat.AttachmentType, name string) {
		if m == nil || m.ID == "" {
			return
		}
		if m.Filename != "" {
			name = m.Filename
		}
		out = append(out, a.RehydrateAttachment(chat.Attachment{
			Type:          kind,
			Name:          name,
			MIMEType:      m.MIMEType,
			FetchMetadata: map[string]string{"mediaId": m.ID},
		}))
	}
	add(in.Image, chat.AttachmentImage, "")
	add(in.Document, chat.AttachmentFile, "")
	add(in.Audio, chat.AttachmentAudio, "")
	add(in.Video, chat.AttachmentVideo, "")
	add(in.Voice, chat.AttachmentAudio, "voice")
	add(in.Sticker, chat.AttachmentImage, "sticker")
	if l := in.Location; l != nil {
		name := l.Name
		if name == "" {
			name = "Location"
		}
		out = append(out, chat.Attachment{
			Type:     chat.AttachmentFile,
			Name:     name,
			URL:      "https://www.google.com/maps?q=" + formatCoordinate(l.Latitude) + "," + formatCoordinate(l.Longitude),
			MIMEType: "application/geo+json",
		})
	}
	return out
}

// RehydrateAttachment restores the download of a WhatsApp media attachment
// from its media ID, after the message was serialised.
func (a *Adapter) RehydrateAttachment(att chat.Attachment) chat.Attachment {
	mediaID := att.FetchMetadata["mediaId"]
	if mediaID == "" {
		return att
	}
	att.Fetch = func(ctx context.Context) (io.ReadCloser, error) { return a.DownloadMedia(ctx, mediaID) }
	return att
}

func (a *Adapter) author(u identity, contact *Contact) chat.Author {
	var name, username string
	if contact != nil {
		name, username = contact.Profile.Name, contact.Profile.Username
	}
	return chat.Author{
		UserID:   u.userID,
		UserName: cmp.Or(username, name, u.userID),
		FullName: cmp.Or(name, username, u.userID),
		IsBot:    chat.NotBot,
		IsMe:     u.userID == a.cfg.PhoneNumberID,
	}
}

// identity is who sent a message. WhatsApp names a user by phone number,
// and for users who hide it, by business-scoped user ID (BSUID) and parent
// BSUID; userID is the one the conversation's thread ID holds.
type identity struct {
	bsuid, parent, phone string
	userID               string
}

// route holds the identifiers the bot can address a user by. It is stored
// as JSON, compatible with the TypeScript SDK.
type route struct {
	BSUID  string `json:"bsuid,omitempty"`
	Parent string `json:"parent,omitempty"`
	Phone  string `json:"phone,omitempty"`
}

// identityOf reads the sender's identifiers from a message and its contact.
// Meta sends an absent identifier as an empty string or leaves it out.
func identityOf(in *InboundMessage, contact *Contact) (identity, bool) {
	var c Contact
	if contact != nil {
		c = *contact
	}
	var sys SystemMessage
	if in.System != nil {
		sys = *in.System
	}
	u := identity{
		phone:  cmp.Or(sys.WaID, in.From, c.WaID),
		bsuid:  cmp.Or(sys.UserID, in.FromUserID, c.UserID),
		parent: cmp.Or(sys.ParentUserID, in.FromParentUserID, c.ParentUserID),
	}
	u.userID = cmp.Or(u.phone, u.bsuid, u.parent)
	return u, u.userID != ""
}

// resolve finds the canonical user of a message from u, so a conversation
// keeps its thread when the user changes number or user ID, and stores the
// identifiers to reach them by. Without the state store it fails: a number may
// have a new user by now, who must not land in the thread of the last one.
func (a *Adapter) resolve(ctx context.Context, host chat.Host, phoneNumberID string, in *InboundMessage, u identity) (identity, error) {
	changed := in.Type == "system"
	// A system message's From is the identifier from before the change:
	// prefer it, so a thread that predates the alias records keeps its key.
	source := ""
	if changed {
		source = in.From
	}
	fallback := cmp.Or(source, u.userID)
	// The number a user changed from is no longer theirs.
	retire := ""
	if changed && source != u.phone {
		retire = source
	}
	return a.link(ctx, host.State(), phoneNumberID, nonEmpty(source, u.bsuid, u.parent, u.phone), fallback, retire, func(r route) route {
		next := route{BSUID: cmp.Or(u.bsuid, r.BSUID), Parent: cmp.Or(u.parent, r.Parent), Phone: cmp.Or(u.phone, r.Phone)}
		if changed {
			// A changed number without a new one means the user hides it now.
			next.Phone = u.phone
		}
		return next
	})
}

// applyUserIDUpdates links the old and new user IDs of users whose phone
// number change rotated their business-scoped user ID.
//
// See https://developers.facebook.com/documentation/business-messaging/whatsapp/business-scoped-user-ids
func (a *Adapter) applyUserIDUpdates(ctx context.Context, host chat.Host, phoneNumberID string, updates []userIDUpdate) error {
	var errs []error
	for _, up := range updates {
		ids := nonEmpty(up.UserID.Previous, up.ParentUserID.Previous, up.UserID.Current, up.ParentUserID.Current, up.WaID)
		if len(ids) == 0 {
			continue
		}
		// The previous ID is the fallback, so a thread keyed by it survives.
		_, err := a.link(ctx, host.State(), phoneNumberID, ids, ids[0], "", func(r route) route {
			// The rotation means a new phone number: keep only the update's.
			return route{BSUID: cmp.Or(up.UserID.Current, r.BSUID), Parent: cmp.Or(up.ParentUserID.Current, r.Parent), Phone: up.WaID}
		})
		if err != nil {
			host.Logger().WarnContext(ctx, "whatsapp: applying user ID update", "error", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// link finds the canonical user of a set of equivalent identifiers, the
// first one that already has an alias or else fallback, and stores the
// aliases and the route that changed.
//
// A phone number the user has left, retire or the route's number before a
// change, is unlinked: WhatsApp gives numbers to new people, who must not
// land in the previous owner's conversation. The number is marked retired,
// so its next user, even without an alias, gets a conversation of their
// own, keyed by their business-scoped user ID when they have one.
func (a *Adapter) link(ctx context.Context, s chat.StateStore, phoneNumberID string, ids []string, fallback, retire string, merge func(route) route) (identity, error) {
	aliases := make([]string, len(ids))
	for i, id := range ids {
		if err := getJSON(ctx, s, identityKey("alias", phoneNumberID, id), &aliases[i]); err != nil {
			return identity{}, err
		}
	}
	userID, claimed := cmp.Or(aliases...), false
	if userID == "" {
		var err error
		if userID, claimed, err = newUserID(ctx, s, phoneNumberID, ids, fallback); err != nil {
			return identity{}, err
		}
	}

	routeKey := identityKey("route", phoneNumberID, userID)
	var old route
	if err := getJSON(ctx, s, routeKey, &old); err != nil {
		return identity{}, err
	}
	updated := merge(old)
	if old.Phone != "" && old.Phone != updated.Phone {
		retire = old.Phone
	}

	for i, id := range ids {
		if id == retire || aliases[i] == userID {
			continue
		}
		if err := setJSON(ctx, s, identityKey("alias", phoneNumberID, id), userID); err != nil {
			return identity{}, err
		}
	}
	if claimed {
		// The retired number has a new user now, whose alias it carries.
		if err := s.Delete(ctx, identityKey("retired", phoneNumberID, fallback)); err != nil {
			return identity{}, err
		}
	}
	if retire != "" {
		if err := s.Delete(ctx, identityKey("alias", phoneNumberID, retire)); err != nil {
			return identity{}, err
		}
		if err := setJSON(ctx, s, identityKey("retired", phoneNumberID, retire), true); err != nil {
			return identity{}, err
		}
	}
	if updated != old {
		if err := setJSON(ctx, s, routeKey, updated); err != nil {
			return identity{}, err
		}
	}
	return identity{bsuid: updated.BSUID, parent: updated.Parent, phone: updated.Phone, userID: userID}, nil
}

// newUserID returns the canonical ID of a user whom none of ids leads to yet:
// fallback, unless that is a retired number. A retired number is claimed, and
// its new user gets another of ids or else an ID made for them.
func newUserID(ctx context.Context, s chat.StateStore, phoneNumberID string, ids []string, fallback string) (userID string, claimed bool, err error) {
	retired, err := s.Get(ctx, identityKey("retired", phoneNumberID, fallback))
	if err != nil || retired == nil {
		return fallback, false, err
	}
	for _, id := range ids {
		if id != fallback {
			return id, true, nil
		}
	}
	return fallback + "~" + rand.Text()[:8], true, nil
}

// getJSON decodes the value at key into v, which it leaves alone when there is
// none.
func getJSON(ctx context.Context, s chat.ValueStore, key string, v any) error {
	raw, err := s.Get(ctx, key)
	if err != nil || raw == nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("whatsapp: decoding %s: %w", key, err)
	}
	return nil
}

// setJSON stores v at key until it is deleted.
func setJSON(ctx context.Context, s chat.ValueStore, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("whatsapp: encoding %s: %w", key, err)
	}
	return s.Set(ctx, key, raw, 0)
}

// recipient is whom a message goes to: a phone number, a business-scoped
// user ID, or both.
type recipient struct {
	To        string `json:"to,omitempty"`
	Recipient string `json:"recipient,omitempty"`
}

// bsuidPattern matches a business-scoped user ID, such as "US.13491208655302741918".
var bsuidPattern = regexp.MustCompile(`^[A-Z]{2}\.(?:ENT\.)?[A-Za-z0-9]{1,128}$`)

// recipientOf returns how to address the user of a thread: by the route
// stored for them, or else by the thread's user ID itself. When the route
// cannot be read it fails, as the thread's number may be someone else's by now.
func (a *Adapter) recipientOf(ctx context.Context, t ThreadID) (recipient, error) {
	if host, err := a.hostOf(); err == nil {
		var r route
		if err := getJSON(ctx, host.State(), identityKey("route", t.PhoneNumberID, t.UserID), &r); err != nil {
			return recipient{}, fmt.Errorf("whatsapp: reading the recipient of %s: %w", t, err)
		}
		if r.Phone != "" || r.BSUID != "" || r.Parent != "" {
			return recipient{To: r.Phone, Recipient: cmp.Or(r.BSUID, r.Parent)}, nil
		}
	}
	if bsuidPattern.MatchString(t.UserID) {
		return recipient{Recipient: t.UserID}, nil
	}
	return recipient{To: t.UserID}, nil
}

// rememberPress records the ID of a button press under the ID of the card
// it answers, which the action carries: typing can only be shown on a
// message from the user.
func (a *Adapter) rememberPress(ctx context.Context, host chat.Host, in *InboundMessage) error {
	card := repliedTo(in)
	if card == "" || card == in.ID {
		return nil
	}
	id, _ := json.Marshal(in.ID) // a string always marshals
	if err := host.State().Set(ctx, pressKey(card), id, pressTTL); err != nil {
		host.Logger().WarnContext(ctx, "whatsapp: recording a button press", "messageId", in.ID, "error", err)
		return fmt.Errorf("whatsapp: recording button press %s: %w", in.ID, err)
	}
	return nil
}

// pressKey keys the latest press of a card's buttons.
func pressKey(cardID string) string { return "whatsapp:press:" + cardID }

// pressTTL is how long a press is remembered: the 24 hours in which the
// business may answer it.
const pressTTL = 24 * time.Hour

// identityKey is the state key of an alias, route or retired number. Aliases
// and routes are named as the TypeScript SDK names them.
func identityKey(kind, phoneNumberID, id string) string {
	return "whatsapp:identity:" + kind + ":" + phoneNumberID + ":" + id
}

// findContact returns the contact card of the sender of in, one of v's
// messages, or nil when the webhook does not say whose card is whose: a
// guess could give one person's messages to another.
func findContact(v *webhookValue, in *InboundMessage) *Contact {
	for i := range v.Contacts {
		c := &v.Contacts[i]
		if (in.FromUserID != "" && c.UserID == in.FromUserID) || (in.From != "" && c.WaID == in.From) {
			return c
		}
		if in.From == "" && in.FromUserID == "" && in.FromParentUserID != "" && c.ParentUserID == in.FromParentUserID {
			return c // the parent ID is all the message has
		}
	}
	if len(v.Contacts) == 1 && len(v.Messages) == 1 {
		return &v.Contacts[0]
	}
	return nil
}

// repliedTo returns the message a button press answers: the message with
// the buttons when the webhook says, or else the press itself.
func repliedTo(in *InboundMessage) string {
	if in.Context != nil && in.Context.ID != "" {
		return in.Context.ID
	}
	return in.ID
}

func unixTime(s string) time.Time {
	sec, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

func formatCoordinate(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func nonEmpty(values ...string) []string {
	var out []string
	for _, v := range values {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}
