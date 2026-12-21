package slack

import (
	"context"
	"strings"
	"unicode/utf8"

	chat "github.com/autonomousminds/chat-go"
)

// Traits reports that under Config.AgentView the user can stop a reply.
func (a *Adapter) Traits() chat.Traits {
	return chat.Traits{TurnCancellation: a.cfg.AgentView}
}

// StopTyping implements chat.TypingStopper: under Config.AgentView, it
// sets the agent session of a thread to status when a reply ends, which
// clears the "processing" state StartTyping set. Otherwise Slack clears the
// status itself when the bot replies.
func (a *Adapter) StopTyping(ctx context.Context, threadID string, status chat.SessionStatus) error {
	if !a.cfg.AgentView {
		return nil
	}
	t, err := DecodeThreadID(threadID)
	if err != nil || t.ThreadTS == "" {
		return err
	}
	return a.SetSessionStatus(ctx, threadID, status, "")
}

// SetSessionStatus sets the lifecycle state of the agent session of a
// thread, creating the session if there is none. initiatorUserID, if set,
// is the user whose message started the work. It needs Config.AgentView in
// the app's manifest.
func (a *Adapter) SetSessionStatus(ctx context.Context, threadID string, status chat.SessionStatus, initiatorUserID string) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	if status == "" {
		status = chat.SessionActive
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

// sessionStopped handles a user pressing Stop: it cancels the handler
// working in the thread, sets the session back to active and delivers a
// chat.AgentSessionStoppedEvent.
func (a *Adapter) sessionStopped(ctx context.Context, host chat.Host, ev *event) error {
	if ev.ThreadTS == "" {
		return nil
	}
	threadID := ThreadID{Channel: ev.Channel, ThreadTS: ev.ThreadTS}.String()
	if err := host.AbortTurn(ctx, threadID); err != nil {
		return err
	}
	if err := a.SetSessionStatus(ctx, threadID, chat.SessionActive, ""); err != nil {
		return err
	}
	host.ProcessEvent(ctx, &chat.AgentSessionStoppedEvent{
		Adapter: a, ThreadID: threadID, ChannelID: ev.Channel, ThreadTS: ev.ThreadTS,
		UserID: ev.User, StreamingMessageTS: ev.StreamingMessageTS,
	})
	return nil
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
