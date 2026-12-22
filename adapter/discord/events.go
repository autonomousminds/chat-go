package discord

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// handleForwarded dispatches a Gateway event that a listener forwarded.
// Events other than new messages and reactions are acknowledged unread.
func (a *Adapter) handleForwarded(ctx context.Context, host chat.Host, ev *ForwardedEvent) error {
	switch ev.Type {
	case "GATEWAY_MESSAGE_CREATE":
		var m Message
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			return fmt.Errorf("%w: message: %w", errMalformedEvent, err)
		}
		if !m.isWritten() {
			return nil
		}
		return a.handleMessage(ctx, host, &m)
	case "GATEWAY_MESSAGE_REACTION_ADD", "GATEWAY_MESSAGE_REACTION_REMOVE":
		var r Reaction
		if err := json.Unmarshal(ev.Data, &r); err != nil {
			return fmt.Errorf("%w: reaction: %w", errMalformedEvent, err)
		}
		return a.handleReaction(ctx, host, &r, ev.Type == "GATEWAY_MESSAGE_REACTION_ADD")
	}
	return nil
}

// errMalformedEvent is a forwarded event that cannot be decoded.
var errMalformedEvent = errors.New("discord: malformed forwarded event")

// handleMessage delivers a new message. A mention outside a thread starts a
// Discord thread on the message, where the conversation goes on.
func (a *Adapter) handleMessage(ctx context.Context, host chat.Host, m *Message) error {
	guild := cmp.Or(m.GuildID, dmGuild)
	parent, thread := a.conversation(ctx, host, guild, m.ChannelID, m.Thread, m.ChannelType)
	mentioned := a.isMentioned(m, parent)
	own := m.Author.ID == a.cfg.ApplicationID // the Chat ignores these
	if thread == "" && mentioned && guild != dmGuild && !own {
		created, err := a.startThread(ctx, m.ChannelID, m.ID)
		if err != nil {
			// The reply goes to the channel instead.
			host.Logger().WarnContext(ctx, "discord: starting a thread for a mention", "message", m.ID, "error", err)
		} else {
			thread = created
		}
	}
	threadID := ThreadID{Guild: guild, Channel: parent, Thread: thread}.String()
	msg := a.parseMessage(m, threadID)
	msg.IsMention = mentioned
	// A ping, a role mention, @everyone or an allowlisted channel settles
	// it; otherwise the Chat may still find "@name" in the text.
	msg.MentionChecked = mentioned
	return host.ProcessMessage(ctx, a, threadID, msg)
}

// handleReaction delivers a reaction added or removed.
func (a *Adapter) handleReaction(ctx context.Context, host chat.Host, r *Reaction, added bool) error {
	guild := cmp.Or(r.GuildID, dmGuild)
	parent, thread := a.conversation(ctx, host, guild, r.ChannelID, r.Thread, r.ChannelType)
	user := r.User
	if user == nil && r.Member != nil {
		user = r.Member.User
	}
	if user == nil {
		// Discord leaves the user out of reactions in direct messages.
		user = &User{ID: r.UserID}
		if info, err := a.fetchUser(ctx, r.UserID); err == nil {
			user = info
		} else {
			host.Logger().WarnContext(ctx, "discord: looking up a reacting user", "user", r.UserID, "error", err)
		}
	}
	if user.ID == "" {
		host.Logger().WarnContext(ctx, "discord: reaction without a user", "message", r.MessageID)
		return nil
	}
	name := cmp.Or(r.Emoji.Name, "unknown")
	raw := name
	emoji := a.emoji.FromUnicode(name)
	if r.Emoji.ID != "" {
		raw = "<:" + name + ":" + r.Emoji.ID + ">"
		if r.Emoji.Animated {
			raw = "<a:" + name + ":" + r.Emoji.ID + ">"
		}
		// A custom emoji may be configured as AddReaction takes it.
		custom := name + ":" + r.Emoji.ID
		if e := a.emoji.FromUnicode(custom); e != chat.Emoji(custom) {
			emoji = e
		}
	}
	who := a.author(user)
	who.FullName = user.Username
	return host.ProcessReaction(ctx, chat.ReactionEvent{
		Adapter:   a,
		ThreadID:  ThreadID{Guild: guild, Channel: parent, Thread: thread}.String(),
		MessageID: r.MessageID,
		Emoji:     emoji,
		RawEmoji:  raw,
		Added:     added,
		User:      who,
		Raw:       r,
	})
}

