package teams

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

// PostMessage posts a message to the thread. Files are sent inline as data
// URLs; a card is sent as an Adaptive Card.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	activity, err := a.messageActivity(ctx, m, true)
	if err != nil {
		return nil, err
	}
	id, err := a.sendActivity(ctx, t, activity)
	if err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: id, ThreadID: threadID, Raw: activity}, nil
}

// PostChannelMessage posts a message to a channel as the first message of
// a new thread, or to a chat.
func (a *Adapter) PostChannelMessage(ctx context.Context, channelID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(channelID)
	if err != nil {
		return nil, err
	}
	t.ConversationID = baseConversationID(t.ConversationID)
	activity, err := a.messageActivity(ctx, m, true)
	if err != nil {
		return nil, err
	}
	id, err := a.sendActivity(ctx, t, activity)
	if err != nil {
		return nil, err
	}
	threadID := channelID
	if id != "" && t.isChannel() {
		thread := t
		thread.ConversationID += ";messageid=" + id
		threadID = thread.String()
	}
	return &chat.SentMessage{ID: id, ThreadID: threadID, Raw: activity}, nil
}

// EditMessage replaces a message the bot posted. Files are not sent again.
func (a *Adapter) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	activity, err := a.messageActivity(ctx, m, false)
	if err != nil {
		return nil, err
	}
	if err := a.updateActivity(ctx, t, messageID, activity); err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: messageID, ThreadID: threadID, Raw: activity}, nil
}

// DeleteMessage deletes a message the bot posted.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, messageID string) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	return a.deleteActivity(ctx, t, messageID)
}

// AddReaction adds the bot's reaction to a message.
func (a *Adapter) AddReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	return a.setReaction(ctx, t, messageID, reactionType(e), true)
}

// RemoveReaction removes the bot's reaction from a message.
func (a *Adapter) RemoveReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	return a.setReaction(ctx, t, messageID, reactionType(e), false)
}

// StartTyping shows the typing indicator. Teams has no status line.
func (a *Adapter) StartTyping(ctx context.Context, threadID string, _ chat.TypingOptions) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	_, err = a.sendActivity(ctx, t, Object{"type": "typing"})
	return err
}

// OpenDM opens a one-to-one chat with a user. Teams needs the user's
// tenant, which the adapter learns when the user writes to the bot; for a
// user who has not, a single-tenant app uses its own tenant, and other apps
// call OpenDMWith.
func (a *Adapter) OpenDM(ctx context.Context, userID string) (string, error) {
	return a.OpenDMWith(ctx, userID, DMOptions{})
}

// DMOptions says where to open a one-to-one chat with a user the bot may
// not have met.
type DMOptions struct {
	// TenantID is the user's Microsoft Entra tenant. Empty means the tenant
	// learnt from the user's messages, else the app's own.
	TenantID string
	// ServiceURL is the Bot Connector service of the user's region. Empty
	// means the one learnt from the user's messages, else the cloud's
	// global endpoint, Cloud.ServiceURL.
	ServiceURL string
}

// OpenDMWith opens a one-to-one chat with a user, by the user's Teams ID
// ("29:…") or Microsoft Entra object ID, in the tenant and region opts
// names. It needs no earlier message from the user, provided the app is
// installed for them.
func (a *Adapter) OpenDMWith(ctx context.Context, userID string, opts DMOptions) (string, error) {
	host, err := a.hostOf()
	if err != nil {
		return "", err
	}
	serviceURL, tenantID := opts.ServiceURL, opts.TenantID
	if serviceURL == "" {
		if serviceURL, err = stateString(ctx, host.State(), serviceURLKey(userID)); err != nil {
			return "", err
		}
	}
	if tenantID == "" {
		if tenantID, err = stateString(ctx, host.State(), tenantKey(userID)); err != nil {
			return "", err
		}
	}
	tenantID = firstNonEmpty(tenantID, a.cfg.AppTenantID)
	if tenantID == "" {
		return "", fmt.Errorf("teams: opening a DM with %s: the user's tenant is unknown; pass it in DMOptions", userID)
	}
	serviceURL = firstNonEmpty(serviceURL, a.cloud.ServiceURL, a.cfg.APIURL)
	if serviceURL == "" {
		return "", fmt.Errorf("teams: opening a DM with %s: the service URL is unknown; pass it in DMOptions", userID)
	}
	id, err := a.createConversation(ctx, serviceURL, userID, tenantID)
	if err != nil {
		return "", err
	}
	return ThreadID{ConversationID: id, ServiceURL: serviceURL, ConversationType: Personal}.String(), nil
}

// FetchMessages is not supported yet: Teams keeps message history in
// Microsoft Graph.
func (a *Adapter) FetchMessages(context.Context, string, chat.FetchOptions) (*chat.MessagePage, error) {
	return nil, chat.NotSupported("teams", "fetching messages")
}

