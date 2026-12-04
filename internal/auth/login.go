package auth

import (
	"bytes"
	_ "embed"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
)

// login.html is shared with minimal-server, which is where its design comes
// from. Its form posts to /auth/authorize, which serves both the app and the
// browser sign-in.
//
//go:embed login.html
var loginHTML string

var loginTemplate = template.Must(template.New("login").Parse(loginHTML))

// Checked on username mismatch so a failed sign-in takes as long either way.
var dummyHash = HashPassword("")

type loginPageData struct {
	Flow               string
	InvalidCredentials bool
}

// renderLogin serves the sign-in page. status is 200 for a fresh flow and 401
// after credentials were refused, in which case the same flow is offered again
// so the page can be retried.
func (a *Authenticator) renderLogin(w http.ResponseWriter, status int, flowID string, invalidCredentials bool) {
	var buf bytes.Buffer
	err := loginTemplate.Execute(&buf, loginPageData{
		Flow:               flowID,
		InvalidCredentials: invalidCredentials,
	})
	if err != nil {
		slog.Error("failed to render login page", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	// form-action 'self' goes further than minimal-server: this page may only
	// ever post back to the connector it came from.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
	noStore(w)
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// checkPassword compares username (case-insensitively) and password against
// auth.username and auth.password_hash.
func (a *Authenticator) checkPassword(username, password string) (bool, error) {
	if !strings.EqualFold(username, a.cfg.Auth.Username) {
		// Spend the same time as a real comparison on an unknown username.
		verifyPassword(password, dummyHash)
		return false, nil
	}
	return verifyPassword(password, a.cfg.Auth.PasswordHash)
}
