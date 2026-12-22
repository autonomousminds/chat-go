package twitch

import (
	"cmp"
	"errors"
	"fmt"
)

var (
	// ErrEmptyMessage is returned for a message that renders to no text,
	// such as one holding only a horizontal rule.
	ErrEmptyMessage = errors.New("twitch: message has no text")

	// ErrNoUserToken is returned when sending a whisper without a user
	// access token: set Config.UserAccessToken, RefreshToken or UserToken.
	ErrNoUserToken = errors.New("twitch: whispers need the bot's user access token, with the user:manage:whispers scope")

	// ErrTokenFailed is wrapped by the error of an API call when Twitch
	// refused to issue an access token: the client credentials are wrong,
	// or the refresh token was revoked and the bot must be authorized
	// again.
	ErrTokenFailed = errors.New("twitch: getting an access token failed")

	// ErrInvalidRaw is returned by ParseMessage for a RawMessage that holds
	// neither a chat message nor a whisper.
	ErrInvalidRaw = errors.New("twitch: raw message has neither a chat message nor a whisper")
)

// DroppedError is returned when Twitch accepted a chat message but did not
// send it, such as when AutoMod held it, it repeated the previous message,
// or the room's modes forbid it.
type DroppedError struct {
	// Code and Message are Twitch's reason, such as "msg_duplicate".
	Code, Message string
}

func (e *DroppedError) Error() string {
	msg := cmp.Or(e.Message, "no reason given")
	if e.Code != "" {
		msg += " (" + e.Code + ")"
	}
	return fmt.Sprintf("twitch: Twitch dropped the chat message: %s", msg)
}
