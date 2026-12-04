package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/izziec/suwayomi-musubi/internal/auth"
	"github.com/izziec/suwayomi-musubi/internal/config"
	"golang.org/x/term"
	"gopkg.in/yaml.v3"
)

// initConfigTemplate is the file `suwayomi-musubi init-config` writes, comments
// included. Every CHANGE_ME is replaced with an answer from the prompts.
const initConfigTemplate = `server:
  host: 0.0.0.0
  port: 8080
  public_url: CHANGE_ME

database:
  # The connector's SQLite file. Offline chapter archives go in a downloads/
  # folder next to it.
  path: CHANGE_ME

suwayomi:
  url: CHANGE_ME
  # Only needed when Suwayomi uses basic auth. Set both or neither.
  username: ""
  password: ""
  # Source languages to offer, such as [en] or [en, pt-BR]. Empty offers every
  # language.
  languages: []
  # Serve Suwayomi's own web UI at /, behind the connector's sign-in.
  proxy_ui: false

auth:
  # password: sign in on the connector's own page, checked against username and
  # password_hash below. Use oidc to sign in through an OpenID Connect provider
  # instead (see config.example.yaml).
  mode: password
  # Stable opaque ID for your library. Changing it makes every app delete its
  # local copy and sync from scratch.
  user_id: CHANGE_ME
  username: CHANGE_ME
  password_hash: CHANGE_ME
  # Where sign-in may send you back to. Keep the Musubi app's URI, and add one
  # for any other client you trust.
  redirect_uris:
    - musubi://auth/callback
`

type secretReader func(r *bufio.Reader, out io.Writer, prompt string) (string, error)

func runInitConfig(args []string) error {
	fs := flag.NewFlagSet("init-config", flag.ExitOnError)
	configPath := fs.String("config", "config.yaml", "Path to the configuration file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := initConfigFile(*configPath, os.Stdin, os.Stdout, readSecret); err != nil {
		return err
	}
	fmt.Fprintf(os.Stdout, "\nWrote %s. Start the server with:\n  suwayomi-musubi serve -config %s\n", *configPath, *configPath)
	return nil
}

func initConfigFile(path string, in io.Reader, out io.Writer, readSec secretReader) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("refusing to overwrite existing %s", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	r := bufio.NewReader(in)
	publicURL, err := promptDefault(r, out, "Public URL", "http://localhost:8080")
	if err != nil {
		return err
	}
	dbPath, err := promptDefault(r, out, "Connector database path", "./data/connector.db")
	if err != nil {
		return err
	}
	suwayomiURL, err := promptDefault(r, out, "Suwayomi URL", "http://127.0.0.1:4567")
	if err != nil {
		return err
	}
	suwayomiUser, err := promptDefault(r, out, "Suwayomi username (leave empty if Suwayomi needs no login)", "")
	if err != nil {
		return err
	}
	var suwayomiPassword string
	if suwayomiUser != "" {
		if suwayomiPassword, err = readSec(r, out, "Suwayomi password: "); err != nil {
			return err
		}
	}
	proxyUI, err := promptYesNo(r, out, "Expose Suwayomi's web UI through the connector", false)
	if err != nil {
		return err
	}
	username, err := promptDefault(r, out, "Sign-in username", "admin")
	if err != nil {
		return err
	}
	password, err := promptNewPassword(r, out, readSec)
	if err != nil {
		return err
	}

	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(initConfigTemplate), &doc); err != nil {
		return err
	}
	for _, kv := range []struct {
		path []string
		val  string
	}{
		{[]string{"server", "public_url"}, publicURL},
		{[]string{"database", "path"}, dbPath},
		{[]string{"suwayomi", "url"}, suwayomiURL},
		{[]string{"suwayomi", "username"}, suwayomiUser},
		{[]string{"suwayomi", "password"}, suwayomiPassword},
		{[]string{"auth", "user_id"}, rand.Text()},
		{[]string{"auth", "username"}, username},
		{[]string{"auth", "password_hash"}, auth.HashPassword(password)},
	} {
		if err := setYAMLField(&doc, kv.val, kv.path...); err != nil {
			return err
		}
	}
	if err := setYAMLBool(&doc, proxyUI, "suwayomi", "proxy_ui"); err != nil {
		return err
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return err
	}
	if _, err := config.Load(path); err != nil {
		os.Remove(path)
		return err
	}

	// Create the database folder only after the config passed validation, so
	// a bad answer leaves nothing behind.
	if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create database directory: %w", err)
		}
	}
	return nil
}

func promptDefault(r *bufio.Reader, out io.Writer, label, def string) (string, error) {
	if def != "" {
		fmt.Fprintf(out, "%s [%s]: ", label, def)
	} else {
		fmt.Fprintf(out, "%s: ", label)
	}
	line, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if v := strings.TrimSpace(line); v != "" {
		return v, nil
	}
	return def, nil
}

func promptYesNo(r *bufio.Reader, out io.Writer, label string, def bool) (bool, error) {
	suffix := "y/N"
	if def {
		suffix = "Y/n"
	}
	fmt.Fprintf(out, "%s [%s]: ", label, suffix)
	line, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "":
		return def, nil
	case "y", "yes":
		return true, nil
	case "n", "no":
		return false, nil
	default:
		return false, fmt.Errorf("answer yes or no, got %q", strings.TrimSpace(line))
	}
}

func promptNewPassword(r *bufio.Reader, out io.Writer, readSec secretReader) (string, error) {
	pw, err := readSec(r, out, "Sign-in password: ")
	if err != nil {
		return "", err
	}
	if pw == "" {
		return "", errors.New("password cannot be empty")
	}
	confirm, err := readSec(r, out, "Confirm password: ")
	if err != nil {
		return "", err
	}
	if pw != confirm {
		return "", errors.New("passwords do not match")
	}
	return pw, nil
}

func readSecret(r *bufio.Reader, out io.Writer, prompt string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return readPipedSecret(r, out, prompt)
	}
	fmt.Fprint(out, prompt)
	b, err := term.ReadPassword(fd)
	fmt.Fprintln(out)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func readPipedSecret(r *bufio.Reader, out io.Writer, prompt string) (string, error) {
	fmt.Fprint(out, prompt)
	line, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func findYAMLNode(doc *yaml.Node, path ...string) (*yaml.Node, error) {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, errors.New("empty YAML document")
	}
	node := doc.Content[0]
	for i, key := range path {
		if node.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("expected mapping at %q", strings.Join(path[:i], "."))
		}
		var found *yaml.Node
		for j := 0; j+1 < len(node.Content); j += 2 {
			if node.Content[j].Value == key {
				found = node.Content[j+1]
				break
			}
		}
		if found == nil {
			return nil, fmt.Errorf("missing key %q", strings.Join(path[:i+1], "."))
		}
		node = found
	}
	return node, nil
}

func setYAMLField(doc *yaml.Node, value string, path ...string) error {
	node, err := findYAMLNode(doc, path...)
	if err != nil {
		return err
	}
	node.Kind = yaml.ScalarNode
	node.Tag = "!!str"
	node.Value = value
	return nil
}

func setYAMLBool(doc *yaml.Node, value bool, path ...string) error {
	node, err := findYAMLNode(doc, path...)
	if err != nil {
		return err
	}
	node.Kind = yaml.ScalarNode
	node.Tag = "!!bool"
	node.Value = "false"
	if value {
		node.Value = "true"
	}
	return nil
}
