package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/izziec/suwayomi-musubi/internal/config"
	"github.com/izziec/suwayomi-musubi/internal/store"
)

const (
	testUserID   = "user-1"
	testClientID = "musubi"
	testRedirect = "musubi://auth/callback"
)

type harness struct {
	t     *testing.T
	auth  *Authenticator
	store *store.Store
	now   time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := &config.Config{
		Auth: config.Auth{
			UserID:       testUserID,
			RedirectURIs: []string{testRedirect},
		},
	}
	h := &harness{t: t, store: st, now: time.Unix(1_800_000_000, 0)}
	h.auth = newAuthenticator(cfg, st)
	h.auth.now = func() time.Time { return h.now }
	return h
}

// issueCode stands in for a completed sign-in.
func (h *harness) issueCode(verifier string) string {
	h.t.Helper()
	code := randomToken()
	h.auth.codes.put(code, authCode{redirectURI: testRedirect, codeChallenge: challengeFor(verifier)}, h.now)
	return code
}

func challengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (h *harness) token(form url.Values) (int, map[string]any) {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.auth.Router().ServeHTTP(rec, req)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		h.t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		h.t.Fatalf("token response is not JSON: %q", rec.Body.String())
	}
	return rec.Code, body
}

func (h *harness) exchange(code, verifier string) (int, map[string]any) {
	return h.token(url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {testClientID},
		"code":          {code},
		"redirect_uri":  {testRedirect},
		"code_verifier": {verifier},
	})
}

func (h *harness) refresh(refreshToken string) (int, map[string]any) {
	return h.token(url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {testClientID},
		"refresh_token": {refreshToken},
	})
}

func (h *harness) authorized(accessToken string) bool {
	h.t.Helper()
	handler := h.auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	req := httptest.NewRequest(http.MethodGet, "/api", nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code == http.StatusOK
}

func (h *harness) signIn() (access, refresh string) {
	h.t.Helper()
	verifier := randomToken()
	status, body := h.exchange(h.issueCode(verifier), verifier)
	if status != http.StatusOK {
		h.t.Fatalf("exchange status = %d, body %v", status, body)
	}
	return body["access_token"].(string), body["refresh_token"].(string)
}

func TestCodeExchange(t *testing.T) {
	h := newHarness(t)
	verifier := randomToken()
	code := h.issueCode(verifier)

	status, body := h.exchange(code, verifier)
	if status != http.StatusOK || body["user_id"] != testUserID {
		t.Fatalf("status = %d, body %v", status, body)
	}
	if body["token_type"] != "Bearer" || body["expires_in"] != float64(3600) || body["user_id"] != testUserID {
		t.Errorf("unexpected token response %v", body)
	}
	if !h.authorized(body["access_token"].(string)) {
		t.Error("issued access token was refused")
	}

	if status, _ := h.exchange(code, verifier); status != http.StatusBadRequest {
		t.Errorf("reused code: status = %d, want 400", status)
	}
}

func TestCodeExchangeRejectsBadRequests(t *testing.T) {
	h := newHarness(t)
	verifier := randomToken()

	if status, _ := h.exchange(h.issueCode(verifier), randomToken()); status != http.StatusBadRequest {
		t.Errorf("wrong verifier: status = %d, want 400", status)
	}
	if status, _ := h.exchange(h.issueCode(verifier), challengeFor(verifier)); status != http.StatusBadRequest {
		t.Errorf("challenge sent as verifier: status = %d, want 400", status)
	}

	code := h.issueCode(verifier)
	h.now = h.now.Add(2 * time.Minute)
	if status, _ := h.exchange(code, verifier); status != http.StatusBadRequest {
		t.Errorf("expired code: status = %d, want 400", status)
	}

	status, body := h.token(url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {testClientID, "other"},
		"code":          {h.issueCode(verifier)},
		"redirect_uri":  {testRedirect},
		"code_verifier": {verifier},
	})
	if status != http.StatusBadRequest || body["error"] != "invalid_request" {
		t.Errorf("repeated client_id: status = %d, body %v", status, body)
	}

	status, body = h.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {"other"}, "refresh_token": {"x"}})
	if status != http.StatusBadRequest || body["error"] != "invalid_client" {
		t.Errorf("unknown client: status = %d, body %v", status, body)
	}
}

