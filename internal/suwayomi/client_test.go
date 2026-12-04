package suwayomi

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/izziec/suwayomi-musubi/internal/config"
)

func TestFetchImage(t *testing.T) {
	var hits atomic.Int32
	var body []byte
	var status int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	c, err := New(config.Suwayomi{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	c.maxImageBytes = 64

	ctx := context.Background()
	validPath := "/api/v1/manga/1/chapter/10/page/0"

	// Allowed path up to maxImageBytes succeeds with exact bytes.
	status = http.StatusOK
	body = bytes.Repeat([]byte("A"), 64)
	got, err := c.FetchImage(ctx, validPath)
	if err != nil {
		t.Fatalf("FetchImage(64B) error = %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("FetchImage(64B) returned mismatched bytes")
	}

	// Body exceeding maxImageBytes fails instead of truncating.
	body = bytes.Repeat([]byte("B"), 65)
	if _, err := c.FetchImage(ctx, validPath); err == nil {
		t.Fatal("FetchImage(65B) succeeded, want error")
	}

	// Non-2xx upstream status fails.
	status = http.StatusBadGateway
	body = []byte("bad gateway")
	if _, err := c.FetchImage(ctx, validPath); err == nil {
		t.Fatal("FetchImage(502) succeeded, want error")
	}

	// Disallowed paths fail without hitting the upstream server.
	hitsBefore := hits.Load()
	for _, badPath := range []string{
		"/api/v1/manga/1",
		"/api/v1/manga/1/chapter/10/page/0?foo=bar",
	} {
		if _, err := c.FetchImage(ctx, badPath); err == nil {
			t.Errorf("FetchImage(%q) succeeded, want error", badPath)
		}
	}
	if hits.Load() != hitsBefore {
		t.Errorf("disallowed paths made %d upstream requests, want 0", hits.Load()-hitsBefore)
	}
}

func TestUIHandlerHeadersCookiesAndRedirects(t *testing.T) {
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Cookie"); got != "" {
			t.Errorf("upstream received Cookie header %q, want stripped", got)
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "admin" || pass != "secret" {
			t.Errorf("upstream BasicAuth = (%q, %q, %v), want (admin, secret, true)", user, pass, ok)
		}
		if got := r.Header.Get("Origin"); got != "" && got != upstream.URL {
			t.Errorf("upstream Origin = %q, want %q", got, upstream.URL)
		}

		http.SetCookie(w, &http.Cookie{Name: "upstream_cookie", Value: "nope"})

		switch r.URL.Path {
		case "/redirect-internal":
			http.Redirect(w, r, upstream.URL+"/library?tab=1#top", http.StatusFound)
		case "/redirect-external":
			http.Redirect(w, r, "https://example.org/docs", http.StatusFound)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok:" + r.URL.RequestURI()))
		}
	}))
	t.Cleanup(upstream.Close)

	c, err := New(config.Suwayomi{URL: upstream.URL, Username: "admin", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "https://connector.test/api/graphql?op=test", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer musubi-token")
	req.Header.Set("Cookie", "musubi_session=secret-session")
	req.Header.Set("Origin", "https://connector.test")
	rec := httptest.NewRecorder()
	c.UIHandler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != "ok:/api/graphql?op=test" {
		t.Fatalf("UIHandler POST: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("upstream Set-Cookie was not stripped: %v", rec.Result().Cookies())
	}

	// Internal upstream redirect is rewritten to a relative path.
	redirReq := httptest.NewRequest(http.MethodGet, "https://connector.test/redirect-internal", nil)
	redirRec := httptest.NewRecorder()
	c.UIHandler().ServeHTTP(redirRec, redirReq)
	if got := redirRec.Header().Get("Location"); got != "/library?tab=1#top" {
		t.Errorf("internal redirect Location = %q, want /library?tab=1#top", got)
	}

	// External redirect is left intact.
	extReq := httptest.NewRequest(http.MethodGet, "https://connector.test/redirect-external", nil)
	extRec := httptest.NewRecorder()
	c.UIHandler().ServeHTTP(extRec, extReq)
	if got := extRec.Header().Get("Location"); got != "https://example.org/docs" {
		t.Errorf("external redirect Location = %q, want https://example.org/docs", got)
	}
}

func TestUIHandlerWebSocketUpgrade(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "expected upgrade", http.StatusBadRequest)
			return
		}
		if r.Header.Get("Cookie") != "" {
			http.Error(w, "cookie leaked", http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = rw.Flush()

		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = rw.WriteString("echo:" + line)
		_ = rw.Flush()
	}))
	t.Cleanup(upstream.Close)

	c, err := New(config.Suwayomi{URL: upstream.URL})
	if err != nil {
		t.Fatal(err)
	}
	proxySrv := httptest.NewServer(c.UIHandler())
	t.Cleanup(proxySrv.Close)

	conn, err := net.Dial("tcp", proxySrv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	_, err = io.WriteString(conn, "GET /api/graphql HTTP/1.1\r\nHost: connector.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nCookie: musubi_session=secret\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade status = %d, want 101", resp.StatusCode)
	}

	if _, err := io.WriteString(conn, "hello-suwayomi\n"); err != nil {
		t.Fatal(err)
	}
	got, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if got != "echo:hello-suwayomi\n" {
		t.Fatalf("upgraded echo = %q, want %q", got, "echo:hello-suwayomi\n")
	}
}

func TestUIHandlerHTTPSAndHTTP2Upgrade(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			if r.ProtoMajor != 1 {
				http.Error(w, "upgrade must use HTTP/1.1", http.StatusBadRequest)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			_ = rw.Flush()
			line, err := rw.ReadString('\n')
			if err != nil {
				return
			}
			_, _ = rw.WriteString("h1-echo:" + line)
			_ = rw.Flush()
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(r.Proto))
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	t.Cleanup(upstream.Close)

	// Warm up a transport so its TLSClientConfig already advertises h2 (matching
	// http.DefaultTransport after OIDC discovery runs before suwayomi.New).
	warm := upstream.Client().Transport.(*http.Transport).Clone()
	warm.ForceAttemptHTTP2 = true
	resp, err := (&http.Client{Transport: warm}).Get(upstream.URL + "/warmup")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	c, err := newWithTransport(config.Suwayomi{URL: upstream.URL}, warm)
	if err != nil {
		t.Fatal(err)
	}

	// Regular UI request succeeds over HTTPS/HTTP2 without malformed-response errors.
	rec := httptest.NewRecorder()
	c.UIHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://connector.test/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "HTTP/2.0" {
		t.Fatalf("HTTPS UI GET: status=%d body=%q, want 200 HTTP/2.0", rec.Code, rec.Body.String())
	}

	// WebSocket upgrade negotiates HTTP/1.1 and echoes bidirectionally.
	proxySrv := httptest.NewServer(c.UIHandler())
	t.Cleanup(proxySrv.Close)

	conn, err := net.Dial("tcp", proxySrv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	_, err = io.WriteString(conn, "GET /api/graphql HTTP/1.1\r\nHost: connector.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	upResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	if upResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("HTTPS WS upgrade status = %d, want 101", upResp.StatusCode)
	}
	if _, err := io.WriteString(conn, "ping\n"); err != nil {
		t.Fatal(err)
	}
	got, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if got != "h1-echo:ping\n" {
		t.Fatalf("HTTPS WS echo = %q, want %q", got, "h1-echo:ping\n")
	}
}
