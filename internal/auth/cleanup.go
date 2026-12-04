package auth

import (
	"context"
	"log/slog"
	"time"
)

const cleanupInterval = time.Hour

// RunCleanup deletes expired tokens and sessions until ctx is done.
func (a *Authenticator) RunCleanup(ctx context.Context) error {
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()

	for {
		if err := a.store.DeleteExpired(ctx, sessionIdleTimeout, a.now()); err != nil && ctx.Err() == nil {
			slog.Error("failed to delete expired sessions", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
