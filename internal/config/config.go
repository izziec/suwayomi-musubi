package config

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server   Server   `yaml:"server"`
	Suwayomi Suwayomi `yaml:"suwayomi"`
	Database Database `yaml:"database"`
	Auth     Auth     `yaml:"auth"`
}

type Server struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	// The URL clients (and, in oidc mode, the identity provider) reach the
	// connector at.
	PublicURL string `yaml:"public_url"`
}

type Suwayomi struct {
	URL string `yaml:"url"`
	// Basic auth credentials, for a server not running with authMode NONE.
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	// The languages whose sources are offered as catalogs, such as "en" or "pt-BR". A language without a
	// region also matches its regional variants. Empty offers every language. Multi-language and local
	// sources are always offered.
	Languages []string `yaml:"languages"`
	// ProxyUI serves Suwayomi's web UI through the connector, behind its sign-in.
	ProxyUI bool `yaml:"proxy_ui"`
}

type Database struct {
	Path string `yaml:"path"`
}

type Auth struct {
	// Mode selects how clients sign in: "oidc" delegates to an upstream OpenID
	// Connect provider, "password" checks the single username/password below.
	// Defaults to "oidc".
	Mode string `yaml:"mode"`
	// Identifies the user who owns this connector's library.
	UserID       string   `yaml:"user_id"`
	RedirectURIs []string `yaml:"redirect_uris"`
	// Password mode only: the login name (matched case-insensitively) and its
	// PHC-encoded argon2id hash. Generate both with `suwayomi-musubi init-config`.
	Username     string `yaml:"username"`
	PasswordHash string `yaml:"password_hash"`
	OIDC         OIDC   `yaml:"oidc"`
}

type OIDC struct {
	Issuer       string `yaml:"issuer"`
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
	// When set, only users in at least one of these groups may sign in.
	AllowedGroups []string `yaml:"allowed_groups"`
}

const (
	// ModeOIDC delegates sign-in to an upstream OpenID Connect provider.
	ModeOIDC = "oidc"
	// ModePassword signs in one YAML-configured username/password pair.
	ModePassword = "password"
)

func (o OIDC) empty() bool {
	return o.Issuer == "" && o.ClientID == "" && o.ClientSecret == "" && len(o.AllowedGroups) == 0
}

func (c *Config) validate() error {
	if c.Server.Host == "" {
		return fmt.Errorf("server.host is required")
	}
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("server.port must be between 1 and 65535, got %d", c.Server.Port)
	}
	if err := validateBaseURL(c.Server.PublicURL); err != nil {
		return fmt.Errorf("server.public_url: %w", err)
	}

	if err := validateBaseURL(c.Suwayomi.URL); err != nil {
		return fmt.Errorf("suwayomi.url: %w", err)
	}
	if (c.Suwayomi.Username == "") != (c.Suwayomi.Password == "") {
		return fmt.Errorf("suwayomi.username and suwayomi.password must both be set or both be empty")
	}

	if c.Database.Path == "" {
		return fmt.Errorf("database.path is required")
	}

	if err := c.Auth.validate(); err != nil {
		return err
	}

	return nil
}

func (a *Auth) validate() error {
	if a.UserID == "" {
		return fmt.Errorf("auth.user_id is required")
	}
	if len(a.RedirectURIs) == 0 {
		return fmt.Errorf("auth.redirect_uris needs at least one URI")
	}
	for _, uri := range a.RedirectURIs {
		u, err := url.Parse(uri)
		if err != nil || u.Scheme == "" || u.Fragment != "" {
			return fmt.Errorf("auth.redirect_uris: invalid URI %q", uri)
		}
	}

	switch a.Mode {
	case ModeOIDC:
		if a.Username != "" || a.PasswordHash != "" {
			return fmt.Errorf("auth.username and auth.password_hash are only valid when auth.mode is %s", ModePassword)
		}
		if a.OIDC.Issuer == "" {
			return fmt.Errorf("auth.oidc.issuer is required")
		}
		if a.OIDC.ClientID == "" {
			return fmt.Errorf("auth.oidc.client_id is required")
		}
		if a.OIDC.ClientSecret == "" {
			return fmt.Errorf("auth.oidc.client_secret is required")
		}
	case ModePassword:
		if !a.OIDC.empty() {
			return fmt.Errorf("auth.oidc must be omitted when auth.mode is %s", ModePassword)
		}
		if a.Username == "" {
			return fmt.Errorf("auth.username is required when auth.mode is %s", ModePassword)
		}
		// The hash's shape is checked when the authenticator starts up.
		if a.PasswordHash == "" {
			return fmt.Errorf("auth.password_hash is required when auth.mode is %s", ModePassword)
		}
	default:
		return fmt.Errorf("auth.mode must be %q or %q, got %q", ModeOIDC, ModePassword, a.Mode)
	}

	return nil
}

// applyDefaults keeps existing deployments working: an unset mode is "oidc".
func (c *Config) applyDefaults() {
	if c.Auth.Mode == "" {
		c.Auth.Mode = ModeOIDC
	}
}

func validateBaseURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("must be an http or https URL")
	}
	if u.Host == "" || u.RawQuery != "" || u.Fragment != "" || strings.HasSuffix(u.Path, "/") {
		return fmt.Errorf("must be a base URL without a trailing slash, query or fragment")
	}
	return nil
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to load config %s: %w", path, err)
	}

	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)

	cfg := &Config{}
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config %s: %w", path, err)
	}
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return cfg, nil
}
