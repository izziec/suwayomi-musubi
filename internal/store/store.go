package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("not found")
	// A refresh token that was already rotated was presented again. The
	// session has been revoked.
	ErrRefreshReused = errors.New("refresh token reused")
)

type Store struct {
	db *sql.DB
}

var migrations = []string{
	`
	CREATE TABLE session (
		id                    TEXT PRIMARY KEY,
		client_name           TEXT NOT NULL,
		created_at            INTEGER NOT NULL,
		last_refreshed_at     INTEGER NOT NULL,
		expires_at            INTEGER NOT NULL,
		revoked_at            INTEGER,
		generation            INTEGER NOT NULL,
		refresh_hash          BLOB NOT NULL UNIQUE,
		previous_refresh_hash BLOB UNIQUE,
		unconfirmed           INTEGER NOT NULL
	);

	CREATE TABLE access_token (
		hash       BLOB PRIMARY KEY,
		session_id TEXT NOT NULL REFERENCES session (id) ON DELETE CASCADE,
		generation INTEGER NOT NULL,
		expires_at INTEGER NOT NULL
	);

	CREATE INDEX access_token_session ON access_token (session_id);
	`,
	`
	CREATE TABLE download_token (
		hash       BLOB PRIMARY KEY,
		session_id TEXT REFERENCES session (id) ON DELETE CASCADE,
		chapter_id INTEGER NOT NULL,
		expires_at INTEGER NOT NULL
	);

	CREATE INDEX download_token_chapter ON download_token (chapter_id);
	CREATE INDEX download_token_expires ON download_token (expires_at);
	`,
	`
	CREATE TABLE browser_session (
		hash       BLOB PRIMARY KEY,
		expires_at INTEGER NOT NULL
	);

	CREATE INDEX browser_session_expires ON browser_session (expires_at);
	`,
	`
	CREATE TABLE auth_state (
		key   TEXT PRIMARY KEY,
		value BLOB NOT NULL
	);
	`,
}

func Open(path string) (*Store, error) {
	dsn := path +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	// One connection serialises every statement, which keeps SQLite free of
	// busy errors. The connector's load is far below what this can serve.
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("failed to read schema version: %w", err)
	}
	if version > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this connector supports", version)
	}

	for i := version; i < len(migrations); i++ {
		err := s.tx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1))
			return err
		})
		if err != nil {
			return fmt.Errorf("failed to migrate database to version %d: %w", i+1, err)
		}
	}
	return nil
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}
