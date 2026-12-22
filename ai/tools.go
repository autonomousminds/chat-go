package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// Tool is a function a language model can call. Register its Name,
// Description and InputSchema with the model's SDK, and call Run with the
// arguments the model sends. Its result marshals to JSON.
type Tool struct {
	Name        string
	Description string
	// InputSchema is a JSON Schema for the tool's arguments.
	InputSchema json.RawMessage
	// NeedsApproval reports that a person should approve the call before
	// Run, because it writes to the chat or reads another user's profile.
	// Run does not check it.
	NeedsApproval bool
	// Run validates input against the scope and does the call.
	Run func(ctx context.Context, input json.RawMessage) (any, error)
}

// ToolsOptions selects and configures the tools Tools returns.
type ToolsOptions struct {
	// Scope confines the tools to one conversation: a thread or channel ID.
	// A call naming a thread or channel in another channel fails with
	// ErrOutOfScope. Set Scope, or Unscoped to reach every conversation the
	// bot can see.
	Scope string
	// Strict confines a thread Scope to that thread alone, refusing its
	// sibling threads and its channel. A channel Scope is not affected.
	Strict bool
	// Unscoped lets tools reach any conversation. Tools refuses to build
	// unscoped tools unless this is set.
	Unscoped bool
	// Presets limits the tools to those of the presets; none means all.
	Presets []Preset
	// Approval overrides NeedsApproval by tool name. By default the tools
	// that write and getUser need approval. A name that is not a tool's is
	// an error.
	Approval map[string]bool
}

// Preset is a named set of tools.
type Preset string

// Presets.
const (
	// Reader reads threads, messages, channels and users.
	Reader Preset = "reader"
	// Messenger reads threads and posts, sends direct messages, reacts and
	// types.
	Messenger Preset = "messenger"
	// Moderator has every tool, including edits, deletes and
	// subscriptions.
	Moderator Preset = "moderator"
)

// Tool names.
const (
	FetchMessages         = "fetchMessages"
	FetchChannelMessages  = "fetchChannelMessages"
	FetchThread           = "fetchThread"
	ListThreads           = "listThreads"
	GetThreadParticipants = "getThreadParticipants"
	GetChannelInfo        = "getChannelInfo"
	GetUser               = "getUser"
	StartTyping           = "startTyping"
	PostMessage           = "postMessage"
	PostChannelMessage    = "postChannelMessage"
	SendDirectMessage     = "sendDirectMessage"
	EditMessage           = "editMessage"
	DeleteMessage         = "deleteMessage"
	AddReaction           = "addReaction"
	RemoveReaction        = "removeReaction"
	SubscribeThread       = "subscribeThread"
	UnsubscribeThread     = "unsubscribeThread"
)

var presetTools = map[Preset][]string{
	Reader: {FetchMessages, FetchChannelMessages, FetchThread, ListThreads, GetThreadParticipants, GetChannelInfo, GetUser},
	Messenger: {FetchMessages, FetchThread, GetChannelInfo, GetUser, PostMessage, PostChannelMessage,
		SendDirectMessage, AddReaction, RemoveReaction, StartTyping},
}

// Errors the tools return.
var (
	// ErrOutOfScope means a tool call named a conversation outside
	// ToolsOptions.Scope.
	ErrOutOfScope = errors.New("ai: conversation is outside the tools' scope")
	// ErrNoScope means Tools was called with neither Scope nor Unscoped.
	ErrNoScope = errors.New("ai: set ToolsOptions.Scope, or Unscoped to reach every conversation")
)

