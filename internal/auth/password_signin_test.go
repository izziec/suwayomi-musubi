package auth

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/izziec/suwayomi-musubi/internal/config"
	"github.com/izziec/suwayomi-musubi/internal/store"
)

const testPassword = "correct horse battery staple"

var flowFieldRe = regexp.MustCompile(`name="flow" value="([^"]+)"`)

// passwordConfig is a password-mode config whose issuer is unreachable on
// purpose: password mode must never contact a provider.
func passwordConfig(username, password string, proxyUI bool) *config.Config {
	return &config.Config{
		Server:   config.Server{PublicURL: "https://connector.test"},
		Suwayomi: config.Suwayomi{URL: "http://suwayomi.test:4567", ProxyUI: proxyUI},
		Auth: config.Auth{
			Mode:         config.ModePassword,
			UserID:       testUserID,
			RedirectURIs: []string{testRedirect},
			Username:     username,
			PasswordHash: HashPassword(password),
			OIDC:         config.OIDC{Issuer: "http://127.0.0.1:1"},
		},
	}
}

// newPasswordSignIn builds an authenticator that signs in from the config alone.
func newPasswordSignIn(t *testing.T, username, password string, proxyUI bool) *signIn {
	t.Helper()

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	a, err := New(context.Background(), passwordConfig(username, password, proxyUI), st)
	if err != nil {
		t.Fatal(err)
	}
	return &signIn{t: t, auth: a}
}

// startFlow runs the app's authorize request and returns the login page's flow ID.
func (s *signIn) startFlow(challenge string) (rec *httptest.ResponseRecorder, flowID string) {
	s.t.Helper()

	rec = s.get("/authorize?" + appAuthorizeQuery(challenge).Encode())
	if rec.Code != http.StatusOK {
		s.t.Fatalf("GET /authorize: status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		s.t.Errorf("Content-Type = %q, want HTML", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		s.t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	m := flowFieldRe.FindStringSubmatch(rec.Body.String())
	if len(m) != 2 {
		s.t.Fatalf("login page carries no flow field: %q", rec.Body.String())
	}
	return rec, m[1]
}

func (s *signIn) postAuthorize(form url.Values) *httptest.ResponseRecorder {
	s.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	s.auth.Router().ServeHTTP(rec, req)
	return rec
}

func (s *signIn) postToken(form url.Values) map[string]any {
	s.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	s.auth.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		s.t.Fatalf("POST /token: status = %d, body %q", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		s.t.Fatalf("token response is not JSON: %q", rec.Body.String())
	}
	return body
}

// TestPasswordSignInEndToEnd is the whole username/password sign-in as the Musubi
// app sees it: authorize, login page, credentials, code, token exchange.
func TestPasswordSignInEndToEnd(t *testing.T) {
	s := newPasswordSignIn(t, "admin", testPassword, false)

	verifier := randomToken()
	rec, flowID := s.startFlow(challengeFor(verifier))
	if strings.Contains(rec.Body.String(), "Invalid username or password") {
		t.Error("fresh login page shows the invalid-credentials banner")
	}

	// Wrong password: 401 with the banner, and the flow survives so the page can
	// simply be retried.
	rec = s.postAuthorize(url.Values{"flow": {flowID}, "username": {"admin"}, "password": {"wrong"}})
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Invalid username or password") {
		t.Fatalf("wrong password: status = %d, body = %q", rec.Code, rec.Body.String())
	}

	// The username is matched case-insensitively.
	rec = s.postAuthorize(url.Values{"flow": {flowID}, "username": {"ADMIN"}, "password": {testPassword}})
	if rec.Code != http.StatusFound {
		t.Fatalf("right password: status = %d, want 302", rec.Code)
	}
	location, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := location.Query().Get("code")
	if location.Scheme != "musubi" || code == "" || location.Query().Get("state") != "app-state" {
		t.Fatalf("unexpected redirect: %s", location)
	}

	// Success consumes the flow; resubmitting the same one is refused.
	rec = s.postAuthorize(url.Values{"flow": {flowID}, "username": {"admin"}, "password": {testPassword}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("reused flow: status = %d, want 400", rec.Code)
	}

	body := s.postToken(url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {testClientID},
		"code":          {code},
		"redirect_uri":  {testRedirect},
		"code_verifier": {verifier},
	})
	if body["user_id"] != testUserID || body["token_type"] != "Bearer" {
		t.Errorf("token response = %v", body)
	}
	access, _ := body["access_token"].(string)
	if access == "" || body["refresh_token"] == "" {
		t.Fatalf("token response carries no tokens: %v", body)
	}

	handler := s.auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	req := httptest.NewRequest(http.MethodGet, "/musubi.v1.LibraryService/RefreshLibrary", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Errorf("access token from password sign-in: status = %d, want 200", rec2.Code)
	}
}

func TestPasswordSignInRefusals(t *testing.T) {
	s := newPasswordSignIn(t, "admin", testPassword, false)
	_, flowID := s.startFlow(challengeFor(randomToken()))

	// An unknown username still gets the same 401 answer, not a different one.
	rec := s.postAuthorize(url.Values{"flow": {flowID}, "username": {"root"}, "password": {testPassword}})
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Invalid username or password") {
		t.Fatalf("unknown username: status = %d, body = %q", rec.Code, rec.Body.String())
	}

	// A flow that was never issued cannot be posted to.
	rec = s.postAuthorize(url.Values{"flow": {"made-up"}, "username": {"admin"}, "password": {testPassword}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown flow: status = %d, want 400", rec.Code)
	}

	// The form must come from the connector's own origin.
	req := httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader("flow=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	s.auth.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST: status = %d, want 403", rec.Code)
	}

	// The app's client_id and redirect URI are checked before any page is shown.
	rec = s.get("/authorize?client_id=nobody&redirect_uri=" + url.QueryEscape(testRedirect))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown client: status = %d, want 400", rec.Code)
	}
	rec = s.get("/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {testClientID},
		"redirect_uri":          {"https://elsewhere.test/callback"},
		"state":                 {"app-state"},
		"code_challenge":        {challengeFor(randomToken())},
		"code_challenge_method": {"S256"},
	}.Encode())
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unlisted redirect_uri: status = %d, want 400", rec.Code)
	}
}

