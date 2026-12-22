package slack

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// interaction is an interactivity payload: a block action, a modal
// submission or close, or an options request.
type interaction struct {
	Type                string `json:"type"`
	TriggerID           string `json:"trigger_id"`
	ResponseURL         string `json:"response_url"`
	ActionID            string `json:"action_id"` // block_suggestion
	Value               string `json:"value"`     // block_suggestion
	IsEnterpriseInstall bool   `json:"is_enterprise_install"`
	Team                *struct {
		ID string `json:"id"`
	} `json:"team"`
	Enterprise *struct {
		ID string `json:"id"`
	} `json:"enterprise"`
	User struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Name     string `json:"name"`
		TeamID   string `json:"team_id"`
	} `json:"user"`
	Channel *struct {
		ID string `json:"id"`
	} `json:"channel"`
	Container *struct {
		Type        string `json:"type"`
		ChannelID   string `json:"channel_id"`
		MessageTS   string `json:"message_ts"`
		ThreadTS    string `json:"thread_ts"`
		IsEphemeral bool   `json:"is_ephemeral"`
	} `json:"container"`
	Message *struct {
		TS       string `json:"ts"`
		ThreadTS string `json:"thread_ts"`
	} `json:"message"`
	Actions []struct {
		ActionID string `json:"action_id"`
		input
	} `json:"actions"`
	State *struct {
		Values stateValues `json:"values"`
	} `json:"state"`
	View *struct {
		ID              string `json:"id"`
		CallbackID      string `json:"callback_id"`
		PrivateMetadata string `json:"private_metadata"`
		// InstalledTeamID is the workspace the app is installed in, which
		// for a modal opened in a Slack Connect channel may not be the
		// user's.
		InstalledTeamID string `json:"app_installed_team_id"`
		State           struct {
			Values stateValues `json:"values"`
		} `json:"state"`
	} `json:"view"`
}

// input is what a user entered in an interactive element. Which field is set
// depends on the kind of element.
type input struct {
	Value                *string         `json:"value"`
	SelectedOption       *selectedOption `json:"selected_option"`
	SelectedDate         *string         `json:"selected_date"`
	SelectedTime         *string         `json:"selected_time"`
	SelectedDateTime     *json.Number    `json:"selected_date_time"`
	SelectedUser         *string         `json:"selected_user"`
	SelectedChannel      *string         `json:"selected_channel"`
	SelectedConversation *string         `json:"selected_conversation"`

	// These are nil for an element that takes one value.
	SelectedOptions       []selectedOption `json:"selected_options"`
	SelectedUsers         []string         `json:"selected_users"`
	SelectedChannels      []string         `json:"selected_channels"`
	SelectedConversations []string         `json:"selected_conversations"`
}

type selectedOption struct {
	Value string `json:"value"`
}

// single returns the value of an element that takes one, or nil when it has
// none.
func (in *input) single() *string {
	if in.SelectedOption != nil {
		return &in.SelectedOption.Value
	}
	if in.SelectedDateTime != nil {
		return new(in.SelectedDateTime.String())
	}
	for _, v := range []*string{in.Value, in.SelectedDate, in.SelectedTime, in.SelectedUser, in.SelectedChannel, in.SelectedConversation} {
		if v != nil {
			return v
		}
	}
	return nil
}

// multiple returns the values of an element that takes several, and whether
// it is one.
func (in *input) multiple() ([]string, bool) {
	if in.SelectedOptions != nil {
		values := make([]string, len(in.SelectedOptions))
		for i, o := range in.SelectedOptions {
			values[i] = o.Value
		}
		return values, true
	}
	for _, values := range [][]string{in.SelectedUsers, in.SelectedChannels, in.SelectedConversations} {
		if values != nil {
			return values, true
		}
	}
	return nil, false
}

// stateValues are the values of a message's or view's inputs, by block ID
// and then action ID.
type stateValues map[string]map[string]input

