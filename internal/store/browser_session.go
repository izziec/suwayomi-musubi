package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// CreateBrowserSession stores a hashed browser session cookie token.
func (s *Store) CreateBrowserSession(ctx context.Context, hash []byte, expiresAt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO browser_session (hash, expires_at) VALUES (?, ?)`,
		hash, expiresAt.Unix(),
	)
	return err
}

// LookupBrowserSession returns the expiry of a live browser session, or ErrNotFound.
func (s *Store) LookupBrowserSession(ctx context.Context, hash []byte, now time.Time) (time.Time, error) {
	var expiresAt int64
	err := s.db.QueryRowContext(ctx,
		`SELECT expires_at FROM browser_session WHERE hash = ? AND expires_at > ?`,
		hash, now.Unix(),
	).Scan(&expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrNotFound
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(expiresAt, 0), nil
}

// RenewBrowserSession extends a browser session's expiry.
func (s *Store) RenewBrowserSession(ctx context.Context, hash []byte, expiresAt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE browser_session SET expires_at = ? WHERE hash = ?`,
		expiresAt.Unix(), hash,
	)
	return err
}

// DeleteBrowserSession removes a browser session by token hash.
func (s *Store) DeleteBrowserSession(ctx context.Context, hash []byte) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM browser_session WHERE hash = ?`,
		hash,
	)
	return err
}
