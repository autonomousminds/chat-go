package discord

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/mention"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/internal/plaintext"
	"github.com/autonomousminds/chat-go/internal/utf16"
	"github.com/autonomousminds/chat-go/markdown"
)

// PostMessage implements chat.Adapter. Inside a slash command's handlers, a
// post to the command's conversation answers the command instead.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	payload, files, err := a.payload(m)
	if err != nil {
		return nil, err
	}
	if c := commandReplyFor(ctx, threadID); c != nil {
		sent, err := a.answerCommand(ctx, c, threadID, payload, files)
		if !expired(err) || c.ephemeral() {
			return sent, err
		}
		// Too late to answer the command: post to its conversation.
	}
	target, err := a.target(ctx, t)
	if err != nil {
		return nil, err
	}
	return a.create(ctx, target, threadID, payload, files)
}

// PostChannelMessage implements chat.ChannelPoster: it posts to the
// channel's own timeline, outside any thread.
func (a *Adapter) PostChannelMessage(ctx context.Context, channelID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(channelID)
	if err != nil {
		return nil, err
	}
	payload, files, err := a.payload(m)
	if err != nil {
		return nil, err
	}
	if commandReplyFor(ctx, channelID) != nil {
		return a.PostMessage(ctx, channelID, m)
	}
	return a.create(ctx, t.Channel, channelID, payload, files)
}

// create posts a message in a channel or thread.
func (a *Adapter) create(ctx context.Context, channel, threadID string, payload *MessagePayload, files []upload) (*chat.SentMessage, error) {
	const op = "POST /channels/{id}/messages"
	var sent Message
	var err error
	if len(files) > 0 {
		err = a.callWithFiles(ctx, apiRequest{op: op, method: http.MethodPost, path: "/channels/" + channel + "/messages", asBot: true}, payload, files, &sent)
	} else {
		err = a.call(ctx, op, http.MethodPost, "/channels/"+channel+"/messages", payload, &sent)
	}
	if err != nil {
		return nil, err
	}
	a.rememberFormat(ctx, sent.ID, payload)
	return &chat.SentMessage{ID: sent.ID, ThreadID: threadID, Raw: &sent}, nil
}

// answerCommand answers a slash command through its interaction: the first
// answer fills in the deferred "thinking" response, later ones follow it.
func (a *Adapter) answerCommand(ctx context.Context, c *commandReply, threadID string, payload *MessagePayload, files []upload) (*chat.SentMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	path := a.webhookPath(c)
	method, op := http.MethodPost, "POST /webhooks/{app}/{token}"
	if len(c.sent) == 0 {
		path += "/messages/@original"
		method, op = http.MethodPatch, "PATCH /webhooks/{app}/{token}/messages/@original"
	} else {
		path += "?wait=true"
	}
	body := *payload
	body.Flags |= c.flags
	var sent Message
	var err error
	if len(files) > 0 {
		err = a.callWithFiles(ctx, apiRequest{op: op, method: method, path: path}, &body, files, &sent)
	} else {
		err = a.callInteraction(ctx, op, method, path, &body, &sent)
	}
	if err != nil {
		return nil, err
	}
	c.sent = append(c.sent, sent.ID)
	a.rememberFormat(ctx, sent.ID, &body)
	return &chat.SentMessage{ID: sent.ID, ThreadID: threadID, Raw: &sent}, nil
}

// webhookPath is the API path of a command's interaction webhook.
func (a *Adapter) webhookPath(c *commandReply) string {
	return "/webhooks/" + a.cfg.ApplicationID + "/" + url.PathEscape(c.token)
}

