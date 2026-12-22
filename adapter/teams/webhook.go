package teams

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// ServeHTTP receives Bot Framework activities. It verifies each request's
// token, hands the activity to the Chat and answers invokes, such as card
// actions and dialogs, with their response.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, err := a.hostOf()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestSize))
	if err != nil {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	var act Activity
	if err := json.Unmarshal(body, &act); err != nil {
		http.Error(w, "invalid activity", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	if err := a.verify(ctx, r, body, &act); err != nil {
		host.Logger().WarnContext(ctx, "teams: rejected webhook", "error", err)
		if errors.Is(err, chat.ErrUnauthorized) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		} else {
			// The signing keys could not be fetched: Teams should try again.
			http.Error(w, "cannot verify the request now", http.StatusServiceUnavailable)
		}
		return
	}
	if act.Name != "application/search" || a.searches.due(act.From.ID+"|"+act.Conversation.ID, a.now()) {
		a.rememberContext(ctx, host, &act)
	}
	res, err := a.dispatch(ctx, host, &act)
	if err != nil {
		host.Logger().ErrorContext(ctx, "teams: handling activity", "type", act.Type, "name", act.Name, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if res == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res) // the status is sent; a failed write has no one to tell
}

func (a *Adapter) verify(ctx context.Context, r *http.Request, body []byte, act *Activity) error {
	if a.cfg.VerifyRequest != nil {
		if err := a.cfg.VerifyRequest(r, body); err != nil {
			return errors.Join(chat.ErrUnauthorized, err)
		}
		return nil
	}
	return a.verifier.verify(ctx, r.Header.Get("Authorization"), act.ServiceURL, act.ChannelID)
}

// dispatch hands an activity to the Chat and returns the invoke response,
// or nil for an empty 200.
func (a *Adapter) dispatch(ctx context.Context, host chat.Host, act *Activity) (any, error) {
	switch act.Type {
	case "message":
		var submit map[string]any
		if json.Unmarshal(act.Value, &submit) == nil {
			if id, _ := submit["actionId"].(string); id != "" {
				return nil, a.cardAction(ctx, host, act, submit)
			}
		}
		threadID := act.threadID()
		return nil, host.ProcessMessage(ctx, a, threadID, a.message(act, threadID))
	case "messageUpdate":
		if act.channelData().EventType != "editMessage" {
			return nil, nil // undeletes and other updates
		}
		threadID := act.threadID()
		m := a.message(act, threadID)
		// The timestamp is the edit's; Teams doesn't send the original.
		m.Metadata.Edited, m.Metadata.EditedAt = true, m.Metadata.DateSent
		host.ProcessMessageUpdated(ctx, a, threadID, m, nil)
	case "messageReaction":
		return nil, a.reactions(ctx, host, act)
	case "invoke":
		return a.invoke(ctx, host, act)
	case "conversationUpdate":
		a.conversationUpdate(ctx, host, act)
	case "installationUpdate":
		a.installationUpdate(ctx, host, act)
	}
	return nil, nil
}

// invoke answers an invoke activity.
func (a *Adapter) invoke(ctx context.Context, host chat.Host, act *Activity) (any, error) {
	var value map[string]any
	_ = json.Unmarshal(act.Value, &value) // a missing or odd value reads as empty
	switch act.Name {
	case "adaptiveCard/action":
		action, _ := value["action"].(map[string]any)
		data, _ := action["data"].(map[string]any)
		if id, _ := data["actionId"].(string); id != "" {
			if err := a.cardAction(ctx, host, act, data); err != nil {
				return nil, err
			}
		}
		// An empty value makes Teams show "Unable to reach app" and retry.
		return map[string]any{"statusCode": 200, "type": "application/vnd.microsoft.activity.message", "value": "OK"}, nil
	case "application/search":
		return a.search(ctx, host, act, value), nil
	case "message/submitAction":
		if value["actionName"] == "feedback" {
			return nil, a.feedback(ctx, host, act, value)
		}
		return nil, nil
	case "task/fetch":
		data, _ := value["data"].(map[string]any)
		return a.dialogOpen(ctx, host, act, data), nil
	case "task/submit":
		data, _ := value["data"].(map[string]any)
		return a.dialogSubmit(ctx, host, act, data)
	}
	return nil, nil
}

// cardAction delivers an Action.Submit: a button press, or for the added
// Submit button one action per input, in the order of their IDs. The choices
// of an input that takes several are in MultiValues only.
func (a *Adapter) cardAction(ctx context.Context, host chat.Host, act *Activity, data map[string]any) error {
	e := chat.ActionEvent{
		Adapter:   a,
		ThreadID:  act.threadID(),
		MessageID: cmp.Or(act.ReplyToID, act.ID),
		User:      a.author(act),
		Raw:       act,
	}
	actionID, _ := data["actionId"].(string)
	if actionID != AutoSubmitActionID {
		e.ActionID = actionID
		e.DeliveryID = act.deliveryID("action", actionID)
		e.Value, _ = submitValue(data["value"])
		e.MultiValues = cardMultiValues(data)
		e.Values = singleValues(cardInputValues(data, buttonSubmitKeys), e.MultiValues)
		return host.ProcessAction(ctx, e)
	}
	e.MultiValues = cardMultiValues(data)
	e.Values = singleValues(cardInputValues(data, autoSubmitKeys), e.MultiValues)
	var errs []error
	for _, key := range slices.Sorted(maps.Keys(data)) {
		if slices.Contains(autoSubmitKeys, key) {
			continue
		}
		each := e
		each.ActionID = key
		each.DeliveryID = act.deliveryID("action", key)
		if _, multi := e.MultiValues[key]; !multi {
			each.Value, _ = submitValue(data[key])
		}
		errs = append(errs, host.ProcessAction(ctx, each))
	}
	return errors.Join(errs...)
}

// feedback delivers a press of Teams' thumbs-up or thumbs-down buttons as
// the action "message_feedback", valued "positive" or "negative", with any
// comment as the input "feedback".
func (a *Adapter) feedback(ctx context.Context, host chat.Host, act *Activity, value map[string]any) error {
	actionValue, _ := value["actionValue"].(map[string]any)
	var v string
	switch actionValue["reaction"] {
	case "like":
		v = "positive"
	case "dislike":
		v = "negative"
	default:
		host.Logger().WarnContext(ctx, "teams: feedback with an unknown reaction")
		return nil
	}
	e := chat.ActionEvent{
		Adapter:   a,
		ThreadID:  act.threadID(),
		MessageID: act.ReplyToID,
		ActionID:  FeedbackActionID,
		Value:     v,
		User:      a.author(act),
		Raw:       act,

		DeliveryID: act.deliveryID("action", FeedbackActionID),
	}
	if raw, ok := actionValue["feedback"].(string); ok && raw != "" {
		var f struct {
			FeedbackText *string `json:"feedbackText"`
		}
		if json.Unmarshal([]byte(raw), &f) == nil && f.FeedbackText != nil {
			if strings.TrimSpace(*f.FeedbackText) != "" {
				e.Values = map[string]string{"feedback": *f.FeedbackText}
			}
		} else {
			host.Logger().WarnContext(ctx, "teams: feedback comment in an unknown format", "length", len(raw))
		}
	}
	return host.ProcessAction(ctx, e)
}

// FeedbackActionID is the action ID of presses of Teams' feedback buttons.
const FeedbackActionID = "message_feedback"

// dialogOpen answers a dialog button: it delivers the press as an action
// and waits for a handler to open a dialog with OpenModal, or for the
// handlers to finish without one.
func (a *Adapter) dialogOpen(ctx context.Context, host chat.Host, act *Activity, data map[string]any) any {
	triggerID := rand.Text()
	opened := make(chan openedDialog, 1)
	a.dialogs.Store(triggerID, opened)

	actionID, _ := data["actionId"].(string)
	value, _ := submitValue(data["value"])
	multi := cardMultiValues(data)
	e := chat.ActionEvent{
		Adapter:     a,
		ThreadID:    act.threadID(),
		MessageID:   cmp.Or(act.ReplyToID, act.ID),
		ActionID:    cmp.Or(actionID, "dialog.open"),
		Value:       value,
		Values:      singleValues(cardInputValues(data, buttonSubmitKeys), multi),
		MultiValues: multi,
		TriggerID:   triggerID,
		User:        a.author(act),
		Raw:         act,
	}
	handled := make(chan struct{})
	// In a goroutine, since Config.Go may run the task before it returns.
	go host.Go(ctx, func(ctx context.Context) error {
		defer close(handled)
		return host.HandleAction(ctx, e)
	})
	timeout := a.cfg.DialogOpenTimeout
	if timeout <= 0 {
		timeout = defaultDialogOpenTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var d openedDialog
	answered := false
	select {
	case d = <-opened:
		answered = true
	case <-handled:
	case <-timer.C:
	case <-ctx.Done():
	}
	if !answered {
		if _, waiting := a.dialogs.LoadAndDelete(triggerID); waiting {
			host.Logger().WarnContext(ctx, "teams: no dialog opened for a dialog button", "action", actionID)
			return nil
		}
		d = <-opened // OpenModal took the trigger, so it is sending the dialog
	}
	return modalResponse(d.modal, d.contextID, a.emoji)
}

const defaultDialogOpenTimeout = 5 * time.Second

// dialogSubmit delivers a dialog's submission and returns what the dialog
// shows next.
func (a *Adapter) dialogSubmit(ctx context.Context, host chat.Host, act *Activity, data map[string]any) (any, error) {
	s := parseDialogSubmit(data)
	res, err := host.ProcessModalSubmit(ctx, chat.ModalSubmitEvent{
		Adapter:     a,
		CallbackID:  s.callbackID,
		ViewID:      act.ID,
		ContextID:   s.contextID,
		Values:      s.values,
		MultiValues: s.multiValues,
		User:        a.author(act),
		Raw:         act,
	})
	if err != nil {
		return nil, err
	}
	if r := taskModuleResponse(res, s.contextID, a.emoji, host.Logger()); r != nil {
		return r, nil
	}
	return nil, nil
}

// search answers an Adaptive Card typeahead with the options of the
// select's handler, found by the select's ID, within 2.5 seconds.
func (a *Adapter) search(ctx context.Context, host chat.Host, act *Activity, value map[string]any) any {
	dataset, _ := value["dataset"].(string)
	query, _ := value["queryText"].(string)
	limit := maxSearchResults
	if opts, ok := value["queryOptions"].(map[string]any); ok {
		if top, ok := opts["top"].(float64); ok && top > 0 && top == float64(int(top)) {
			limit = min(int(top), maxSearchResults)
		}
	}
	results := []Object{}
	if dataset != "" {
		seen := map[string]bool{}
		for _, g := range a.loadOptions(ctx, host, chat.OptionsLoadEvent{Adapter: a, ActionID: dataset, Query: query, User: a.author(act), Raw: act}) {
			for _, o := range g.Options {
				if len(results) < limit && !seen[o.Value] {
					seen[o.Value] = true
					results = append(results, Object{"title": unicodeEmoji(o.Label, a.emoji), "value": o.Value})
				}
			}
		}
	}
	return Object{"statusCode": 200, "type": "application/vnd.microsoft.search.searchResponse", "value": Object{"results": results}}
}

// loadOptions runs the options handlers. One that fails, or that takes
// longer than searchTimeout whether or not it heeds its context, gives none.
func (a *Adapter) loadOptions(ctx context.Context, host chat.Host, e chat.OptionsLoadEvent) []chat.OptionGroup {
	loaded := make(chan []chat.OptionGroup, 1)
	// In a goroutine, since Config.Go may run the task before it returns.
	go host.Go(ctx, func(ctx context.Context) error {
		defer close(loaded)
		ctx, cancel := context.WithTimeout(ctx, searchTimeout)
		defer cancel()
		groups, err := host.ProcessOptionsLoad(ctx, e)
		if err != nil {
			return fmt.Errorf("teams: loading options for %q: %w", e.ActionID, err)
		}
		loaded <- groups
		return nil
	})
	timer := time.NewTimer(searchTimeout)
	defer timer.Stop()
	select {
	case groups := <-loaded:
		return groups
	case <-timer.C:
		host.Logger().WarnContext(ctx, "teams: no search options in time", "action", e.ActionID)
	case <-ctx.Done():
	}
	return nil
}

const (
	searchTimeout    = 2500 * time.Millisecond
	maxSearchResults = 100
)

// reactions delivers the reactions added and removed in an activity.
func (a *Adapter) reactions(ctx context.Context, host chat.Host, act *Activity) error {
	threadID := act.threadID()
	user := a.author(act)
	messageID := act.ReplyToID
	if messageID == "" {
		// A reaction to a channel thread's first message names it only in
		// the conversation ID.
		_, messageID, _ = strings.Cut(act.Conversation.ID, ";messageid=")
	}
	var errs []error
	deliver := func(rs []Reaction, added bool) {
		kind := "removed"
		if added {
			kind = "added"
		}
		for _, r := range rs {
			errs = append(errs, host.ProcessReaction(ctx, chat.ReactionEvent{
				Adapter:   a,
				ThreadID:  threadID,
				MessageID: messageID,
				Emoji:     a.reactionEmoji(r.Type),
				RawEmoji:  r.Type,
				Added:     added,
				User:      user,
				Raw:       act,

				DeliveryID: act.deliveryID(kind, r.Type),
			}))
		}
	}
	deliver(act.ReactionsAdded, true)
	deliver(act.ReactionsRemoved, false)
	return errors.Join(errs...)
}

// conversationUpdate delivers the bot being added to a channel or group
// chat as a MemberJoinedChannelEvent.
func (a *Adapter) conversationUpdate(ctx context.Context, host chat.Host, act *Activity) {
	if !a.isBot(act.Recipient.ID) || act.Conversation.ID == "" || act.ServiceURL == "" {
		return
	}
	added := false
	for _, m := range act.MembersAdded {
		added = added || m.ID == act.Recipient.ID
	}
	t := ThreadID{ConversationID: act.Conversation.ID, ServiceURL: act.ServiceURL, ConversationType: act.conversationType()}
	if !added || t.isPersonal() {
		return
	}
	host.ProcessEvent(ctx, &chat.MemberJoinedChannelEvent{
		Adapter:   a,
		ChannelID: t.String(),
		UserID:    a.BotUserID(),
		InviterID: act.From.ID,
	})
}

// installationUpdate delivers the app being added to or removed from a
// team or chat.
func (a *Adapter) installationUpdate(ctx context.Context, host chat.Host, act *Activity) {
	action := chat.InstallationAction(act.Action)
	switch action {
	case chat.Installed, chat.InstalledByUpgrade, chat.Uninstalled, chat.UninstalledByUpgrade:
	default:
		return
	}
	if !a.isBot(act.Recipient.ID) || act.Conversation.ID == "" {
		return
	}
	e := &chat.InstallationEvent{
		Adapter:        a,
		Action:         action,
		ID:             act.ID,
		ConversationID: act.Conversation.ID,
		TenantID:       act.tenantID(),
		UserID:         act.From.ID,
		Locale:         act.Locale,
		Raw:            act,
	}
	if act.ServiceURL != "" {
		e.ChannelID = ThreadID{ConversationID: act.Conversation.ID, ServiceURL: act.ServiceURL, ConversationType: act.conversationType()}.String()
	}
	host.ProcessEvent(ctx, e)
}

// message builds a chat message from a message activity.
func (a *Adapter) message(act *Activity, threadID string) *chat.Message {
	text := strings.TrimSpace(act.Text)
	formatted := ParseMessage(text)
	m := &chat.Message{
		ID:        act.ID,
		ThreadID:  threadID,
		Text:      markdown.PlainText(formatted),
		Formatted: formatted,
		Raw:       act,
		Author:    a.author(act),
		Metadata:  chat.MessageMetadata{DateSent: act.timestamp()},
		// Teams names the bot's mentions in entities, so the Chat need not
		// guess from "@name", which would also match other bots whose names
		// start with the bot's.
		MentionChecked: true,
	}
	for _, e := range act.Entities {
		if e.Type == "mention" && e.Mentioned != nil && a.isBot(e.Mentioned.ID) {
			m.IsMention = true
		}
	}
	for _, att := range act.Attachments {
		if att.ContentType == adaptiveCardType || att.ContentType == "text/html" && att.ContentURL == "" {
			continue
		}
		m.Attachments = append(m.Attachments, a.attachment(att, act.ServiceURL))
	}
	return m
}

// author describes an activity's sender.
func (a *Adapter) author(act *Activity) chat.Author {
	author := chat.Author{
		UserID:   cmp.Or(act.From.ID, "unknown"),
		UserName: cmp.Or(act.From.Name, "unknown"),
		FullName: cmp.Or(act.From.Name, "unknown"),
		IsMe:     a.isBot(act.From.ID),
	}
	if strings.EqualFold(act.From.Role, "bot") || strings.HasPrefix(act.From.ID, botIDPrefix) || author.IsMe {
		author.IsBot = chat.Bot
	}
	return author
}

// rememberContext stores what later calls need to know about the sender:
// the service URL and tenant to open a DM with them. Like the other caches
// of the adapter, a failure is logged, not returned: the message itself is
// still delivered.
func (a *Adapter) rememberContext(ctx context.Context, host chat.Host, act *Activity) {
	if act.From.ID == "" {
		return
	}
	set := func(key, value string) {
		if value == "" {
			return
		}
		raw, _ := json.Marshal(value)
		if err := host.State().Set(ctx, key, raw, contextTTL); err != nil {
			host.Logger().WarnContext(ctx, "teams: caching user context", "key", key, "error", err)
		}
	}
	set(serviceURLKey(act.From.ID), act.ServiceURL)
	set(tenantKey(act.From.ID), act.tenantID())
	set("teams:aadObjectId:"+act.From.ID, act.From.AADObjectID)
}

// searchThrottle limits how often search invokes, which Teams sends for
// every key pressed, write the user's context.
type searchThrottle struct {
	mu   sync.Mutex
	last map[string]time.Time // by user and conversation
}

// due reports whether key's context should be written at now, and records
// that it was.
func (s *searchThrottle) due(key string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.last[key]; ok && now.Sub(last) < searchContextInterval {
		return false
	}
	if s.last == nil || len(s.last) >= maxSearchContexts {
		s.last = make(map[string]time.Time)
	}
	s.last[key] = now
	return true
}

const (
	searchContextInterval = time.Minute
	maxSearchContexts     = 1000
)

// contextTTL is how long a user's service URL and tenant are remembered.
const contextTTL = 30 * 24 * time.Hour

func serviceURLKey(userID string) string { return "teams:serviceUrl:" + userID }
func tenantKey(userID string) string     { return "teams:tenantId:" + userID }

// stateString reads a JSON string from the state store; a missing key is "".
func stateString(ctx context.Context, s chat.ValueStore, key string) (string, error) {
	raw, err := s.Get(ctx, key)
	if err != nil || raw == nil {
		return "", err
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", err
	}
	return v, nil
}

// maxRequestSize caps a webhook request's body.
const maxRequestSize = 4 << 20
