// Package oneshot marks calls that are not worth repeating: an
// intermediate edit of a streamed reply is out of date by the time a rate
// limit has passed. It is apart from package retry, which honours the mark,
// because the core sets it and retry depends on the core.
package oneshot

import "context"

// Context returns a copy of ctx whose platform calls are made once.
func Context(ctx context.Context) context.Context { return context.WithValue(ctx, key{}, true) }

// Is reports whether calls under ctx are made once.
func Is(ctx context.Context) bool { return ctx.Value(key{}) != nil }

type key struct{}
