package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/izziec/suwayomi-musubi/internal/config"
)

func fakeSecrets(answers ...string) secretReader {
	i := 0
	return func(*bufio.Reader, io.Writer, string) (string, error) {
		if i >= len(answers) {
			return "", io.EOF
		}
		v := answers[i]
		i++
		return v, nil
	}
}

func TestInitConfigCreatesValidConfigAndRefusesOverwrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	dbPath := filepath.Join(dir, "state", "connector.db")
	in := strings.NewReader("https://musubi.example.com\n" + dbPath + "\nhttp://suwayomi:4567\nreader\ny\ndemo-user\n")
	var out bytes.Buffer

	secrets := fakeSecrets("upstream-pass", "s3cr3t", "s3cr3t")
	if err := initConfigFile(path, in, &out, secrets); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.Server.PublicURL != "https://musubi.example.com" || cfg.Database.Path != dbPath {
		t.Fatalf("cfg = %+v", cfg)
	}
	if cfg.Suwayomi.URL != "http://suwayomi:4567" || cfg.Suwayomi.Username != "reader" || cfg.Suwayomi.Password != "upstream-pass" {
		t.Fatalf("suwayomi = %+v", cfg.Suwayomi)
	}
	if !cfg.Suwayomi.ProxyUI {
		t.Error("proxy_ui answer was not recorded")
	}
	if cfg.Auth.Mode != config.ModePassword || cfg.Auth.Username != "demo-user" {
		t.Fatalf("auth = %+v", cfg.Auth)
	}
	if cfg.Auth.UserID == "" || !strings.HasPrefix(cfg.Auth.PasswordHash, "$argon2id$") {
		t.Fatalf("auth = %+v", cfg.Auth)
	}
	if len(cfg.Auth.RedirectURIs) != 1 || cfg.Auth.RedirectURIs[0] != "musubi://auth/callback" {
		t.Errorf("redirect_uris = %v", cfg.Auth.RedirectURIs)
	}
	if !strings.Contains(out.String(), "Sign-in username") {
		t.Errorf("prompts = %q", out.String())
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}

	// The password is stored hashed, never as the answer that was typed.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "s3cr3t") {
		t.Error("the sign-in password was written to config.yaml in the clear")
	}
	// Comments survive, so the file still explains itself.
	if !strings.Contains(string(raw), "# Stable opaque ID") {
		t.Error("the written config lost the template's comments")
	}

	// Refuses to overwrite an existing config.
	if err := initConfigFile(path, strings.NewReader(""), &out, fakeSecrets()); err == nil {
		t.Fatal("expected overwrite refusal")
	}
}

func TestInitConfigDefaultsAndNoUpstreamAuth(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	dbPath := filepath.Join(dir, "connector.db")
	in := strings.NewReader("https://musubi.example.com\n" + dbPath + "\nhttp://127.0.0.1:4567\n\n\nadmin\n")
	var out bytes.Buffer

	if err := initConfigFile(path, in, &out, fakeSecrets("s3cr3t", "s3cr3t")); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.Auth.Mode != config.ModePassword || cfg.Auth.Username != "admin" {
		t.Fatalf("auth = %+v", cfg.Auth)
	}
	if cfg.Suwayomi.Username != "" || cfg.Suwayomi.Password != "" {
		t.Errorf("upstream credentials = %+v, want none", cfg.Suwayomi)
	}
	if cfg.Suwayomi.ProxyUI {
		t.Error("proxy_ui default should be false")
	}
	if cfg.Database.Path != dbPath {
		t.Errorf("database.path = %q, want %q", cfg.Database.Path, dbPath)
	}
}

func TestInitConfigReadsSecretsFromPipedInput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	in := strings.NewReader("https://musubi.example.com\n./connector.db\nhttp://127.0.0.1:4567\nreader\nupstream-pass\nn\nadmin\ns3cr3t\ns3cr3t\n")
	var out bytes.Buffer

	// Piped input answers everything in prompt order: the Suwayomi password right
	// after its username, then the sign-in password and its confirmation.
	if err := initConfigFile(path, in, &out, readPipedSecret); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.Suwayomi.Password != "upstream-pass" {
		t.Errorf("suwayomi.password = %q", cfg.Suwayomi.Password)
	}
	for _, want := range []string{"Suwayomi password", "Sign-in password", "Confirm password"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("piped prompts are missing %q: %q", want, out.String())
		}
	}
}

func TestInitConfigRejectsBadAnswers(t *testing.T) {
	cases := map[string]struct {
		in      string
		secrets []string
	}{
		"public_url":      {"not-a-url\n./connector.db\nhttp://127.0.0.1:4567\n\nn\nadmin\n", []string{"pw", "pw"}},
		"suwayomi_url":    {"https://musubi.example.com\n./connector.db\nnot-a-url\n\nn\nadmin\n", []string{"pw", "pw"}},
		"empty password":  {"https://musubi.example.com\n./connector.db\nhttp://127.0.0.1:4567\n\nn\nadmin\n", []string{"", ""}},
		"password typo":   {"https://musubi.example.com\n./connector.db\nhttp://127.0.0.1:4567\n\nn\nadmin\n", []string{"pw", "other"}},
		"proxy_ui answer": {"https://musubi.example.com\n./connector.db\nhttp://127.0.0.1:4567\n\nmaybe\nadmin\n", []string{"pw", "pw"}},
	}

	for name, tc := range cases {
		path := filepath.Join(t.TempDir(), "config.yaml")
		var out bytes.Buffer
		if err := initConfigFile(path, strings.NewReader(tc.in), &out, fakeSecrets(tc.secrets...)); err == nil {
			t.Errorf("%s: accepted a bad answer", name)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: left a config on disk", name)
		}
	}
}

// TestInitConfigCreatesDatabaseDirectory covers the common case of pointing
// database.path somewhere that does not exist yet.
func TestInitConfigCreatesDatabaseDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	dbPath := filepath.Join(dir, "state", "connector.db")

	in := strings.NewReader("https://musubi.example.com\n" + dbPath + "\nhttp://127.0.0.1:4567\n\nn\nadmin\n")
	var out bytes.Buffer
	if err := initConfigFile(path, in, &out, fakeSecrets("pw", "pw")); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Dir(dbPath)); err != nil {
		t.Errorf("database directory: %v", err)
	}
}
