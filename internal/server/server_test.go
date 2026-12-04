package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/izziec/suwayomi-musubi/internal/api"
	"github.com/izziec/suwayomi-musubi/internal/auth"
	"github.com/izziec/suwayomi-musubi/internal/config"
	"github.com/izziec/suwayomi-musubi/internal/downloads"
	"github.com/izziec/suwayomi-musubi/internal/store"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
)

type testEnv struct {
	srv            *Server
	bearerToken    string
	browserCookie  *http.Cookie
	downloadToken  string
	suwayomiServer *httptest.Server
}

type noopDownloadUpstream struct{}

func (noopDownloadUpstream) FetchPages(context.Context, int) ([]string, error) { return nil, nil }
func (noopDownloadUpstream) FetchImage(context.Context, string) ([]byte, error) {
	return nil, nil
}

func newTestEnv(t *testing.T, proxyUI bool) *testEnv {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	oidcMux := http.NewServeMux()
	var oidcSrv *httptest.Server
	oidcMux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.MarshalWrite(w, map[string]any{
			"issuer":                                oidcSrv.URL,
			"authorization_endpoint":                oidcSrv.URL + "/authorize",
			"token_endpoint":                        oidcSrv.URL + "/token",
			"jwks_uri":                              oidcSrv.URL + "/jwks",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	oidcMux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		json.MarshalWrite(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"},
		}})
	})
	oidcSrv = httptest.NewServer(oidcMux)
	t.Cleanup(oidcSrv.Close)

	suwayomiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("suwayomi:" + r.URL.Path))
	}))
	t.Cleanup(suwayomiSrv.Close)

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	now := time.Now()
	bearer := "test-bearer-token"
	bearerHash := sha256.Sum256([]byte(bearer))
	refreshHash := sha256.Sum256([]byte("test-refresh-token"))
	if err := st.CreateSession(context.Background(), store.NewSession{
		ID:              "sess-1",
		ClientName:      "test",
		RefreshHash:     refreshHash[:],
		AccessHash:      bearerHash[:],
		AccessExpiresAt: now.Add(time.Hour),
		ExpiresAt:       now.Add(24 * time.Hour),
	}, now); err != nil {
		t.Fatal(err)
	}

	cookieToken := "test-browser-cookie"
	cookieHash := sha256.Sum256([]byte(cookieToken))
	if err := st.CreateBrowserSession(context.Background(), cookieHash[:], now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	dl, err := downloads.NewManager(filepath.Join(t.TempDir(), "downloads"), st, noopDownloadUpstream{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dl.Close)

	cfg := &config.Config{
		Server: config.Server{
			Host:      "127.0.0.1",
			Port:      8080,
			PublicURL: "https://connector.test",
		},
		Suwayomi: config.Suwayomi{
			URL:     suwayomiSrv.URL,
			ProxyUI: proxyUI,
		},
		Auth: config.Auth{
			UserID:       "user-1",
			RedirectURIs: []string{"musubi://auth/callback"},
			OIDC: config.OIDC{
				Issuer:       oidcSrv.URL,
				ClientID:     "connector",
				ClientSecret: "secret",
			},
		},
	}

	a, err := auth.New(context.Background(), cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := suwayomi.New(cfg.Suwayomi)
	if err != nil {
		t.Fatal(err)
	}

	routes := []api.Route{
		{
			Path: "/musubi.v1.TestService/",
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("connect:" + r.URL.Path))
			}),
		},
	}

	var ui http.Handler
	if proxyUI {
		ui = upstream.UIHandler()
	}

	return &testEnv{
		srv:            New(cfg, a, routes, upstream.ImageHandler(), dl, ui),
		bearerToken:    bearer,
		browserCookie:  &http.Cookie{Name: "musubi_session", Value: cookieToken},
		suwayomiServer: suwayomiSrv,
	}
}

