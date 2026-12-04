package config

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

func validConfig() Config {
	return Config{
		Server: Server{
			Host:      "127.0.0.1",
			Port:      8080,
			PublicURL: "https://connector.example.com",
		},
		Suwayomi: Suwayomi{
			URL: "http://127.0.0.1:4567",
		},
		Database: Database{
			Path: "connector.db",
		},
		Auth: Auth{
			Mode:         ModeOIDC,
			UserID:       "user-1",
			RedirectURIs: []string{"musubi://auth/callback"},
			OIDC: OIDC{
				Issuer:       "https://id.example.com",
				ClientID:     "connector",
				ClientSecret: "secret",
			},
		},
	}
}

// Not verified by config; only its presence is checked. auth validates the shape.
const argon2idFixture = "$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$a2V5"

func TestValidateAuthMode(t *testing.T) {
	if got := validConfig().Auth.Mode; got != ModeOIDC {
		t.Errorf("oidc-mode fixture reads as %q; it must pin the mode it tests", got)
	}

	oidcMode := func(mutate func(a *Auth)) Config {
		cfg := validConfig()
		if mutate != nil {
			mutate(&cfg.Auth)
		}
		return cfg
	}
	passwordMode := func(mutate func(a *Auth)) Config {
		return oidcMode(func(a *Auth) {
			a.Mode = ModePassword
			a.OIDC = OIDC{}
			a.Username = "admin"
			a.PasswordHash = argon2idFixture
			if mutate != nil {
				mutate(a)
			}
		})
	}

	validPassword := passwordMode(nil)
	if err := validPassword.validate(); err != nil {
		t.Fatalf("valid password-mode config rejected: %v", err)
	}

	// An unset mode keeps signing in through OIDC.
	defaults := validConfig()
	defaults.Auth.Mode = ""
	defaults.applyDefaults()
	if defaults.Auth.Mode != ModeOIDC {
		t.Errorf("unset mode defaulted to %q, want %q", defaults.Auth.Mode, ModeOIDC)
	}
	if err := defaults.validate(); err != nil {
		t.Fatalf("defaulted config rejected: %v", err)
	}

	for name, cfg := range map[string]Config{
		"unknown mode":          passwordMode(func(a *Auth) { a.Mode = "local" }),
		"missing username":      passwordMode(func(a *Auth) { a.Username = "" }),
		"missing password_hash": passwordMode(func(a *Auth) { a.PasswordHash = "" }),
		"oidc under password":   passwordMode(func(a *Auth) { a.OIDC.Issuer = "https://id.example.com" }),
		"allowed_groups only":   passwordMode(func(a *Auth) { a.OIDC.AllowedGroups = []string{"manga"} }),
		"username under oidc":   oidcMode(func(a *Auth) { a.Username = "admin"; a.PasswordHash = argon2idFixture }),
		"missing oidc issuer":   oidcMode(func(a *Auth) { a.OIDC.Issuer = "" }),
		"missing oidc client":   oidcMode(func(a *Auth) { a.OIDC.ClientID = "" }),
		"missing oidc secret":   oidcMode(func(a *Auth) { a.OIDC.ClientSecret = "" }),
		"empty user_id":         oidcMode(func(a *Auth) { a.UserID = "" }),
		"no redirect_uris":      oidcMode(func(a *Auth) { a.RedirectURIs = nil }),
	} {
		if err := cfg.validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestValidateRedirectURIs(t *testing.T) {
	cfg := validConfig()
	if err := cfg.validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	for _, bad := range []string{"", "relative/path", "musubi://auth/callback#frag", "://missing"} {
		cfg := validConfig()
		cfg.Auth.RedirectURIs = []string{bad}
		if err := cfg.validate(); err == nil {
			t.Errorf("redirect URI %q accepted", bad)
		}
	}
}

func TestLoadPasswordMode(t *testing.T) {
	cfg := validConfig()
	cfg.Auth.Mode = ModePassword
	cfg.Auth.OIDC = OIDC{}
	cfg.Auth.Username = "admin"
	cfg.Auth.PasswordHash = argon2idFixture

	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("password-mode Load: %v", err)
	}
	if loaded.Auth.Mode != ModePassword || loaded.Auth.Username != "admin" {
		t.Errorf("loaded mode=%q username=%q", loaded.Auth.Mode, loaded.Auth.Username)
	}
}

// The shipped example is what a fresh deployment starts from, so it must parse.
func TestLoadExampleConfig(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("config.example.yaml: %v", err)
	}
	if cfg.Auth.Mode != ModeOIDC {
		t.Errorf("config.example.yaml auth.mode = %q, want %q", cfg.Auth.Mode, ModeOIDC)
	}
}

func TestLoadProxyUI(t *testing.T) {
	write := func(t *testing.T, cfg Config) string {
		t.Helper()
		data, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	cfg, err := Load(write(t, validConfig()))
	if err != nil || cfg.Suwayomi.ProxyUI {
		t.Fatalf("default Load: proxy_ui=%v, err=%v; want false, nil", cfg != nil && cfg.Suwayomi.ProxyUI, err)
	}

	enabled := validConfig()
	enabled.Suwayomi.ProxyUI = true
	cfg, err = Load(write(t, enabled))
	if err != nil || !cfg.Suwayomi.ProxyUI {
		t.Fatalf("enabled Load: proxy_ui=%v, err=%v; want true, nil", cfg != nil && cfg.Suwayomi.ProxyUI, err)
	}
}