// serveInteraction handles an interactivity request.
func (a *Adapter) serveInteraction(ctx context.Context, w http.ResponseWriter, host chat.Host, payload string) {
	if payload == "" {
		http.Error(w, errNoPayload.Error(), http.StatusBadRequest)
		return
	}
	var p interaction
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		http.Error(w, "invalid payload JSON", http.StatusBadRequest)
		return
	}
	ctx, ok, err := a.interactionWorkspace(ctx, &p)
	if err != nil {
		host.Logger().ErrorContext(ctx, "slack: handling interaction", "type", p.Type, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError) // Slack tells the user
		return
	}
	if !ok {
		host.Logger().WarnContext(ctx, "slack: no installation for interaction", "type", p.Type)
		w.WriteHeader(http.StatusOK)
		return
	}
	raw := json.RawMessage(payload)
	user := chat.Author{
		UserID:   p.User.ID,
		UserName: cmp.Or(p.User.Username, p.User.Name, "unknown"),
		FullName: cmp.Or(p.User.Name, p.User.Username, "unknown"),
		IsBot:    chat.NotBot,
	}
	switch p.Type {
	case "block_actions":
		if err := a.blockActions(ctx, host, &p, user, raw); err != nil {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable) // Slack tells the user
			return
		}
		w.WriteHeader(http.StatusOK)
	case "block_suggestion":
		user.UserName = cmp.Or(p.User.Username, p.User.Name, p.User.ID)
		user.FullName = cmp.Or(p.User.Name, p.User.Username, p.User.ID)
		writeJSON(w, a.loadOptions(ctx, host, chat.OptionsLoadEvent{Adapter: a, ActionID: p.ActionID, Query: p.Value, User: user, Raw: raw}))
	case "view_submission":
		a.viewSubmission(ctx, w, host, &p, user, raw)
	case "view_closed":
		if p.View != nil {
			meta := decodeModalMetadata(p.View.PrivateMetadata)
			host.ProcessModalClose(ctx, chat.ModalCloseEvent{
				Adapter: a, CallbackID: p.View.CallbackID, ViewID: p.View.ID,
				ContextID: meta.ContextID, PrivateMetadata: meta.PrivateMetadata, User: user, Raw: raw,
			})
		}
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusOK)
	}
}

// interactionWorkspace finds the workspace of an interaction, as
// resolveWorkspace does.
func (a *Adapter) interactionWorkspace(ctx context.Context, p *interaction) (context.Context, bool, error) {
	teamID, enterpriseID := p.User.TeamID, ""
	if p.Team != nil && p.Team.ID != "" {
		teamID = p.Team.ID
	}
	if p.Enterprise != nil {
		enterpriseID = p.Enterprise.ID
	}
	if p.View != nil && !p.IsEnterpriseInstall && strings.HasPrefix(p.View.InstalledTeamID, "T") &&
		(p.Type == "view_submission" || p.Type == "view_closed") {
		// Slack does not document this field, so the user's team remains
		// the fallback.
		wctx, ok, err := a.resolveWorkspace(ctx, p.View.InstalledTeamID, enterpriseID, false)
		if ok || err != nil {
			return wctx, ok, err
		}
	}
	return a.resolveWorkspace(ctx, teamID, enterpriseID, p.IsEnterpriseInstall)
}

