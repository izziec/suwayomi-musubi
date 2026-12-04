package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/izziec/suwayomi-musubi/internal/config"
	"github.com/izziec/suwayomi-musubi/internal/store"
)

func newBrowserSignIn(t *testing.T, proxyUI bool, allowedGroups ...string) *signIn {
	t.Helper()
	provider := newFakeProvider(t)

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := &config.Config{
		Server:   config.Server{PublicURL: "https://connector.test"},
		Suwayomi: config.Suwayomi{ProxyUI: proxyUI},
		Auth: config.Auth{
			UserID:       testUserID,
			RedirectURIs: []string{testRedirect},
			OIDC: config.OIDC{
				Issuer:        provider.server.URL,
				ClientID:      upstreamClientID,
				ClientSecret:  upstreamSecret,
				AllowedGroups: allowedGroups,
			},
		},
	}
	a, err := New(context.Background(), cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	return &signIn{t: t, auth: a, provider: provider}
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func (s *signIn) completeBrowserLogin(next string) (*http.Response, *http.Cookie) {
	s.t.Helper()
	path := "/login"
	if next != "" {
		path += "?next=" + url.QueryEscape(next)
	}
	loginRec := s.get(path)
	if loginRec.Code != http.StatusFound {
		s.t.Fatalf("login status = %d, want 302", loginRec.Code)
	}
	loc, err := url.Parse(loginRec.Header().Get("Location"))
	if err != nil {
		s.t.Fatal(err)
	}
	stateCookie := findCookie(loginRec.Result().Cookies(), loginStateCookieName)
	if stateCookie == nil || !stateCookie.HttpOnly || !stateCookie.Secure {
		s.t.Fatalf("login state cookie = %v", stateCookie)
	}

	upstream := loc.Query()
	s.provider.nonce = upstream.Get("nonce")

	cbReq := httptest.NewRequest(http.MethodGet, "/callback?"+url.Values{
		"state": {upstream.Get("state")},
		"code":  {goodCode},
	}.Encode(), nil)
	cbReq.AddCookie(stateCookie)
	cbRec := httptest.NewRecorder()
	s.auth.Router().ServeHTTP(cbRec, cbReq)
	res := cbRec.Result()
	return res, findCookie(res.Cookies(), sessionCookieName)
}

func TestBrowserRoutesDisabledByDefault(t *testing.T) {
	s := newBrowserSignIn(t, false)
	if rec := s.get("/login"); rec.Code != http.StatusNotFound {
		t.Errorf("GET /login when ProxyUI=false: status = %d, want 404", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	rec := httptest.NewRecorder()
	s.auth.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("POST /logout when ProxyUI=false: status = %d, want 404", rec.Code)
	}
}

func TestBrowserSignInAndLogout(t *testing.T) {
	s := newBrowserSignIn(t, true, "admin")
	s.provider.groups = []string{"admin"}

	res, sessionCookie := s.completeBrowserLogin("/extensions?tab=installed")
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/extensions?tab=installed" {
		t.Fatalf("callback: status = %d, location = %q", res.StatusCode, res.Header.Get("Location"))
	}
	if sessionCookie == nil || sessionCookie.Value == "" || !sessionCookie.HttpOnly || !sessionCookie.Secure || sessionCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected session cookie: %+v", sessionCookie)
	}
	if cleared := findCookie(res.Cookies(), loginStateCookieName); cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("login state cookie was not cleared: %+v", cleared)
	}

	protected := s.auth.BrowserMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Valid session cookie succeeds.
	req := httptest.NewRequest(http.MethodGet, "/library", nil)
	req.AddCookie(sessionCookie)
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated GET: status = %d, want 200", rec.Code)
	}

	// Logout rejects cross-site POST.
	crossLogout := httptest.NewRequest(http.MethodPost, "/logout", nil)
	crossLogout.Header.Set("Sec-Fetch-Site", "cross-site")
	crossLogout.AddCookie(sessionCookie)
	crossRec := httptest.NewRecorder()
	s.auth.Router().ServeHTTP(crossRec, crossLogout)
	if crossRec.Code != http.StatusForbidden {
		t.Fatalf("cross-site logout: status = %d, want 403", crossRec.Code)
	}

	// Same-origin logout clears the cookie and invalidates the session.
	logoutReq := httptest.NewRequest(http.MethodPost, "/logout", nil)
	logoutReq.Header.Set("Sec-Fetch-Site", "same-origin")
	logoutReq.AddCookie(sessionCookie)
	logoutRec := httptest.NewRecorder()
	s.auth.Router().ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout: status = %d, want 200", logoutRec.Code)
	}
	if cleared := findCookie(logoutRec.Result().Cookies(), sessionCookieName); cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("session cookie not cleared on logout: %+v", cleared)
	}

	// Session no longer works after logout.
	afterReq := httptest.NewRequest(http.MethodGet, "/api/graphql", nil)
	afterReq.AddCookie(sessionCookie)
	afterRec := httptest.NewRecorder()
	protected.ServeHTTP(afterRec, afterReq)
	if afterRec.Code != http.StatusUnauthorized {
		t.Fatalf("after logout: status = %d, want 401", afterRec.Code)
	}
}

