package auth

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/izziec/suwayomi-musubi/internal/config"
	"github.com/izziec/suwayomi-musubi/internal/store"
	"golang.org/x/oauth2"
)

const (
	sessionCookieName    = "musubi_session"
	loginStateCookieName = "musubi_login_state"
)

// handleBrowserLogin starts a browser sign-in. In password mode the connector
// shows its own sign-in page, whose form posts back to /auth/authorize; in oidc
// mode it hands the browser to the provider and comes back at /auth/callback.
func (a *Authenticator) handleBrowserLogin(w http.ResponseWriter, r *http.Request) {
	if a.mode() == config.ModePassword {
		a.renderPasswordBrowserLogin(w, r)
		return
	}

	f := flow{
		browser:    true,
		returnTo:   safeReturnPath(r.URL.Query().Get("next")),
		loginState: randomToken(),
		nonce:      randomToken(),
		verifier:   oauth2.GenerateVerifier(),
	}

	flowID := randomToken()
	if !a.flows.put(flowID, f, a.now()) {
		slog.Warn("too many sign-ins in progress")
		http.Error(w, "too many sign-ins in progress", http.StatusServiceUnavailable)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     loginStateCookieName,
		Value:    f.loginState,
		Path:     "/auth/callback",
		MaxAge:   int(flowTTL / time.Second),
		HttpOnly: true,
		Secure:   a.secureCookies,
		SameSite: http.SameSiteLaxMode,
	})
	noStore(w)
	http.Redirect(w, r, a.oauth.AuthCodeURL(flowID, oidc.Nonce(f.nonce), oauth2.S256ChallengeOption(f.verifier)), http.StatusFound)
}

// renderPasswordBrowserLogin offers a browser the same sign-in page the app's
// sign-in uses. handleAuthorizeSubmit issues the session cookie instead of a
// code when the flow it finds belongs to a browser.
func (a *Authenticator) renderPasswordBrowserLogin(w http.ResponseWriter, r *http.Request) {
	f := flow{
		browser:  true,
		returnTo: safeReturnPath(r.URL.Query().Get("next")),
	}

	flowID := randomToken()
	if !a.flows.put(flowID, f, a.now()) {
		slog.Warn("too many sign-ins in progress")
		http.Error(w, "too many sign-ins in progress", http.StatusServiceUnavailable)
		return
	}

	a.renderLogin(w, http.StatusOK, flowID, false)
}

func (a *Authenticator) finishBrowserSignIn(w http.ResponseWriter, r *http.Request, f flow) {
	now := a.now()
	token := randomToken()
	expiresAt := now.Add(browserSessionTTL)

	if err := a.store.CreateBrowserSession(r.Context(), hashToken(token), expiresAt); err != nil {
		slog.Error("failed to create browser session", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	a.setBrowserSessionCookie(w, token, expiresAt)
	noStore(w)
	http.Redirect(w, r, f.returnTo, http.StatusSeeOther)
}

func (a *Authenticator) handleBrowserLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		if err := a.store.DeleteBrowserSession(r.Context(), hashToken(c.Value)); err != nil {
			slog.Error("failed to delete browser session", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   a.secureCookies,
		SameSite: http.SameSiteLaxMode,
	})
	noStore(w)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("Signed out.\n"))
}

// BrowserMiddleware protects browser-facing routes with an OIDC-backed session cookie
// and cross-origin request checks (including WebSocket upgrades).
func (a *Authenticator) BrowserMiddleware(next http.Handler) http.Handler {
	return a.crossOrigin.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrade := isUpgradeRequest(r)
		if upgrade && !a.upgradeOriginAllowed(r) {
			http.Error(w, "cross-origin upgrade rejected", http.StatusForbidden)
			return
		}

		c, err := r.Cookie(sessionCookieName)
		if err != nil || c.Value == "" {
			a.rejectBrowserUnauthenticated(w, r)
			return
		}

		hash := hashToken(c.Value)
		now := a.now()
		expiresAt, err := a.store.LookupBrowserSession(r.Context(), hash, now)
		if errors.Is(err, store.ErrNotFound) {
			a.rejectBrowserUnauthenticated(w, r)
			return
		}
		if err != nil {
			slog.Error("failed to authenticate browser session", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}

		if !upgrade {
			newExpiresAt := now.Add(browserSessionTTL)
			if newExpiresAt.Sub(expiresAt) >= maxCookieRenewInterval {
				if err := a.store.RenewBrowserSession(r.Context(), hash, newExpiresAt); err != nil {
					slog.Error("failed to renew browser session", "error", err)
				} else {
					a.setBrowserSessionCookie(w, c.Value, newExpiresAt)
				}
			}
		}

		next.ServeHTTP(w, r)
	}))
}

// HasBrowserSession reports whether r carries a browser session cookie, without
// validating it; BrowserMiddleware does that.
func (a *Authenticator) HasBrowserSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	return err == nil && c.Value != ""
}

func (a *Authenticator) rejectBrowserUnauthenticated(w http.ResponseWriter, r *http.Request) {
	if isBrowserNavigation(r) {
		noStore(w)
		target := "/auth/login"
		if next := safeReturnPath(r.URL.RequestURI()); next != "/" {
			target += "?next=" + url.QueryEscape(next)
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func (a *Authenticator) setBrowserSessionCookie(w http.ResponseWriter, token string, expiresAt time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  expiresAt,
		HttpOnly: true,
		Secure:   a.secureCookies,
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *Authenticator) clearLoginStateCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     loginStateCookieName,
		Path:     "/auth/callback",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   a.secureCookies,
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *Authenticator) upgradeOriginAllowed(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if a.publicOrigin != "" {
		return strings.EqualFold(origin, a.publicOrigin)
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
}

func isUpgradeRequest(r *http.Request) bool {
	return r.Header.Get("Upgrade") != ""
}

func isBrowserNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet || isUpgradeRequest(r) {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		return false
	}
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" {
		return mode == "navigate"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// safeReturnPath keeps post-login redirects on this origin and out of /auth.
func safeReturnPath(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\r\n") {
		return "/"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return "/"
	}
	if u.Path == "/auth" || strings.HasPrefix(u.Path, "/auth/") {
		return "/"
	}
	return u.RequestURI()
}
