package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"time"
)

type NewSession struct {
	ID              string
	ClientName      string
	RefreshHash     []byte
	AccessHash      []byte
	AccessExpiresAt time.Time
	ExpiresAt       time.Time
}

type Rotation struct {
	NewRefreshHash []byte
	NewAccessHash  []byte
	AccessTTL      time.Duration
	IdleTimeout    time.Duration
}

func (s *Store) CreateSession(ctx context.Context, ns NewSession, now time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO session (
				id, client_name, created_at, last_refreshed_at, expires_at,
				generation, refresh_hash, unconfirmed
			) VALUES (?, ?, ?, ?, ?, 0, ?, 0)`,
			ns.ID, ns.ClientName, now.Unix(), now.Unix(), ns.ExpiresAt.Unix(),
			ns.RefreshHash,
		)
		if err != nil {
			return err
		}
		return insertAccessToken(ctx, tx, ns.AccessHash, ns.ID, 0, ns.AccessExpiresAt)
	})
}

// RotateRefresh exchanges a refresh token for a new refresh and access token.
//
// The previous refresh token stays usable until the client shows it received
// the new pair, by using either of them. A client whose refresh response was
// lost can therefore retry. Presenting the previous token after that is
// treated as theft: the session is revoked and ErrRefreshReused returned.
//
// It returns the access token's expiry.
func (s *Store) RotateRefresh(ctx context.Context, presented []byte, r Rotation, now time.Time) (time.Time, error) {
	var (
		accessExpiresAt time.Time
		reused          bool
	)
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var (
			id                      string
			lastRefreshedAt, expiry int64
			revokedAt               sql.NullInt64
			generation              int64
			current, previous       []byte
			unconfirmed             bool
		)
		err := tx.QueryRowContext(ctx, `
			SELECT id, last_refreshed_at, expires_at, revoked_at, generation,
				refresh_hash, previous_refresh_hash, unconfirmed
			FROM session
			WHERE refresh_hash = ? OR previous_refresh_hash = ?`,
			presented, presented,
		).Scan(&id, &lastRefreshedAt, &expiry, &revokedAt, &generation, &current, &previous, &unconfirmed)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		if revokedAt.Valid || now.Unix() >= expiry || now.Sub(time.Unix(lastRefreshedAt, 0)) > r.IdleTimeout {
			return ErrNotFound
		}

		newPrevious := previous
		switch {
		case bytes.Equal(presented, current):
			newPrevious = current
		case unconfirmed:
			// The client never received the last rotation. Keep the same
			// previous token and replace the unconfirmed one.
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM access_token WHERE session_id = ? AND generation = ?`,
				id, generation,
			); err != nil {
				return err
			}
		default:
			reused = true
			return revoke(ctx, tx, id, now)
		}

		generation++
		_, err = tx.ExecContext(ctx, `
			UPDATE session
			SET refresh_hash = ?, previous_refresh_hash = ?, generation = ?,
				unconfirmed = 1, last_refreshed_at = ?
			WHERE id = ?`,
			r.NewRefreshHash, newPrevious, generation, now.Unix(), id,
		)
		if err != nil {
			return err
		}

		accessExpiresAt = now.Add(r.AccessTTL)
		if sessionEnd := time.Unix(expiry, 0); sessionEnd.Before(accessExpiresAt) {
			accessExpiresAt = sessionEnd
		}
		return insertAccessToken(ctx, tx, r.NewAccessHash, id, generation, accessExpiresAt)
	})
	if err != nil {
		return time.Time{}, err
	}
	if reused {
		return time.Time{}, ErrRefreshReused
	}
	return accessExpiresAt, nil
}

// Authenticate checks that an access token belongs to a live session and returns its session ID.
func (s *Store) Authenticate(ctx context.Context, accessHash []byte, now time.Time) (string, error) {
	var sessionID string
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var (
			tokenGeneration, sessionGeneration int64
			unconfirmed                        bool
		)
		err := tx.QueryRowContext(ctx, `
			SELECT s.id, a.generation, s.generation, s.unconfirmed
			FROM access_token a
			JOIN session s ON s.id = a.session_id
			WHERE a.hash = ? AND a.expires_at > ? AND s.revoked_at IS NULL AND s.expires_at > ?`,
			accessHash, now.Unix(), now.Unix(),
		).Scan(&sessionID, &tokenGeneration, &sessionGeneration, &unconfirmed)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		if unconfirmed && tokenGeneration == sessionGeneration {
			_, err = tx.ExecContext(ctx,
				`UPDATE session SET unconfirmed = 0 WHERE id = ? AND generation = ?`,
				sessionID, sessionGeneration,
			)
		}
		return err
	})
	if err != nil {
		return "", err
	}
	return sessionID, nil
}

// DeleteExpired removes expired access/download tokens and sessions that can
// no longer be refreshed.
func (s *Store) DeleteExpired(ctx context.Context, idleTimeout time.Duration, now time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM access_token WHERE expires_at <= ?`, now.Unix()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM download_token WHERE expires_at <= ?`, now.Unix()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM browser_session WHERE expires_at <= ?`, now.Unix()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			DELETE FROM session
			WHERE revoked_at IS NOT NULL OR expires_at <= ? OR last_refreshed_at < ?`,
			now.Unix(), now.Add(-idleTimeout).Unix(),
		)
		return err
	})
}

func revoke(ctx context.Context, tx *sql.Tx, id string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE session SET revoked_at = ? WHERE id = ?`, now.Unix(), id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM access_token WHERE session_id = ?`, id)
	return err
}

func insertAccessToken(ctx context.Context, tx *sql.Tx, hash []byte, sessionID string, generation int64, expiresAt time.Time) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO access_token (hash, session_id, generation, expires_at) VALUES (?, ?, ?, ?)`,
		hash, sessionID, generation, expiresAt.Unix(),
	)
	return err
}
