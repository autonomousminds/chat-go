package gchat

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// PostMessage implements chat.Adapter. When the thread is gone, Google Chat
// starts a new one, whose ID the sent message then has. A card is sent as a
// card alone, since Google Chat would show text above it. Native takes
// []gchat.CardV2. Files and attachments are not supported.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	body, err := a.messageBody(m)
	if err != nil {
		return nil, err
	}
	return a.create(ctx, t, threadID, body)
}

// PostChannelMessage implements chat.ChannelPoster: it starts a new
// conversation at the top level of a space. The sent message's ThreadID is
// the new thread.
func (a *Adapter) PostChannelMessage(ctx context.Context, channelID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(channelID)
	if err != nil {
		return nil, err
	}
	body, err := a.messageBody(m)
	if err != nil {
		return nil, err
	}
	return a.create(ctx, ThreadID{Space: t.Space, DM: t.DM}, channelID, body)
}

// PostEphemeral implements chat.EphemeralPoster: the message is shown to
// userID alone, "users/{id}".
func (a *Adapter) PostEphemeral(ctx context.Context, threadID, userID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	body, err := a.messageBody(m)
	if err != nil {
		return nil, err
	}
	body.PrivateMessageViewer = &User{Name: userID}
	return a.create(ctx, t, threadID, body)
}

// MentionUser implements chat.Mentioner for a user, "users/{id}", or
// "users/all" for everyone in the space. Google documents mentions for the
// text of a message, not for cards.
//
// See https://developers.google.com/workspace/chat/format-messages
func (a *Adapter) MentionUser(userID string) string { return "<" + userID + ">" }

// create posts body in t's space, replying in its thread when it has one.
// threadID is the ID the caller knows t by.
func (a *Adapter) create(ctx context.Context, t ThreadID, threadID string, body *Message) (*chat.SentMessage, error) {
	var query url.Values
	// A message without a thread is a conversation of its own, named by the
	// message (see eventThreadID), which Google Chat can't reply in.
	if threadNamePattern.MatchString(t.Thread) {
		body.Thread = &Thread{Name: t.Thread}
		query = url.Values{"messageReplyOption": {"REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD"}}
	}
	var sent Message
	if err := a.call(ctx, asBot, request{op: "spaces.messages.create", method: http.MethodPost, url: a.api + resourcePath(t.Space) + "/messages", query: query, body: body}, &sent); err != nil {
		return nil, err
	}
	if sent.Thread != nil && sent.Thread.Name != "" && sent.Thread.Name != t.Thread {
		known, _ := a.spaces.isDM(t.Space)
		threadID = conversationID(t.Space, sent.Thread.Name, sent.Space.isDM(t.DM || known))
	}
	return &chat.SentMessage{ID: sent.Name, ThreadID: threadID, Raw: &sent}, nil
}

// threadNamePattern matches a thread's resource name.
var threadNamePattern = regexp.MustCompile(`^spaces/[A-Za-z0-9_-]+/threads/[A-Za-z0-9_-]+$`)

// EditMessage implements chat.MessageEditor. Text replaces a card and a card
// replaces text.
func (a *Adapter) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	if _, err := checkMessageInSpace(threadID, messageID); err != nil {
		return nil, err
	}
	body, err := a.messageBody(m)
	if err != nil {
		return nil, err
	}
	// Both are always written, since an empty one removes what the message
	// had.
	cards := body.CardsV2
	if cards == nil {
		cards = []CardV2{}
	}
	update := map[string]any{"text": body.Text, "cardsV2": cards}
	var updated Message
	if err := a.call(ctx, asBot, request{op: "spaces.messages.update", method: http.MethodPatch, url: a.api + resourcePath(messageID), query: url.Values{"updateMask": {"text,cardsV2"}}, body: update}, &updated); err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: updated.Name, ThreadID: threadID, Raw: &updated}, nil
}

// DeleteMessage implements chat.MessageDeleter.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, messageID string) error {
	if _, err := checkMessageInSpace(threadID, messageID); err != nil {
		return err
	}
	return a.call(ctx, asBot, request{op: "spaces.messages.delete", method: http.MethodDelete, url: a.api + resourcePath(messageID)}, nil)
}

// AddReaction implements chat.Reactor.
func (a *Adapter) AddReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	if _, err := checkMessageInSpace(threadID, messageID); err != nil {
		return err
	}
	body := map[string]any{"emoji": map[string]string{"unicode": a.emoji.Unicode(e)}}
	return a.call(ctx, asBot, request{op: "spaces.messages.reactions.create", method: http.MethodPost, url: a.api + resourcePath(messageID) + "/reactions", body: body}, nil)
}