// EditMessage implements chat.MessageEditor. Text replaces a card and a card
// replaces text.
func (a *Adapter) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	if len(m.Files) > 0 {
		return nil, chat.NotSupported("discord", "files in edits")
	}
	payload, _, err := a.payload(m)
	if err != nil {
		return nil, err
	}
	// Empty lists remove the embeds and components the message had. A
	// Components v2 card must clear the content with null.
	body := map[string]any{"embeds": []Embed{}, "components": []Component{}}
	if payload.Embeds != nil {
		body["embeds"] = payload.Embeds
	}
	if payload.Components != nil {
		body["components"] = payload.Components
	}
	switch {
	case payload.Flags&flagIsComponentsV2 != 0:
		body["content"] = nil
		body["flags"] = payload.Flags
	case isCard(m.Body):
		body["content"] = payload.Content
		if payload.Flags != 0 {
			body["flags"] = payload.Flags
		}
	default:
		// Discord never takes the Components v2 flag off a message, and
		// such a message shows text only in a text display component.
		v2, err := a.isComponentsV2(ctx, messageID)
		if err != nil {
			return nil, err
		}
		if v2 {
			body["components"] = []Component{textDisplay(payload.Content)}
			body["content"] = nil
			body["flags"] = flagIsComponentsV2
		} else {
			body["content"] = payload.Content
		}
	}
	var edited Message
	if err := a.changeMessage(ctx, threadID, messageID, http.MethodPatch, body, &edited); err != nil {
		return nil, err
	}
	a.rememberFormat(ctx, messageID, payload)
	return &chat.SentMessage{ID: edited.ID, ThreadID: threadID, Raw: &edited}, nil
}

// rememberFormat records that the message id was sent as a Components v2
// message, when payload is one, so a later text edit keeps that format. The
// message is on Discord already, so a failure is only logged: an error would
// make callers send it again.
func (a *Adapter) rememberFormat(ctx context.Context, id string, payload *MessagePayload) {
	if payload.Flags&flagIsComponentsV2 == 0 || id == "" {
		return
	}
	host, err := a.hostOf()
	if err != nil {
		return // not initialized: no state to record it in
	}
	ctx = context.WithoutCancel(ctx)
	if err := host.State().Set(ctx, componentsV2KeyPrefix+id, json.RawMessage("true"), componentsV2TTL); err != nil {
		host.Logger().WarnContext(ctx, "discord: recording a message's format", "message", id, "error", err)
	}
}

// isComponentsV2 reports whether the message id was sent as a Components v2
// message.
func (a *Adapter) isComponentsV2(ctx context.Context, id string) (bool, error) {
	host, err := a.hostOf()
	if err != nil {
		return false, err
	}
	v, err := host.State().Get(ctx, componentsV2KeyPrefix+id)
	if err != nil {
		return false, fmt.Errorf("discord: reading the format of message %s: %w", id, err)
	}
	return v != nil, nil
}

// componentsV2KeyPrefix keys the record of a message sent as Components v2.
const componentsV2KeyPrefix = "discord:components-v2:"

// componentsV2TTL is how long that record is kept: long enough for any
// edit a bot makes to its own message.
const componentsV2TTL = 30 * 24 * time.Hour

// DeleteMessage implements chat.MessageDeleter.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, messageID string) error {
	return a.changeMessage(ctx, threadID, messageID, http.MethodDelete, nil, nil)
}

// changeMessage edits or deletes a message. Inside a slash command's
// handlers, an answer to the command is changed through its interaction, the
// only way to reach an ephemeral one.
func (a *Adapter) changeMessage(ctx context.Context, threadID, messageID, method string, body, out any) error {
	if err := checkMessageID(messageID); err != nil {
		return err
	}
	if c := commandReplyFor(ctx, threadID); c != nil && c.answered(messageID) {
		err := a.callInteraction(ctx, method+" /webhooks/{app}/{token}/messages/{id}", method, a.webhookPath(c)+"/messages/"+messageID, body, out)
		if !expired(err) || c.ephemeral() {
			return err
		}
	}
	return a.withMessageChannel(ctx, threadID, messageID, func(channel string) error {
		return a.call(ctx, method+" /channels/{id}/messages/{id}", method, "/channels/"+channel+"/messages/"+messageID, body, out)
	})
}

// AddReaction implements chat.Reactor.
func (a *Adapter) AddReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	return a.react(ctx, threadID, messageID, e, http.MethodPut)
}

// RemoveReaction implements chat.Reactor.
func (a *Adapter) RemoveReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	return a.react(ctx, threadID, messageID, e, http.MethodDelete)
}