// Tools returns tools that let an agent work in the chat: read messages and
// threads, post, send direct messages, react, edit, delete and manage
// subscriptions, on every adapter of c. They are in a fixed order, the
// order of the tool name constants.
//
//	tools, err := ai.Tools(bot, ai.ToolsOptions{Scope: th.ID(), Presets: []ai.Preset{ai.Messenger}})
func Tools(c *chat.Chat, opts ToolsOptions) ([]Tool, error) {
	scope, err := newScope(c, opts)
	if err != nil {
		return nil, err
	}
	b := toolBuilder{chat: c, scope: scope}
	all := b.tools()
	for name, needed := range opts.Approval {
		i := slices.IndexFunc(all, func(t Tool) bool { return t.Name == name })
		if i < 0 {
			return nil, fmt.Errorf("ai: ToolsOptions.Approval: unknown tool %q", name)
		}
		all[i].NeedsApproval = needed
	}
	if len(opts.Presets) == 0 {
		return all, nil
	}
	allowed := map[string]bool{}
	for _, p := range opts.Presets {
		if p == Moderator {
			return all, nil
		}
		names, ok := presetTools[p]
		if !ok {
			return nil, fmt.Errorf("ai: unknown preset %q", p)
		}
		for _, n := range names {
			allowed[n] = true
		}
	}
	return slices.DeleteFunc(all, func(t Tool) bool { return !allowed[t.Name] }), nil
}

type toolBuilder struct {
	chat  *chat.Chat
	scope *scope
}

