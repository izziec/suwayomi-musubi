package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/izziec/suwayomi-musubi/internal/config"
	"github.com/izziec/suwayomi-musubi/internal/store"
)

const (
	upstreamClientID = "connector"
	upstreamSecret   = "secret"
	goodCode         = "good-code"
)

// fakeProvider is a minimal OpenID Connect provider.
type fakeProvider struct {
	t      *testing.T
	server *httptest.Server
	signer jose.Signer
	key    *rsa.PrivateKey

	// What the next token response contains.
	nonce       string
	groups      []string
	tokenStatus int
	audience    string
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"),
	)
	if err != nil {
		t.Fatal(err)
	}

	p := &fakeProvider{t: t, signer: signer, key: key, tokenStatus: http.StatusOK, audience: upstreamClientID}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /jwks", p.jwks)
	mux.HandleFunc("POST /token", p.token)
	p.server = httptest.NewServer(mux)
	t.Cleanup(p.server.Close)
	return p
}

func (p *fakeProvider) discovery(w http.ResponseWriter, r *http.Request) {
	json.MarshalWrite(w, map[string]any{
		"issuer":                                p.server.URL,
		"authorization_endpoint":                p.server.URL + "/authorize",
		"token_endpoint":                        p.server.URL + "/token",
		"jwks_uri":                              p.server.URL + "/jwks",
		"id_token_signing_alg_values_supported": []string{"RS256"},
	})
}

func (p *fakeProvider) jwks(w http.ResponseWriter, r *http.Request) {
	json.MarshalWrite(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
		{Key: &p.key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"},
	}})
}

func (p *fakeProvider) token(w http.ResponseWriter, r *http.Request) {
	if p.tokenStatus != http.StatusOK {
		w.WriteHeader(p.tokenStatus)
		return
	}
	r.ParseForm()
	user, pass, _ := r.BasicAuth()
	if r.Form.Get("code") != goodCode || r.Form.Get("code_verifier") == "" || user != upstreamClientID || pass != upstreamSecret {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid_grant"}`))
		return
	}

	now := time.Now()
	idToken, err := jwt.Signed(p.signer).Claims(jwt.Claims{
		Issuer:   p.server.URL,
		Subject:  "sub-1",
		Audience: jwt.Audience{p.audience},
		IssuedAt: jwt.NewNumericDate(now),
		Expiry:   jwt.NewNumericDate(now.Add(time.Hour)),
	}).Claims(map[string]any{"nonce": p.nonce, "groups": p.groups}).Serialize()
	if err != nil {
		p.t.Fatal(err)
	}

	w.Header().Set("Content-Type", "application/json")
	json.MarshalWrite(w, map[string]any{
		"access_token": "upstream-access",
		"token_type":   "Bearer",
		"expires_in":   3600,
		"id_token":     idToken,
	})
}

type signIn struct {
	t        *testing.T
	auth     *Authenticator
	provider *fakeProvider
}

