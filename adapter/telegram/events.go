package telegram

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/once"
)

const (
	// Media groups (albums) arrive as one update per file. The adapter
	// collects them in the state store until none has arrived for
	// mediaGroupSettle, then delivers them as one message.
	mediaGroupSettle   = time.Second
	mediaGroupTTL      = 30 * time.Second
	mediaGroupLockWait = 50 * time.Millisecond
	mediaGroupRetry    = 200 * time.Millisecond
	maxMediaGroup      = 10

	// mediaGroupLockTTL is longer than the Chat may take to record a message.
	// Were the lock to lapse meanwhile, an item added then would be deleted
	// with those delivered.
	mediaGroupLockTTL = 20 * time.Second

	// dispatchTimeout is how long an update waits for the state store. The
	// poller waits with it, and has no deadline of its own.
	dispatchTimeout = 10 * time.Second

	// businessConnectionTTL bounds how stale a cached business connection
	// gets if Telegram's update about a change of rights is lost.
	businessConnectionTTL = time.Hour
)

// dispatch delivers the events of one update to the host. An error means that
// Telegram should send the update again.
func (a *Adapter) dispatch(ctx context.Context, host chat.Host, u *Update) error {
	ctx, cancel := context.WithTimeout(ctx, dispatchTimeout)
	defer cancel()
	// Connection state is recorded before the allowlist check: the update
	// names no customer, and dropping it would leave a revoked connection
	// looking usable.
	if a.cfg.BusinessMode && u.BusinessConnection != nil {
		if err := a.storeConnection(ctx, host, u.BusinessConnection); err != nil {
			return fmt.Errorf("telegram: recording business connection %s: %w", u.BusinessConnection.ID, err)
		}
	}

	msg := firstMessage(u.Message, u.EditedMessage, u.ChannelPost, u.EditedChannelPost)
	business := firstMessage(u.BusinessMessage, u.EditedBusinessMessage)
	if !a.allowedUpdate(u, msg, business) {
		return nil
	}

	if u.EditedMessage != nil || u.EditedChannelPost != nil {
		isNew, err := a.isNewEdit(ctx, host, u.UpdateID)
		if err != nil || !isNew {
			return err
		}
	}

	var failed error
	handled := false
	if u.Message != nil && u.Message.MediaGroupID == "" {
		handled, failed = a.slashCommand(ctx, host, u.Message, threadOf(u.Message, nil).String())
	}
	switch {
	case msg != nil && (u.EditedMessage != nil || u.EditedChannelPost != nil):
		a.edited(ctx, host, msg, threadOf(msg, nil).String())
	case msg != nil && !handled:
		failed = a.incoming(ctx, host, msg, threadOf(msg, nil).String())
	}
	if u.CallbackQuery != nil {
		failed = errors.Join(failed, a.callbackQuery(ctx, host, u.CallbackQuery))
	}
	if u.MessageReaction != nil {
		failed = errors.Join(failed, a.reaction(ctx, host, u.UpdateID, u.MessageReaction))
	}
	if a.cfg.BusinessMode && business != nil {
		failed = errors.Join(failed, a.businessMessage(ctx, host, u.UpdateID, business, u.BusinessMessage == nil))
	}
	return failed
}

// isNewEdit records the update of an edit and reports whether it is the first
// delivery. The Chat finds duplicates of all other events, but an edit has the
// ID of the message it changes. It comes after everything about the edit that
// can fail.
func (a *Adapter) isNewEdit(ctx context.Context, host chat.Host, updateID int64) (bool, error) {
	if updateID == 0 {
		return true, nil
	}
	key := "telegram:edit:" + a.webhookScope() + ":" + strconv.FormatInt(updateID, 10)
	first, err := once.Record(ctx, host.State(), key, updateTTL, func(err error) {
		host.Logger().WarnContext(ctx, "telegram: the state store failed", "error", err)
	})
	if err != nil {
		return false, fmt.Errorf("telegram: deduplicating the edit of update %d: %w", updateID, err)
	}
	return first, nil
}

func firstMessage(msgs ...*Message) *Message {
	for _, m := range msgs {
		if m != nil {
			return m
		}
	}
	return nil
}

