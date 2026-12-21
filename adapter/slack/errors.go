package slack

import "errors"

var (
	// ErrNoToken means a call needed a bot token and none was configured or
	// found for the workspace.
	ErrNoToken = errors.New("slack: no bot token")

	// ErrNoInstallation means the app is not installed in the workspace or
	// organisation asked for.
	ErrNoInstallation = errors.New("slack: no installation")

	// ErrTooLong means an edit's text is longer than Slack takes in one
	// message, 12,000 characters of Markdown. New messages that long are
	// split instead.
	ErrTooLong = errors.New("slack: message too long")
)