// TestPasswordModeRejectsMalformedHash keeps a typo in auth.password_hash from
// starting a server nobody can sign in to.
func TestPasswordModeRejectsMalformedHash(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := &config.Config{
		Auth: config.Auth{
			Mode:         config.ModePassword,
			UserID:       testUserID,
			RedirectURIs: []string{testRedirect},
			Username:     "admin",
			PasswordHash: "not-a-hash",
		},
	}
	if _, err := New(context.Background(), cfg, st); err == nil {
		t.Fatal("malformed auth.password_hash started up")
	}
}

// TestPasswordChangeSignsOutExistingDevices is what editing auth.password_hash
// in config.yaml and restarting does: every device signed in before has to start
// over.
func TestPasswordChangeSignsOutExistingDevices(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	if _, err := New(context.Background(), passwordConfig("admin", "old-password", false), st); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	err = st.CreateSession(context.Background(), store.NewSession{
		ID:              "device-1",
		ClientName:      "Musubi",
		RefreshHash:     hashToken("refresh-token"),
		AccessHash:      hashToken("access-token"),
		AccessExpiresAt: now.Add(time.Hour),
		ExpiresAt:       now.Add(90 * 24 * time.Hour),
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st.Authenticate(context.Background(), hashToken("access-token"), now); err != nil {
		t.Fatalf("session before the password change: %v", err)
	}

	if _, err := New(context.Background(), passwordConfig("admin", "new-password", false), st); err != nil {
		t.Fatal(err)
	}

	if _, err := st.Authenticate(context.Background(), hashToken("access-token"), now); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("session after the password change: %v, want ErrNotFound", err)
	}
}

// TestOIDCModeHasNoPasswordRoutes keeps the sign-in form unreachable for a
// connector that delegates sign-in to a provider.
func TestOIDCModeHasNoPasswordRoutes(t *testing.T) {
	s := newSignIn(t)

	rec := s.get("/authorize?" + appAuthorizeQuery(challengeFor(randomToken())).Encode())
	if rec.Code != http.StatusFound {
		t.Fatalf("oidc GET /authorize: status = %d, want 302 to the provider", rec.Code)
	}
	if flowFieldRe.MatchString(rec.Body.String()) {
		t.Error("oidc authorize served the password login page")
	}

	rec = s.postAuthorize(url.Values{"flow": {"x"}, "username": {"admin"}, "password": {testPassword}})
	if rec.Code != http.StatusMethodNotAllowed && rec.Code != http.StatusNotFound {
		t.Errorf("oidc POST /authorize: status = %d, want 404/405", rec.Code)
	}
}