// allowedUpdate applies Config.AllowedUserIDs to the user behind an update.
func (a *Adapter) allowedUpdate(u *Update, msg, business *Message) bool {
	if a.allowed == nil {
		return true
	}
	var user *User
	switch {
	case u.CallbackQuery != nil:
		user = &u.CallbackQuery.From
	case u.MessageReaction != nil && u.MessageReaction.User != nil:
		user = u.MessageReaction.User
	case msg != nil && msg.From != nil:
		user = msg.From
	case business != nil && business.From != nil:
		user = business.From
	}
	return user != nil && a.allowed[strconv.FormatInt(user.ID, 10)]
}

// incoming delivers a message, or collects it when it is part of an album.
func (a *Adapter) incoming(ctx context.Context, host chat.Host, m *Message, threadID string) error {
	if m.MediaGroupID != "" {
		return a.collectMediaGroup(ctx, host, m, threadID)
	}
	parsed := a.parseMessage(m, threadID, nil)
	if parsed.Text == "" && len(parsed.Attachments) == 0 && m.RichMessage == nil {
		// Telegram's own notice, such as that someone joined or pinned a
		// message. Nobody wrote it, so it needs no answer.
		return nil
	}
	a.typeInPrivate(ctx, host, m, threadID)
	a.cache.put(parsed)
	return host.ProcessMessage(ctx, a, threadID, parsed)
}

// edited delivers an edited message with the version it replaces, when the
// adapter has seen that one. Telegram sends an edit with the original's
// message ID, so as a new message it would be dropped as a duplicate.
func (a *Adapter) edited(ctx context.Context, host chat.Host, m *Message, threadID string) {
	parsed := a.parseMessage(m, threadID, nil)
	previous := a.cache.get(threadID, parsed.ID)
	a.cache.put(parsed)
	host.ProcessMessageUpdated(ctx, a, threadID, parsed, previous)
}

// typeInPrivate shows the typing indicator while a private message is
// handled, as a group would find it noisy.
func (a *Adapter) typeInPrivate(ctx context.Context, host chat.Host, m *Message, threadID string) {
	if m.Chat.Type != ChatPrivate || (m.From != nil && m.From.IsBot) {
		return
	}
	host.Go(ctx, func(ctx context.Context) error { return a.StartTyping(ctx, threadID, chat.TypingOptions{}) })
}

// slashCommand delivers a message that starts with a bot command as a slash
// command, and reports whether it did.
func (a *Adapter) slashCommand(ctx context.Context, host chat.Host, m *Message, threadID string) (bool, error) {
	command, text, ok := a.parseCommand(m)
	if !ok {
		return false, nil
	}
	a.typeInPrivate(ctx, host, m, threadID)
	parsed := a.parseMessage(m, threadID, nil)
	a.cache.put(parsed)
	return true, host.ProcessSlashCommand(ctx, chat.SlashCommandEvent{
		Adapter:   a,
		ChannelID: threadID,
		Command:   command,
		Text:      text,
		User:      parsed.Author,
		Message:   parsed,
		Raw:       m,
		// A business chat numbers its messages apart from the bot's own.
		DeliveryID: threadID + ":" + parsed.ID,
	})
}

// parseCommand finds a bot command at the start of a message's text or
// caption. A command addressed to another bot ("/start@otherbot") is not
// one for this bot.
func (a *Adapter) parseCommand(m *Message) (command, text string, ok bool) {
	body, entities := m.Text, m.Entities
	if body == "" {
		body, entities = m.Caption, m.CaptionEntities
	}
	if body == "" {
		return "", "", false
	}
	i := slices.IndexFunc(entities, func(e MessageEntity) bool { return e.Type == "bot_command" && e.Offset == 0 })
	if i < 0 {
		return "", "", false
	}
	raw := entityText(body, entities[i])
	name, bot, _ := strings.Cut(strings.TrimPrefix(raw, "/"), "@")
	if !strings.HasPrefix(raw, "/") || name == "" {
		return "", "", false
	}
	if bot != "" && !strings.EqualFold(bot, a.UserName()) {
		return "", "", false
	}
	rest := entityText(body, MessageEntity{Offset: entities[i].Length, Length: len(body)})
	return "/" + name, strings.TrimLeft(rest, " \t\n\r"), true
}