// blockActions dispatches each action of a block_actions payload.
func (a *Adapter) blockActions(ctx context.Context, host chat.Host, p *interaction, user chat.Author, raw json.RawMessage) error {
	var channel, messageTS, threadTS string
	isView := false
	if p.Container != nil {
		channel, messageTS, threadTS = p.Container.ChannelID, p.Container.MessageTS, p.Container.ThreadTS
		isView = p.Container.Type == "view"
	}
	if p.Channel != nil && p.Channel.ID != "" {
		channel = p.Channel.ID
	}
	if p.Message != nil {
		messageTS = cmp.Or(p.Message.TS, messageTS)
		threadTS = cmp.Or(p.Message.ThreadTS, threadTS)
	}
	threadTS = cmp.Or(threadTS, messageTS)
	if channel == "" && !isView {
		host.Logger().WarnContext(ctx, "slack: block action without a channel")
		return nil
	}
	var threadID string
	if channel != "" && threadTS != "" {
		threadID = ThreadID{Channel: channel, ThreadTS: threadTS}.String()
	}
	messageID := messageTS
	if p.Container != nil && p.Container.IsEphemeral && p.ResponseURL != "" && messageTS != "" {
		if id, ok := encodeEphemeralID(messageTS, p.ResponseURL, p.User.ID); ok {
			messageID = id
		}
	}
	var values stateValues
	if p.State != nil {
		values = p.State.Values
	} else if p.View != nil {
		values = p.View.State.Values
	}
	single, multi, ambiguous := values.extract(true)
	var errs []error
	for _, action := range p.Actions {
		value := ""
		if v := action.single(); v != nil {
			value = *v
		}
		multiValues := multi
		if values, ok := action.multiple(); ok && !ambiguous[action.ActionID] {
			multiValues = make(map[string][]string, len(multi)+1)
			maps.Copy(multiValues, multi)
			multiValues[action.ActionID] = values
		}
		errs = append(errs, host.ProcessAction(ctx, chat.ActionEvent{
			Adapter: a, ThreadID: threadID, MessageID: messageID, Ephemeral: p.Container != nil && p.Container.IsEphemeral, ActionID: action.ActionID,
			Value: value, Values: single, MultiValues: nilIfEmpty(multiValues),
			TriggerID: p.TriggerID, User: user, Raw: raw,
		}))
	}
	return errors.Join(errs...)
}

// loadOptions runs the options handlers for an external select, giving
// them until Slack's deadline. A late or failing handler gets no options.
func (a *Adapter) loadOptions(ctx context.Context, host chat.Host, e chat.OptionsLoadEvent) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, optionsLoadTimeout)
	defer cancel()
	type result struct {
		groups []chat.OptionGroup
		err    error
	}
	done := make(chan result, 1)
	go func() {
		groups, err := host.ProcessOptionsLoad(ctx, e)
		done <- result{groups, err}
	}()
	var groups []chat.OptionGroup
	select {
	case r := <-done:
		if r.err != nil {
			host.Logger().ErrorContext(ctx, "slack: options handler failed", "action", e.ActionID, "error", r.err)
		}
		groups = r.groups
	case <-ctx.Done():
		host.Logger().WarnContext(ctx, "slack: options handler timed out", "action", e.ActionID)
	}
	return a.optionsResponse(groups)
}

// optionsResponse is Slack's answer to an options request: option groups
// when the handler labelled its groups, a flat list otherwise.
func (a *Adapter) optionsResponse(groups []chat.OptionGroup) map[string]any {
	r := &blockRenderer{emoji: a.emoji}
	grouped := len(groups) > 1 || len(groups) == 1 && groups[0].Label != ""
	if !grouped {
		options := []Block{}
		if len(groups) == 1 {
			for _, o := range groups[0].Options[:min(len(groups[0].Options), menuOptionsMax)] {
				options = append(options, r.option(o, "plain_text", "plain_text"))
			}
		}
		return map[string]any{"options": options}
	}
	out := make([]Block, 0, len(groups))
	for _, g := range groups[:min(len(groups), menuOptionsMax)] {
		options := make([]Block, 0, len(g.Options))
		for _, o := range g.Options[:min(len(g.Options), menuOptionsMax)] {
			options = append(options, r.option(o, "plain_text", "plain_text"))
		}
		out = append(out, Block{"label": plainText(truncate(r.convertEmoji(g.Label), optionTextMax), false), "options": options})
	}
	return map[string]any{"option_groups": out}
}

// viewSubmission runs the modal's submit handlers and answers with their
// response.
func (a *Adapter) viewSubmission(ctx context.Context, w http.ResponseWriter, host chat.Host, p *interaction, user chat.Author, raw json.RawMessage) {
	if p.View == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	single, multi, _ := p.View.State.Values.extract(false)
	meta := decodeModalMetadata(p.View.PrivateMetadata)
	resp, err := host.ProcessModalSubmit(ctx, chat.ModalSubmitEvent{
		Adapter: a, CallbackID: p.View.CallbackID, ViewID: p.View.ID,
		ContextID: meta.ContextID, PrivateMetadata: meta.PrivateMetadata,
		Values: single, MultiValues: nilIfEmpty(multi), User: user, Raw: raw,
	})
	if err != nil {
		host.Logger().ErrorContext(ctx, "slack: modal submit handler failed", "callback", p.View.CallbackID, "error", err)
		w.WriteHeader(http.StatusOK)
		return
	}
	out, err := a.modalResponse(resp, meta.ContextID)
	if err != nil {
		host.Logger().ErrorContext(ctx, "slack: rendering modal response", "callback", p.View.CallbackID, "error", err)
		w.WriteHeader(http.StatusOK)
		return
	}
	if out == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	writeJSON(w, out)
}

