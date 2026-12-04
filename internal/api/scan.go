package api

import (
	"context"

	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
	"golang.org/x/sync/errgroup"
)

const (
	scanSeriesPage  = 500
	scanChapterPage = 5000
)

// snapshot reads everything the Musubi API syncs out of Suwayomi.
func (a *API) snapshot(ctx context.Context) (*snapshot, error) {
	snap := &snapshot{}
	var (
		mangas   []suwayomi.MangaFields
		chapters []suwayomi.ChapterFields
	)

	eg, ctx := errgroup.WithContext(ctx)
	eg.Go(func() (err error) {
		snap.catalogs, err = a.catalogs(ctx)
		return err
	})
	eg.Go(func() (err error) {
		snap.categories, err = a.categories(ctx)
		return err
	})
	eg.Go(func() (err error) {
		snap.refresh, err = a.refreshState(ctx)
		return err
	})
	eg.Go(func() error {
		for after := -1; ; {
			data, err := suwayomi.LibrarySeries(ctx, a.gql, scanSeriesPage, after)
			if err != nil {
				return err
			}
			for _, m := range data.Mangas.Nodes {
				mangas = append(mangas, m.MangaFields)
				after = m.Id
			}
			if len(data.Mangas.Nodes) < scanSeriesPage {
				return nil
			}
		}
	})
	eg.Go(func() error {
		for after := -1; ; {
			data, err := suwayomi.LibraryChapters(ctx, a.gql, scanChapterPage, after)
			if err != nil {
				return err
			}
			for _, c := range data.Chapters.Nodes {
				chapters = append(chapters, c.ChapterFields)
				after = c.Id
			}
			if len(data.Chapters.Nodes) < scanChapterPage {
				return nil
			}
		}
	})
	if err := eg.Wait(); err != nil {
		return nil, err
	}

	// The two lists are read separately, so the library can change between
	// them. A chapter whose series is missing is left for the next scan.
	bySeries := make(map[int]int, len(mangas))
	for i := range mangas {
		m := &mangas[i]
		if !m.InLibrary {
			continue
		}
		bySeries[m.Id] = len(snap.series)
		snap.series = append(snap.series, seriesSnapshot{series: series(m), entry: libraryEntry(m)})
	}
	for i := range chapters {
		c := &chapters[i]
		if at, ok := bySeries[c.MangaId]; ok {
			s := &snap.series[at]
			s.chapters = append(s.chapters, chapterSnapshot{chapter: chapter(c), state: chapterState(c)})
		}
	}
	return snap, nil
}

func (a *API) categories(ctx context.Context) ([]*musubiv1.Category, error) {
	data, err := suwayomi.Categories(ctx, a.gql)
	if err != nil {
		return nil, err
	}
	var out []*musubiv1.Category
	for _, c := range data.Categories.Nodes {
		if c.IsDefaultCategory || c.Id == defaultCategoryID {
			continue
		}
		out = append(out, category(&c.CategoryFields))
	}
	return out, nil
}

// refreshState reads Suwayomi's library update status as the LibraryRefresh
// resource.
func (a *API) refreshState(ctx context.Context) (*musubiv1.LibraryRefresh, error) {
	data, err := suwayomi.RefreshState(ctx, a.gql)
	if err != nil {
		return nil, err
	}
	jobs := data.LibraryUpdateStatus.JobsInfo
	return a.refreshes.observe(a.now(), jobs.IsRunning, jobs.FinishedJobs, jobs.TotalJobs), nil
}
