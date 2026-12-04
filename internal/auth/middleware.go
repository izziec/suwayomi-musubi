package auth

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/izziec/suwayomi-musubi/internal/downloads"
	"github.com/izziec/suwayomi-musubi/internal/store"
)

// Middleware rejects requests without a valid access token.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r)
		if !ok {
			rejectUnauthorized(w)
			return
		}

		sessionID, err := a.store.Authenticate(r.Context(), hashToken(token), a.now())
		if errors.Is(err, store.ErrNotFound) {
			rejectUnauthorized(w)
			return
		}
		if err != nil {
			slog.Error("failed to authenticate request", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}

		next.ServeHTTP(w, r.WithContext(downloads.WithSessionID(r.Context(), sessionID)))
	})
}

func bearerToken(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "bearer") || token == "" || strings.Contains(token, " ") {
		return "", false
	}
	return token, true
}

func rejectUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}