// RemoveReaction implements chat.Reactor. Google Chat deletes a reaction by
// its name, so the message's reactions are listed to find it; removing a
// reaction that is not there does nothing.
func (a *Adapter) RemoveReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	if _, err := checkMessageInSpace(threadID, messageID); err != nil {
		return err
	}
	unicode := a.emoji.Unicode(e)
	query := url.Values{"filter": {"emoji.unicode = " + jsonString(unicode)}, "pageSize": {"200"}}
	for {
		var list struct {
			Reactions     []Reaction `json:"reactions"`
			NextPageToken string     `json:"nextPageToken"`
		}
		if err := a.call(ctx, asBot, request{op: "spaces.messages.reactions.list", method: http.MethodGet, url: a.api + resourcePath(messageID) + "/reactions", query: query}, &list); err != nil {
			return err
		}
		for _, r := range list.Reactions {
			mine := a.isSelf(r.User) || a.cfg.BotUserID == "" && (r.User == nil || r.User.Type != "HUMAN")
			if r.Emoji.Unicode == unicode && r.Name != "" && mine {
				return a.call(ctx, asBot, request{op: "spaces.messages.reactions.delete", method: http.MethodDelete, url: a.api + resourcePath(r.Name)}, nil)
			}
		}
		if list.NextPageToken == "" {
			return nil
		}
		query.Set("pageToken", list.NextPageToken)
	}
}

// OpenDM implements chat.DMOpener for a user, "users/{id}". It finds the
// app's direct message with the user. When there is none yet, it sets one
// up acting as that user, which needs domain-wide delegation (signalled by
// ImpersonateUser) and the user's email, known once the user has written in
// a space the app is in; without them it returns ErrCannotOpenDM.
func (a *Adapter) OpenDM(ctx context.Context, userID string) (string, error) {
	var found Space
	err := a.call(ctx, asBot, request{op: "spaces.findDirectMessage", method: http.MethodGet, url: a.api + "/v1/spaces:findDirectMessage", query: url.Values{"name": {userID}}}, &found)
	switch {
	case err == nil && found.Name != "":
		return ThreadID{Space: found.Name, DM: true}.String(), nil
	case err != nil && !isNotFound(err):
		return "", err
	}
	if a.cfg.ImpersonateUser == "" {
		return "", fmt.Errorf("%w: %s: no domain-wide delegation", ErrCannotOpenDM, userID)
	}
	user, err := a.users.get(ctx, userID)
	if err != nil {
		return "", err
	}
	if user == nil || user.Email == "" {
		return "", fmt.Errorf("%w: %s: email unknown", ErrCannotOpenDM, userID)
	}
	// A direct message between the app and one user is set up by that
	// user, with no memberships.
	token := func(ctx context.Context) (string, error) { return a.tokens.token(ctx, userScopes, user.Email) }
	body := map[string]any{"space": map[string]any{"spaceType": "DIRECT_MESSAGE", "singleUserBotDm": true}}
	var created Space
	if err := a.callWith(ctx, token, request{op: "spaces.setup", method: http.MethodPost, url: a.api + "/v1/spaces:setup", body: body}, &created); err != nil {
		return "", err
	}
	if created.Name == "" {
		return "", &chat.PlatformError{Adapter: "gchat", Op: "spaces.setup", Err: errNoSpaceName}
	}
	return ThreadID{Space: created.Name, DM: true}.String(), nil
}

// messageBody renders m as a message's text or cards.
func (a *Adapter) messageBody(m chat.PostableMessage) (*Message, error) {
	if len(m.Files) > 0 || len(m.Attachments) > 0 {
		return nil, chat.NotSupported("gchat", "files and attachments")
	}
	var text string
	convert := func(s string) string { return chat.ReplaceEmojiPlaceholders(s, a.emoji.Unicode) }
	switch b := m.Body.(type) {
	case chat.NativeBody:
		cards, ok := b.Message.([]CardV2)
		if !ok {
			return nil, fmt.Errorf("gchat: a Native message is %T, not []gchat.CardV2: %w", b.Message, chat.ErrNotSupported)
		}
		return &Message{CardsV2: cards, FallbackText: b.FallbackText}, nil
	case chat.CardBody:
		c := RenderCard(b.Card, CardOptions{CardID: newCardID(), EndpointURL: a.buttonEndpoint(), Emoji: a.emoji})
		return &Message{CardsV2: []CardV2{c}, FallbackText: cmp.Or(b.FallbackText, markdown.PlainText(markdown.Parse(CardText(b.Card, a.emoji))))}, nil
	case chat.MarkdownBody:
		text = renderMarkdown(markdown.Parse(string(b)), convert)
	case chat.ASTBody:
		text = renderMarkdown(b.Root, convert)
	case chat.TextBody:
		text = string(b)
	}
	return &Message{Text: convert(text)}, nil
}

// newCardID returns a card ID unique within its message.
func newCardID() string { return "card-" + rand.Text()[:12] }

// download streams an attachment's data from the media API.
func (a *Adapter) download(ctx context.Context, resourceName string) (io.ReadCloser, error) {
	const op = "media.download"
	token, err := a.accessToken(ctx, asBot)
	if err != nil {
		return nil, err
	}
	segments := strings.Split(resourceName, "/")
	for i, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return nil, fmt.Errorf("gchat: %q is not a media resource name", resourceName)
		}
		segments[i] = url.PathEscape(seg)
	}
	target := a.api + "/v1/media/" + strings.Join(segments, "/") + "?alt=media"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("gchat: %s: %w", op, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "gchat", Op: op, Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, responseError(op, resp, data)
	}
	return resp.Body, nil
}

// jsonString quotes s for an API filter.
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