// callbackQuery delivers a button press and acknowledges it, which stops
// the button's loading spinner.
func (a *Adapter) callbackQuery(ctx context.Context, host chat.Host, q *CallbackQuery) error {
	if q.Message == nil {
		return nil
	}
	threadID := threadOf(q.Message, &ThreadID{BusinessConnectionID: q.Message.BusinessConnectionID}).String()
	msgID := messageID(strconv.FormatInt(q.Message.Chat.ID, 10), q.Message.MessageID)
	if q.Message.Date == 0 {
		// Telegram no longer shows bots this message, and names only its
		// chat: its topic is known when the adapter has seen it.
		if m := a.cache.get(threadID, msgID); m != nil {
			threadID = m.ThreadID
		}
	}
	actionID, value := DecodeCallbackData(q.Data)
	if err := host.ProcessAction(ctx, chat.ActionEvent{
		Adapter:    a,
		ThreadID:   threadID,
		MessageID:  msgID,
		ActionID:   actionID,
		Value:      value,
		User:       a.author(&q.From),
		Raw:        q,
		DeliveryID: q.ID,
	}); err != nil {
		return err
	}
	host.Go(ctx, func(ctx context.Context) error {
		return a.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": q.ID}, nil)
	})
	return nil
}

// reaction delivers the reactions a user added to and removed from a
// message, in the update with the given ID.
func (a *Adapter) reaction(ctx context.Context, host chat.Host, updateID int64, r *MessageReactionUpdated) error {
	chatID := strconv.FormatInt(r.Chat.ID, 10)
	msgID := messageID(chatID, r.MessageID)
	// The update does not say whether the message is in a topic: it goes to
	// the message's thread when the adapter has seen it, else the chat's.
	threadID := ThreadID{ChatID: chatID}.String()
	if m := a.cache.get(threadID, msgID); m != nil {
		threadID = m.ThreadID
	}
	user := chatAuthor(&r.Chat)
	switch {
	case r.User != nil:
		user = a.author(r.User)
	case r.ActorChat != nil:
		user = chatAuthor(r.ActorChat)
	}
	var errs []error
	deliver := func(from, against []ReactionType, added bool) {
		for _, rt := range from {
			key := reactionKey(rt)
			if slices.ContainsFunc(against, func(o ReactionType) bool { return reactionKey(o) == key }) {
				continue
			}
			errs = append(errs, host.ProcessReaction(ctx, chat.ReactionEvent{
				Adapter:    a,
				ThreadID:   threadID,
				MessageID:  msgID,
				Emoji:      a.reactionEmoji(rt),
				RawEmoji:   key,
				Added:      added,
				User:       user,
				Raw:        r,
				DeliveryID: fmt.Sprintf("%d:%s:%t", updateID, key, added),
			}))
		}
	}
	deliver(r.NewReaction, r.OldReaction, true)
	deliver(r.OldReaction, r.NewReaction, false)
	return errors.Join(errs...)
}

// reactionKey identifies a reaction: its emoji, "custom:{id}" or "paid".
func reactionKey(r ReactionType) string {
	if r.Type == "custom_emoji" {
		return "custom:" + r.CustomEmojiID
	}
	return cmp.Or(r.Emoji, r.Type) // a paid reaction has no emoji
}

func (a *Adapter) reactionEmoji(r ReactionType) chat.Emoji {
	if r.Type == "custom_emoji" {
		return chat.Emoji("custom:" + r.CustomEmojiID)
	}
	return a.emoji.FromUnicode(reactionKey(r))
}

// mediaGroupEntry is one album item waiting in the state store. Its JSON
// matches the TypeScript SDK's.
type mediaGroupEntry struct {
	Message    *Message `json:"message"`
	ReceivedAt int64    `json:"receivedAt"`
}

