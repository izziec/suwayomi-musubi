// Package auth makes the connector an OAuth 2 authorization server for the
// app. Sign-in is delegated to an upstream OpenID Connect provider, and the
// connector issues its own access and refresh tokens. The provider's tokens
// never leave the connector and are not kept.
package auth

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-chi/chi/v5"
	"github.com/izziec/suwayomi-musubi/internal/config"
	"github.com/izziec/suwayomi-musubi/internal/store"
	"golang.org/x/oauth2"
)

// MetadataPath is the RFC 8414 OAuth 2.0 Authorization Server Metadata path.
const MetadataPath = "/.well-known/oauth-authorization-server"

const (
	clientID = "musubi"

	accessTokenTTL     = time.Hour
	sessionIdleTimeout = 30 * 24 * time.Hour
	sessionMaxAge      = 90 * 24 * time.Hour

	browserSessionTTL      = 30 * 24 * time.Hour
	maxCookieRenewInterval = 24 * time.Hour

	flowTTL         = 10 * time.Minute
	codeTTL         = time.Minute
	maxPending      = 1000
	maxFormBytes    = 16 << 10
	providerTimeout = 15 * time.Second
)

type Authenticator struct {
	cfg           *config.Config
	store         *store.Store
	router        chi.Router
	now           func() time.Time
	secureCookies bool
	publicOrigin  string
	crossOrigin   *http.CrossOriginProtection

	httpClient *http.Client
	oauth      oauth2.Config
	verifier   *oidc.IDTokenVerifier

	flows *expiringMap[flow]
	codes *expiringMap[authCode]
}

// mode returns the configured sign-in mode. An empty mode is OIDC, matching
// config.applyDefaults for configs that were not built by config.Load.
func (a *Authenticator) mode() string {
	if a.cfg.Auth.Mode == "" {
		return config.ModeOIDC
	}
	return a.cfg.Auth.Mode
}

// New wires sign-in for the configured auth.mode. In password mode no upstream
// identity provider is contacted; in oidc mode the provider is discovered now,
// so a provider that is down fails the connector's startup.
func New(ctx context.Context, cfg *config.Config, st *store.Store) (*Authenticator, error) {
	a := newAuthenticator(cfg, st)

	if a.mode() == config.ModePassword {
		if err := validatePasswordHash(cfg.Auth.PasswordHash); err != nil {
			return nil, fmt.Errorf("invalid auth.password_hash: %w", err)
		}
		rotated, err := st.SyncPasswordHashDigest(ctx, hashToken(cfg.Auth.PasswordHash))
		if err != nil {
			return nil, fmt.Errorf("failed to check auth.password_hash: %w", err)
		}
		if rotated {
			slog.Warn("auth.password_hash changed: every existing session was signed out")
		}
		// The sign-in page posts to this same origin, and Musubi clients never carry
		// a browser session cookie, so the browser CSRF guard is the right one here.
		a.router.Method(http.MethodPost, "/authorize",
			a.crossOrigin.Handler(http.HandlerFunc(a.handleAuthorizeSubmit)))
		return a, nil
	}

	httpClient := &http.Client{Timeout: providerTimeout}

	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, httpClient), cfg.Auth.OIDC.Issuer)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to OIDC provider: %w", err)
	}

	scopes := []string{oidc.ScopeOpenID}
	if len(cfg.Auth.OIDC.AllowedGroups) > 0 {
		scopes = append(scopes, "groups")
	}

	a.httpClient = httpClient
	a.oauth = oauth2.Config{
		ClientID:     cfg.Auth.OIDC.ClientID,
		ClientSecret: cfg.Auth.OIDC.ClientSecret,
		Endpoint:     provider.Endpoint(),
		RedirectURL:  cfg.Server.PublicURL + "/auth/callback",
		Scopes:       scopes,
	}
	a.verifier = provider.VerifierContext(
		oidc.ClientContext(context.Background(), httpClient),
		&oidc.Config{ClientID: cfg.Auth.OIDC.ClientID},
	)

	a.router.Get("/callback", a.handleCallback)
	return a, nil
}

func newAuthenticator(cfg *config.Config, st *store.Store) *Authenticator {
	var (
		secureCookies bool
		publicOrigin  string
	)
	if u, err := url.Parse(cfg.Server.PublicURL); err == nil && u.Host != "" {
		secureCookies = u.Scheme == "https"
		publicOrigin = u.Scheme + "://" + u.Host
	}
	cop := http.NewCrossOriginProtection()
	if publicOrigin != "" {
		_ = cop.AddTrustedOrigin(publicOrigin)
	}

	a := &Authenticator{
		cfg:           cfg,
		store:         st,
		router:        chi.NewRouter(),
		now:           time.Now,
		secureCookies: secureCookies,
		publicOrigin:  publicOrigin,
		crossOrigin:   cop,
		flows:         newExpiringMap[flow](maxPending, flowTTL),
		codes:         newExpiringMap[authCode](maxPending, codeTTL),
	}

	a.router.Post("/token", a.handleToken)
	a.router.Get("/authorize", a.handleAuthorize)
	if cfg.Suwayomi.ProxyUI {
		// Browser sign-in is registered for both modes: the page is the same, only
		// where its credentials come from differs.
		a.router.Get("/login", a.handleBrowserLogin)
		a.router.Post("/logout", cop.Handler(http.HandlerFunc(a.handleBrowserLogout)).ServeHTTP)
	}

	return a
}

func (a *Authenticator) Router() chi.Router {
	return a.router
}

type metadataWire struct {
	Issuer                        string   `json:"issuer"`
	AuthorizationEndpoint         string   `json:"authorization_endpoint"`
	TokenEndpoint                 string   `json:"token_endpoint"`
	ResponseTypesSupported        []string `json:"response_types_supported"`
	GrantTypesSupported           []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
}

// HandleMetadata serves the RFC 8414 OAuth 2.0 Authorization Server Metadata document.
func (a *Authenticator) HandleMetadata(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.MarshalWrite(w, metadataWire{
		Issuer:                        a.cfg.Server.PublicURL,
		AuthorizationEndpoint:         a.cfg.Server.PublicURL + "/auth/authorize",
		TokenEndpoint:                 a.cfg.Server.PublicURL + "/auth/token",
		ResponseTypesSupported:        []string{"code"},
		GrantTypesSupported:           []string{"authorization_code", "refresh_token"},
		CodeChallengeMethodsSupported: []string{"S256"},
		TokenEndpointAuthMethods:      []string{"none"},
	})
}

func (a *Authenticator) inAllowedGroup(groups []string) bool {
	allowed := a.cfg.Auth.OIDC.AllowedGroups
	return len(allowed) == 0 || slices.ContainsFunc(groups, func(g string) bool { return slices.Contains(allowed, g) })
}