func (a *Adapter) react(ctx context.Context, threadID, messageID string, e chat.Emoji, method string) error {
	emoji := a.emoji.Unicode(e)
	if m := customEmojiID.FindStringSubmatch(emoji); m != nil {
		emoji = m[1] // the API takes <:name:id> without the brackets
	}
	emoji = url.PathEscape(emoji)
	return a.withMessageChannel(ctx, threadID, messageID, func(channel string) error {
		return a.call(ctx, method+" /channels/{id}/messages/{id}/reactions/{emoji}/@me", method,
			"/channels/"+channel+"/messages/"+messageID+"/reactions/"+emoji+"/@me", nil, nil)
	})
}

// StartTyping implements chat.TypingStarter. Discord shows the indicator for ten
// seconds or until the bot posts.
func (a *Adapter) StartTyping(ctx context.Context, threadID string, _ chat.TypingOptions) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	target, err := a.target(ctx, t)
	if err != nil {
		return err
	}
	return a.call(oneshot.Context(ctx), "POST /channels/{id}/typing", http.MethodPost, "/channels/"+target+"/typing", nil, nil)
}

// OpenDM implements chat.DMOpener.
func (a *Adapter) OpenDM(ctx context.Context, userID string) (string, error) {
	if !isSnowflake(userID) {
		return "", fmt.Errorf("discord: %q is not a user ID", userID)
	}
	var dm Channel
	if err := a.call(ctx, "POST /users/@me/channels", http.MethodPost, "/users/@me/channels", map[string]string{"recipient_id": userID}, &dm); err != nil {
		return "", err
	}
	return ThreadID{Guild: dmGuild, Channel: dm.ID}.String(), nil
}

// SetThreadTitle renames the Discord thread of a conversation, cutting the
// title to the 100 characters Discord allows. It does
// nothing for a conversation that is not a thread.
func (a *Adapter) SetThreadTitle(ctx context.Context, threadID, title string) error {
	t, err := DecodeThreadID(threadID)
	if err != nil || t.Thread == "" {
		return err
	}
	target, err := a.target(ctx, t)
	if err != nil {
		return err
	}
	return a.call(ctx, "PATCH /channels/{id}", http.MethodPatch, "/channels/"+target, map[string]string{"name": utf16.Truncate(title, maxThreadName)}, nil)
}

// target returns the channel that holds a conversation's messages, after
// checking that its thread belongs to its channel, so that a thread ID
// cannot pair a thread with a channel it is not in.
func (a *Adapter) target(ctx context.Context, t ThreadID) (string, error) {
	if t.Thread == "" {
		return t.Channel, nil
	}
	parent, ok := a.channels.parent(t.Thread)
	if !ok {
		c, err := a.fetchChannel(ctx, t.Thread)
		if err != nil {
			return "", err
		}
		parent = c.ParentID
		a.channels.remember(t.Thread, parent)
	}
	if parent != t.Channel {
		return "", fmt.Errorf("discord: thread %s is not in channel %s: %w", t.Thread, t.Channel, chat.ErrInvalidThreadID)
	}
	return t.Thread, nil
}

// withMessageChannel runs call with the channel that holds a message. A
// thread started on a message has that message's ID, and the message lives
// in the parent channel: when the message is the thread's own, the thread
// is tried first and the parent channel after an unknown-message error.
func (a *Adapter) withMessageChannel(ctx context.Context, threadID, messageID string, call func(channel string) error) error {
	if err := checkMessageID(messageID); err != nil {
		return err
	}
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	target, err := a.target(ctx, t)
	if err != nil {
		return err
	}
	err = call(target)
	if t.Thread != "" && t.Thread == messageID && hasCode(err, errUnknownMessage) {
		return call(t.Channel)
	}
	return err
}

