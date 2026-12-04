package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/izziec/suwayomi-musubi/internal/api"
	"github.com/izziec/suwayomi-musubi/internal/auth"
	"github.com/izziec/suwayomi-musubi/internal/config"
	"github.com/izziec/suwayomi-musubi/internal/downloads"
	"golang.org/x/sync/errgroup"
)

const (
	shutdownTimeout   = 5 * time.Second
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 2 * time.Minute
)

type Server struct {
	cfg       *config.Config
	auth      *auth.Authenticator
	downloads *downloads.Manager
	router    chi.Router
}

// New serves OAuth metadata at /.well-known/oauth-authorization-server, sign-in
// under /auth, token-protected downloads under /downloads, and the Musubi API
// and images to signed-in clients. When cfg.Suwayomi.ProxyUI is enabled and ui
// is non-nil, cookie-authenticated browser requests to /api/v1/* and all
// remaining paths are proxied to Suwayomi's web UI.
func New(cfg *config.Config, a *auth.Authenticator, routes []api.Route, images http.Handler, dl *downloads.Manager, ui http.Handler) *Server {
	r := chi.NewRouter()
	r.Get(auth.MetadataPath, a.HandleMetadata)
	r.Mount("/auth", a.Router())
	if dl != nil {
		r.Handle("/downloads/*", dl.Handler())
	}

	r.Group(func(r chi.Router) {
		r.Use(a.Middleware)
		for _, route := range routes {
			r.Handle(route.Path+"*", route.Handler)
		}
	})

	bearerImages := a.Middleware(images)
	if cfg.Suwayomi.ProxyUI && ui != nil {
		browserUI := a.BrowserMiddleware(ui)
		r.Handle("/api/v1/*", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Suwayomi's WebUI attaches its own Authorization header to image and REST
			// fetches whenever the upstream server has auth enabled, so the header cannot
			// identify the caller; a browser session cookie can (Musubi clients never
			// send one).
			if a.HasBrowserSession(r) {
				browserUI.ServeHTTP(w, r)
				return
			}
			bearerImages.ServeHTTP(w, r)
		}))
		r.Handle("/*", browserUI)
	} else {
		r.Handle("/api/v1/*", bearerImages)
	}

	return &Server{cfg: cfg, auth: a, downloads: dl, router: r}
}

func (s *Server) Run(ctx context.Context) error {
	eg, ctx := errgroup.WithContext(ctx)

	srv := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", s.cfg.Server.Host, s.cfg.Server.Port),
		Handler:           s.router,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
	}

	eg.Go(func() error {
		err := srv.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})

	eg.Go(func() error {
		return s.auth.RunCleanup(ctx)
	})

	if s.downloads != nil {
		eg.Go(func() error {
			return s.downloads.RunCleanup(ctx)
		})
	}

	eg.Go(func() error {
		<-ctx.Done()

		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		return srv.Shutdown(ctx)
	})

	slog.Info("Server running", "host", s.cfg.Server.Host, "port", s.cfg.Server.Port)

	return eg.Wait()
}
