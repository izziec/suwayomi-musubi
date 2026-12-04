package store

import (
	"errors"
	"testing"
	"time"
)

func TestSyncPasswordHashDigest(t *testing.T) {
	s := openTest(t)
	newSession(t, s) // session "s1", refresh hash "r0", access hash "a0"

	if err := s.CreateBrowserSession(ctx, []byte("b1"), start.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	err := s.CreateDownloadTokens(ctx, "s1", []NewDownloadToken{{Hash: []byte("d1"), ChapterID: 7}}, start.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	// The first run only records the digest.
	if rotated, err := s.SyncPasswordHashDigest(ctx, []byte("hash-a")); err != nil || rotated {
		t.Fatalf("first run: rotated=%v err=%v", rotated, err)
	}

	// An unchanged password leaves every session alone.
	if rotated, err := s.SyncPasswordHashDigest(ctx, []byte("hash-a")); err != nil || rotated {
		t.Fatalf("unchanged password: rotated=%v err=%v", rotated, err)
	}
	if !authenticates(s, "a0", start) {
		t.Error("access token stopped working without a password change")
	}

	// A changed password signs every device out.
	if rotated, err := s.SyncPasswordHashDigest(ctx, []byte("hash-b")); err != nil || !rotated {
		t.Fatalf("changed password: rotated=%v err=%v", rotated, err)
	}
	if authenticates(s, "a0", start) {
		t.Error("access token still works after the password changed")
	}
	if _, err := s.LookupBrowserSession(ctx, []byte("b1"), start); !errors.Is(err, ErrNotFound) {
		t.Errorf("browser session after rotation: %v, want ErrNotFound", err)
	}
	if _, err := s.LookupDownloadToken(ctx, []byte("d1"), start); !errors.Is(err, ErrNotFound) {
		t.Errorf("download token after rotation: %v, want ErrNotFound", err)
	}

	// A stolen refresh token cannot buy a way back in either.
	_, err = s.RotateRefresh(ctx, []byte("r0"), Rotation{
		NewRefreshHash: []byte("r1"),
		NewAccessHash:  []byte("a1"),
		AccessTTL:      accessTTL,
		IdleTimeout:    idle,
	}, start)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("RotateRefresh after rotation: %v, want ErrNotFound", err)
	}

	var leftovers int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM access_token`).Scan(&leftovers); err != nil {
		t.Fatal(err)
	}
	if leftovers != 0 {
		t.Errorf("access_token rows left after rotation = %d, want 0", leftovers)
	}

	// Restarting with the new password changes nothing further.
	if rotated, err := s.SyncPasswordHashDigest(ctx, []byte("hash-b")); err != nil || rotated {
		t.Fatalf("restart with the new password: rotated=%v err=%v", rotated, err)
	}
}
