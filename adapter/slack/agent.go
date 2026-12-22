package slack

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	chat "github.com/autonomousminds/chat-go"
)

// Traits reports that under Config.AgentView the user can stop a reply.
func (a *Adapter) Traits() chat.Traits {
	return chat.Traits{TurnCancellation: a.cfg.AgentView}
}

// StopTyping implements chat.TypingStopper: under Config.AgentView, it
// sets the agent session of a thread to the StreamOptions.SessionStatus in
// opts, or else to SessionActive, when a reply ends, which clears the "processing" state StartTyping set. Otherwise Slack clears the
// status itself when the bot replies.
func (a *Adapter) StopTyping(ctx context.Context, threadID string, opts chat.PlatformOptions) error {
	if !a.cfg.AgentView {
		return nil
	}
	t, err := DecodeThreadID(threadID)
	if err != nil || t.ThreadTS == "" {
		return err
	}
	return a.SetSessionStatus(ctx, threadID, streamOptions(opts).SessionStatus, "")
}

// SetSessionStatus sets the lifecycle state of the agent session of a
// thread, creating the session if there is none. initiatorUserID, if set,
// is the user whose message started the work. It needs Config.AgentView in
// the app's manifest.
func (a *Adapter) SetSessionStatus(ctx context.Context, threadID string, status SessionStatus, initiatorUserID string) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	if status == "" {
		status = SessionActive
	}
	args := Args{"channel_id": t.Channel, "status": string(status)}
	if t.ThreadTS != "" {
		args["thread_ts"] = t.ThreadTS
	}
	if initiatorUserID != "" {
		args["initiator_user_id"] = initiatorUserID
	}
	return a.client.Call(ctx, "agents.sessions.setStatus", args, nil)
}

// SessionStatus is the lifecycle state of an agent session, a conversation in
// Slack's agent view.
type SessionStatus string

// Session states.
const (
	// SessionActive is a session waiting for the user.
	SessionActive SessionStatus = "active"
	// SessionProcessing is a session whose agent is working.
	SessionProcessing SessionStatus = "processing"
	// SessionSuspended is a session paused until something resumes it.
	SessionSuspended SessionStatus = "suspended"
	// SessionClosed is a finished session.
	SessionClosed SessionStatus = "closed"
)

// sessionStopped handles a user pressing Stop: it cancels the handler
// working in the thread, sets the session back to active and delivers a
// AgentSessionStoppedEvent.
func (a *Adapter) sessionStopped(ctx context.Context, host chat.Host, ev *event) error {
	if ev.ThreadTS == "" {
		return nil
	}
	threadID := ThreadID{Channel: ev.Channel, ThreadTS: ev.ThreadTS}.String()
	// The handlers hear of the stop whatever else fails.
	err := errors.Join(
		host.AbortTurn(ctx, threadID),
		a.SetSessionStatus(ctx, threadID, SessionActive, ""),
	)
	host.ProcessEvent(ctx, &AgentSessionStoppedEvent{
		Adapter: a, ThreadID: threadID, ChannelID: ev.Channel, ThreadTS: ev.ThreadTS,
		UserID: ev.User, StreamingMessageTS: ev.StreamingMessageTS,
	})
	return err
}

// contextEntities reads a context object, which says what the user is
// looking at, most relevant first. An entity this package does not know, or
// that is malformed, has kind "unknown".
func contextEntities(raw json.RawMessage) []AppContextEntity {
	var c struct {
		Entities []struct {
			Type         string          `json:"type"`
			Value        json.RawMessage `json:"value"`
			TeamID       string          `json:"team_id"`
			EnterpriseID string          `json:"enterprise_id"`
		} `json:"entities"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return nil
	}
	entities := make([]AppContextEntity, len(c.Entities))
	for i, in := range c.Entities {
		e := AppContextEntity{TeamID: in.TeamID, EnterpriseID: in.EnterpriseID}
		var id string
		isID := json.Unmarshal(in.Value, &id) == nil
		var message struct {
			TS      string `json:"message_ts"`
			Channel string `json:"channel_id"`
		}
		switch {
		case in.Type == "slack#/types/channel_id" && isID:
			e.Kind, e.ChannelID = "channel", id
		case in.Type == "slack#/types/canvas_id" && isID:
			e.Kind, e.CanvasID = "canvas", id
		case in.Type == "slack#/types/list_id" && isID:
			e.Kind, e.ListID = "list", id
		case in.Type == "slack#/types/message_context" &&
			json.Unmarshal(in.Value, &message) == nil && message.TS != "" && message.Channel != "":
			e.Kind, e.MessageTS, e.ChannelID = "message", message.TS, message.Channel
		default:
			e.Kind, e.Type, e.Value = "unknown", in.Type, in.Value
		}
		entities[i] = e
	}
	return entities
}

// sessionThread returns the thread of a top-level DM under agent view. It
// is the message's own thread, unless the app subscribed to the whole
// conversation (see OpenDM): then the message goes there, so that a
// conversation the bot started keeps receiving the user's messages.
func (a *Adapter) sessionThread(ctx context.Context, host chat.Host, ev *event, threadID string) (string, error) {
	conversation := ThreadID{Channel: ev.Channel}.String()
	subscribed, err := host.State().IsSubscribed(ctx, conversation)
	if err != nil {
		return "", err
	}
	if subscribed {
		return conversation, nil
	}
	return threadID, nil
}

// titleSession names the agent session a user's top-level DM starts, with
// Config.SessionTitle or the message's first line.
func (a *Adapter) titleSession(ctx context.Context, ev *event, m *chat.Message) error {
	if a.cfg.NoSessionTitle || ev.User == "" || ev.BotID != "" || ev.Subtype != "" || strings.TrimSpace(m.Text) == "" {
		return nil
	}
	title, _, _ := strings.Cut(m.Text, "\n")
	if a.cfg.SessionTitle != nil {
		var err error
		if title, err = a.cfg.SessionTitle(ctx, m); err != nil {
			return err
		}
	}
	title = truncateRunes(strings.TrimSpace(title), sessionTitleMax)
	if title == "" {
		return nil
	}
	return a.renameSession(ctx, ev.Channel, ev.TS, title)
}

// sessionTitleMax is the most characters a session title gets.
const sessionTitleMax = 80

func (a *Adapter) renameSession(ctx context.Context, channel, threadTS, title string) error {
	return a.client.Call(ctx, "agents.sessions.rename", Args{"channel_id": channel, "thread_ts": threadTS, "title": title}, nil)
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:n]))
}