// FetchThread describes a thread from its ID.
func (a *Adapter) FetchThread(_ context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	channelID, err := a.ChannelID(threadID)
	if err != nil {
		return nil, err
	}
	return &chat.ThreadInfo{
		ID:        threadID,
		ChannelID: channelID,
		IsDM:      t.isPersonal(),
		Metadata:  map[string]any{"conversationId": t.ConversationID, "serviceUrl": t.ServiceURL},
	}, nil
}

// messageActivity builds the message activity for m. Files are inlined
// only when sending: an edit keeps the files the message has.
func (a *Adapter) messageActivity(ctx context.Context, m chat.PostableMessage, withFiles bool) (Object, error) {
	activity := Object{"type": "message"}
	var attachments []Object
	if m.Native != nil {
		ac, ok := m.Native.(Object)
		if !ok {
			return nil, fmt.Errorf("teams: a Native message is %T, not a teams.Object Adaptive Card: %w", m.Native, chat.ErrNotSupported)
		}
		attachments = append(attachments, Object{"contentType": adaptiveCardType, "content": ac})
		if m.FallbackText != "" {
			activity["summary"] = m.FallbackText
		}
	} else if m.Card != nil {
		ac, err := CardToAdaptiveCard(m.Card, a.emoji)
		if err != nil {
			return nil, err
		}
		attachments = append(attachments, Object{"contentType": adaptiveCardType, "content": ac})
		if m.FallbackText != "" {
			activity["summary"] = m.FallbackText
		}
	} else {
		activity["text"] = a.renderText(m)
		activity["textFormat"] = "markdown"
	}
	for _, att := range m.Attachments {
		if att.URL == "" {
			return nil, fmt.Errorf("teams: attachment %q has no public URL to send", att.Name)
		}
		attachments = append(attachments, Object{"contentType": firstNonEmpty(att.MIMEType, "application/octet-stream"), "contentUrl": att.URL, "name": att.Name})
	}
	if withFiles {
		for _, f := range m.Files {
			mime := firstNonEmpty(f.MIMEType, "application/octet-stream")
			attachments = append(attachments, Object{
				"contentType": mime,
				"contentUrl":  "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(f.Data),
				"name":        f.Filename,
			})
		}
	}
	if len(attachments) > 0 {
		activity["attachments"] = attachments
	}
	if m.AIGenerated {
		activity["entities"] = []Object{aiGeneratedEntity()}
	}
	if m.FeedbackButtons {
		activity["channelData"] = Object{"feedbackLoop": Object{"type": "default"}}
	}
	return activity, nil
}

// renderText renders a text message in Teams' Markdown.
func (a *Adapter) renderText(m chat.PostableMessage) string {
	var text string
	switch {
	case m.Markdown != "":
		text = renderMarkdown(markdown.Parse(m.Markdown))
	case m.AST != nil:
		text = renderMarkdown(m.AST)
	default:
		text = m.Text
	}
	return unicodeEmoji(text, a.emoji)
}

// aiGeneratedEntity is the message entity that labels a message as AI
// generated.
func aiGeneratedEntity() Object {
	return Object{
		"type":           "https://schema.org/Message",
		"@type":          "Message",
		"@context":       "https://schema.org",
		"@id":            "",
		"additionalType": []string{"AIGeneratedContent"},
	}
}

// reactionType returns the Teams reaction for an emoji: Teams' own name
// for the few that differ, else the emoji's name.
func reactionType(e chat.Emoji) string {
	if r, ok := teamsReactions[string(e)]; ok {
		return r
	}
	return string(e)
}

var teamsReactions = map[string]string{
	"check":     "2705_whiteheavycheckmark",
	"eyes":      "1f440_eyes",
	"pin":       "1f4cc_pushpin",
	"rocket":    "launch",
	"thinking":  "think",
	"thumbs_up": "like",
	"x":         "274c_crossmark",
}

// OpenModal opens a dialog for a dialog button press. triggerID is the
// press the dialog answers; the dialog must open within
// Config.DialogOpenTimeout of it.
func (a *Adapter) OpenModal(_ context.Context, triggerID string, m *card.Modal, contextID string) (string, error) {
	v, ok := a.dialogs.Load(triggerID)
	if !ok {
		return "", errors.New("teams: a dialog can only open in answer to a dialog button, before it times out")
	}
	select {
	case v.(chan openedDialog) <- openedDialog{modal: m, contextID: contextID}:
		return contextID, nil
	default:
		return "", errors.New("teams: this button already opened a dialog")
	}
}

// openedDialog is a dialog a handler opened for a dialog button.
type openedDialog struct {
	modal     *card.Modal
	contextID string
}