// modalResponse renders a submit handler's response as Slack's
// response_action, or nil to close the modal.
func (a *Adapter) modalResponse(r chat.ModalResponse, contextID string) (map[string]any, error) {
	switch r.Action {
	case chat.ModalClear:
		return map[string]any{"response_action": "clear"}, nil
	case chat.ModalErrors:
		return map[string]any{"response_action": "errors", "errors": r.Errors}, nil
	case chat.ModalUpdate, chat.ModalPush:
		if r.Modal == nil {
			return nil, nil
		}
		meta := modalMetadata{ContextID: contextID, PrivateMetadata: r.Modal.PrivateMetadata}.encode()
		view, err := ModalToView(r.Modal, meta, a.emoji)
		if err != nil {
			return nil, err
		}
		return map[string]any{"response_action": string(r.Action), "view": view}, nil
	}
	return nil, nil
}

// extract flattens input values by action ID: one value for text inputs,
// pickers and single selects, a list for multi-selects and checkboxes.
// For actions (forAction), inputs without a value are skipped and an action
// ID used in two blocks is ambiguous and left out.
func (v stateValues) extract(forAction bool) (single map[string]string, multi map[string][]string, ambiguous map[string]bool) {
	single, multi, ambiguous = map[string]string{}, map[string][]string{}, map[string]bool{}
	seen := map[string]bool{}
	for _, block := range v {
		for actionID, input := range block {
			value := input.single()
			values, isMulti := input.multiple()
			if forAction && !isMulti && value == nil {
				continue
			}
			if forAction && seen[actionID] {
				ambiguous[actionID] = true
				delete(single, actionID)
				delete(multi, actionID)
				continue
			}
			seen[actionID] = true
			switch {
			case isMulti:
				multi[actionID] = values
			case value != nil:
				single[actionID] = *value
			default:
				single[actionID] = ""
			}
		}
	}
	if len(single) == 0 {
		single = nil
	}
	return single, multi, ambiguous
}

// An ephemeral message has no ID Slack can edit it by; it is changed
// through its interaction's response_url. Its message ID carries that URL:
// "ephemeral:{ts}:{base64 JSON}".
func encodeEphemeralID(ts, responseURL, userID string) (string, bool) {
	if !isTrustedResponseURL(responseURL) {
		return "", false
	}
	data, _ := json.Marshal(ephemeralRef{ResponseURL: responseURL, UserID: userID})
	return "ephemeral:" + ts + ":" + base64.StdEncoding.EncodeToString(data), true
}

type ephemeralRef struct {
	TS          string `json:"-"`
	ResponseURL string `json:"responseUrl"`
	UserID      string `json:"userId"`
}

// decodeEphemeralID reads an ID made by encodeEphemeralID. It returns nil for
// an ordinary message's ID.
func decodeEphemeralID(id string) (*ephemeralRef, error) {
	rest, ok := strings.CutPrefix(id, "ephemeral:")
	if !ok {
		return nil, nil
	}
	ts, encoded, _ := strings.Cut(rest, ":")
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("slack: message ID %q: %w", id, err)
	}
	ref := &ephemeralRef{TS: ts}
	if err := json.Unmarshal(data, ref); err != nil {
		return nil, fmt.Errorf("slack: message ID %q: %w", id, err)
	}
	if ref.UserID == "" || !isTrustedResponseURL(ref.ResponseURL) {
		return nil, fmt.Errorf("slack: message ID %q has no user or no Slack response URL", id)
	}
	return ref, nil
}

func nilIfEmpty[M ~map[K]V, K comparable, V any](m M) M {
	if len(m) == 0 {
		return nil
	}
	return m
}

// optionsLoadTimeout leaves room within Slack's three seconds.
const optionsLoadTimeout = 2500 * time.Millisecond