// conversation returns the parent channel and thread of an event in
// channel: the thread a forwarder named, else what the channel cache or a
// channel lookup says. A channel that is not a thread is its own parent.
// A failed lookup is logged and the channel taken as not a thread.
func (a *Adapter) conversation(ctx context.Context, host chat.Host, guild, channel string, forwarded *ForwardedThread, channelType *int) (parent, thread string) {
	switch {
	case forwarded != nil && forwarded.ID != "" && forwarded.ParentID != "":
		a.channels.remember(forwarded.ID, forwarded.ParentID)
		return forwarded.ParentID, forwarded.ID
	case guild == dmGuild:
		return channel, ""
	case channelType != nil && !isThread(*channelType):
		return channel, ""
	}
	if p, ok := a.channels.parent(channel); ok {
		if p == "" {
			return channel, ""
		}
		return p, channel
	}
	c, err := a.fetchChannel(ctx, channel)
	if err != nil {
		host.Logger().WarnContext(ctx, "discord: looking up a channel", "channel", channel, "error", err)
		return channel, ""
	}
	if isThread(c.Type) && c.ParentID != "" {
		a.channels.remember(channel, c.ParentID)
		return c.ParentID, channel
	}
	a.channels.remember(channel, "")
	return channel, ""
}

// startThread starts a thread on a message and returns its ID. When the
// message already has one, its ID is the message's.
func (a *Adapter) startThread(ctx context.Context, channel, messageID string) (string, error) {
	body := map[string]any{
		"name":                  "Thread " + a.now().UTC().Format("2006-01-02 15:04"),
		"auto_archive_duration": 1440, // minutes
	}
	var created Channel
	err := a.call(ctx, "POST /channels/{id}/messages/{id}/threads", http.MethodPost, "/channels/"+channel+"/messages/"+messageID+"/threads", body, &created)
	switch {
	case hasCode(err, errThreadAlreadyCreated):
		created.ID = messageID
	case err != nil:
		return "", err
	}
	a.channels.remember(created.ID, channel)
	return created.ID, nil
}

// parseMessage converts a Discord message in threadID. A thread's starter
// message stands for the message it refers to. Forwarded messages'
// content and files are appended.
func (a *Adapter) parseMessage(raw *Message, threadID string) *chat.Message {
	m := raw
	if raw.Type == messageTypeThreadStarter && raw.ReferencedMessage != nil {
		m = raw.ReferencedMessage
	}
	texts := []string{m.Content}
	files := m.Attachments
	stickers := m.StickerItems
	for _, s := range m.MessageSnapshots {
		texts = append(texts, s.Message.Content)
		files = slices.Concat(files, s.Message.Attachments)
		stickers = slices.Concat(stickers, s.Message.StickerItems)
	}
	text := joinNonEmpty(texts, "\n\n")
	if text == "" {
		text = describeContent(m.Poll, stickers)
	}
	formatted := ParseMessage(text)
	out := &chat.Message{
		ID:        m.ID,
		ThreadID:  threadID,
		Text:      markdown.PlainText(formatted),
		Formatted: formatted,
		Raw:       raw,
		Author:    a.author(&m.Author),
		Metadata:  chat.MessageMetadata{DateSent: m.sent()},
	}
	if m.EditedTimestamp != nil && *m.EditedTimestamp != "" {
		out.Metadata.Edited = true
		out.Metadata.EditedAt = (&Message{Timestamp: *m.EditedTimestamp}).sent()
	}
	if m.Type == messageTypeReply && m.ReferencedMessage != nil {
		out.ReplyTo = a.parseMessage(m.ReferencedMessage, repliedThread(m.ReferencedMessage, threadID))
	}
	for _, f := range files {
		out.Attachments = append(out.Attachments, a.RehydrateAttachment(chat.Attachment{
			Type:          attachmentType(f.ContentType),
			URL:           f.URL,
			Name:          f.Filename,
			MIMEType:      f.ContentType,
			Size:          f.Size,
			Width:         f.Width,
			Height:        f.Height,
			FetchMetadata: map[string]string{"url": f.URL},
		}))
	}
	for _, s := range stickers {
		if s.FormatType != stickerLottie { // which is no image
			out.Attachments = append(out.Attachments, a.stickerImage(s))
		}
	}
	return out
}

