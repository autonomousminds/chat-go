package instagram

import "errors"

var (
	// ErrEmptyMessage means a message has no text, card or attachment to
	// send.
	ErrEmptyMessage = errors.New("instagram: message is empty")

	// ErrWindowClosed means the person last wrote more than 24 hours ago,
	// so Instagram refuses ordinary messages. A human agent may still
	// answer within 7 days with PostHumanAgentMessage, when the app has the
	// permission for it. The error wraps the *graph.Error Meta returned.
	ErrWindowClosed = errors.New("instagram: the 24-hour messaging window has closed")

	// ErrMediaTooLarge means a file is over Instagram's limit: 8 MB for an
	// image, 25 MB for anything else.
	ErrMediaTooLarge = errors.New("instagram: media is too large")

	// ErrNoMediaSource means an attachment to send has neither a way to
	// fetch it nor a public HTTPS URL.
	ErrNoMediaSource = errors.New("instagram: attachment has no data and no HTTPS URL")
)
