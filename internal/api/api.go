// Package api implements the Musubi API by translating it to Suwayomi's
// GraphQL API.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"github.com/Khan/genqlient/graphql"
	"github.com/izziec/suwayomi-musubi/gen/musubi/v1/musubiv1connect"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

const (
	defaultPageSize = 50
	maxPageSize     = 500
	maxRequestBytes = 1 << 20
)

var errEmptyResponse = errors.New("empty response from Suwayomi")

type Downloader interface {
	IssueDownloads(ctx context.Context, chapterIDs []int) ([]string, error)
}

type Option func(*API)

func WithDownloader(d Downloader) Option {
	return func(a *API) { a.downloads = d }
}

type API struct {
	gql       graphql.Client
	languages []string
	downloads Downloader
	now       func() time.Time
	sync      *syncer
	refreshes refreshTracker
}

// New serves the Musubi API from Suwayomi. Only sources in languages are listed as catalogs; empty lists
// every source.
func New(gql graphql.Client, languages []string, opts ...Option) *API {
	a := &API{gql: gql, languages: languages, now: time.Now}
	for _, opt := range opts {
		opt(a)
	}
	a.sync = newSyncer(a.snapshot, a.refreshState, a.now)
	return a
}

type Route struct {
	Path    string
	Handler http.Handler
}

// Routes returns the Connect handlers, each to be mounted at its path prefix.
func (a *API) Routes() []Route {
	opts := []connect.HandlerOption{
		connect.WithInterceptors(errorLogger{}),
		connect.WithReadMaxBytes(maxRequestBytes),
	}
	var routes []Route
	add := func(path string, h http.Handler) {
		routes = append(routes, Route{Path: path, Handler: h})
	}
	add(musubiv1connect.NewMetadataServiceHandler(metadataService{a}, opts...))
	add(musubiv1connect.NewSyncServiceHandler(a.sync, opts...))
	add(musubiv1connect.NewLibraryServiceHandler(libraryService{a}, opts...))
	add(musubiv1connect.NewSeriesServiceHandler(seriesService{a}, opts...))
	add(musubiv1connect.NewHistoryServiceHandler(historyService{a}, opts...))
	add(musubiv1connect.NewCatalogServiceHandler(catalogService{a}, opts...))
	return routes
}

// upstream turns a failed Suwayomi request into a Connect error.
func upstream(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return connect.NewError(connect.CodeCanceled, err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	}
	var netErr net.Error
	var httpErr *graphql.HTTPError
	if errors.As(err, &netErr) || errors.As(err, &httpErr) {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("suwayomi unavailable: %w", err))
	}
	return connect.NewError(connect.CodeInternal, err)
}

// sourceUpstream turns a failure while fetching from a manga source in Suwayomi
// into UNAVAILABLE so clients know the source, rather than the connector, failed.
func sourceUpstream(err error) error {
	var list gqlerror.List
	if errors.As(err, &list) {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("source unavailable: %w", err))
	}
	return upstream(err)
}

// missing reports whether err is Suwayomi failing to find the object at the
// top-level field, which it signals by returning null for a non-null field.
func missing(err error, field string) bool {
	var list gqlerror.List
	if !errors.As(err, &list) {
		return false
	}
	for _, e := range list {
		if len(e.Path) == 1 && e.Path.String() == field {
			return true
		}
	}
	return false
}

func notFound(what string) error {
	return connect.NewError(connect.CodeNotFound, fmt.Errorf("%s not found", what))
}

func invalid(format string, args ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, args...))
}

// parseID reads one of the decimal IDs the connector hands out.
func parseID(kind, id string) (int, error) {
	n, err := strconv.Atoi(id)
	if err != nil || n < 0 || strconv.Itoa(n) != id {
		return 0, invalid("invalid %s ID %q", kind, id)
	}
	return n, nil
}

func parseIDs(kind string, ids []string) ([]int, error) {
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		n, err := parseID(kind, id)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

func formatID(n int) string {
	return strconv.Itoa(n)
}

// pageSize bounds a requested page size.
func pageSize(size uint32) int {
	if size == 0 {
		return defaultPageSize
	}
	return min(int(size), maxPageSize)
}

type errorLogger struct{}

func (errorLogger) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		resp, err := next(ctx, req)
		logError(req.Spec().Procedure, err)
		return resp, err
	}
}

func (errorLogger) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (errorLogger) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		err := next(ctx, conn)
		logError(conn.Spec().Procedure, err)
		return err
	}
}

func logError(procedure string, err error) {
	if err == nil {
		return
	}
	switch connect.CodeOf(err) {
	case connect.CodeInternal, connect.CodeUnavailable, connect.CodeUnknown:
		slog.Error("request failed", "procedure", procedure, "error", err)
	}
}