// payload renders a message for Discord, with the files to upload.
func (a *Adapter) payload(m chat.PostableMessage) (*MessagePayload, []upload, error) {
	if len(m.Attachments) > 0 {
		return nil, nil, chat.NotSupported("discord", "attachments by URL")
	}
	var p *MessagePayload
	switch b := m.Body.(type) {
	case chat.NativeBody:
		switch n := b.Message.(type) {
		case *MessagePayload:
			p = n.clone()
		case MessagePayload:
			p = n.clone()
		default:
			return nil, nil, chat.NotSupported("discord", fmt.Sprintf("native messages of type %T", b.Message))
		}
	case chat.CardBody:
		var err error
		if p, err = RenderCard(b.Card, a.cfg.ContentFormat, a.emoji); err != nil {
			return nil, nil, err
		}
	default:
		p = &MessagePayload{Content: truncate(a.renderText(b))}
	}
	files := make([]upload, len(m.Files))
	for i, f := range m.Files {
		// Without a name, Discord takes the part for a field, not a file.
		name := cmp.Or(f.Filename, "file-"+strconv.Itoa(i+1))
		files[i] = upload{name: name, mimeType: f.MIMEType, data: f.Data}
	}
	if err := attachFilesV2(p, files); err != nil {
		return nil, nil, err
	}
	return p, files, nil
}

// isCard reports whether b is a card or a payload of the caller's own.
func isCard(b chat.Body) bool {
	switch b.(type) {
	case chat.CardBody, chat.NativeBody:
		return true
	default:
		return false
	}
}

// renderText renders a text body as Discord's Markdown, with its emoji
// placeholders replaced: in tables first, as they are drawn to the width of
// their text. The addresses of a table's links are left out when the message
// would be cut because of them.
func (a *Adapter) renderText(b chat.Body) string {
	text := a.renderTextWith(b, plaintext.DrawTables)
	if utf16.Len(text) > maxContentLength {
		return a.renderTextWith(b, plaintext.DrawTablesAlone)
	}
	return text
}

func (a *Adapter) renderTextWith(b chat.Body, drawTables func(*markdown.Root, func(string) string) *markdown.Root) string {
	unicode := func(s string) string { return chat.ReplaceEmojiPlaceholders(s, a.emoji.Unicode) }
	switch b := b.(type) {
	case chat.MarkdownBody:
		return unicode(renderMarkdownSource(string(b), drawTables(markdown.Parse(string(b)), unicode)))
	case chat.ASTBody:
		return unicode(RenderMarkdown(drawTables(b.Root, unicode)))
	case chat.TextBody:
		return unicode(mention.ReplaceBare(string(b), func(_, name string) string { return "<@" + name + ">" }))
	default:
		return ""
	}
}

// attachFilesV2 shows uploaded files inside a Components v2 message, which
// draws only what its components name: images and videos as a gallery,
// other files as file components.
func attachFilesV2(p *MessagePayload, files []upload) error {
	if len(files) == 0 || p.Flags&flagIsComponentsV2 == 0 {
		return nil
	}
	var refs []Component
	// The first file of a name keeps it, as a native message's own
	// components may refer to it.
	taken := map[string]bool{}
	for _, f := range files {
		taken[attachmentName(f.name)] = true
	}
	used := map[string]bool{}
	for i := range files {
		f := &files[i]
		title := f.name
		f.name = attachmentName(f.name)
		if used[f.name] {
			for base, n := f.name, 2; taken[f.name]; n++ {
				f.name = strconv.Itoa(n) + "-" + base
			}
			taken[f.name] = true
		}
		used[f.name] = true
		ref := Media{URL: "attachment://" + f.name}
		if strings.HasPrefix(f.mimeType, "image/") || strings.HasPrefix(f.mimeType, "video/") {
			refs = append(refs, Component{Type: ComponentMediaGallery, Items: []MediaItem{{Media: ref, Description: utf16.Truncate(title, maxAltLength)}}})
		} else {
			refs = append(refs, Component{Type: ComponentFile, File: &ref})
		}
	}
	for i := range p.Components {
		if p.Components[i].Type == ComponentContainer {
			p.Components[i].Components = slices.Concat(p.Components[i].Components, refs)
			return checkComponentsV2(p.Components)
		}
	}
	p.Components = append(p.Components, refs...)
	return checkComponentsV2(p.Components)
}

// attachmentName makes a file name one that an attachment:// URL can refer
// to: letters, digits, dots, dashes and underscores. Discord rewrites others.
func attachmentName(name string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x80 && (r == '.' || r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return r
		}
		return '_'
	}, name)
}

// truncate cuts content to Discord's 2,000 characters, ending in "...".
func truncate(content string) string {
	if utf16.Len(content) <= maxContentLength {
		return content
	}
	return utf16.Prefix(content, maxContentLength-3) + "..."
}
