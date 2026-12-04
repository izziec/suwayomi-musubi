package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

var (
	ctx   = context.Background()
	start = time.Unix(1_800_000_000, 0)
)

const (
	accessTTL = time.Hour
	idle      = 30 * 24 * time.Hour
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newSession(t *testing.T, s *Store) {
	t.Helper()
	err := s.CreateSession(ctx, NewSession{
		ID:              "s1",
		ClientName:      "test",
		RefreshHash:     []byte("r0"),
		AccessHash:      []byte("a0"),
		AccessExpiresAt: start.Add(accessTTL),
		ExpiresAt:       start.Add(90 * 24 * time.Hour),
	}, start)
	if err != nil {
		t.Fatal(err)
	}
}

func rotate(s *Store, presented, next string, now time.Time) error {
	_, err := s.RotateRefresh(ctx, []byte("r"+presented), Rotation{
		NewRefreshHash: []byte("r" + next),
		NewAccessHash:  []byte("a" + next),
		AccessTTL:      accessTTL,
		IdleTimeout:    idle,
	}, now)
	return err
}

func authenticates(s *Store, access string, now time.Time) bool {
	_, err := s.Authenticate(ctx, []byte(access), now)
	return err == nil
}

func TestMigrateIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	for range 2 {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
}

func TestAuthenticate(t *testing.T) {
	s := openTest(t)
	newSession(t, s)

	sid, err := s.Authenticate(ctx, []byte("a0"), start)
	if err != nil || sid != "s1" {
		t.Fatalf("got (%q, %v), want (\"s1\", nil)", sid, err)
	}
	if authenticates(s, "a0", start.Add(accessTTL)) {
		t.Error("expired access token accepted")
	}
	if authenticates(s, "unknown", start) {
		t.Error("unknown access token accepted")
	}
}

func TestRotation(t *testing.T) {
	s := openTest(t)
	newSession(t, s)
	now := start.Add(time.Minute)

	if err := rotate(s, "0", "1", now); err != nil {
		t.Fatal(err)
	}
	if err := rotate(s, "1", "2", now); err != nil {
		t.Fatalf("current token refused: %v", err)
	}
	if !authenticates(s, "a2", now) {
		t.Error("new access token refused")
	}
}

func TestRetryBeforeConfirmation(t *testing.T) {
	s := openTest(t)
	newSession(t, s)

	if err := rotate(s, "0", "1", start); err != nil {
		t.Fatal(err)
	}
	// The client never received r1 and retries with r0.
	if err := rotate(s, "0", "2", start); err != nil {
		t.Fatalf("retry refused: %v", err)
	}
	if !errors.Is(rotate(s, "1", "3", start), ErrNotFound) {
		t.Error("the lost token should be replaced, not kept")
	}
	if authenticates(s, "a1", start) {
		t.Error("the lost rotation's access token should be deleted")
	}
	if !authenticates(s, "a2", start) {
		t.Error("access token from the retry refused")
	}
	if err := rotate(s, "2", "4", start); err != nil {
		t.Errorf("token from the retry refused: %v", err)
	}
}

func TestReuseAfterConfirmationRevokes(t *testing.T) {
	s := openTest(t)
	newSession(t, s)

	if err := rotate(s, "0", "1", start); err != nil {
		t.Fatal(err)
	}
	if !authenticates(s, "a1", start) {
		t.Fatal("new access token refused")
	}

	if err := rotate(s, "0", "2", start); !errors.Is(err, ErrRefreshReused) {
		t.Fatalf("got %v, want ErrRefreshReused", err)
	}
	if authenticates(s, "a1", start) {
		t.Error("revocation must survive the transaction")
	}
	if !errors.Is(rotate(s, "1", "3", start), ErrNotFound) {
		t.Error("revoked session refreshed")
	}
}

func TestOlderTokensStopWorking(t *testing.T) {
	s := openTest(t)
	newSession(t, s)

	rotate(s, "0", "1", start)
	rotate(s, "1", "2", start)
	if !errors.Is(rotate(s, "0", "3", start), ErrNotFound) {
		t.Error("a token two rotations old should be unknown")
	}
	// r2 is unconfirmed, so r1 still counts as a retry.
	if err := rotate(s, "1", "3", start); err != nil {
		t.Errorf("retry with the previous token refused: %v", err)
	}
}

func TestSessionLimits(t *testing.T) {
	s := openTest(t)
	newSession(t, s)

	if !errors.Is(rotate(s, "0", "1", start.Add(idle+time.Second)), ErrNotFound) {
		t.Error("idle session refreshed")
	}

	s = openTest(t)
	newSession(t, s)
	now := start.Add(90*24*time.Hour - 30*time.Minute)
	if err := rotate(s, "0", "1", start.Add(29*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := rotate(s, "1", "2", start.Add(58*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := rotate(s, "2", "3", start.Add(87*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	expiresAt, err := s.RotateRefresh(ctx, []byte("r3"), Rotation{
		NewRefreshHash: []byte("r4"), NewAccessHash: []byte("a4"), AccessTTL: accessTTL, IdleTimeout: idle,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := start.Add(90 * 24 * time.Hour); !expiresAt.Equal(want) {
		t.Errorf("access expiry %v, want it capped at the session end %v", expiresAt, want)
	}
	if !errors.Is(rotate(s, "4", "5", start.Add(90*24*time.Hour)), ErrNotFound) {
		t.Error("session past its maximum age refreshed")
	}
}

func TestDeleteExpired(t *testing.T) {
	s := openTest(t)
	newSession(t, s)

	if err := s.DeleteExpired(ctx, idle, start.Add(accessTTL)); err != nil {
		t.Fatal(err)
	}
	var tokens, sessions int
	s.db.QueryRow(`SELECT COUNT(*) FROM access_token`).Scan(&tokens)
	s.db.QueryRow(`SELECT COUNT(*) FROM session`).Scan(&sessions)
	if tokens != 0 || sessions != 1 {
		t.Errorf("after access expiry: %d tokens, %d sessions; want 0, 1", tokens, sessions)
	}

	if err := s.DeleteExpired(ctx, idle, start.Add(idle+time.Second)); err != nil {
		t.Fatal(err)
	}
	s.db.QueryRow(`SELECT COUNT(*) FROM session`).Scan(&sessions)
	if sessions != 0 {
		t.Errorf("idle session not deleted")
	}
}

func TestDownloadTokens(t *testing.T) {
	s := openTest(t)
	newSession(t, s)

	expShort := start.Add(time.Hour)
	expLong := start.Add(24 * time.Hour)
	if err := s.CreateDownloadTokens(ctx, "s1", []NewDownloadToken{{Hash: []byte("d1"), ChapterID: 101}}, expShort); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateDownloadTokens(ctx, "s1", []NewDownloadToken{{Hash: []byte("d2"), ChapterID: 102}}, expLong); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateDownloadTokens(ctx, "", []NewDownloadToken{{Hash: []byte("d3"), ChapterID: 103}}, expLong); err != nil {
		t.Fatal(err)
	}

	ch, err := s.LookupDownloadToken(ctx, []byte("d1"), start)
	if err != nil || ch != 101 {
		t.Fatalf("LookupDownloadToken(d1) = (%d, %v), want (101, nil)", ch, err)
	}
	if _, err := s.LookupDownloadToken(ctx, []byte("d1"), expShort); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired token still accepted: %v", err)
	}

	// ActiveDownloadChapters includes d2 and d3 but not expired d1.
	active, err := s.ActiveDownloadChapters(ctx, expShort)
	if err != nil {
		t.Fatal(err)
	}
	if active[101] || !active[102] || !active[103] {
		t.Fatalf("ActiveDownloadChapters = %v, want {102, 103}", active)
	}

	// Revoking session invalidates session-bound tokens immediately, while sessionless d3 remains.
	if err := rotate(s, "0", "1", start); err != nil {
		t.Fatal(err)
	}
	if !authenticates(s, "a1", start) {
		t.Fatal("a1 failed")
	}
	if err := rotate(s, "0", "2", start); !errors.Is(err, ErrRefreshReused) {
		t.Fatalf("expected ErrRefreshReused, got %v", err)
	}
	if _, err := s.LookupDownloadToken(ctx, []byte("d2"), expShort); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked session's download token still accepted: %v", err)
	}
	if ch3, err := s.LookupDownloadToken(ctx, []byte("d3"), expShort); err != nil || ch3 != 103 {
		t.Fatalf("sessionless token d3 = (%d, %v), want (103, nil)", ch3, err)
	}
	active, err = s.ActiveDownloadChapters(ctx, expShort)
	if err != nil {
		t.Fatal(err)
	}
	if active[102] || !active[103] {
		t.Fatalf("ActiveDownloadChapters after revoke = %v, want {103}", active)
	}

	// DeleteExpired cleans expired download_token rows and cascades on deleted session.
	if err := s.DeleteExpired(ctx, idle, expShort); err != nil {
		t.Fatal(err)
	}
	var count int
	s.db.QueryRow(`SELECT COUNT(*) FROM download_token`).Scan(&count)
	if count != 1 {
		t.Fatalf("download_token count = %d, want 1 (only d3)", count)
	}
}

func TestBrowserSessions(t *testing.T) {
	s := openTest(t)

	exp1 := start.Add(24 * time.Hour)
	exp2 := start.Add(48 * time.Hour)
	if err := s.CreateBrowserSession(ctx, []byte("b1"), exp1); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateBrowserSession(ctx, []byte("b2"), exp2); err != nil {
		t.Fatal(err)
	}

	got, err := s.LookupBrowserSession(ctx, []byte("b1"), start)
	if err != nil || !got.Equal(exp1) {
		t.Fatalf("LookupBrowserSession(b1) = (%v, %v), want (%v, nil)", got, err, exp1)
	}
	if _, err := s.LookupBrowserSession(ctx, []byte("unknown"), start); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LookupBrowserSession(unknown) = %v, want ErrNotFound", err)
	}
	if _, err := s.LookupBrowserSession(ctx, []byte("b1"), exp1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LookupBrowserSession(expired) = %v, want ErrNotFound", err)
	}

	renewed := start.Add(72 * time.Hour)
	if err := s.RenewBrowserSession(ctx, []byte("b2"), renewed); err != nil {
		t.Fatal(err)
	}
	got, err = s.LookupBrowserSession(ctx, []byte("b2"), exp2)
	if err != nil || !got.Equal(renewed) {
		t.Fatalf("LookupBrowserSession(b2 after renew) = (%v, %v), want (%v, nil)", got, err, renewed)
	}

	if err := s.DeleteExpired(ctx, idle, exp1); err != nil {
		t.Fatal(err)
	}
	var count int
	s.db.QueryRow(`SELECT COUNT(*) FROM browser_session`).Scan(&count)
	if count != 1 {
		t.Fatalf("browser_session count after DeleteExpired = %d, want 1", count)
	}

	if err := s.DeleteBrowserSession(ctx, []byte("b2")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupBrowserSession(ctx, []byte("b2"), exp2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LookupBrowserSession(deleted) = %v, want ErrNotFound", err)
	}
}