// describeContent describes a poll or stickers sent without text, so that such
// a message never arrives empty. Discord shows their words as typed, so marks in
// them are escaped.
func describeContent(poll *Poll, stickers []Sticker) string {
	var lines []string
	if poll != nil {
		lines = append(lines, "📊 "+escapeSyntax(poll.Question.Text))
		for _, answer := range poll.Answers {
			lines = append(lines, "- "+escapeSyntax(describePollMedia(answer.PollMedia)))
		}
	}
	for _, s := range stickers {
		lines = append(lines, escapeSyntax(cmp.Or(s.Name, "sticker")))
	}
	return strings.Join(lines, "\n")
}

// describePollMedia returns the emoji and the text of a poll's answer.
func describePollMedia(m PollMedia) string {
	if m.Emoji == nil || m.Emoji.Name == "" {
		return m.Text
	}
	emoji := m.Emoji.Name
	if m.Emoji.ID != "" {
		emoji = ":" + emoji + ":"
	}
	return strings.TrimSpace(emoji + " " + m.Text)
}

// stickerImage returns a sticker as an image to download.
//
// See https://discord.com/developers/docs/reference#image-formatting-cdn-endpoints
func (a *Adapter) stickerImage(s Sticker) chat.Attachment {
	mimeType, url := "image/png", "https://cdn.discordapp.com/stickers/"+s.ID+".png"
	if s.FormatType == stickerGIF {
		mimeType, url = "image/gif", "https://media.discordapp.net/stickers/"+s.ID+".gif"
	}
	return a.RehydrateAttachment(chat.Attachment{
		Type:          chat.AttachmentImage,
		URL:           url,
		Name:          s.Name,
		MIMEType:      mimeType,
		FetchMetadata: map[string]string{"url": url},
	})
}

// repliedThread returns the thread that m, which a message in threadID
// replies to, is in: the channel when only the reply is in a Discord thread.
// The message a thread started on counts as in it.
func repliedThread(m *Message, threadID string) string {
	t, err := DecodeThreadID(threadID)
	if err != nil || t.Thread == "" || m.ChannelID != t.Channel || m.ID == t.Thread {
		return threadID
	}
	t.Thread = ""
	return t.String()
}

// RehydrateAttachment implements chat.AttachmentRehydrater. Discord's
// attachment URLs are signed, so Fetch needs no token; they expire after a
// day.
func (a *Adapter) RehydrateAttachment(att chat.Attachment) chat.Attachment {
	url := cmp.Or(att.FetchMetadata["url"], att.URL)
	if !strings.HasPrefix(url, "https://") {
		return att
	}
	att.Fetch = func(ctx context.Context) (io.ReadCloser, error) { return a.download(ctx, url) }
	return att
}

func (a *Adapter) download(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "discord", Op: "download", Err: withoutURL(err)}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &chat.PlatformError{Adapter: "discord", Op: "download", StatusCode: resp.StatusCode}
	}
	return resp.Body, nil
}

func attachmentType(contentType string) chat.AttachmentType {
	switch {
	case strings.HasPrefix(contentType, "image/"):
		return chat.AttachmentImage
	case strings.HasPrefix(contentType, "video/"):
		return chat.AttachmentVideo
	case strings.HasPrefix(contentType, "audio/"):
		return chat.AttachmentAudio
	}
	return chat.AttachmentFile
}

func joinNonEmpty(parts []string, sep string) string {
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, sep)
}
