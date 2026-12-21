package slack

import "errors"

// ErrNoToken means a call needed a bot token and none was configured or
// found for the workspace.
var ErrNoToken = errors.New("slack: no bot token")