func TestBrowserSignInLoginCSRFAndGroupRejection(t *testing.T) {
	t.Run("missing login state cookie rejected", func(t *testing.T) {
		s := newBrowserSignIn(t, true)
		loginRec := s.get("/login")
		loc, _ := url.Parse(loginRec.Header().Get("Location"))
		upstream := loc.Query()
		s.provider.nonce = upstream.Get("nonce")

		// Omit the login state cookie (simulates Login CSRF).
		cbRec := s.get("/callback?" + url.Values{"state": {upstream.Get("state")}, "code": {goodCode}}.Encode())
		if cbRec.Code != http.StatusBadRequest {
			t.Fatalf("missing state cookie: status = %d, want 400", cbRec.Code)
		}
		if findCookie(cbRec.Result().Cookies(), sessionCookieName) != nil {
			t.Fatal("session cookie must not be issued on CSRF mismatch")
		}
	})

	t.Run("disallowed group rejected with 403", func(t *testing.T) {
		s := newBrowserSignIn(t, true, "admin")
		s.provider.groups = []string{"viewer"}

		res, sessionCookie := s.completeBrowserLogin("/")
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("disallowed group: status = %d, want 403", res.StatusCode)
		}
		if sessionCookie != nil {
			t.Fatal("session cookie must not be issued to disallowed group")
		}
	})
}

