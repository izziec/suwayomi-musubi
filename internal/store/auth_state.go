package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
)

// passwordHashKey holds the digest of the auth.password_hash the server last
// started with.
const passwordHashKey = "password_hash_sha256"

// SyncPasswordHashDigest records digest as the digest of the configured
// auth.password_hash. If a different digest was stored, the password was
// rotated: every app session and browser session is revoked, so tokens handed
// out under the old password stop working. It reports whether that happened.
//
// Download tokens hang off their session and go with it, which leaves their
// cached archives unreachable until the download cleanup drops them.
func (s *Store) SyncPasswordHashDigest(ctx context.Context, digest []byte) (bool, error) {
	rotated := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var stored []byte
		err := tx.QueryRowContext(ctx, `SELECT value FROM auth_state WHERE key = ?`, passwordHashKey).Scan(&stored)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return setPasswordHashDigest(ctx, tx, digest)
		case err != nil:
			return err
		}
		if bytes.Equal(stored, digest) {
			return nil
		}

		// session cascades to access_token and download_token.
		if _, err := tx.ExecContext(ctx, `DELETE FROM session`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM browser_session`); err != nil {
			return err
		}
		rotated = true
		return setPasswordHashDigest(ctx, tx, digest)
	})
	if err != nil {
		return false, err
	}
	return rotated, nil
}

func setPasswordHashDigest(ctx context.Context, tx *sql.Tx, digest []byte) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO auth_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		passwordHashKey, digest,
	)
	return err
}
