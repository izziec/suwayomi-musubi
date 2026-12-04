package api

import (
	"context"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
	"google.golang.org/protobuf/proto"
)

const (
	listingPopular = "popular"
	listingLatest  = "latest"
)

// Suwayomi language codes that do not name one language.
var multiLanguage = map[string]bool{"all": true, "multi": true, "other": true, "localsourcelang": true}

// offers reports whether sources in lang are listed. A configured language without a region also matches
// its regional variants, so "pt" matches "pt-BR".
func (a *API) offers(lang string) bool {
	if len(a.languages) == 0 || multiLanguage[lang] {
		return true
	}
	primary, _, _ := strings.Cut(lang, "-")
	for _, configured := range a.languages {
		if strings.EqualFold(configured, lang) || strings.EqualFold(configured, primary) {
			return true
		}
	}
	return false
}

type catalogService struct{ *API }

// catalogs lists the sources offered as catalogs. Sources left out stay usable through Browse and
// GetCatalogFilters, since library series keep their catalog.
func (a *API) catalogs(ctx context.Context) ([]*musubiv1.Catalog, error) {
	data, err := suwayomi.Sources(ctx, a.gql)
	if err != nil {
		return nil, err
	}

	var out []*musubiv1.Catalog
	for _, src := range data.Sources.Nodes {
		if !a.offers(src.Lang) {
			continue
		}
		title := src.DisplayName
		if title == "" {
			title = src.Name
		}
		catalog := &musubiv1.Catalog{
			Id:         proto.String(src.Id),
			Title:      proto.String(title),
			Icon:       image(src.IconUrl),
			Listings:   []*musubiv1.Listing{listing(listingPopular, "Popular")},
			Searchable: proto.Bool(true),
			HasFilters: proto.Bool(true),
		}
		if src.SupportsLatest {
			catalog.Listings = append(catalog.Listings, listing(listingLatest, "Latest"))
		}
		out = append(out, catalog)
	}
	return out, nil
}

func listing(id, title string) *musubiv1.Listing {
	return &musubiv1.Listing{Id: proto.String(id), Title: proto.String(title)}
}

func (s catalogService) rawFilters(ctx context.Context, id string) ([]rawFilter, error) {
	if id == "" {
		return nil, notFound("catalog")
	}
	data, err := suwayomi.SourceFilters(ctx, s.gql, id)
	if missing(err, "source") {
		return nil, notFound("catalog")
	}
	if err != nil {
		return nil, upstream(err)
	}
	if data.Source.Id != id {
		return nil, notFound("catalog")
	}
	return sourceFilters(data.Source.Filters), nil
}

func (s catalogService) GetCatalogFilters(ctx context.Context, req *connect.Request[musubiv1.GetCatalogFiltersRequest]) (*connect.Response[musubiv1.GetCatalogFiltersResponse], error) {
	filters, err := s.rawFilters(ctx, req.Msg.GetCatalogId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&musubiv1.GetCatalogFiltersResponse{
		FilterGroups: filterGroups(filters),
	}), nil
}

func (s catalogService) Browse(ctx context.Context, req *connect.Request[musubiv1.BrowseRequest]) (*connect.Response[musubiv1.BrowseResponse], error) {
	catalogID := req.Msg.GetCatalogId()
	if catalogID == "" {
		return nil, notFound("catalog")
	}

	pageNumber := 1
	if token := req.Msg.GetPageToken(); token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < 1 {
			return nil, invalid("invalid page token")
		}
		pageNumber = n
	}

	var (
		kind         suwayomi.FetchSourceMangaType
		query        *string
		filters      []suwayomi.FilterChangeInput
		knownCatalog bool
	)
	switch mode := req.Msg.Mode.(type) {
	case *musubiv1.BrowseRequest_ListingId:
		switch mode.ListingId {
		case listingPopular:
			kind = suwayomi.FetchSourceMangaTypePopular
		case listingLatest:
			kind = suwayomi.FetchSourceMangaTypeLatest
		default:
			return nil, invalid("unknown listing %q", mode.ListingId)
		}
	case *musubiv1.BrowseRequest_Search:
		kind = suwayomi.FetchSourceMangaTypeSearch
		query = proto.String(mode.Search.GetQuery())
		if values := mode.Search.GetFilters(); len(values) > 0 {
			current, err := s.rawFilters(ctx, catalogID)
			if err != nil {
				return nil, err
			}
			knownCatalog = true
			if filters, err = filterChanges(values, current); err != nil {
				return nil, err
			}
		}
	default:
		return nil, invalid("a listing or search is required")
	}

	data, err := suwayomi.FetchSourceManga(ctx, s.gql, catalogID, kind, pageNumber, query, filters)
	if err != nil {
		if !knownCatalog && missing(err, "fetchSourceManga") {
			if _, chkErr := s.rawFilters(ctx, catalogID); connect.CodeOf(chkErr) == connect.CodeNotFound {
				return nil, chkErr
			}
		}
		return nil, sourceUpstream(err)
	}
	if data.FetchSourceManga == nil {
		return nil, upstream(errEmptyResponse)
	}

	resp := &musubiv1.BrowseResponse{}
	for _, m := range data.FetchSourceManga.Mangas {
		resp.Entries = append(resp.Entries, &musubiv1.CatalogEntry{
			SeriesId: proto.String(formatID(m.Id)),
			Title:    proto.String(m.Title),
			Cover:    cover(m.ThumbnailUrl, m.ThumbnailUrlLastFetched, m.LastFetchedAt),
		})
	}
	if data.FetchSourceManga.HasNextPage {
		resp.NextPageToken = proto.String(strconv.Itoa(pageNumber + 1))
	}
	return connect.NewResponse(resp), nil
}
