package api

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/config"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
	"google.golang.org/protobuf/proto"
)

// These tests run against a real Suwayomi server, and only when SUWAYOMI_URL
// is set (plus SUWAYOMI_USERNAME and SUWAYOMI_PASSWORD for basic auth). They
// only read, except the one that also needs SUWAYOMI_WRITES=1, which puts back
// what it changed.

func newLive(t *testing.T) *API {
	t.Helper()
	url := os.Getenv("SUWAYOMI_URL")
	if url == "" {
		t.Skip("SUWAYOMI_URL not set")
	}
	upstream, err := suwayomi.New(config.Suwayomi{
		URL:      url,
		Username: os.Getenv("SUWAYOMI_USERNAME"),
		Password: os.Getenv("SUWAYOMI_PASSWORD"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return New(upstream.GraphQL(), nil)
}

func TestLiveSync(t *testing.T) {
	a := newLive(t)
	ctx := context.Background()

	start := time.Now()
	if _, err := a.snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("one scan of Suwayomi took %s", time.Since(start).Round(time.Millisecond))

	c := newClient(t)
	var state string
	var pages, series, chapters, bytes int
	for {
		resp, err := a.sync.Sync(ctx, connect.NewRequest(&musubiv1.SyncRequest{SinceState: optional(state)}))
		if err != nil {
			t.Fatal(err)
		}
		page := resp.Msg.GetPage()
		if page == nil {
			t.Fatal("a sync from the beginning asked for a resync")
		}
		// Reuse the unit tests' client to check that nothing arrives before what it depends on.
		for _, s := range page.Series {
			c.series[s.GetId()] = s.GetTitle()
		}
		for _, e := range page.LibraryEntries {
			if _, ok := c.series[e.GetSeriesId()]; !ok {
				t.Fatalf("library entry %s arrived before its series", e.GetSeriesId())
			}
		}
		for _, ch := range page.Chapters {
			if _, ok := c.series[ch.GetSeriesId()]; !ok {
				t.Fatalf("chapter %s arrived before its series", ch.GetId())
			}
			c.chapters[ch.GetId()] = ch.GetSeriesId()
		}
		for _, st := range page.ChapterStates {
			if _, ok := c.chapters[st.GetChapterId()]; !ok {
				t.Fatalf("state %s arrived before its chapter", st.GetChapterId())
			}
			if isDefaultChapterState(st) {
				t.Errorf("default chapter state %s was sent on initial sync", st.GetChapterId())
			}
			c.states[st.GetChapterId()] = true
		}
		pages++
		series += len(page.Series)
		chapters += len(page.Chapters)
		bytes += proto.Size(resp.Msg)
		state = page.GetNewState()
		if !page.GetHasMore() {
			break
		}
	}
	if len(c.states) > len(c.chapters) {
		t.Errorf("%d chapters but %d chapter states", len(c.chapters), len(c.states))
	}
	t.Logf("first sync: %d series, %d chapters, and %d chapter states in %d pages, %d KB before compression", series, chapters, len(c.states), pages, bytes/1024)

	again, err := a.sync.Sync(ctx, connect.NewRequest(&musubiv1.SyncRequest{SinceState: proto.String(state)}))
	if err != nil {
		t.Fatal(err)
	}
	againPage := again.Msg.GetPage()
	if againPage == nil {
		t.Fatal("second sync asked for a resync")
	}
	if n := len(againPage.Series) + len(againPage.Chapters) + len(againPage.ChapterStates); n != 0 {
		t.Errorf("a second sync straight away returned %d resources", n)
	}
}

func TestLiveHistoryPagesDoNotOverlap(t *testing.T) {
	a := newLive(t)
	seen := map[string]bool{}
	var token string
	for range 5 {
		resp, err := historyService{a}.ListHistory(context.Background(), connect.NewRequest(&musubiv1.ListHistoryRequest{
			PageSize: proto.Uint32(20), PageToken: optional(token),
		}))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range resp.Msg.Entries {
			if seen[e.GetChapterId()] {
				t.Errorf("chapter %s appears on two pages", e.GetChapterId())
			}
			seen[e.GetChapterId()] = true
		}
		if token = resp.Msg.GetNextPageToken(); token == "" {
			break
		}
	}
	t.Logf("read %d history entries", len(seen))
}

func TestLiveBookmarkRoundTrip(t *testing.T) {
	a := newLive(t)
	if os.Getenv("SUWAYOMI_WRITES") != "1" {
		t.Skip("SUWAYOMI_WRITES not set")
	}
	ctx := context.Background()
	snap, err := a.snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var target *musubiv1.ChapterState
	for _, s := range snap.series {
		if len(s.chapters) > 0 {
			target = s.chapters[0].state
			break
		}
	}
	if target == nil {
		t.Skip("the library has no chapters")
	}

	set := func(bookmarked bool) *musubiv1.ChapterState {
		resp, err := seriesService{a}.SetChaptersBookmarked(ctx, connect.NewRequest(&musubiv1.SetChaptersBookmarkedRequest{
			ChapterIds: []string{target.GetChapterId()}, Bookmarked: proto.Bool(bookmarked),
		}))
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Msg.ChapterStates) != 1 {
			t.Fatalf("got %d states back", len(resp.Msg.ChapterStates))
		}
		return resp.Msg.ChapterStates[0]
	}
	defer set(target.GetBookmarked())
	if got := set(!target.GetBookmarked()); got.GetBookmarked() == target.GetBookmarked() {
		t.Errorf("bookmark did not change: %v", got)
	}
}

func TestLiveCategoryLifecycle(t *testing.T) {
	a := newLive(t)
	if os.Getenv("SUWAYOMI_WRITES") != "1" {
		t.Skip("SUWAYOMI_WRITES not set")
	}
	ctx := context.Background()
	library := libraryService{a}
	ids := func(categories []*musubiv1.Category) []string {
		out := make([]string, len(categories))
		for i, c := range categories {
			out[i] = c.GetId()
		}
		return out
	}

	before, err := a.categories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	original := ids(before)

	name := fmt.Sprintf("musubi-test-%d", time.Now().UnixNano())
	if _, err := library.CreateCategory(ctx, connect.NewRequest(&musubiv1.CreateCategoryRequest{Name: proto.String(name)})); err != nil {
		t.Fatal(err)
	}
	var temp string
	createdList, err := a.categories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range createdList {
		if c.GetName() == name {
			temp = c.GetId()
			break
		}
	}
	if temp == "" {
		t.Fatalf("created category %q not found in %v", name, createdList)
	}
	// Whatever happens below, the category goes and the original order comes back.
	defer func() {
		if _, err := library.ReorderCategories(ctx, connect.NewRequest(&musubiv1.ReorderCategoriesRequest{CategoryIds: original})); err != nil {
			t.Errorf("restoring the category order failed: %v", err)
		}
		if _, err := library.DeleteCategory(ctx, connect.NewRequest(&musubiv1.DeleteCategoryRequest{CategoryId: proto.String(temp)})); err != nil {
			t.Errorf("deleting the test category failed: %v", err)
		}
		after, err := a.categories(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ids(after), original) {
			t.Errorf("categories afterwards = %v, want %v", ids(after), original)
		}
		for i := range after {
			if i < len(before) && after[i].GetName() != before[i].GetName() {
				t.Errorf("category %s is now named %q, was %q", after[i].GetId(), after[i].GetName(), before[i].GetName())
			}
		}
	}()

	if _, err := library.CreateCategory(ctx, connect.NewRequest(&musubiv1.CreateCategoryRequest{Name: proto.String(name)})); err != nil {
		t.Fatal(err)
	}
	if now, _ := a.categories(ctx); !slices.Equal(ids(now), append(slices.Clone(original), temp)) {
		t.Errorf("after creating, categories = %v, want the new one last", ids(now))
	}

	if _, err := library.RenameCategory(ctx, connect.NewRequest(&musubiv1.RenameCategoryRequest{
		CategoryId: proto.String(temp), Name: proto.String(name + "-renamed"),
	})); err != nil {
		t.Fatal(err)
	}
	renamedList, err := a.categories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if idx := slices.IndexFunc(renamedList, func(c *musubiv1.Category) bool { return c.GetId() == temp }); idx < 0 || renamedList[idx].GetName() != name+"-renamed" {
		t.Errorf("renamed categories = %v", renamedList)
	}
	if len(before) > 0 {
		_, err := library.RenameCategory(ctx, connect.NewRequest(&musubiv1.RenameCategoryRequest{
			CategoryId: proto.String(temp), Name: proto.String(before[0].GetName()),
		}))
		if connect.CodeOf(err) != connect.CodeAlreadyExists {
			t.Errorf("renaming to a taken name gave %v, want ALREADY_EXISTS", err)
		}
	}

	// Listing only the new category moves it to the front and keeps the rest in order.
	if _, err := library.ReorderCategories(ctx, connect.NewRequest(&musubiv1.ReorderCategoriesRequest{CategoryIds: []string{temp}})); err != nil {
		t.Fatal(err)
	}
	reordered, err := a.categories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := append([]string{temp}, original...)
	if got := ids(reordered); !slices.Equal(got, want) {
		t.Errorf("after moving to the front, categories = %v, want %v", got, want)
	}
	for _, c := range reordered {
		t.Logf("category %s has sort order %d", c.GetId(), c.GetSortOrder())
	}
}