func TestRoutingProxyUIDisabled(t *testing.T) {
	env := newTestEnv(t, false)

	// OAuth metadata is public even when proxy_ui is false.
	metaRec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(metaRec, httptest.NewRequest(http.MethodGet, auth.MetadataPath, nil))
	if metaRec.Code != http.StatusOK {
		t.Fatalf("GET %s (proxy_ui=false): status = %d, want 200", auth.MetadataPath, metaRec.Code)
	}

	// Root and GraphQL are not exposed when proxy_ui is false.
	for _, path := range []string{"/", "/library", "/api/graphql", "/auth/login"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(env.browserCookie)
		rec := httptest.NewRecorder()
		env.srv.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s (proxy_ui=false): status = %d, want 404", path, rec.Code)
		}
	}

	// /api/v1/* still requires Bearer auth and ignores browser cookies.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/manga/1/thumbnail", nil)
	req.AddCookie(env.browserCookie)
	rec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("cookie-only /api/v1 (proxy_ui=false): status = %d, want 401", rec.Code)
	}

	bearerReq := httptest.NewRequest(http.MethodGet, "/api/v1/manga/1/thumbnail", nil)
	bearerReq.Header.Set("Authorization", "Bearer "+env.bearerToken)
	bearerRec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(bearerRec, bearerReq)
	if bearerRec.Code != http.StatusOK || bearerRec.Body.String() != "suwayomi:/api/v1/manga/1/thumbnail" {
		t.Fatalf("bearer /api/v1 thumbnail: status=%d body=%q", bearerRec.Code, bearerRec.Body.String())
	}
}