func (b toolBuilder) tools() []Tool {
	threadID := `"threadId": {"type": "string", "description": "Full thread id"}`
	channelID := `"channelId": {"type": "string", "description": "Full channel id including adapter prefix"}`
	page := `"limit": {"type": "integer", "minimum": 1, "maximum": 100, "default": 20, "description": "Maximum number of messages to fetch"},
		"cursor": {"type": "string", "description": "Pagination cursor from a previous call"},
		"direction": {"type": "string", "enum": ["forward", "backward"], "default": "backward", "description": "'backward' (default) returns the most recent messages; 'forward' iterates from the oldest"}`
	userID := `"userId": {"type": "string", "description": "Platform-specific user id"},
		"adapter": {"type": "string", "description": "Adapter name, such as 'slack'. Defaults to the adapter of the conversation in scope."}`
	messageID := func(what string) string {
		return `"messageId": {"type": "string", "description": "Platform-specific message id of the message to ` + what + `"}`
	}
	emoji := `"emoji": {"type": "string", "description": "Emoji name or platform shortcode (e.g. 'thumbs_up', 'white_check_mark')"}`

	return []Tool{
		tool(FetchMessages, false,
			"Fetch recent messages from a thread, ordered chronologically (oldest first within the page). Use to read the conversation before responding.",
			[]string{"threadId"}, threadID+", "+page,
			b.fetchMessages),
		tool(FetchChannelMessages, false,
			"Fetch top-level messages in a channel (not thread replies). Returns messages in chronological order within the page.",
			[]string{"channelId"}, channelID+", "+page,
			b.fetchChannelMessages),
		tool(FetchThread, false,
			"Fetch metadata about a thread (channel id, channel name, visibility, DM status, etc).",
			[]string{"threadId"}, threadID,
			b.fetchThread),
		tool(ListThreads, false,
			"List recent threads in a channel. Returns lightweight summaries with the root message of each thread.",
			[]string{"channelId"}, channelID+", "+`"limit": {"type": "integer", "minimum": 1, "maximum": 100, "default": 20}, "cursor": {"type": "string"}`,
			b.listThreads),
		tool(GetThreadParticipants, false,
			"Return the unique non-bot participants in a thread. Useful for deciding whether to subscribe (1:1) or stay quiet (group).",
			[]string{"threadId"}, threadID,
			b.getThreadParticipants),
		tool(GetChannelInfo, false,
			"Fetch metadata for a channel: name, member count, DM status, visibility, etc. Use to identify a channel before posting.",
			[]string{"channelId"}, channelID,
			b.getChannelInfo),
		tool(GetUser, true,
			"Look up profile information about a user by their platform-specific id (e.g. 'U123456' for Slack, '29:...' for Teams, 'users/123' for Google Chat). Returns null if the user is unknown.",
			[]string{"userId"}, userID,
			b.getUser),
		tool(StartTyping, false,
			"Show a typing indicator in a thread. Use this when starting a long-running operation so users know the bot is working.",
			[]string{"threadId"}, threadID+", "+`"status": {"type": "string", "description": "Optional human-readable status (some platforms display this, others ignore it)"}`,
			b.startTyping),
		tool(PostMessage, true,
			"Post a message inside an existing thread. Use this to reply within a conversation the bot already has context for. The threadId is the full id (e.g. 'slack:C123:1234567890.123456').",
			[]string{"threadId", "message"}, `"threadId": {"type": "string", "description": "Full thread id including adapter prefix"}`+", "+bodySchema,
			b.postMessage),
		tool(PostChannelMessage, true,
			"Post a top-level message to a channel (not threaded under an existing message). The channelId is the full id (e.g. 'slack:C123ABC').",
			[]string{"channelId", "message"}, channelID+", "+bodySchema,
			b.postChannelMessage),
		tool(SendDirectMessage, true,
			"Open (or reuse) a 1:1 direct-message conversation with a user and post a message in it. The userId format is platform-specific (e.g. 'U123456' for Slack, 'users/123' for Google Chat).",
			[]string{"userId", "message"}, userID+", "+bodySchema,
			b.sendDirectMessage),
		tool(EditMessage, true,
			"Edit a previously posted message in a thread. Replaces the existing message body. Only messages the bot itself authored can be edited on most platforms.",
			[]string{"threadId", "messageId", "message"}, threadID+", "+messageID("edit")+", "+bodySchema,
			b.editMessage),
		tool(DeleteMessage, true,
			"Delete a message from a thread. Only messages the bot itself authored can be deleted on most platforms.",
			[]string{"threadId", "messageId"}, threadID+", "+messageID("delete"),
			b.deleteMessage),
		tool(AddReaction, true,
			"Add an emoji reaction to a specific message. Use a well-known emoji name (e.g. 'thumbs_up', 'heart', 'check') or a platform-native shorthand.",
			[]string{"threadId", "messageId", "emoji"}, threadID+", "+`"messageId": {"type": "string", "description": "Platform-specific message id to react to"}`+", "+emoji,
			b.addReaction),
		tool(RemoveReaction, true,
			"Remove an emoji reaction the bot previously added to a message.",
			[]string{"threadId", "messageId", "emoji"}, threadID+", "+`"messageId": {"type": "string", "description": "Platform-specific message id to remove the reaction from"}`+", "+emoji,
			b.removeReaction),
		tool(SubscribeThread, true,
			"Subscribe to all future messages in a thread. After subscribing, the bot will receive every message in this thread (not just @mentions).",
			[]string{"threadId"}, `"threadId": {"type": "string", "description": "Full thread id to subscribe to"}`,
			b.subscribeThread),
		tool(UnsubscribeThread, true,
			"Unsubscribe from a thread. The bot will stop receiving non-mention messages in this thread.",
			[]string{"threadId"}, `"threadId": {"type": "string", "description": "Full thread id to unsubscribe from"}`,
			b.unsubscribeThread),
	}
}

func (b toolBuilder) fetchMessages(ctx context.Context, in pageInput) (any, error) {
	th, err := b.thread(in.ThreadID)
	if err != nil {
		return nil, err
	}
	p, err := th.FetchMessages(ctx, in.options())
	if err != nil {
		return nil, err
	}
	return messagePage(p), nil
}

func (b toolBuilder) fetchChannelMessages(ctx context.Context, in pageInput) (any, error) {
	ch, err := b.channel(in.ChannelID)
	if err != nil {
		return nil, err
	}
	p, err := ch.FetchMessages(ctx, in.options())
	if err != nil {
		return nil, err
	}
	return messagePage(p), nil
}

func (b toolBuilder) fetchThread(ctx context.Context, in pageInput) (any, error) {
	th, err := b.thread(in.ThreadID)
	if err != nil {
		return nil, err
	}
	info, err := th.Adapter().FetchThread(ctx, th.ID())
	if err != nil {
		return nil, err
	}
	return threadInfo{ID: info.ID, ChannelID: info.ChannelID, ChannelName: info.ChannelName, Visibility: info.Visibility, IsDM: info.IsDM}, nil
}

