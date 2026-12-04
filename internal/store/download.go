package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type NewDownloadToken struct {
	Hash      []byte
	ChapterID int
}

// CreateDownloadTokens inserts chapter download tokens bound to sessionID (when non-empty).
func (s *Store) CreateDownloadTokens(ctx context.Context, sessionID string, tokens []NewDownloadToken, expiresAt time.Time) error {
	var sid sql.NullString
	if sessionID != "" {
		sid = sql.NullString{String: sessionID, Valid: true}
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO download_token (hash, session_id, chapter_id, expires_at) VALUES (?, ?, ?, ?)`,
		)
		if err != nil {
			return err
		}
		defer stmt.Close()

		exp := expiresAt.Unix()
		for _, tok := range tokens {
			if _, err := stmt.ExecContext(ctx, tok.Hash, sid, tok.ChapterID, exp); err != nil {
				return err
			}
		}
		return nil
	})
}

// LookupDownloadToken returns the chapter ID for a live, unrevoked download token.
func (s *Store) LookupDownloadToken(ctx context.Context, hash []byte, now time.Time) (int, error) {
	var chapterID int
	err := s.db.QueryRowContext(ctx, `
		SELECT d.chapter_id
		FROM download_token d
		LEFT JOIN session s ON s.id = d.session_id
		WHERE d.hash = ?
			AND d.expires_at > ?
			AND (d.session_id IS NULL OR (s.id IS NOT NULL AND s.revoked_at IS NULL AND s.expires_at > ?))`,
		hash, now.Unix(), now.Unix(),
	).Scan(&chapterID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	return chapterID, nil
}

// ActiveDownloadChapters returns the set of chapter IDs with at least one live download token.
func (s *Store) ActiveDownloadChapters(ctx context.Context, now time.Time) (map[int]bool, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT d.chapter_id
		FROM download_token d
		LEFT JOIN session s ON s.id = d.session_id
		WHERE d.expires_at > ?
			AND (d.session_id IS NULL OR (s.id IS NOT NULL AND s.revoked_at IS NULL AND s.expires_at > ?))`,
		now.Unix(), now.Unix(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	active := make(map[int]bool)
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		active[id] = true
	}
	return active, rows.Err()
}
