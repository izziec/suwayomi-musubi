package downloads

import (
	"context"
	"errors"
	"fmt"

	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

// SuwayomiUpstream adapts suwayomi.Client for chapter bundle assembly.
type SuwayomiUpstream struct {
	client *suwayomi.Client
}

func NewSuwayomiUpstream(client *suwayomi.Client) *SuwayomiUpstream {
	return &SuwayomiUpstream{client: client}
}

func (u *SuwayomiUpstream) FetchPages(ctx context.Context, chapterID int) ([]string, error) {
	data, err := suwayomi.FetchChapterPages(ctx, u.client.GraphQL(), chapterID)
	if err != nil {
		if hasTopLevelError(err, "fetchChapterPages") {
			chk, chkErr := suwayomi.ChapterDetails(ctx, u.client.GraphQL(), chapterID)
			if hasTopLevelError(chkErr, "chapter") || (chkErr == nil && chk.Chapter.Id != chapterID) {
				return nil, fmt.Errorf("%w: chapter %d", ErrNotFound, chapterID)
			}
		}
		return nil, fmt.Errorf("%w: %v", ErrUpstream, err)
	}
	if data.FetchChapterPages == nil || len(data.FetchChapterPages.Pages) == 0 {
		return nil, fmt.Errorf("%w: empty page list for chapter %d", ErrUpstream, chapterID)
	}
	return data.FetchChapterPages.Pages, nil
}

func (u *SuwayomiUpstream) FetchImage(ctx context.Context, path string) ([]byte, error) {
	data, err := u.client.FetchImage(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUpstream, err)
	}
	return data, nil
}

func hasTopLevelError(err error, field string) bool {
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