// collectMediaGroup adds an album item to the album's entry in the state store,
// and delivers the album in the background once it has settled. Every instance
// of the bot shares the entry, so it works whichever instance receives each
// item. An error means that the item was not added.
func (a *Adapter) collectMediaGroup(ctx context.Context, host chat.Host, m *Message, threadID string) error {
	key := "telegram:incoming-media-group:" + threadID + ":" + m.MediaGroupID
	add := func(entries []mediaGroupEntry) error {
		entries = slices.DeleteFunc(entries, func(e mediaGroupEntry) bool { return e.Message.MessageID == m.MessageID })
		entries = append(entries, mediaGroupEntry{Message: m, ReceivedAt: a.now().UnixMilli()})
		data, err := json.Marshal(entries[max(0, len(entries)-maxMediaGroup):])
		if err != nil {
			return err
		}
		return host.State().Set(ctx, key, data, mediaGroupTTL)
	}
	err := a.withMediaGroup(ctx, host, key, add)
	// Try again before Telegram does: by then the album may have settled, and
	// this item would be a message of its own.
	for range 2 {
		if err == nil || a.sleep(ctx, mediaGroupRetry) != nil {
			break
		}
		err = a.withMediaGroup(ctx, host, key, add)
	}
	if err != nil {
		return fmt.Errorf("telegram: adding message %d to its album: %w", m.MessageID, err)
	}
	host.Go(ctx, func(ctx context.Context) error { return a.settleMediaGroup(ctx, host, key, threadID) })
	return nil
}

// settleMediaGroup waits until no item was added to an album for
// mediaGroupSettle, then delivers it. One call runs for each item; the first to
// find the album settled delivers it, and the others find it gone. Telegram has
// been told that the items arrived, so what fails is tried again for as long as
// the state store keeps them.
func (a *Adapter) settleMediaGroup(ctx context.Context, host chat.Host, key, threadID string) error {
	ctx, cancel := context.WithTimeout(ctx, mediaGroupTTL)
	defer cancel()
	wait := mediaGroupSettle
	var failed error
	for wait > 0 {
		if err := a.sleep(ctx, wait); err != nil {
			return fmt.Errorf("telegram: delivering an album: %w", cmp.Or(failed, err))
		}
		wait = 0
		failed = a.withMediaGroup(ctx, host, key, func(entries []mediaGroupEntry) error {
			if len(entries) == 0 {
				return nil // another call delivered it
			}
			var newest int64
			for _, e := range entries {
				newest = max(newest, e.ReceivedAt)
			}
			if wait = mediaGroupSettle - a.now().Sub(time.UnixMilli(newest)); wait > 0 {
				return nil
			}
			if err := a.deliverMediaGroup(ctx, host, entries, threadID); err != nil {
				return err
			}
			// Should this fail, the Chat drops the album when it comes again.
			return host.State().Delete(ctx, key)
		})
		if failed != nil {
			wait = mediaGroupSettle
		}
	}
	return nil
}

// withMediaGroup calls do with the album items stored under key, holding the
// album's lock.
func (a *Adapter) withMediaGroup(ctx context.Context, host chat.Host, key string, do func(entries []mediaGroupEntry) error) error {
	state := host.State()
	var lock *chat.Lock
	for {
		var err error
		if lock, err = state.AcquireLock(ctx, key+":lock", mediaGroupLockTTL); err != nil {
			return err
		}
		if lock != nil {
			break
		}
		if err := a.sleep(ctx, mediaGroupLockWait); err != nil {
			return err
		}
	}
	defer func() {
		if state.ReleaseLock(ctx, lock) == nil {
			return
		}
		// What do did stands. The lock runs out by itself, but the album's
		// other items wait for it, so try once more.
		host.Go(ctx, func(ctx context.Context) error {
			if err := errors.Join(a.sleep(ctx, mediaGroupLockWait), state.ReleaseLock(ctx, lock)); err != nil {
				return fmt.Errorf("telegram: releasing an album: %w", err)
			}
			return nil
		})
	}()
	raw, err := state.Get(ctx, key)
	if err != nil {
		return err
	}
	var entries []mediaGroupEntry
	if raw != nil {
		if err := json.Unmarshal(raw, &entries); err != nil {
			return fmt.Errorf("telegram: reading media group %s: %w", key, err)
		}
	}
	return do(entries)
}

