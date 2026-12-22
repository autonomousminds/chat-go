package x

import "errors"

var (
	// ErrEmptyMessage is returned when a message has no text and no media
	// to send.
	ErrEmptyMessage = errors.New("x: message has no text or media")

	// ErrTooManyMedia is returned for a message with more than MaxMedia
	// files and attachments.
	ErrTooManyMedia = errors.New("x: too many media files")

	// ErrUnsupportedMedia is returned for media other than PNG, JPEG and
	// WebP images, or whose type cannot be told from its MIME type or file
	// name.
	ErrUnsupportedMedia = errors.New("x: unsupported media type")

	// ErrMediaTooLarge is returned for an image over MaxImageSize.
	ErrMediaTooLarge = errors.New("x: image is too large")

	// ErrNoMediaSource is returned for an attachment with nothing to
	// upload: X takes uploaded files only, so an attachment needs Fetch.
	ErrNoMediaSource = errors.New("x: attachment has no data to upload")

	// ErrNotLike is returned for a reaction other than a like: X has no
	// other reaction. Use chat.EmojiHeart or "like".
	ErrNotLike = errors.New("x: likes are the only reaction")

	// ErrNotPublicChannel is returned by PostChannelMessage for a channel
	// other than PublicChannel.
	ErrNotPublicChannel = errors.New("x: top-level posts go to the x:public channel only")

	// ErrNotDeleted is returned by DeleteMessage when X answers without
	// deleting the post or DM.
	ErrNotDeleted = errors.New("x: X did not delete the message")

	// ErrInvalidRaw is returned by ParseMessage for a RawMessage that holds
	// neither a post nor a DM.
	ErrInvalidRaw = errors.New("x: raw message has neither a post nor a DM")

	// ErrRefreshFailed is wrapped by the error of an API call when managed
	// refresh could not renew the access token, such as when the refresh
	// token was revoked. The account's owner must authorize the app again.
	ErrRefreshFailed = errors.New("x: refreshing the access token failed")
)