func (b toolBuilder) listThreads(ctx context.Context, in pageInput) (any, error) {
	ch, err := b.channel(in.ChannelID)
	if err != nil {
		return nil, err
	}
	p, err := ch.ListThreads(ctx, in.Cursor, in.limit())
	if err != nil {
		return nil, err
	}
	out := threadList{Threads: []threadSummary{}, NextCursor: p.NextCursor}
	for _, t := range p.Threads {
		s := threadSummary{ID: t.ID, ReplyCount: t.ReplyCount}
		if t.RootMessage != nil {
			s.RootMessage = project(t.RootMessage)
		}
		if !t.LastReplyAt.IsZero() {
			s.LastReplyAt = t.LastReplyAt.UTC().Format(time.RFC3339Nano)
		}
		out.Threads = append(out.Threads, s)
	}
	return out, nil
}

func (b toolBuilder) getThreadParticipants(ctx context.Context, in pageInput) (any, error) {
	th, err := b.thread(in.ThreadID)
	if err != nil {
		return nil, err
	}
	people, err := th.Participants(ctx)
	if err != nil {
		return nil, err
	}
	out := participants{Participants: []author{}}
	for _, a := range people {
		out.Participants = append(out.Participants, projectAuthor(a))
	}
	return out, nil
}

func (b toolBuilder) getChannelInfo(ctx context.Context, in pageInput) (any, error) {
	ch, err := b.channel(in.ChannelID)
	if err != nil {
		return nil, err
	}
	info, err := ch.Info(ctx)
	if err != nil {
		return nil, err
	}
	return channelInfo{ID: info.ID, Name: info.Name, IsDM: info.IsDM, MemberCount: info.MemberCount, Visibility: info.Visibility}, nil
}

func (b toolBuilder) getUser(ctx context.Context, in userInput) (any, error) {
	a, err := b.userAdapter(in.Adapter)
	if err != nil {
		return nil, err
	}
	f, ok := a.(chat.UserFetcher)
	if !ok {
		return nil, chat.NotSupported(a.Name(), "user lookup")
	}
	u, err := f.FetchUser(ctx, in.UserID)
	if err != nil || u == nil {
		return nil, err
	}
	return userInfo{UserID: u.UserID, UserName: u.UserName, FullName: u.FullName, Email: u.Email, IsBot: u.IsBot, AvatarURL: u.AvatarURL}, nil
}

func (b toolBuilder) startTyping(ctx context.Context, in typingInput) (any, error) {
	th, err := b.thread(in.ThreadID)
	if err != nil {
		return nil, err
	}
	if err := th.StartTyping(ctx, in.Status); err != nil {
		return nil, err
	}
	return map[string]any{"typing": true, "threadId": in.ThreadID}, nil
}

func (b toolBuilder) postMessage(ctx context.Context, in postInput) (any, error) {
	th, err := b.thread(in.ThreadID)
	if err != nil {
		return nil, err
	}
	sent, err := th.Post(ctx, in.Message.postable())
	if err != nil {
		return nil, err
	}
	return sentMessage{MessageID: sent.ID, ThreadID: sent.ThreadID}, nil
}

func (b toolBuilder) postChannelMessage(ctx context.Context, in postInput) (any, error) {
	ch, err := b.channel(in.ChannelID)
	if err != nil {
		return nil, err
	}
	sent, err := ch.Post(ctx, in.Message.postable())
	if err != nil {
		return nil, err
	}
	return sentMessage{MessageID: sent.ID, ThreadID: sent.ThreadID}, nil
}