func newSignIn(t *testing.T, allowedGroups ...string) *signIn {
	t.Helper()
	provider := newFakeProvider(t)

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := &config.Config{
		Server: config.Server{PublicURL: "https://connector.test"},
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

func (s *signIn) get(path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.auth.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func appAuthorizeQuery(challenge string) url.Values {
	return url.Values{
		"response_type":         {"code"},
		"client_id":             {testClientID},
		"redirect_uri":          {testRedirect},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"app-state"},
		"scope":                 {""},
	}
}

// authorize runs the app's authorize request and returns the provider-bound
// redirect's query.
func (s *signIn) authorize(challenge string) url.Values {
	s.t.Helper()
	rec := s.get("/authorize?" + appAuthorizeQuery(challenge).Encode())
	location, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusFound || location.Host != s.provider.server.Listener.Addr().String() {
		s.t.Fatalf("authorize: status = %d, location %v", rec.Code, location)
	}
	return location.Query()
}

// callback delivers the provider's redirect and returns the app-bound
// redirect's query.
func (s *signIn) callback(query url.Values) url.Values {
	s.t.Helper()
	rec := s.get("/callback?" + query.Encode())
	location, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusFound || location.Scheme != "musubi" {
		s.t.Fatalf("callback: status = %d, location %v", rec.Code, location)
	}
	if got := location.Query().Get("state"); got != "app-state" {
		s.t.Errorf("app state = %q, want it returned unchanged", got)
	}
	return location.Query()
}

func TestSignIn(t *testing.T) {
	s := newSignIn(t)
	verifier := randomToken()

	upstream := s.authorize(challengeFor(verifier))
	if upstream.Get("client_id") != upstreamClientID || upstream.Get("redirect_uri") != "https://connector.test/auth/callback" {
		t.Errorf("provider request: %v", upstream)
	}
	if upstream.Get("code_challenge_method") != "S256" || upstream.Get("nonce") == "" {
		t.Errorf("provider request lacks PKCE or nonce: %v", upstream)
	}
	if upstream.Get("state") == "app-state" || upstream.Get("code_challenge") == challengeFor(verifier) {
		t.Error("the app's state and challenge must not be forwarded to the provider")
	}
	if upstream.Get("scope") != "openid" {
		t.Errorf("scope = %q, want openid", upstream.Get("scope"))
	}

	s.provider.nonce = upstream.Get("nonce")
	back := s.callback(url.Values{"state": {upstream.Get("state")}, "code": {goodCode}})
	if back.Get("error") != "" || back.Get("code") == "" {
		t.Fatalf("callback result: %v", back)
	}

	h := &harness{t: t, auth: s.auth, now: time.Now()}
	status, body := h.exchange(back.Get("code"), verifier)
	if status != http.StatusOK || !h.authorized(body["access_token"].(string)) {
		t.Fatalf("exchange: status = %d, body %v", status, body)
	}

	// Each provider round trip is single use.
	rec := s.get("/callback?" + url.Values{"state": {upstream.Get("state")}, "code": {goodCode}}.Encode())
	if rec.Code != http.StatusBadRequest {
		t.Errorf("replayed callback: status = %d, want 400", rec.Code)
	}
}

func TestSignInRefusals(t *testing.T) {
	cases := []struct {
		name   string
		groups []string
		setup  func(*fakeProvider, url.Values) url.Values
		want   string
	}{
		{
			name: "provider error",
			setup: func(p *fakeProvider, up url.Values) url.Values {
				return url.Values{"state": {up.Get("state")}, "error": {"access_denied"}}
			},
			want: "access_denied",
		},
		{
			name: "missing code",
			setup: func(p *fakeProvider, up url.Values) url.Values {
				return url.Values{"state": {up.Get("state")}}
			},
			want: "access_denied",
		},
		{
			name: "wrong nonce",
			setup: func(p *fakeProvider, up url.Values) url.Values {
				p.nonce = "other"
				return url.Values{"state": {up.Get("state")}, "code": {goodCode}}
			},
			want: "access_denied",
		},
		{
			name: "token for another client",
			setup: func(p *fakeProvider, up url.Values) url.Values {
				p.nonce, p.audience = up.Get("nonce"), "someone-else"
				return url.Values{"state": {up.Get("state")}, "code": {goodCode}}
			},
			want: "access_denied",
		},
		{
			name: "code refused by provider",
			setup: func(p *fakeProvider, up url.Values) url.Values {
				return url.Values{"state": {up.Get("state")}, "code": {"bad-code"}}
			},
			want: "access_denied",
		},
		{
			name: "provider failing",
			setup: func(p *fakeProvider, up url.Values) url.Values {
				p.tokenStatus = http.StatusBadGateway
				return url.Values{"state": {up.Get("state")}, "code": {goodCode}}
			},
			want: "temporarily_unavailable",
		},
		{
			name:   "not in an allowed group",
			groups: []string{"musubi"},
			setup: func(p *fakeProvider, up url.Values) url.Values {
				p.nonce, p.groups = up.Get("nonce"), []string{"other"}
				return url.Values{"state": {up.Get("state")}, "code": {goodCode}}
			},
			want: "access_denied",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSignIn(t, tc.groups...)
			upstream := s.authorize(challengeFor(randomToken()))
			back := s.callback(tc.setup(s.provider, upstream))
			if back.Get("error") != tc.want || back.Get("code") != "" {
				t.Errorf("got %v, want error %q and no code", back, tc.want)
			}
		})
	}
}

func TestSignInInAllowedGroup(t *testing.T) {
	s := newSignIn(t, "musubi")
	upstream := s.authorize(challengeFor(randomToken()))
	if upstream.Get("scope") != "openid groups" {
		t.Errorf("scope = %q, want groups requested", upstream.Get("scope"))
	}
	s.provider.nonce, s.provider.groups = upstream.Get("nonce"), []string{"other", "musubi"}
	if back := s.callback(url.Values{"state": {upstream.Get("state")}, "code": {goodCode}}); back.Get("code") == "" {
		t.Errorf("member of an allowed group refused: %v", back)
	}
}

func TestAuthorizeValidation(t *testing.T) {
	s := newSignIn(t)
	challenge := challengeFor(randomToken())
	with := func(key, value string) url.Values {
		q := appAuthorizeQuery(challenge)
		q.Set(key, value)
		return q
	}

	for _, q := range []url.Values{with("client_id", "other"), with("redirect_uri", "evil://x")} {
		if rec := s.get("/authorize?" + q.Encode()); rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
			t.Errorf("%v: status = %d, should fail without redirecting", q, rec.Code)
		}
	}

	repeated := appAuthorizeQuery(challenge)
	repeated.Add("redirect_uri", "evil://x")
	if rec := s.get("/authorize?" + repeated.Encode()); rec.Code != http.StatusBadRequest {
		t.Errorf("repeated redirect_uri: status = %d, want 400", rec.Code)
	}

	for _, q := range []url.Values{
		with("code_challenge_method", "plain"),
		with("code_challenge", "short"),
		with("state", ""),
		with("response_type", "token"),
	} {
		rec := s.get("/authorize?" + q.Encode())
		location, _ := url.Parse(rec.Header().Get("Location"))
		if rec.Code != http.StatusFound || location.Scheme != "musubi" || location.Query().Get("error") == "" {
			t.Errorf("%v: status = %d, location %v, want an error redirect to the app", q, rec.Code, location)
		}
	}
}

func TestCallbackRejectsUnknownState(t *testing.T) {
	s := newSignIn(t)
	rec := s.get("/callback?state=unknown&code=x")
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Errorf("status = %d, location %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = s.get("/callback?state=a&state=b&code=x")
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Errorf("repeated state: status = %d, location %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestMetadata(t *testing.T) {
	s := newSignIn(t)
	rec := httptest.NewRecorder()
	s.auth.HandleMetadata(rec, httptest.NewRequest(http.MethodGet, MetadataPath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	want := `{"issuer":"https://connector.test","authorization_endpoint":"https://connector.test/auth/authorize","token_endpoint":"https://connector.test/auth/token","response_types_supported":["code"],"grant_types_supported":["authorization_code","refresh_token"],"code_challenge_methods_supported":["S256"],"token_endpoint_auth_methods_supported":["none"]}`
	if got := rec.Body.String(); got != want {
		t.Errorf("metadata = %s, want %s", got, want)
	}
}
