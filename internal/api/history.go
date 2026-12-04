package api

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
	"google.golang.org/protobuf/proto"
)

type historyService struct{ *API }

// historyCursor is the sort key of the last entry on a page. The next page
// seeks past it, so entries read in between neither repeat nor go missing.
type historyCursor struct {
	readAt string
	id     int
}

func (c historyCursor) token() string {
	return base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "v1:%s:%d", c.readAt, c.id))
}

func parseHistoryCursor(token string) (historyCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return historyCursor{}, invalid("invalid page token")
	}
	parts := strings.Split(string(raw), ":")
	if len(parts) != 3 || parts[0] != "v1" {
		return historyCursor{}, invalid("invalid page token")
	}
	if _, err := strconv.ParseInt(parts[1], 10, 64); err != nil {
		return historyCursor{}, invalid("invalid page token")
	}
	id, err := strconv.Atoi(parts[2])
	if err != nil {
		return historyCursor{}, invalid("invalid page token")
	}
	return historyCursor{readAt: parts[1], id: id}, nil
}

func (s historyService) ListHistory(ctx context.Context, req *connect.Request[musubiv1.ListHistoryRequest]) (*connect.Response[musubiv1.ListHistoryResponse], error) {
	limit := pageSize(req.Msg.GetPageSize())

	var (
		nodes   []suwayomi.HistoryFields
		hasNext bool
	)
	if token := req.Msg.GetPageToken(); token == "" {
		data, err := suwayomi.History(ctx, s.gql, limit)
		if err != nil {
			return nil, upstream(err)
		}
		hasNext = data.Chapters.PageInfo.HasNextPage
		for _, c := range data.Chapters.Nodes {
			nodes = append(nodes, c.HistoryFields)
		}
	} else {
		cursor, err := parseHistoryCursor(token)
		if err != nil {
			return nil, err
		}
		data, err := suwayomi.HistoryAfter(ctx, s.gql, limit, cursor.readAt, cursor.id)
		if err != nil {
			return nil, upstream(err)
		}
		hasNext = data.Chapters.PageInfo.HasNextPage
		for _, c := range data.Chapters.Nodes {
			nodes = append(nodes, c.HistoryFields)
		}
	}

	resp := &musubiv1.ListHistoryResponse{}
	for _, c := range nodes {
		m := &c.Manga.MangaSummary
		resp.Entries = append(resp.Entries, &musubiv1.HistoryEntry{
			ChapterId:    proto.String(formatID(c.Id)),
			SeriesId:     proto.String(formatID(m.Id)),
			ChapterTitle: proto.String(c.Name),
			SeriesTitle:  proto.String(m.Title),
			Cover:        cover(m.ThumbnailUrl, m.ThumbnailUrlLastFetched, m.LastFetchedAt),
			ReadAt:       seconds(c.LastReadAt),
		})
	}
	if hasNext && len(nodes) > 0 {
		last := nodes[len(nodes)-1]
		resp.NextPageToken = proto.String(historyCursor{readAt: last.LastReadAt, id: last.Id}.token())
	}
	return connect.NewResponse(resp), nil
}

func (s historyService) DeleteHistoryEntries(_ context.Context, req *connect.Request[musubiv1.DeleteHistoryEntriesRequest]) (*connect.Response[musubiv1.DeleteHistoryEntriesResponse], error) {
	if _, err := parseIDs("chapter", req.Msg.GetChapterIds()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&musubiv1.DeleteHistoryEntriesResponse{}), nil
}

func (s historyService) ClearHistory(_ context.Context, _ *connect.Request[musubiv1.ClearHistoryRequest]) (*connect.Response[musubiv1.ClearHistoryResponse], error) {
	return connect.NewResponse(&musubiv1.ClearHistoryResponse{}), nil
}
