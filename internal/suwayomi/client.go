// Package suwayomi talks to the Suwayomi server the connector fronts.
package suwayomi

//go:generate go tool genqlient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Khan/genqlient/graphql"
	"github.com/izziec/suwayomi-musubi/internal/config"
)

// Fetching from a source can be slow, so requests get a generous limit.
const (
	requestTimeout = 2 * time.Minute
	maxImageBytes  = 256 << 20
)

type Client struct {
	base          *url.URL
	httpClient    *http.Client
	graphql       graphql.Client
	proxy         *httputil.ReverseProxy
	uiProxy       *httputil.ReverseProxy
	maxImageBytes int64
}

func New(cfg config.Suwayomi) (*Client, error) {
	return newWithTransport(cfg, http.DefaultTransport.(*http.Transport))
}

func newWithTransport(cfg config.Suwayomi, defaultTransport *http.Transport) (*Client, error) {
	base, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid Suwayomi URL: %w", err)
	}

	baseTransport := defaultTransport.Clone()
	baseTransport.ResponseHeaderTimeout = requestTimeout
	baseTransport.MaxIdleConnsPerHost = 16
	transport := http.RoundTripper(baseTransport)
	if cfg.Username != "" {
		transport = basicAuth{next: transport, username: cfg.Username, password: cfg.Password}
	}

	httpClient := &http.Client{
		Timeout:   requestTimeout,
		Transport: transport,
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(base)
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
		},
		Transport: transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// The client giving up on an image, as it does while scrubbing in the reader, is not a failure.
			if errors.Is(err, context.Canceled) {
				return
			}
			slog.Error("image request to Suwayomi failed", "path", r.URL.Path, "error", err)
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		},
	}

	// Regular UI requests share the main transport (supporting HTTP/2). Protocol
	// upgrades (WebSockets for Suwayomi's GraphQL subscriptions) use an HTTP/1.1-only
	// transport so TLS ALPN does not negotiate h2, which cannot switch protocols.
	var http1Only http.Protocols
	http1Only.SetHTTP1(true)
	uiUpgradeBase := baseTransport.Clone()
	uiUpgradeBase.ForceAttemptHTTP2 = false
	uiUpgradeBase.TLSNextProto = nil
	uiUpgradeBase.Protocols = &http1Only
	if uiUpgradeBase.TLSClientConfig != nil {
		uiUpgradeBase.TLSClientConfig.NextProtos = nil
	}
	uiUpgradeTransport := http.RoundTripper(uiUpgradeBase)
	if cfg.Username != "" {
		uiUpgradeTransport = basicAuth{next: uiUpgradeTransport, username: cfg.Username, password: cfg.Password}
	}
	uiTransport := upgradeTransport{normal: transport, upgrade: uiUpgradeTransport}

	uiProxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(base)
			pr.SetXForwarded()
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
			if pr.Out.Header.Get("Origin") != "" {
				pr.Out.Header.Set("Origin", base.Scheme+"://"+base.Host)
			}
		},
		Transport:     uiTransport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			if loc := resp.Header.Get("Location"); loc != "" {
				if rewritten, ok := rewriteUpstreamLocation(loc, base); ok {
					resp.Header.Set("Location", rewritten)
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			slog.Error("UI request to Suwayomi failed", "path", r.URL.Path, "error", err)
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		},
	}

	return &Client{
		base:          base,
		httpClient:    httpClient,
		graphql:       graphql.NewClient(base.JoinPath("api", "graphql").String(), httpClient),
		proxy:         proxy,
		uiProxy:       uiProxy,
		maxImageBytes: maxImageBytes,
	}, nil
}

func (c *Client) GraphQL() graphql.Client {
	return c.graphql
}

// FetchImage fetches a single allowed image path from Suwayomi.
func (c *Client) FetchImage(ctx context.Context, imagePath string) ([]byte, error) {
	u, err := url.Parse(imagePath)
	if err != nil || u.RawQuery != "" || !IsImagePath(u.Path) {
		return nil, fmt.Errorf("invalid image path %q", imagePath)
	}
	target := c.base.JoinPath(strings.TrimPrefix(u.Path, "/")).String()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("suwayomi image %s returned status %d", u.Path, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.maxImageBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > c.maxImageBytes {
		return nil, fmt.Errorf("suwayomi image %s exceeds %d bytes", u.Path, c.maxImageBytes)
	}
	return data, nil
}

// imagePath matches the upstream paths covers, pages and source icons are
// served from. Other REST endpoints under the same prefixes have side effects,
// so nothing else is proxied.
var imagePath = regexp.MustCompile(`^/api/v1/(manga/\d+/thumbnail|manga/\d+/chapter/\d+/page/\d+|extension/icon/[^/]+)$`)

// IsImagePath reports whether path is one ImageHandler serves.
func IsImagePath(path string) bool {
	return imagePath.MatchString(path) && !strings.Contains(path, "..")
}

// ImageHandler serves covers, pages and icons by proxying them from Suwayomi.
func (c *Client) ImageHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || !IsImagePath(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		c.proxy.ServeHTTP(w, r)
	})
}

// UIHandler reverse-proxies Suwayomi's web UI, GraphQL API (including WebSocket
// subscriptions), and REST endpoints.
func (c *Client) UIHandler() http.Handler {
	return c.uiProxy
}

func rewriteUpstreamLocation(loc string, base *url.URL) (string, bool) {
	u, err := url.Parse(loc)
	if err != nil || !u.IsAbs() {
		return "", false
	}
	if !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
		return "", false
	}
	path := u.Path
	if base.Path != "" {
		if path == base.Path {
			path = "/"
		} else if trimmed, ok := strings.CutPrefix(path, base.Path+"/"); ok {
			path = "/" + trimmed
		}
	}
	if path == "" {
		path = "/"
	}
	rel := &url.URL{
		Path:     path,
		RawQuery: u.RawQuery,
		Fragment: u.Fragment,
	}
	return rel.String(), true
}

type basicAuth struct {
	next               http.RoundTripper
	username, password string
}

func (b basicAuth) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.SetBasicAuth(b.username, b.password)
	return b.next.RoundTrip(r)
}

type upgradeTransport struct {
	normal  http.RoundTripper
	upgrade http.RoundTripper
}

func (t upgradeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Upgrade") != "" {
		return t.upgrade.RoundTrip(r)
	}
	return t.normal.RoundTrip(r)
}