func (b toolBuilder) sendDirectMessage(ctx context.Context, in postInput) (any, error) {
	a, err := b.userAdapter(in.Adapter)
	if err != nil {
		return nil, err
	}
	dm, err := b.chat.OpenDM(ctx, a.Name(), in.UserID)
	if err != nil {
		return nil, err
	}
	sent, err := dm.Post(ctx, in.Message.postable())
	if err != nil {
		return nil, err
	}
	return sentMessage{MessageID: sent.ID, ThreadID: sent.ThreadID}, nil
}

func (b toolBuilder) editMessage(ctx context.Context, in postInput) (any, error) {
	th, err := b.thread(in.ThreadID)
	if err != nil {
		return nil, err
	}
	sent, err := posted(th, in.MessageID).Edit(ctx, in.Message.postable())
	if err != nil {
		return nil, err
	}
	return sentMessage{MessageID: sent.ID, ThreadID: sent.ThreadID}, nil
}

func (b toolBuilder) deleteMessage(ctx context.Context, in postInput) (any, error) {
	th, err := b.thread(in.ThreadID)
	if err != nil {
		return nil, err
	}
	if err := posted(th, in.MessageID).Delete(ctx); err != nil {
		return nil, err
	}
	return map[string]any{"deleted": true, "messageId": in.MessageID, "threadId": in.ThreadID}, nil
}

func (b toolBuilder) addReaction(ctx context.Context, in reactionInput) (any, error) {
	th, err := b.thread(in.ThreadID)
	if err != nil {
		return nil, err
	}
	if err := posted(th, in.MessageID).AddReaction(ctx, chat.Emoji(in.Emoji)); err != nil {
		return nil, err
	}
	return map[string]any{"added": true, "emoji": in.Emoji, "messageId": in.MessageID, "threadId": in.ThreadID}, nil
}

func (b toolBuilder) removeReaction(ctx context.Context, in reactionInput) (any, error) {
	th, err := b.thread(in.ThreadID)
	if err != nil {
		return nil, err
	}
	if err := posted(th, in.MessageID).RemoveReaction(ctx, chat.Emoji(in.Emoji)); err != nil {
		return nil, err
	}
	return map[string]any{"removed": true, "emoji": in.Emoji, "messageId": in.MessageID, "threadId": in.ThreadID}, nil
}

func (b toolBuilder) subscribeThread(ctx context.Context, in pageInput) (any, error) {
	th, err := b.thread(in.ThreadID)
	if err != nil {
		return nil, err
	}
	if err := th.Subscribe(ctx); err != nil {
		return nil, err
	}
	return map[string]any{"subscribed": true, "threadId": in.ThreadID}, nil
}

func (b toolBuilder) unsubscribeThread(ctx context.Context, in pageInput) (any, error) {
	th, err := b.thread(in.ThreadID)
	if err != nil {
		return nil, err
	}
	if err := th.Unsubscribe(ctx); err != nil {
		return nil, err
	}
	return map[string]any{"subscribed": false, "threadId": in.ThreadID}, nil
}

// tool builds a Tool with the given properties and required arguments, whose
// Run decodes its input into In.
func tool[In any](name string, needsApproval bool, description string, required []string, properties string, run func(context.Context, In) (any, error)) Tool {
	return Tool{
		Name: name, Description: description, InputSchema: object(required, properties), NeedsApproval: needsApproval,
		Run: func(ctx context.Context, input json.RawMessage) (any, error) {
			if err := checkRequired(input, required); err != nil {
				return nil, fmt.Errorf("ai: %s: invalid input: %w", name, err)
			}
			var in In
			if err := json.Unmarshal(input, &in); err != nil {
				return nil, fmt.Errorf("ai: %s: invalid input: %w", name, err)
			}
			return run(ctx, in)
		},
	}
}

// checkRequired returns an error if a required argument is missing or empty.
func checkRequired(input json.RawMessage, required []string) error {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(input, &args); err != nil {
		return err
	}
	for _, name := range required {
		switch string(args[name]) {
		case "", "null", `""`:
			return fmt.Errorf("%s is required", name)
		}
	}
	return nil
}

