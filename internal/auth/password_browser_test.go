package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestPasswordBrowserSignInAndLogout covers exposing Suwayomi's WebUI behind the
// connector's own sign-in page: cookie session, return path, and logout.
func TestPasswordBrowserSignInAndLogout(t *testing.T) {
	s := newPasswordSignIn(t, "admin", testPassword, true)

	guard := s.auth.BrowserMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("upstream ui"))
	}))

	// A navigation without a session is sent to the sign-in page, remembering
	// where the browser was headed.
	rec := s.navigate(guard, "/manga/1", "")
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/auth/login?next=%2Fmanga%2F1" {
		t.Fatalf("unauthenticated navigation: status = %d, location = %q", rec.Code, rec.Header().Get("Location"))
	}

	rec = s.get("/login?next=" + url.QueryEscape("/manga/1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /login: status = %d, want 200 with the page rather than a provider redirect", rec.Code)
	}
	m := flowFieldRe.FindStringSubmatch(rec.Body.String())
	if len(m) != 2 {
		t.Fatalf("browser login page has no flow field: %q", rec.Body.String())
	}
	flowID := m[1]

	rec = s.postAuthorize(url.Values{"flow": {flowID}, "username": {"admin"}, "password": {"nope"}})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: status = %d, want 401", rec.Code)
	}

	rec = s.postAuthorize(url.Values{"flow": {flowID}, "username": {"admin"}, "password": {testPassword}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/manga/1" {
		t.Fatalf("sign-in: status = %d, location = %q", rec.Code, rec.Header().Get("Location"))
	}
	session := findCookie(rec.Result().Cookies(), sessionCookieName)
	if session == nil || session.Value == "" || !session.HttpOnly || !session.Secure ||
		session.SameSite != http.SameSiteLaxMode {
		t.Fatalf("session cookie = %+v", session)
	}
	// A browser sign-in gets a cookie, never an authorization code.
	if strings.Contains(rec.Header().Get("Location"), "code=") {
		t.Errorf("browser sign-in redirected with %q", rec.Header().Get("Location"))
	}

	rec = s.navigate(guard, "/manga/1", session.Value)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "upstream ui") {
		t.Fatalf("authenticated navigation: status = %d, body = %q", rec.Code, rec.Body.String())
	}

	// A cross-site request that would change state is refused, and the session
	// survives it. (Safe GETs are not what CSRF protection guards.)
	crossLogout := httptest.NewRequest(http.MethodPost, "/logout", nil)
	crossLogout.Header.Set("Sec-Fetch-Site", "cross-site")
	crossLogout.AddCookie(session)
	rec = httptest.NewRecorder()
	s.auth.Router().ServeHTTP(rec, crossLogout)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site logout: status = %d, want 403", rec.Code)
	}
	if rec = s.navigate(guard, "/manga/1", session.Value); rec.Code != http.StatusOK {
		t.Fatalf("session after the refused logout: status = %d, want 200", rec.Code)
	}

	// Logout revokes the session server-side, so a kept cookie is dead.
	logout := httptest.NewRequest(http.MethodPost, "/logout", nil)
	logout.Header.Set("Sec-Fetch-Site", "same-origin")
	logout.AddCookie(session)
	rec = httptest.NewRecorder()
	s.auth.Router().ServeHTTP(rec, logout)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout: status = %d, want 200", rec.Code)
	}
	if cleared := findCookie(rec.Result().Cookies(), sessionCookieName); cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("session cookie not cleared on logout: %+v", cleared)
	}
	if rec = s.navigate(guard, "/manga/1", session.Value); rec.Code != http.StatusFound {
		t.Errorf("navigation after logout: status = %d, want 302 back to sign-in", rec.Code)
	}
}

// TestPasswordBrowserLoginStaysOnThisOrigin keeps a crafted ?next from turning
// sign-in into an open redirect.
func TestPasswordBrowserLoginStaysOnThisOrigin(t *testing.T) {
	s := newPasswordSignIn(t, "admin", testPassword, true)

	for _, next := range []string{"https://evil.test/x", "//evil.test/x", "/\\evil.test", "/auth/logout", ""} {
		rec := s.get("/login?next=" + url.QueryEscape(next))
		if rec.Code != http.StatusOK {
			t.Fatalf("next=%q: GET /login status = %d", next, rec.Code)
		}
		m := flowFieldRe.FindStringSubmatch(rec.Body.String())
		if len(m) != 2 {
			t.Fatalf("next=%q: no flow field in %q", next, rec.Body.String())
		}

		rec = s.postAuthorize(url.Values{"flow": {m[1]}, "username": {"admin"}, "password": {testPassword}})
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
			t.Errorf("next=%q: status = %d, location = %q, want 302 to /", next, rec.Code, rec.Header().Get("Location"))
		}
	}
}

// TestPasswordBrowserSignInHasNoProviderRoutes keeps an OIDC-delegating
// connector from also serving local credentials to browsers, and vice versa.
func TestPasswordBrowserSignInHasNoProviderRoutes(t *testing.T) {
	s := newPasswordSignIn(t, "admin", testPassword, true)

	if rec := s.get("/callback?state=x&code=y"); rec.Code != http.StatusNotFound {
		t.Errorf("GET /callback in password mode: status = %d, want 404", rec.Code)
	}
}

func (s *signIn) navigate(h http.Handler, path, sessionValue string) *httptest.ResponseRecorder {
	s.t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if sessionValue != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionValue})
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}
