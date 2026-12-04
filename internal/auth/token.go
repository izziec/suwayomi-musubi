package auth

import (
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/izziec/suwayomi-musubi/internal/store"
)

const maxClientNameLength = 200

type tokenWire struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	UserID       string `json:"user_id"`
}

type tokenErrorWire struct {
	Error string `json:"error"`
}

func (a *Authenticator) handleToken(w http.ResponseWriter, r *http.Request) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/x-www-form-urlencoded" {
		tokenError(w, "invalid_request")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFormBytes))
	if err != nil {
		tokenError(w, "invalid_request")
		return
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		tokenError(w, "invalid_request")
		return
	}
	form, err := singleValues(values)
	if err != nil {
		tokenError(w, "invalid_request")
		return
	}

	if form["client_id"] != clientID {
		slog.Warn("token request rejected: unknown client", "client_id", form["client_id"])
		tokenError(w, "invalid_client")
		return
	}

	switch form["grant_type"] {
	case "authorization_code":
		a.exchangeCode(w, r, form)
	case "refresh_token":
		a.refresh(w, r, form)
	default:
		tokenError(w, "unsupported_grant_type")
	}
}

func (a *Authenticator) exchangeCode(w http.ResponseWriter, r *http.Request, form map[string]string) {
	now := a.now()

	// Codes are single use: taking one consumes it even if the rest of the
	// request turns out to be wrong.
	code, ok := a.codes.take(form["code"], now)
	if !ok || form["redirect_uri"] != code.redirectURI || !verifyPKCE(form["code_verifier"], code.codeChallenge) {
		tokenError(w, "invalid_grant")
		return
	}

	refreshToken, accessToken := randomToken(), randomToken()
	accessExpiresAt := now.Add(accessTokenTTL)

	err := a.store.CreateSession(r.Context(), store.NewSession{
		ID:              randomToken(),
		ClientName:      clientName(r),
		RefreshHash:     hashToken(refreshToken),
		AccessHash:      hashToken(accessToken),
		AccessExpiresAt: accessExpiresAt,
		ExpiresAt:       now.Add(sessionMaxAge),
	}, now)
	if err != nil {
		slog.Error("failed to create session", "error", err)
		tokenServerError(w)
		return
	}

	a.writeToken(w, accessToken, refreshToken, accessExpiresAt.Sub(now))
}

func (a *Authenticator) refresh(w http.ResponseWriter, r *http.Request, form map[string]string) {
	now := a.now()
	refreshToken, accessToken := randomToken(), randomToken()

	accessExpiresAt, err := a.store.RotateRefresh(r.Context(), hashToken(form["refresh_token"]), store.Rotation{
		NewRefreshHash: hashToken(refreshToken),
		NewAccessHash:  hashToken(accessToken),
		AccessTTL:      accessTokenTTL,
		IdleTimeout:    sessionIdleTimeout,
	}, now)
	switch {
	case errors.Is(err, store.ErrNotFound):
		tokenError(w, "invalid_grant")
		return
	case errors.Is(err, store.ErrRefreshReused):
		slog.Warn("rotated refresh token presented again; session revoked")
		tokenError(w, "invalid_grant")
		return
	case err != nil:
		slog.Error("failed to rotate refresh token", "error", err)
		tokenServerError(w)
		return
	}

	a.writeToken(w, accessToken, refreshToken, accessExpiresAt.Sub(now))
}

func (a *Authenticator) writeToken(w http.ResponseWriter, accessToken, refreshToken string, expiresIn time.Duration) {
	noStore(w)
	w.Header().Set("Content-Type", "application/json")
	json.MarshalWrite(w, tokenWire{
		AccessToken:  accessToken,
		TokenType:    "Bearer",
		ExpiresIn:    int64(expiresIn / time.Second),
		RefreshToken: refreshToken,
		UserID:       a.cfg.Auth.UserID,
	})
}

// tokenError answers 400, which the app takes as the credential being refused.
func tokenError(w http.ResponseWriter, code string) {
	noStore(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	json.MarshalWrite(w, tokenErrorWire{Error: code})
}

// tokenServerError answers 500, which the app retries without signing out.
func tokenServerError(w http.ResponseWriter) {
	noStore(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	json.MarshalWrite(w, tokenErrorWire{Error: "server_error"})
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}

func clientName(r *http.Request) string {
	name := strings.ToValidUTF8(r.UserAgent(), "")
	if len(name) > maxClientNameLength {
		name = name[:maxClientNameLength]
		for !utf8.ValidString(name) {
			name = name[:len(name)-1]
		}
	}
	return name
}
