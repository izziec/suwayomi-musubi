package api

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
	"google.golang.org/protobuf/proto"
)

// Large updates are sent in chunks to keep each request bounded.
const updateChunk = 500

type seriesService struct{ *API }

func (s seriesService) GetSeries(ctx context.Context, req *connect.Request[musubiv1.GetSeriesRequest]) (*connect.Response[musubiv1.GetSeriesResponse], error) {
	id, err := parseID("series", req.Msg.GetSeriesId())
	if err != nil {
		return nil, err
	}
	details, err := s.details(ctx, id, false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&musubiv1.GetSeriesResponse{Details: details}), nil
}

func (s seriesService) RefreshSeries(ctx context.Context, req *connect.Request[musubiv1.RefreshSeriesRequest]) (*connect.Response[musubiv1.RefreshSeriesResponse], error) {
	id, err := parseID("series", req.Msg.GetSeriesId())
	if err != nil {
		return nil, err
	}
	details, err := s.details(ctx, id, true)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&musubiv1.RefreshSeriesResponse{Details: details}), nil
}

// details reads a series with its chapters, fetching from the source first
// when refresh is set or Suwayomi has never fetched them.
func (s seriesService) details(ctx context.Context, id int, refresh bool) (*musubiv1.SeriesDetails, error) {
	data, err := s.read(ctx, id)
	if err != nil {
		return nil, err
	}

	// Suwayomi only knows what it has fetched from the source. A series found by browsing has neither its
	// details nor its chapters until something asks for them.
	fetchManga := refresh || !data.Manga.Initialized
	fetchChapters := refresh || data.Manga.ChaptersLastFetchedAt == nil || *data.Manga.ChaptersLastFetchedAt == "0"
	if fetchManga || fetchChapters {
		if _, err := suwayomi.FetchSeries(ctx, s.gql, id, fetchManga, fetchChapters); err != nil {
			return nil, sourceUpstream(err)
		}
		if data, err = s.read(ctx, id); err != nil {
			return nil, err
		}
		if data.Manga.InLibrary {
			s.sync.invalidate()
		}
	}

	details := &musubiv1.SeriesDetails{Series: series(&data.Manga.MangaFields)}
	for i := range data.Chapters.Nodes {
		c := &data.Chapters.Nodes[i].ChapterFields
		details.Chapters = append(details.Chapters, chapter(c))
		if st := chapterState(c); !isDefaultChapterState(st) {
			details.ChapterStates = append(details.ChapterStates, st)
		}
	}
	return details, nil
}

func (s seriesService) read(ctx context.Context, id int) (*suwayomi.SeriesDetailsResponse, error) {
	data, err := suwayomi.SeriesDetails(ctx, s.gql, id)
	if missing(err, "manga") {
		return nil, notFound("series")
	}
	if err != nil {
		return nil, upstream(err)
	}
	if data.Manga.Id != id {
		return nil, notFound("series")
	}
	return data, nil
}

func (s seriesService) GetChapter(ctx context.Context, req *connect.Request[musubiv1.GetChapterRequest]) (*connect.Response[musubiv1.GetChapterResponse], error) {
	id, err := parseID("chapter", req.Msg.GetChapterId())
	if err != nil {
		return nil, err
	}
	data, err := suwayomi.ChapterDetails(ctx, s.gql, id)
	if missing(err, "chapter") {
		return nil, notFound("chapter")
	}
	if err != nil {
		return nil, upstream(err)
	}
	if data.Chapter.Id != id {
		return nil, notFound("chapter")
	}
	resp := &musubiv1.GetChapterResponse{
		Chapter: chapter(&data.Chapter.ChapterFields),
	}
	if st := chapterState(&data.Chapter.ChapterFields); !isDefaultChapterState(st) {
		resp.ChapterState = st
	}
	return connect.NewResponse(resp), nil
}

