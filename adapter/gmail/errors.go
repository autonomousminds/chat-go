package gmail

import "errors"

var (
	// ErrTooLarge means a message, response or stream is over this
	// package's size limits: 25 MiB of MIME, or 1 MiB of streamed text.
	ErrTooLarge = errors.New("gmail: content is too large")

	// ErrFormat means a message's MIME source could not be parsed.
	ErrFormat = errors.New("gmail: MIME content could not be parsed")

	// ErrNotWatched means Sync ran before Watch registered the mailbox and
	// saved its first cursor.
	ErrNotWatched = errors.New("gmail: call Watch before Sync")

	// ErrSyncRunning means another Sync or Watch of the mailbox holds its
	// lock. Pub/Sub retries the notification.
	ErrSyncRunning = errors.New("gmail: mailbox synchronization is already running")

	// ErrLeaseLost means a Sync lost its lock part way through, so it
	// stopped without saving its cursor.
	ErrLeaseLost = errors.New("gmail: mailbox synchronization lost its lock")

	// ErrNoIncomingMessage means a thread has no message from someone else
	// to reply to.
	ErrNoIncomingMessage = errors.New("gmail: no incoming message to reply to")

	// ErrOtherMailbox means a thread, message or attachment ID belongs to
	// another mailbox.
	ErrOtherMailbox = errors.New("gmail: the ID belongs to another mailbox")
)