func TestRoutingProxyUIEnabled(t *testing.T) {
	env := newTestEnv(t, true)

	// OAuth metadata stays public and is not intercepted by browserUI.
	metaRec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(metaRec, httptest.NewRequest(http.MethodGet, auth.MetadataPath, nil))
	if metaRec.Code != http.StatusOK {
		t.Fatalf("GET %s (proxy_ui=true): status = %d, want 200", auth.MetadataPath, metaRec.Code)
	}

	// Unauthenticated browser navigation redirects to /auth/login.
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/", "/auth/login"},
		{"/downloads", "/auth/login?next=%2Fdownloads"},
		{"/extensions", "/auth/login?next=%2Fextensions"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		rec := httptest.NewRecorder()
		env.srv.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != tc.want {
			t.Errorf("unauthenticated GET %s: status=%d location=%q, want 302 %q", tc.path, rec.Code, rec.Header().Get("Location"), tc.want)
		}
	}

	// Authenticated browser accesses root, Suwayomi's /downloads SPA page, GraphQL, and full /api/v1/*.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/"},
		{http.MethodGet, "/downloads"},
		{http.MethodPost, "/api/graphql"},
		{http.MethodGet, "/api/v1/manga/1/thumbnail"},
		{http.MethodGet, "/api/v1/backup/export/file"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.AddCookie(env.browserCookie)
		rec := httptest.NewRecorder()
		env.srv.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "suwayomi:"+tc.path {
			t.Errorf("cookie %s %s: status=%d body=%q", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// /downloads/{token} stays on the connector's download handler (404 for unknown token), not Suwayomi UI.
	dlReq := httptest.NewRequest(http.MethodGet, "/downloads/unknown-token", nil)
	dlReq.AddCookie(env.browserCookie)
	dlRec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusNotFound {
		t.Errorf("GET /downloads/unknown-token: status=%d body=%q, want 404", dlRec.Code, dlRec.Body.String())
	}

	// /auth/* stays on authenticator (404 for unknown sub-path), not Suwayomi UI.
	authReq := httptest.NewRequest(http.MethodGet, "/auth/does-not-exist", nil)
	authReq.AddCookie(env.browserCookie)
	authRec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusNotFound {
		t.Errorf("GET /auth/does-not-exist: status=%d, want 404", authRec.Code)
	}

	// Connect API routes remain Bearer-only and reject browser cookies.
	cookieConnect := httptest.NewRequest(http.MethodPost, "/musubi.v1.TestService/Ping", nil)
	cookieConnect.Header.Set("Sec-Fetch-Site", "same-origin")
	cookieConnect.AddCookie(env.browserCookie)
	cookieConnectRec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(cookieConnectRec, cookieConnect)
	if cookieConnectRec.Code != http.StatusUnauthorized {
		t.Errorf("cookie Connect RPC: status=%d, want 401", cookieConnectRec.Code)
	}

	bearerConnect := httptest.NewRequest(http.MethodPost, "/musubi.v1.TestService/Ping", nil)
	bearerConnect.Header.Set("Authorization", "Bearer "+env.bearerToken)
	bearerConnectRec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(bearerConnectRec, bearerConnect)
	if bearerConnectRec.Code != http.StatusOK || bearerConnectRec.Body.String() != "connect:/musubi.v1.TestService/Ping" {
		t.Errorf("bearer Connect RPC: status=%d body=%q", bearerConnectRec.Code, bearerConnectRec.Body.String())
	}

	// Bearer token on /api/v1/* stays restricted to ImageHandler (allowed image succeeds, REST admin endpoint 404s).
	bearerThumb := httptest.NewRequest(http.MethodGet, "/api/v1/manga/1/thumbnail", nil)
	bearerThumb.Header.Set("Authorization", "Bearer "+env.bearerToken)
	bearerThumbRec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(bearerThumbRec, bearerThumb)
	if bearerThumbRec.Code != http.StatusOK {
		t.Errorf("bearer thumbnail: status=%d, want 200", bearerThumbRec.Code)
	}

	bearerBackup := httptest.NewRequest(http.MethodGet, "/api/v1/backup/export/file", nil)
	bearerBackup.Header.Set("Authorization", "Bearer "+env.bearerToken)
	bearerBackupRec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(bearerBackupRec, bearerBackup)
	if bearerBackupRec.Code != http.StatusNotFound {
		t.Errorf("bearer /api/v1/backup/export/file: status=%d, want 404", bearerBackupRec.Code)
	}

	// A browser session cookie wins over any Authorization header: Suwayomi's WebUI
	// attaches its own bearer token to image fetches when the upstream server has
	// auth enabled, and the UI proxy re-authenticates upstream itself.
	webUIImage := httptest.NewRequest(http.MethodGet, "/api/v1/manga/1/thumbnail", nil)
	webUIImage.Header.Set("Authorization", "Bearer invalid")
	webUIImage.AddCookie(env.browserCookie)
	webUIImageRec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(webUIImageRec, webUIImage)
	if webUIImageRec.Code != http.StatusOK || webUIImageRec.Body.String() != "suwayomi:/api/v1/manga/1/thumbnail" {
		t.Errorf("cookie + stale WebUI bearer: status=%d body=%q, want 200 suwayomi:/api/v1/manga/1/thumbnail", webUIImageRec.Code, webUIImageRec.Body.String())
	}

	// Without a browser cookie a stale Bearer header is still judged on its own.
	badBearer := httptest.NewRequest(http.MethodGet, "/api/v1/manga/1/thumbnail", nil)
	badBearer.Header.Set("Authorization", "Bearer invalid")
	badBearerRec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(badBearerRec, badBearer)
	if badBearerRec.Code != http.StatusUnauthorized || badBearerRec.Header().Get("WWW-Authenticate") == "" {
		t.Errorf("invalid bearer, no cookie: status=%d www-auth=%q, want 401 with WWW-Authenticate", badBearerRec.Code, badBearerRec.Header().Get("WWW-Authenticate"))
	}

	// Cross-site POST to /api/graphql is rejected even with valid cookie.
	csrfReq := httptest.NewRequest(http.MethodPost, "/api/graphql", nil)
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfReq.AddCookie(env.browserCookie)
	csrfRec := httptest.NewRecorder()
	env.srv.router.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Errorf("cross-site POST /api/graphql: status=%d, want 403", csrfRec.Code)
	}
}