func (s seriesService) ListPages(ctx context.Context, req *connect.Request[musubiv1.ListPagesRequest]) (*connect.Response[musubiv1.ListPagesResponse], error) {
	id, err := parseID("chapter", req.Msg.GetChapterId())
	if err != nil {
		return nil, err
	}
	data, err := suwayomi.FetchChapterPages(ctx, s.gql, id)
	if err != nil {
		if missing(err, "fetchChapterPages") {
			if chk, chkErr := suwayomi.ChapterDetails(ctx, s.gql, id); missing(chkErr, "chapter") || (chkErr == nil && chk.Chapter.Id != id) {
				return nil, notFound("chapter")
			}
		}
		return nil, sourceUpstream(err)
	}
	if data.FetchChapterPages == nil {
		return nil, upstream(errEmptyResponse)
	}
	resp := &musubiv1.ListPagesResponse{}
	for _, path := range data.FetchChapterPages.Pages {
		resp.Pages = append(resp.Pages, &musubiv1.Page{Image: image(path)})
	}
	return connect.NewResponse(resp), nil
}

func (s seriesService) CreateChapterDownloads(ctx context.Context, req *connect.Request[musubiv1.CreateChapterDownloadsRequest]) (*connect.Response[musubiv1.CreateChapterDownloadsResponse], error) {
	if s.downloads == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("chapter downloads not configured"))
	}
	rawIDs := req.Msg.GetChapterIds()
	if len(rawIDs) == 0 {
		return nil, invalid("chapter_ids must not be empty")
	}
	ids, err := parseIDs("chapter", rawIDs)
	if err != nil {
		return nil, err
	}
	if err := chunked(uniqueIDs(ids), func(chunk []int) error {
		data, err := suwayomi.ExistingChapters(ctx, s.gql, chunk)
		if err != nil {
			return upstream(err)
		}
		if len(data.Chapters.Nodes) < len(chunk) {
			return notFound("chapter")
		}
		return nil
	}); err != nil {
		return nil, err
	}
	paths, err := s.downloads.IssueDownloads(ctx, ids)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	resp := &musubiv1.CreateChapterDownloadsResponse{
		Downloads: make([]*musubiv1.ChapterDownload, len(rawIDs)),
	}
	for i := range rawIDs {
		resp.Downloads[i] = &musubiv1.ChapterDownload{
			ChapterId:    proto.String(rawIDs[i]),
			DownloadPath: proto.String(paths[i]),
		}
	}
	return connect.NewResponse(resp), nil
}

func (s seriesService) SetSeriesRead(ctx context.Context, req *connect.Request[musubiv1.SetSeriesReadRequest]) (*connect.Response[musubiv1.SetSeriesReadResponse], error) {
	id, err := parseID("series", req.Msg.GetSeriesId())
	if err != nil {
		return nil, err
	}
	data, err := suwayomi.SeriesChapters(ctx, s.gql, id)
	if missing(err, "manga") {
		return nil, notFound("series")
	}
	if err != nil {
		return nil, upstream(err)
	}
	if data.Manga.Id != id {
		return nil, notFound("series")
	}
	ids := make([]int, 0, len(data.Chapters.Nodes))
	for _, c := range data.Chapters.Nodes {
		ids = append(ids, c.Id)
	}
	states, err := s.setRead(ctx, ids, req.Msg.GetRead())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&musubiv1.SetSeriesReadResponse{ChapterStates: states}), nil
}

func (s seriesService) SetChapterProgress(ctx context.Context, req *connect.Request[musubiv1.SetChapterProgressRequest]) (*connect.Response[musubiv1.SetChapterProgressResponse], error) {
	id, err := parseID("chapter", req.Msg.GetChapterId())
	if err != nil {
		return nil, err
	}
	data, err := suwayomi.SetProgress(ctx, s.gql, id, int(req.Msg.GetPageIndex()))
	if missing(err, "updateChapter") {
		return nil, notFound("chapter")
	}
	if err != nil {
		return nil, upstream(err)
	}
	if data.UpdateChapter == nil {
		return nil, upstream(errEmptyResponse)
	}
	ch := data.UpdateChapter.Chapter.ChapterFields
	s.sync.updateChapters([]suwayomi.ChapterFields{ch})
	return connect.NewResponse(&musubiv1.SetChapterProgressResponse{
		ChapterState: chapterState(&ch),
	}), nil
}