// deliverMediaGroup delivers an album as one message: the newest item's ID,
// every item's files, and the text of the item that has some.
func (a *Adapter) deliverMediaGroup(ctx context.Context, host chat.Host, entries []mediaGroupEntry, threadID string) error {
	slices.SortFunc(entries, func(x, y mediaGroupEntry) int { return int(x.Message.MessageID - y.Message.MessageID) })
	parsed := make([]*chat.Message, len(entries))
	for i, e := range entries {
		parsed[i] = a.parseMessage(e.Message, threadID, nil)
	}
	combined := *parsed[len(parsed)-1]
	content := parsed[len(parsed)-1]
	if i := slices.IndexFunc(parsed, func(m *chat.Message) bool { return m.Text != "" }); i >= 0 {
		content = parsed[i]
	}
	combined.Text, combined.Formatted = content.Text, content.Formatted
	combined.Attachments, combined.Links, combined.ReplyTo, combined.IsMention = nil, nil, nil, false
	for _, m := range parsed {
		combined.Attachments = append(combined.Attachments, m.Attachments...)
		combined.Links = append(combined.Links, m.Links...)
		if combined.ReplyTo == nil {
			combined.ReplyTo = m.ReplyTo
		}
		combined.IsMention = combined.IsMention || m.IsMention
	}
	a.typeInPrivate(ctx, host, entries[0].Message, threadID)
	a.cache.put(&combined)
	return host.ProcessMessage(ctx, a, threadID, &combined)
}

// businessMessage delivers a customer's message to a connected business
// account, when the connection lets the bot reply.
func (a *Adapter) businessMessage(ctx context.Context, host chat.Host, updateID int64, m *Message, isEdit bool) error {
	if m.BusinessConnectionID == "" {
		host.Go(ctx, func(context.Context) error {
			return fmt.Errorf("telegram: business message %d has no connection ID", m.MessageID)
		})
		return nil
	}
	conn, err := a.businessConnection(ctx, host, m.BusinessConnectionID)
	switch {
	case isRefusal(err):
		// Telegram would refuse again, and hold up the updates after this one.
		host.Go(ctx, func(context.Context) error {
			return fmt.Errorf("telegram: skipped business message %d: %w", m.MessageID, err)
		})
		return nil
	case err != nil:
		return err
	}
	// Telegram echoes the account's outgoing messages too: those the bot
	// sent for it and those the owner typed. Neither is the customer's.
	if !conn.canReply() || m.SenderBusinessBot != nil || (m.From != nil && m.From.ID == conn.User.ID) {
		return nil
	}
	threadID := ThreadID{ChatID: strconv.FormatInt(m.Chat.ID, 10), BusinessConnectionID: m.BusinessConnectionID}.String()
	if isEdit {
		isNew, err := a.isNewEdit(ctx, host, updateID)
		if err == nil && isNew {
			a.edited(ctx, host, m, threadID)
		}
		return err
	}
	if m.MediaGroupID == "" {
		if handled, err := a.slashCommand(ctx, host, m, threadID); handled || err != nil {
			return err
		}
	}
	return a.incoming(ctx, host, m, threadID)
}

// isRefusal reports whether err is Telegram's answer that a call is wrong, which
// it will be the next time too.
func isRefusal(err error) bool {
	failure, ok := errors.AsType[*chat.PlatformError](err)
	return ok && failure.StatusCode >= 400 && failure.StatusCode < 500 && failure.StatusCode != http.StatusTooManyRequests
}

func businessConnectionKey(id string) string { return "telegram:business-connection:" + id }

// storeConnection records a business connection in the state store, which
// every instance of the bot shares.
func (a *Adapter) storeConnection(ctx context.Context, host chat.Host, c *BusinessConnection) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return host.State().Set(ctx, businessConnectionKey(c.ID), data, businessConnectionTTL)
}

// businessConnection returns a business connection from the state store,
// or from Telegram when the store has none.
func (a *Adapter) businessConnection(ctx context.Context, host chat.Host, id string) (*BusinessConnection, error) {
	raw, err := host.State().Get(ctx, businessConnectionKey(id))
	if err != nil {
		return nil, err
	}
	var c BusinessConnection
	if raw != nil {
		if err := json.Unmarshal(raw, &c); err == nil {
			return &c, nil
		}
	}
	if err := a.call(ctx, "getBusinessConnection", map[string]any{"business_connection_id": id}, &c); err != nil {
		return nil, err
	}
	return &c, a.storeConnection(ctx, host, &c)
}

var errNoHost = errors.New("telegram: adapter is not initialized")