// thread returns the thread named by a tool call, after the scope check.
func (b toolBuilder) thread(id string) (*chat.Thread, error) {
	if err := b.scope.check(id); err != nil {
		return nil, err
	}
	return b.chat.Thread(id)
}

// posted returns a message of the thread that the bot can change.
func posted(t *chat.Thread, messageID string) *chat.PostedMessage {
	return t.Posted(&chat.Message{ID: messageID, ThreadID: t.ID()})
}

// channel returns the channel named by a tool call, after the scope check.
func (b toolBuilder) channel(id string) (*chat.Channel, error) {
	if err := b.scope.check(id); err != nil {
		return nil, err
	}
	return b.chat.Channel(id)
}

// userAdapter returns the adapter a user ID belongs to: the one named, or
// the scope's.
func (b toolBuilder) userAdapter(name string) (chat.Adapter, error) {
	if name == "" && b.scope != nil {
		name = b.scope.adapter
	}
	if name == "" {
		return nil, errors.New("ai: adapter is required when the tools are unscoped")
	}
	a := b.chat.Adapter(name)
	if a == nil {
		return nil, fmt.Errorf("%w: %q", chat.ErrUnknownAdapter, name)
	}
	return a, nil
}

// scope is the conversation the tools are confined to. A nil scope allows
// every conversation.
type scope struct {
	chat    *chat.Chat
	id      string
	channel string
	adapter string
	strict  bool
}

func newScope(c *chat.Chat, opts ToolsOptions) (*scope, error) {
	if opts.Scope == "" {
		if !opts.Unscoped {
			return nil, ErrNoScope
		}
		return nil, nil
	}
	channel, err := channelOf(c, opts.Scope)
	if err != nil {
		return nil, fmt.Errorf("ai: scope %q: %w", opts.Scope, err)
	}
	name, _, _ := strings.Cut(opts.Scope, ":")
	return &scope{chat: c, id: opts.Scope, channel: channel, adapter: name, strict: opts.Strict}, nil
}

// check returns ErrOutOfScope unless id is in the scope's channel, and with
// Strict, is the scoped thread itself when the scope is a thread.
func (s *scope) check(id string) error {
	if s == nil {
		return nil
	}
	channel, err := channelOf(s.chat, id)
	if err != nil {
		return err
	}
	scopeIsChannel := s.id == s.channel
	if channel != s.channel || s.strict && !scopeIsChannel && id != s.id {
		return fmt.Errorf("%w: tools are scoped to %q, and %q is outside it", ErrOutOfScope, s.id, id)
	}
	return nil
}

// channelOf returns the channel holding a thread or channel ID.
func channelOf(c *chat.Chat, id string) (string, error) {
	name, _, _ := strings.Cut(id, ":")
	a := c.Adapter(name)
	if a == nil {
		return "", fmt.Errorf("%w: %q", chat.ErrUnknownAdapter, name)
	}
	if ch, err := a.ChannelID(id); err == nil {
		return ch, nil
	}
	// A channel ID is not always a valid thread ID; the first two parts
	// name the channel, as in the TypeScript SDK.
	parts := strings.SplitN(id, ":", 3)
	return strings.Join(parts[:min(2, len(parts))], ":"), nil
}

// object returns a JSON Schema object with the given properties.
func object(required []string, properties string) json.RawMessage {
	req, _ := json.Marshal(required)
	return json.RawMessage(`{"type": "object", "properties": {` + properties + `}, "required": ` + string(req) + `, "additionalProperties": false}`)
}

const bodySchema = `"message": {"description": "Message body", "anyOf": [
		{"type": "string", "description": "Plain text body"},
		{"type": "object", "properties": {"markdown": {"type": "string"}}, "required": ["markdown"], "additionalProperties": false, "description": "Markdown body, converted to the platform's native format"},
		{"type": "object", "properties": {"raw": {"type": "string"}}, "required": ["raw"], "additionalProperties": false, "description": "Raw body, passed through to the platform untouched"}]}`