func (s seriesService) SetChaptersRead(ctx context.Context, req *connect.Request[musubiv1.SetChaptersReadRequest]) (*connect.Response[musubiv1.SetChaptersReadResponse], error) {
	ids, err := parseIDs("chapter", req.Msg.GetChapterIds())
	if err != nil {
		return nil, err
	}
	states, err := s.setRead(ctx, ids, req.Msg.GetRead())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&musubiv1.SetChaptersReadResponse{ChapterStates: states}), nil
}

func (s seriesService) setRead(ctx context.Context, ids []int, read bool) ([]*musubiv1.ChapterState, error) {
	ids = uniqueIDs(ids)
	var (
		states  []*musubiv1.ChapterState
		updated []suwayomi.ChapterFields
	)
	err := chunked(ids, func(chunk []int) error {
		if read {
			data, err := suwayomi.SetRead(ctx, s.gql, chunk)
			if missing(err, "updateChapters") {
				return notFound("chapter")
			}
			if err != nil {
				return upstream(err)
			}
			if data.UpdateChapters == nil {
				return upstream(errEmptyResponse)
			}
			for i := range data.UpdateChapters.Chapters {
				c := data.UpdateChapters.Chapters[i].ChapterFields
				updated = append(updated, c)
				states = append(states, chapterState(&c))
			}
			if len(data.UpdateChapters.Chapters) < len(chunk) {
				return notFound("chapter")
			}
			return nil
		}
		data, err := suwayomi.SetUnread(ctx, s.gql, chunk)
		if missing(err, "updateChapters") {
			return notFound("chapter")
		}
		if err != nil {
			return upstream(err)
		}
		if data.UpdateChapters == nil {
			return upstream(errEmptyResponse)
		}
		for i := range data.UpdateChapters.Chapters {
			c := data.UpdateChapters.Chapters[i].ChapterFields
			updated = append(updated, c)
			states = append(states, chapterState(&c))
		}
		if len(data.UpdateChapters.Chapters) < len(chunk) {
			return notFound("chapter")
		}
		return nil
	})
	if err != nil {
		if len(ids) > 0 {
			s.sync.invalidate()
		}
		return nil, err
	}
	s.sync.updateChapters(updated)
	return states, nil
}

func (s seriesService) SetChaptersBookmarked(ctx context.Context, req *connect.Request[musubiv1.SetChaptersBookmarkedRequest]) (*connect.Response[musubiv1.SetChaptersBookmarkedResponse], error) {
	ids, err := parseIDs("chapter", req.Msg.GetChapterIds())
	if err != nil {
		return nil, err
	}
	ids = uniqueIDs(ids)
	resp := &musubiv1.SetChaptersBookmarkedResponse{}
	var updated []suwayomi.ChapterFields
	err = chunked(ids, func(chunk []int) error {
		data, err := suwayomi.SetBookmarked(ctx, s.gql, chunk, req.Msg.GetBookmarked())
		if missing(err, "updateChapters") {
			return notFound("chapter")
		}
		if err != nil {
			return upstream(err)
		}
		if data.UpdateChapters == nil {
			return upstream(errEmptyResponse)
		}
		for i := range data.UpdateChapters.Chapters {
			c := data.UpdateChapters.Chapters[i].ChapterFields
			updated = append(updated, c)
			resp.ChapterStates = append(resp.ChapterStates, chapterState(&c))
		}
		if len(data.UpdateChapters.Chapters) < len(chunk) {
			return notFound("chapter")
		}
		return nil
	})
	if err != nil {
		if len(ids) > 0 {
			s.sync.invalidate()
		}
		return nil, err
	}
	s.sync.updateChapters(updated)
	return connect.NewResponse(resp), nil
}

func uniqueIDs(ids []int) []int {
	seen := make(map[int]struct{}, len(ids))
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

func chunked(ids []int, fn func([]int) error) error {
	for start := 0; start < len(ids); start += updateChunk {
		if err := fn(ids[start:min(start+updateChunk, len(ids))]); err != nil {
			return err
		}
	}
	return nil
}