func TestRefreshRotates(t *testing.T) {
	h := newHarness(t)
	access, refresh := h.signIn()

	status, body := h.refresh(refresh)
	if status != http.StatusOK || body["user_id"] != testUserID {
		t.Fatalf("status = %d, body %v", status, body)
	}
	newAccess, newRefresh := body["access_token"].(string), body["refresh_token"].(string)
	if newRefresh == refresh || newAccess == access {
		t.Error("tokens were not rotated")
	}
	if !h.authorized(newAccess) || !h.authorized(access) {
		t.Error("access tokens should stay valid until they expire")
	}

	if status, _ := h.refresh(newRefresh); status != http.StatusOK {
		t.Errorf("refresh with rotated token: status = %d", status)
	}
}

func TestLostRefreshResponseCanBeRetried(t *testing.T) {
	h := newHarness(t)
	_, refresh := h.signIn()

	// The response to this refresh never reaches the client.
	if status, _ := h.refresh(refresh); status != http.StatusOK {
		t.Fatal("first refresh failed")
	}

	status, body := h.refresh(refresh)
	if status != http.StatusOK {
		t.Fatalf("retry with previous token: status = %d, body %v", status, body)
	}
	if !h.authorized(body["access_token"].(string)) {
		t.Error("access token from retry was refused")
	}
}

func TestReusedRefreshTokenRevokesSession(t *testing.T) {
	h := newHarness(t)
	_, refresh := h.signIn()

	_, body := h.refresh(refresh)
	newAccess, newRefresh := body["access_token"].(string), body["refresh_token"].(string)

	// Using the new access token confirms the client received the rotation.
	if !h.authorized(newAccess) {
		t.Fatal("new access token refused")
	}

	if status, body := h.refresh(refresh); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("reused refresh token: status = %d, body %v", status, body)
	}
	if h.authorized(newAccess) {
		t.Error("session should be revoked after reuse")
	}
	if status, _ := h.refresh(newRefresh); status != http.StatusBadRequest {
		t.Error("current refresh token should die with the session")
	}
}

func TestSessionExpiry(t *testing.T) {
	h := newHarness(t)
	access, refresh := h.signIn()

	h.now = h.now.Add(accessTokenTTL)
	if h.authorized(access) {
		t.Error("access token should expire")
	}

	h.now = h.now.Add(sessionIdleTimeout)
	if status, _ := h.refresh(refresh); status != http.StatusBadRequest {
		t.Error("idle session should not refresh")
	}

	h = newHarness(t)
	_, refresh = h.signIn()
	for elapsed := time.Duration(0); elapsed < sessionMaxAge; elapsed += 20 * 24 * time.Hour {
		h.now = h.now.Add(20 * 24 * time.Hour)
		status, body := h.refresh(refresh)
		if h.now.Sub(time.Unix(1_800_000_000, 0)) >= sessionMaxAge {
			if status != http.StatusBadRequest {
				t.Error("session past its maximum age should not refresh")
			}
			break
		}
		if status != http.StatusOK {
			t.Fatalf("refresh within limits failed: %v", body)
		}
		refresh = body["refresh_token"].(string)
	}
}

func TestMiddlewareRejectsMissingToken(t *testing.T) {
	h := newHarness(t)
	for _, header := range []string{"", "Bearer", "Basic abc", "Bearer a b", "Bearer unknown"} {
		handler := h.auth.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Errorf("handler reached with %q", header)
		}))
		req := httptest.NewRequest(http.MethodGet, "/api", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%q: status = %d", header, rec.Code)
		}
	}
}

func TestClientNameTruncatesOnRuneBoundary(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/token", nil)
	req.Header.Set("User-Agent", strings.Repeat("a", maxClientNameLength-1)+"🙂extra")
	got := clientName(req)
	if len(got) != maxClientNameLength-1 || got != strings.Repeat("a", maxClientNameLength-1) {
		t.Errorf("clientName = %q (len %d)", got, len(got))
	}
}
