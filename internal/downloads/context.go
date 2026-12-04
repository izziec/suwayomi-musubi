package downloads

import "context"

type sessionIDKey struct{}

// WithSessionID returns a copy of ctx carrying the authenticated session ID.
func WithSessionID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, sessionIDKey{}, id)
}

// SessionID returns the authenticated session ID carried by ctx, or "".
func SessionID(ctx context.Context) string {
	id, _ := ctx.Value(sessionIDKey{}).(string)
	return id
}