func TestBrowserMiddlewareAuthAndProtection(t *testing.T) {
	s := newBrowserSignIn(t, true)
	now := time.Unix(1_800_000_000, 0)
	s.auth.now = func() time.Time { return now }

	_, cookie := s.completeBrowserLogin("/")
	protected := s.auth.BrowserMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Unauthenticated browser navigation redirects to /auth/login?next=...
	navReq := httptest.NewRequest(http.MethodGet, "/manga/42?tab=chapters", nil)
	navReq.Header.Set("Sec-Fetch-Mode", "navigate")
	navRec := httptest.NewRecorder()
	protected.ServeHTTP(navRec, navReq)
	if navRec.Code != http.StatusFound || navRec.Header().Get("Location") != "/auth/login?next=%2Fmanga%2F42%3Ftab%3Dchapters" {
		t.Fatalf("unauthenticated nav: status = %d, location = %q", navRec.Code, navRec.Header().Get("Location"))
	}

	// Unauthenticated root navigation redirects to /auth/login without redundant ?next.
	rootReq := httptest.NewRequest(http.MethodGet, "/", nil)
	rootReq.Header.Set("Accept", "text/html")
	rootRec := httptest.NewRecorder()
	protected.ServeHTTP(rootRec, rootReq)
	if rootRec.Code != http.StatusFound || rootRec.Header().Get("Location") != "/auth/login" {
		t.Fatalf("unauthenticated root: status = %d, location = %q", rootRec.Code, rootRec.Header().Get("Location"))
	}

	// Unauthenticated API/fetch/WS requests get 401, never an HTML redirect.
	for _, tc := range []struct {
		name   string
		method string
		path   string
		header map[string]string
	}{
		{"graphql post", http.MethodPost, "/api/graphql", map[string]string{"Sec-Fetch-Site": "same-origin"}},
		{"api get", http.MethodGet, "/api/v1/manga/1/thumbnail", map[string]string{"Accept": "text/html"}},
		{"asset get", http.MethodGet, "/assets/app.js", map[string]string{"Sec-Fetch-Mode": "no-cors"}},
		{"ws upgrade", http.MethodGet, "/api/graphql", map[string]string{"Upgrade": "websocket", "Origin": "https://connector.test"}},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		for k, v := range tc.header {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		protected.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", tc.name, rec.Code)
		}
	}

	// Cross-site POST rejected even with valid cookie.
	crossPost := httptest.NewRequest(http.MethodPost, "/api/graphql", nil)
	crossPost.Header.Set("Sec-Fetch-Site", "cross-site")
	crossPost.AddCookie(cookie)
	crossRec := httptest.NewRecorder()
	protected.ServeHTTP(crossRec, crossPost)
	if crossRec.Code != http.StatusForbidden {
		t.Errorf("cross-site POST: status = %d, want 403", crossRec.Code)
	}

	// Cross-origin WebSocket upgrade rejected even with valid cookie.
	badWS := httptest.NewRequest(http.MethodGet, "/api/graphql", nil)
	badWS.Header.Set("Upgrade", "websocket")
	badWS.Header.Set("Origin", "https://evil.example")
	badWS.AddCookie(cookie)
	badWSRec := httptest.NewRecorder()
	protected.ServeHTTP(badWSRec, badWS)
	if badWSRec.Code != http.StatusForbidden {
		t.Errorf("cross-origin WS: status = %d, want 403", badWSRec.Code)
	}

	// Same-origin WebSocket upgrade succeeds with valid cookie.
	goodWS := httptest.NewRequest(http.MethodGet, "/api/graphql", nil)
	goodWS.Header.Set("Upgrade", "websocket")
	goodWS.Header.Set("Origin", "https://connector.test")
	goodWS.Header.Set("Sec-Fetch-Site", "same-origin")
	goodWS.AddCookie(cookie)
	goodWSRec := httptest.NewRecorder()
	protected.ServeHTTP(goodWSRec, goodWS)
	if goodWSRec.Code != http.StatusOK {
		t.Errorf("same-origin WS: status = %d, want 200", goodWSRec.Code)
	}

	// Sliding renewal after 25 hours extends session and re-emits cookie.
	now = now.Add(25 * time.Hour)
	renewReq := httptest.NewRequest(http.MethodGet, "/library", nil)
	renewReq.AddCookie(cookie)
	renewRec := httptest.NewRecorder()
	protected.ServeHTTP(renewRec, renewReq)
	if renewRec.Code != http.StatusOK {
		t.Fatalf("renew GET: status = %d, want 200", renewRec.Code)
	}
	if findCookie(renewRec.Result().Cookies(), sessionCookieName) == nil {
		t.Fatal("expected renewed session cookie after 25 hours")
	}

	// Session expires after browserSessionTTL without further use.
	now = now.Add(browserSessionTTL)
	expReq := httptest.NewRequest(http.MethodGet, "/api/graphql", nil)
	expReq.AddCookie(cookie)
	expRec := httptest.NewRecorder()
	protected.ServeHTTP(expRec, expReq)
	if expRec.Code != http.StatusUnauthorized {
		t.Errorf("expired session: status = %d, want 401", expRec.Code)
	}
}

func TestSafeReturnPath(t *testing.T) {
	cases := map[string]string{
		"":                        "/",
		"/":                       "/",
		"/library":                "/library",
		"/manga/1?tab=chapters":   "/manga/1?tab=chapters",
		"//evil.com":              "/",
		"https://evil.com/path":   "/",
		"/\\evil.com":             "/",
		"/auth/login":             "/",
		"/auth":                   "/",
		"relative/path":           "/",
		"/ok\r\nSet-Cookie: x=1":  "/",
	}
	for input, want := range cases {
		if got := safeReturnPath(input); got != want {
			t.Errorf("safeReturnPath(%q) = %q, want %q", input, got, want)
		}
	}
}
