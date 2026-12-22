package discord

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/httpbody"
)

// maxBodySize caps the size of a webhook request.
const maxBodySize = 4 << 20

// ServeHTTP receives interactions on the app's Interactions Endpoint URL,
// checking their Ed25519 signature, and Gateway events forwarded by a
// listener, authenticated by the bot token in the X-Discord-Gateway-Token
// header.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, err := a.hostOf()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, ok := httpbody.Read(w, r, maxBodySize)
	if !ok {
		return
	}
	ctx := r.Context()
	if token := r.Header.Get("X-Discord-Gateway-Token"); token != "" {
		if subtle.ConstantTimeCompare([]byte(token), []byte(a.cfg.BotToken)) != 1 {
			host.Logger().WarnContext(ctx, "discord: refused a forwarded Gateway event: wrong token")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var ev ForwardedEvent
		if err := json.Unmarshal(body, &ev); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if err := a.handleForwarded(ctx, host, &ev); err != nil {
			host.Logger().ErrorContext(ctx, "discord: handling a forwarded Gateway event", "type", ev.Type, "error", err)
			if errors.Is(err, errMalformedEvent) {
				http.Error(w, "invalid event", http.StatusBadRequest)
			} else {
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			}
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
		return
	}

	if err := a.verify(r, body); err != nil {
		host.Logger().WarnContext(ctx, "discord: refused an interaction", "error", err)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	var in Interaction
	if err := json.Unmarshal(body, &in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	switch in.Type {
	case InteractionPing:
		writeJSON(w, map[string]int{"type": responsePong})
	case InteractionMessageComponent:
		if err := a.handleComponent(ctx, host, &in); err != nil {
			// Discord tells the user that the interaction failed.
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, map[string]int{"type": responseDeferredUpdateMessage})
	case InteractionApplicationCommand:
		ev, reply, ok := a.commandEvent(ctx, host, &in)
		if !ok {
			writeJSON(w, deferredResponse(0))
			return
		}
		// Acknowledge first: an answer that reached Discord before the
		// deferred response would find no response to fill in.
		writeJSON(w, deferredResponse(reply.flags))
		_ = http.NewResponseController(w).Flush() // best effort: not every writer flushes
		// Too late to tell Discord of a failure, which went to Config.OnError.
		_ = host.ProcessSlashCommand(context.WithValue(ctx, commandKey{}, reply), ev)
	default:
		http.Error(w, "unknown interaction type", http.StatusBadRequest)
	}
}

// verify checks an interaction's signature: Ed25519 over the timestamp
// header followed by the body, with the app's public key.
//
// See https://discord.com/developers/docs/interactions/overview#setting-up-an-endpoint-validating-security-request-headers
func (a *Adapter) verify(r *http.Request, body []byte) error {
	if a.cfg.VerifyRequest != nil {
		if err := a.cfg.VerifyRequest(r, body); err != nil {
			return fmt.Errorf("%w: %w", chat.ErrUnauthorized, err)
		}
		return nil
	}
	sig, err := hex.DecodeString(r.Header.Get("X-Signature-Ed25519"))
	timestamp := r.Header.Get("X-Signature-Timestamp")
	if err != nil || len(sig) != ed25519.SignatureSize || timestamp == "" {
		return fmt.Errorf("%w: missing or malformed signature headers", chat.ErrUnauthorized)
	}
	if !ed25519.Verify(a.publicKey, append([]byte(timestamp), body...), sig) {
		return fmt.Errorf("%w: bad signature", chat.ErrUnauthorized)
	}
	return nil
}

// handleComponent delivers a button press or select change as an action.
// The interaction is acknowledged by the caller with a deferred update, so
// handlers may edit the message or post.
func (a *Adapter) handleComponent(ctx context.Context, host chat.Host, in *Interaction) error {
	var data ComponentData
	if err := json.Unmarshal(in.Data, &data); err != nil || data.CustomID == "" {
		host.Logger().WarnContext(ctx, "discord: component interaction without a custom_id")
		return nil //nolint:nilerr // sent again, it would be the same
	}
	user := in.user()
	if user == nil || in.ChannelID == "" || in.Message == nil || in.Message.ID == "" {
		host.Logger().WarnContext(ctx, "discord: component interaction without a user, channel or message")
		return nil
	}
	actionID, value := DecodeCustomID(data.CustomID)
	value = cmp.Or(value, actionID)
	if data.isSelect() {
		value = ""
	}
	if len(data.Values) > 0 {
		value = data.Values[0]
	}
	ev := chat.ActionEvent{
		Adapter:    a,
		ThreadID:   a.interactionThreadID(in),
		MessageID:  in.Message.ID,
		ActionID:   actionID,
		Value:      value,
		User:       a.author(user),
		Raw:        in,
		DeliveryID: in.ID,
	}
	if len(data.Values) > 0 || data.isSelect() {
		ev.Values = map[string]string{actionID: value}
		ev.MultiValues = map[string][]string{actionID: data.Values}
	}
	return host.ProcessAction(ctx, ev)
}

// commandEvent decodes a slash command, or a user or message context menu
// command under its name, and the pending answer that posts from its
// handlers fill in: the first post replaces the deferred response, later
// ones follow it up. It reports false for an interaction it cannot read.
func (a *Adapter) commandEvent(ctx context.Context, host chat.Host, in *Interaction) (chat.SlashCommandEvent, *commandReply, bool) {
	var data CommandData
	if err := json.Unmarshal(in.Data, &data); err != nil || data.Name == "" {
		host.Logger().WarnContext(ctx, "discord: command interaction without a name")
		return chat.SlashCommandEvent{}, nil, false
	}
	user := in.user()
	if user == nil || in.ChannelID == "" {
		host.Logger().WarnContext(ctx, "discord: command interaction without a user or channel")
		return chat.SlashCommandEvent{}, nil, false
	}
	command, text := parseCommand(data.Name, data.Options)
	channelID := a.interactionThreadID(in)
	reply := &commandReply{channelID: channelID, token: in.Token}
	if a.cfg.InteractionFlags != nil {
		reply.flags = a.cfg.InteractionFlags(InteractionContext{ChannelID: channelID, Command: command, Text: text, User: *user, Interaction: in})
	}
	ev := chat.SlashCommandEvent{
		Adapter:    a,
		ChannelID:  channelID,
		Command:    command,
		Text:       text,
		User:       a.author(user),
		Raw:        in,
		DeliveryID: in.ID,
	}
	return ev, reply, true
}

// commandReply is the pending answer to a slash command, kept in the
// context of its handlers.
type commandReply struct {
	channelID string
	token     string
	flags     int

	// mu is held while an answer is sent, so that the first fills in the
	// deferred response before the second follows it up.
	mu sync.Mutex
	// sent are the IDs of the answers.
	sent []string
}

type commandKey struct{}

// commandReplyFor returns the slash command whose answer a post to
// conversation is, if any.
func commandReplyFor(ctx context.Context, conversation string) *commandReply {
	c, _ := ctx.Value(commandKey{}).(*commandReply)
	if c == nil || c.channelID != conversation {
		return nil
	}
	return c
}

// ephemeral reports whether only the user who ran the command sees the
// answers. Such messages exist for the interaction alone, not the channel.
func (c *commandReply) ephemeral() bool { return c.flags&flagEphemeral != 0 }

// answered reports whether messageID is one of the answers.
func (c *commandReply) answered(messageID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.sent, messageID)
}

// expired reports whether err means that the interaction's token is no
// longer valid. Tokens last fifteen minutes.
func expired(err error) bool {
	return hasCode(err, errInvalidWebhookToken) || hasCode(err, errUnknownWebhook)
}

// parseCommand returns a command's path, with its subcommand and
// subcommand-group names, and its option values joined by spaces:
// /project issue create --title "Login fails" gives "/project issue
// create" and "Login fails".
func parseCommand(name string, options []CommandOption) (command, text string) {
	path := []string{"/" + strings.TrimPrefix(name, "/")}
	var values []string
	var collect func([]CommandOption)
	collect = func(options []CommandOption) {
		for _, o := range options {
			if len(o.Value) > 0 {
				values = append(values, optionValue(o.Value))
				continue
			}
			if o.Type == optionSubcommand || o.Type == optionSubcommandGroup {
				path = append(path, o.Name)
				collect(o.Options)
			}
		}
	}
	collect(options)
	return strings.Join(path, " "), strings.TrimSpace(strings.Join(values, " "))
}

// optionValue writes an option's value, a string, number or boolean, as
// text.
func optionValue(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// interactionThreadID returns the conversation an interaction happened in.
// In a thread it is the thread under its parent channel.
func (a *Adapter) interactionThreadID(in *Interaction) string {
	t := ThreadID{Guild: cmp.Or(in.GuildID, dmGuild), Channel: in.ChannelID}
	if c := in.Channel; c != nil && isThread(c.Type) && c.ParentID != "" {
		a.channels.remember(in.ChannelID, c.ParentID)
		t.Channel, t.Thread = c.ParentID, in.ChannelID
	}
	return t.String()
}

// author converts a Discord user.
func (a *Adapter) author(u *User) chat.Author {
	isBot := chat.NotBot
	if u.Bot {
		isBot = chat.Bot
	}
	return chat.Author{
		UserID:   u.ID,
		UserName: u.Username,
		FullName: u.displayName(),
		IsBot:    isBot,
		IsMe:     u.ID == a.cfg.ApplicationID,
	}
}

func deferredResponse(flags int) any {
	resp := map[string]any{"type": responseDeferredChannelMessage}
	if flags != 0 {
		resp["data"] = map[string]int{"flags": flags}
	}
	return resp
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v) // the status is sent; a failed write has no one to tell
}
