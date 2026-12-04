package auth

import (
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/izziec/suwayomi-musubi/internal/config"
)

type idClaims struct {
	Groups []string `json:"groups"`
}

func (a *Authenticator) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q, err := singleValues(r.URL.Query())
	if err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	// Until the client and redirect URI are known to be good, errors cannot be
	// sent back by redirect.
	if q["client_id"] != clientID || !slices.Contains(a.cfg.Auth.RedirectURIs, q["redirect_uri"]) {
		http.Error(w, "unknown client or redirect URI", http.StatusBadRequest)
		return
	}

	f := flow{
		redirectURI:   q["redirect_uri"],
		state:         q["state"],
		codeChallenge: q["code_challenge"],
		nonce:         randomToken(),
		verifier:      oauth2.GenerateVerifier(),
	}

	switch {
	case q["response_type"] != "code":
		a.redirectError(w, r, f, "unsupported_response_type")
		return
	case q["code_challenge_method"] != "S256" || !validChallenge(f.codeChallenge), f.state == "":
		a.redirectError(w, r, f, "invalid_request")
		return
	}

	flowID := randomToken()
	if !a.flows.put(flowID, f, a.now()) {
		slog.Warn("too many sign-ins in progress")
		a.redirectError(w, r, f, "temporarily_unavailable")
		return
	}

	if a.mode() == config.ModePassword {
		a.renderLogin(w, http.StatusOK, flowID, false)
		return
	}

	http.Redirect(w, r, a.oauth.AuthCodeURL(flowID, oidc.Nonce(f.nonce), oauth2.S256ChallengeOption(f.verifier)), http.StatusFound)
}

// handleAuthorizeSubmit finishes a sign-in started by GET /auth/authorize when
// auth.mode is password: it checks the credentials against the config and
// issues the code (or the browser session) instead of an upstream provider.
func (a *Authenticator) handleAuthorizeSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	form, err := singleValues(r.PostForm)
	if err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	flowID := form["flow"]
	if flowID == "" || !a.flows.peek(flowID, a.now()) {
		http.Error(w, "sign-in expired, start again from the app", http.StatusBadRequest)
		return
	}

	ok, err := a.checkPassword(form["username"], form["password"])
	if err != nil {
		slog.Error("failed to check password", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !ok {
		// The flow survives so the page can simply be retried.
		a.renderLogin(w, http.StatusUnauthorized, flowID, true)
		return
	}

	f, ok := a.flows.take(flowID, a.now())
	if !ok {
		http.Error(w, "sign-in expired, start again from the app", http.StatusBadRequest)
		return
	}
	if f.browser {
		a.finishBrowserSignIn(w, r, f)
		return
	}

	code := randomToken()
	if !a.codes.put(code, authCode{redirectURI: f.redirectURI, codeChallenge: f.codeChallenge}, a.now()) {
		slog.Warn("too many authorization codes outstanding")
		a.redirectError(w, r, f, "temporarily_unavailable")
		return
	}

	a.redirect(w, r, f, url.Values{"code": {code}})
}

func (a *Authenticator) handleCallback(w http.ResponseWriter, r *http.Request) {
	q, err := singleValues(r.URL.Query())
	if err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	f, ok := a.flows.take(q["state"], a.now())
	if !ok {
		http.Error(w, "This sign-in has expired. Start again.", http.StatusBadRequest)
		return
	}

	if f.browser {
		a.clearLoginStateCookie(w)
		c, err := r.Cookie(loginStateCookieName)
		if err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(f.loginState)) != 1 {
			http.Error(w, "This sign-in is invalid or has expired. Try again.", http.StatusBadRequest)
			return
		}
	}

	if e := q["error"]; e != "" {
		slog.Info("provider refused sign-in", "error", e)
		a.failFlow(w, r, f, "access_denied")
		return
	}
	if q["code"] == "" {
		a.failFlow(w, r, f, "access_denied")
		return
	}

	ctx := oidc.ClientContext(r.Context(), a.httpClient)

	token, err := a.oauth.Exchange(ctx, q["code"], oauth2.VerifierOption(f.verifier))
	if err != nil {
		var retrieveErr *oauth2.RetrieveError
		if errors.As(err, &retrieveErr) && retrieveErr.Response.StatusCode < http.StatusInternalServerError {
			slog.Warn("provider rejected code exchange", "error", err)
			a.failFlow(w, r, f, "access_denied")
		} else {
			slog.Error("code exchange with provider failed", "error", err)
			a.failFlow(w, r, f, "temporarily_unavailable")
		}
		return
	}

	rawIDToken, _ := token.Extra("id_token").(string)
	idToken, err := a.verifier.Verify(ctx, rawIDToken)
	if err != nil || idToken.Nonce != f.nonce {
		slog.Warn("invalid ID token from provider", "error", err)
		a.failFlow(w, r, f, "access_denied")
		return
	}

	var claims idClaims
	if err := idToken.Claims(&claims); err != nil {
		slog.Warn("unreadable ID token claims", "error", err)
		a.failFlow(w, r, f, "access_denied")
		return
	}
	if !a.inAllowedGroup(claims.Groups) {
		slog.Info("sign-in refused: user is in no allowed group", "subject", idToken.Subject)
		a.failFlow(w, r, f, "access_denied")
		return
	}

	if f.browser {
		a.finishBrowserSignIn(w, r, f)
		return
	}

	code := randomToken()
	if !a.codes.put(code, authCode{redirectURI: f.redirectURI, codeChallenge: f.codeChallenge}, a.now()) {
		a.redirectError(w, r, f, "temporarily_unavailable")
		return
	}

	a.redirect(w, r, f, url.Values{"code": {code}})
}

func (a *Authenticator) failFlow(w http.ResponseWriter, r *http.Request, f flow, code string) {
	if !f.browser {
		a.redirectError(w, r, f, code)
		return
	}
	noStore(w)
	switch code {
	case "access_denied":
		http.Error(w, "sign-in refused", http.StatusForbidden)
	case "temporarily_unavailable":
		http.Error(w, "sign-in temporarily unavailable", http.StatusBadGateway)
	default:
		http.Error(w, "sign-in failed", http.StatusBadRequest)
	}
}

func (a *Authenticator) redirectError(w http.ResponseWriter, r *http.Request, f flow, code string) {
	a.redirect(w, r, f, url.Values{"error": {code}})
}

func (a *Authenticator) redirect(w http.ResponseWriter, r *http.Request, f flow, params url.Values) {
	target, err := url.Parse(f.redirectURI)
	if err != nil {
		http.Error(w, "invalid redirect URI", http.StatusInternalServerError)
		return
	}
	query := target.Query()
	for k, v := range params {
		query[k] = v
	}
	if f.state != "" {
		query.Set("state", f.state)
	}
	target.RawQuery = query.Encode()

	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// validChallenge checks a code challenge is a base64url SHA-256 digest.
func validChallenge(challenge string) bool {
	if len(challenge) != 43 {
		return false
	}
	for _, c := range challenge {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
