package api

import (
	"net/url"
	"strconv"
	"time"

	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The default category holds manga with no category, which the Musubi API
// represents as an empty category list.
const defaultCategoryID = 0

func series(m *suwayomi.MangaFields) *musubiv1.Series {
	s := &musubiv1.Series{
		Id:        proto.String(formatID(m.Id)),
		Title:     proto.String(m.Title),
		Genres:    m.Genre,
		Cover:     cover(m.ThumbnailUrl, m.ThumbnailUrlLastFetched, m.LastFetchedAt),
		CatalogId: proto.String(m.SourceId),
	}
	if m.Description != nil && *m.Description != "" {
		s.Summary = m.Description
	}
	if m.RealUrl != nil && *m.RealUrl != "" {
		s.Links = []string{*m.RealUrl}
	}
	if status, ok := publicationStatus[m.Status]; ok {
		s.Status = status.Enum()
	}
	if m.Author != nil && *m.Author != "" {
		s.Credits = append(s.Credits, credit(*m.Author, musubiv1.Credit_ROLE_WRITER))
	}
	if m.Artist != nil && *m.Artist != "" {
		s.Credits = append(s.Credits, credit(*m.Artist, musubiv1.Credit_ROLE_PENCILLER))
	}
	return s
}

// libraryEntry is nil for a manga outside the library.
func libraryEntry(m *suwayomi.MangaFields) *musubiv1.LibraryEntry {
	if !m.InLibrary {
		return nil
	}
	entry := &musubiv1.LibraryEntry{
		SeriesId: proto.String(formatID(m.Id)),
		AddedAt:  seconds(m.InLibraryAt),
	}
	for _, c := range m.Categories.Nodes {
		if c.Id != defaultCategoryID {
			entry.CategoryIds = append(entry.CategoryIds, formatID(c.Id))
		}
	}
	return entry
}

var publicationStatus = map[suwayomi.MangaStatus]musubiv1.PublicationStatus{
	suwayomi.MangaStatusOngoing:            musubiv1.PublicationStatus_PUBLICATION_STATUS_ONGOING,
	suwayomi.MangaStatusCompleted:          musubiv1.PublicationStatus_PUBLICATION_STATUS_COMPLETED,
	suwayomi.MangaStatusPublishingFinished: musubiv1.PublicationStatus_PUBLICATION_STATUS_COMPLETED,
	suwayomi.MangaStatusCancelled:          musubiv1.PublicationStatus_PUBLICATION_STATUS_CANCELLED,
	suwayomi.MangaStatusOnHiatus:           musubiv1.PublicationStatus_PUBLICATION_STATUS_HIATUS,
}

func credit(name string, role musubiv1.Credit_Role) *musubiv1.Credit {
	return &musubiv1.Credit{Name: proto.String(name), Role: role.Enum()}
}

// chapter leaves out the page count: Suwayomi only learns it when a chapter is
// opened, so sending it would change the chapter every time someone reads it.
func chapter(c *suwayomi.ChapterFields) *musubiv1.Chapter {
	ch := &musubiv1.Chapter{
		Id:          proto.String(formatID(c.Id)),
		SeriesId:    proto.String(formatID(c.MangaId)),
		Title:       proto.String(c.Name),
		SortKey:     proto.Float64(float64(c.SourceOrder)),
		PublishedAt: milliseconds(c.UploadDate),
		AddedAt:     seconds(c.FetchedAt),
	}
	if c.ChapterNumber >= 0 {
		ch.Number = proto.Float64(c.ChapterNumber)
	}
	if c.Scanlator != nil && *c.Scanlator != "" {
		ch.Caption = c.Scanlator
	}
	if c.RealUrl != nil && *c.RealUrl != "" {
		ch.Links = []string{*c.RealUrl}
	}
	return ch
}

func chapterState(c *suwayomi.ChapterFields) *musubiv1.ChapterState {
	return &musubiv1.ChapterState{
		ChapterId:     proto.String(formatID(c.Id)),
		Read:          proto.Bool(c.IsRead),
		Bookmarked:    proto.Bool(c.IsBookmarked),
		LastPageIndex: proto.Uint32(uint32(max(c.LastPageRead, 0))),
		LastReadAt:    seconds(c.LastReadAt),
	}
}

func isDefaultChapterState(s *musubiv1.ChapterState) bool {
	return !s.GetRead() && !s.GetBookmarked() && s.GetLastPageIndex() == 0 && s.GetLastReadAt() == nil
}

func category(c *suwayomi.CategoryFields) *musubiv1.Category {
	return &musubiv1.Category{
		Id:        proto.String(formatID(c.Id)),
		Name:      proto.String(c.Name),
		SortOrder: proto.Int32(int32(c.Order)),
	}
}

// cover adds the time the thumbnail was last fetched to its path, so the path
// changes whenever the image does. Suwayomi does not always record that time;
// the manga's last refresh stands in for it, at the cost of an occasional
// needless reload.
func cover(path, thumbnailFetched, mangaFetched *string) *musubiv1.ImageRef {
	if path == nil || *path == "" {
		return nil
	}
	u, err := url.Parse(*path)
	if err != nil {
		return nil
	}
	for _, version := range []*string{thumbnailFetched, mangaFetched} {
		if version != nil && *version != "" && *version != "0" {
			q := u.Query()
			q.Set("v", *version)
			u.RawQuery = q.Encode()
			break
		}
	}
	return image(u.String())
}

func image(path string) *musubiv1.ImageRef {
	if path == "" {
		return nil
	}
	return &musubiv1.ImageRef{Path: proto.String(path)}
}

// seconds converts one of Suwayomi's epoch-second LongStrings. Zero means
// unset.
func seconds(value string) *timestamppb.Timestamp {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n <= 0 {
		return nil
	}
	return timestamppb.New(time.Unix(n, 0))
}

// milliseconds converts uploadDate, the one timestamp Suwayomi reports in
// milliseconds.
func milliseconds(value string) *timestamppb.Timestamp {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n <= 0 {
		return nil
	}
	return timestamppb.New(time.UnixMilli(n))
}
