package outlook

import "errors"

var (
	// ErrSyncRunning means another Sync or Subscribe of the mailbox holds its
	// lock. That one, or the next, hands off the mail.
	ErrSyncRunning = errors.New("outlook: mailbox synchronization is already running")

	// ErrLeaseLost means a Sync lost its lock part way through, so it stopped
	// without saving its place.
	ErrLeaseLost = errors.New("outlook: mailbox synchronization lost its lock")

	// ErrNoIncomingMessage means a conversation has no message from someone
	// else to reply to.
	ErrNoIncomingMessage = errors.New("outlook: no incoming message to reply to")

	// ErrOtherMailbox means a thread or attachment ID belongs to another
	// mailbox.
	ErrOtherMailbox = errors.New("outlook: the ID belongs to another mailbox")

	// ErrTooLarge means an answer or a file is over this package's size
	// limits: 32 MiB for an answer, and 150 MB for a file to send.
	ErrTooLarge = errors.New("outlook: content is too large")
)
