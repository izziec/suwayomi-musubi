package api

import (
	"context"
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect"
	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
)

type libraryService struct{ *API }

func (s libraryService) SetInLibrary(ctx context.Context, req *connect.Request[musubiv1.SetInLibraryRequest]) (*connect.Response[musubiv1.SetInLibraryResponse], error) {
	id, err := parseID("series", req.Msg.GetSeriesId())
	if err != nil {
		return nil, err
	}
	data, err := suwayomi.SetInLibrary(ctx, s.gql, id, req.Msg.GetInLibrary())
	if missing(err, "updateManga") {
		return nil, notFound("series")
	}
	if err != nil {
		return nil, upstream(err)
	}
	if data.UpdateManga == nil {
		return nil, upstream(errEmptyResponse)
	}
	s.sync.invalidate()
	return connect.NewResponse(&musubiv1.SetInLibraryResponse{}), nil
}

func (s libraryService) SetCategoryMembership(ctx context.Context, req *connect.Request[musubiv1.SetCategoryMembershipRequest]) (*connect.Response[musubiv1.SetCategoryMembershipResponse], error) {
	ids, err := parseIDs("series", req.Msg.GetSeriesIds())
	if err != nil {
		return nil, err
	}
	categoryID, err := parseCategoryID(req.Msg.GetCategoryId())
	if err != nil {
		return nil, err
	}

	if len(ids) == 0 {
		return connect.NewResponse(&musubiv1.SetCategoryMembershipResponse{}), nil
	}
	if req.Msg.GetInCategory() {
		data, err := suwayomi.AddToCategory(ctx, s.gql, ids, categoryID)
		if missing(err, "updateMangasCategories") {
			return nil, notFound("category")
		}
		if err != nil {
			return nil, upstream(err)
		}
		if data.UpdateMangasCategories == nil {
			return nil, upstream(errEmptyResponse)
		}
	} else {
		data, err := suwayomi.RemoveFromCategory(ctx, s.gql, ids, categoryID)
		if missing(err, "updateMangasCategories") {
			return nil, notFound("category")
		}
		if err != nil {
			return nil, upstream(err)
		}
		if data.UpdateMangasCategories == nil {
			return nil, upstream(errEmptyResponse)
		}
	}
	s.sync.invalidate()
	return connect.NewResponse(&musubiv1.SetCategoryMembershipResponse{}), nil
}

// CreateCategory succeeds without creating a second category when the name is
// already taken.
func (s libraryService) CreateCategory(ctx context.Context, req *connect.Request[musubiv1.CreateCategoryRequest]) (*connect.Response[musubiv1.CreateCategoryResponse], error) {
	name := strings.TrimSpace(req.Msg.GetName())
	if name == "" {
		return nil, invalid("a category needs a name")
	}
	existing, err := s.categories(ctx)
	if err != nil {
		return nil, upstream(err)
	}
	for _, c := range existing {
		if c.GetName() == name {
			return connect.NewResponse(&musubiv1.CreateCategoryResponse{}), nil
		}
	}

	data, err := suwayomi.CreateCategory(ctx, s.gql, name)
	if err != nil {
		return nil, upstream(err)
	}
	if data.CreateCategory == nil {
		return nil, upstream(errEmptyResponse)
	}
	s.sync.invalidate()
	return connect.NewResponse(&musubiv1.CreateCategoryResponse{}), nil
}

func (s libraryService) RenameCategory(ctx context.Context, req *connect.Request[musubiv1.RenameCategoryRequest]) (*connect.Response[musubiv1.RenameCategoryResponse], error) {
	id, err := parseCategoryID(req.Msg.GetCategoryId())
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(req.Msg.GetName())
	if name == "" {
		return nil, invalid("a category needs a name")
	}
	existing, err := s.categories(ctx)
	if err != nil {
		return nil, upstream(err)
	}
	for _, c := range existing {
		if c.GetName() == name && c.GetId() != formatID(id) {
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("another category has that name"))
		}
	}

	data, err := suwayomi.RenameCategory(ctx, s.gql, id, name)
	if missing(err, "updateCategory") {
		return nil, notFound("category")
	}
	if err != nil {
		return nil, upstream(err)
	}
	if data.UpdateCategory == nil {
		return nil, upstream(errEmptyResponse)
	}
	s.sync.invalidate()
	return connect.NewResponse(&musubiv1.RenameCategoryResponse{}), nil
}

func (s libraryService) DeleteCategory(ctx context.Context, req *connect.Request[musubiv1.DeleteCategoryRequest]) (*connect.Response[musubiv1.DeleteCategoryResponse], error) {
	id, err := parseCategoryID(req.Msg.GetCategoryId())
	if err != nil {
		return nil, err
	}
	_, err = suwayomi.DeleteCategory(ctx, s.gql, id)
	if missing(err, "deleteCategory") {
		return nil, notFound("category")
	}
	if err != nil {
		return nil, upstream(err)
	}
	s.sync.invalidate()
	return connect.NewResponse(&musubiv1.DeleteCategoryResponse{}), nil
}

func (s libraryService) ReorderCategories(ctx context.Context, req *connect.Request[musubiv1.ReorderCategoriesRequest]) (*connect.Response[musubiv1.ReorderCategoriesResponse], error) {
	for _, id := range req.Msg.GetCategoryIds() {
		if _, err := parseCategoryID(id); err != nil {
			return nil, err
		}
	}
	existing, err := s.categories(ctx)
	if err != nil {
		return nil, upstream(err)
	}
	known := make(map[string]bool, len(existing))
	for _, c := range existing {
		known[c.GetId()] = true
	}

	var order []string
	for _, id := range req.Msg.GetCategoryIds() {
		if !known[id] {
			return nil, notFound("category")
		}
		if !slices.Contains(order, id) {
			order = append(order, id)
		}
	}
	for _, c := range existing {
		if !slices.Contains(order, c.GetId()) {
			order = append(order, c.GetId())
		}
	}

	// Moving each category to its place in turn, front to back, leaves the ones already placed where
	// they are. Positions start at 1; the default category holds 0.
	for i, id := range order {
		n, _ := parseID("category", id)
		if _, err := suwayomi.MoveCategory(ctx, s.gql, n, i+1); err != nil {
			s.sync.invalidate()
			return nil, upstream(err)
		}
	}
	s.sync.invalidate()
	return connect.NewResponse(&musubiv1.ReorderCategoriesResponse{}), nil
}

func (s libraryService) RefreshLibrary(ctx context.Context, _ *connect.Request[musubiv1.RefreshLibraryRequest]) (*connect.Response[musubiv1.RefreshLibraryResponse], error) {
	refresh, err := s.refreshState(ctx)
	if err != nil {
		return nil, upstream(err)
	}
	if !refresh.GetRunning() {
		if _, err := suwayomi.UpdateLibrary(ctx, s.gql); err != nil {
			return nil, upstream(err)
		}
		s.refreshes.start(s.now())
		if refresh, err = s.refreshState(ctx); err != nil {
			return nil, upstream(err)
		}
	}
	s.sync.setRefresh(refresh)
	s.sync.invalidate()
	return connect.NewResponse(&musubiv1.RefreshLibraryResponse{}), nil
}

// parseCategoryID rejects the default category, which the Musubi API does not
// expose.
func parseCategoryID(id string) (int, error) {
	n, err := parseID("category", id)
	if err != nil {
		return 0, err
	}
	if n == defaultCategoryID {
		return 0, notFound("category")
	}
	return n, nil
}
