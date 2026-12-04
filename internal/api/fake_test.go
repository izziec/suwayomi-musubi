package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/Khan/genqlient/graphql"
	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"google.golang.org/protobuf/proto"
)

type obj = map[string]any

// fakeSuwayomi answers the GraphQL operations the connector sends, from a small
// in-memory library.
type fakeSuwayomi struct {
	t  *testing.T
	mu sync.Mutex

	mangas     []obj
	chapters   []obj
	categories []obj
	running    bool
	failPages  bool
	calls      map[string]int
}

type fakeDownloader struct {
	calls [][]int
}

func (d *fakeDownloader) IssueDownloads(_ context.Context, chapterIDs []int) ([]string, error) {
	cp := slices.Clone(chapterIDs)
	d.calls = append(d.calls, cp)
	out := make([]string, len(chapterIDs))
	for i, id := range chapterIDs {
		out[i] = fmt.Sprintf("/downloads/tok-%d-%d", i, id)
	}
	return out, nil
}

func newFakeSuwayomi(t *testing.T, opts ...Option) (*fakeSuwayomi, *API) {
	f := &fakeSuwayomi{t: t, calls: map[string]int{}}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	return f, New(graphql.NewClient(server.URL, server.Client()), nil, opts...)
}

func fakeManga(id int, inLibrary bool, categories ...int) obj {
	nodes := []obj{}
	for _, c := range categories {
		nodes = append(nodes, obj{"id": c})
	}
	return obj{
		"id": id, "title": "Series " + strconv.Itoa(id), "description": nil, "author": "Author", "artist": nil,
		"genre": []string{"Action"}, "status": "ONGOING", "thumbnailUrl": "/api/v1/manga/" + strconv.Itoa(id) + "/thumbnail",
		"thumbnailUrlLastFetched": "100", "lastFetchedAt": "200", "realUrl": "https://example.com/" + strconv.Itoa(id),
		"sourceId": "7", "inLibrary": inLibrary, "inLibraryAt": "1700000000", "categories": obj{"nodes": nodes},
		"initialized": true, "chaptersLastFetchedAt": "300",
	}
}

func fakeChapter(id, mangaID int) obj {
	return obj{
		"id": id, "mangaId": mangaID, "name": "Chapter " + strconv.Itoa(id), "chapterNumber": 12.5, "sourceOrder": id,
		"uploadDate": "1700000000000", "fetchedAt": "1700000100", "scanlator": "Group", "realUrl": nil,
		"isRead": false, "isBookmarked": false, "lastPageRead": 0, "lastReadAt": "0",
	}
}

func fakeCategory(id int, name string, order int) obj {
	return obj{"id": id, "name": name, "order": order, "isDefaultCategory": id == 0}
}

func (f *fakeSuwayomi) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OperationName string         `json:"operationName"`
		Variables     map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[req.OperationName]++
	num := func(name string) int { return int(req.Variables[name].(float64)) }
	ids := func() []int {
		var out []int
		for _, v := range req.Variables["ids"].([]any) {
			out = append(out, int(v.(float64)))
		}
		return out
	}
	after := func(rows []obj, keep func(obj) bool) []obj {
		out := []obj{}
		for _, row := range rows {
			if row["id"].(int) > num("after") && keep(row) && len(out) < num("first") {
				out = append(out, row)
			}
		}
		return out
	}
	patch := func(apply func(obj)) []obj {
		out := []obj{}
		for _, c := range f.chapters {
			if slices.Contains(ids(), c["id"].(int)) {
				apply(c)
				out = append(out, c)
			}
		}
		return out
	}

	var data obj
	switch req.OperationName {
	case "Sources":
		data = obj{"sources": obj{"nodes": []obj{
			{"id": "7", "name": "Source", "displayName": "Source (EN)", "iconUrl": "/api/v1/extension/icon/a.png", "lang": "en", "supportsLatest": true},
		}}}
	case "Categories":
		data = obj{"categories": obj{"nodes": f.categories}}
	case "RefreshState":
		data = obj{
			"libraryUpdateStatus": obj{"jobsInfo": obj{"isRunning": f.running, "finishedJobs": 0, "totalJobs": 0}},
		}
	case "UpdateLibrary":
		data = obj{"updateLibrary": obj{"clientMutationId": nil}}
	case "LibrarySeries":
		data = obj{"mangas": obj{"nodes": after(f.mangas, func(m obj) bool { return m["inLibrary"].(bool) })}}
	case "LibraryChapters":
		inLibrary := map[int]bool{}
		for _, m := range f.mangas {
			inLibrary[m["id"].(int)] = m["inLibrary"].(bool)
		}
		data = obj{"chapters": obj{"nodes": after(f.chapters, func(c obj) bool { return inLibrary[c["mangaId"].(int)] })}}
	case "SetProgress":
		for _, c := range f.chapters {
			if c["id"].(int) == num("id") {
				c["lastPageRead"] = num("lastPageRead")
				c["lastReadAt"] = "1700000500"
				data = obj{"updateChapter": obj{"chapter": c}}
			}
		}
		if data == nil {
			json.NewEncoder(w).Encode(obj{
				"data":   obj{"updateChapter": nil},
				"errors": []obj{{"message": "not found", "path": []any{"updateChapter"}}},
			})
			return
		}
	case "ChapterDetails":
		for _, c := range f.chapters {
			if c["id"].(int) == num("id") {
				data = obj{"chapter": c}
			}
		}
		if data == nil {
			json.NewEncoder(w).Encode(obj{
				"data":   nil,
				"errors": []obj{{"message": "not found", "path": []any{"chapter"}}},
			})
			return
		}
	case "FetchChapterPages":
		var found bool
		for _, c := range f.chapters {
			if c["id"].(int) == num("chapterId") {
				found = true
			}
		}
		if !found || f.failPages {
			json.NewEncoder(w).Encode(obj{
				"data":   obj{"fetchChapterPages": nil},
				"errors": []obj{{"message": "failed to fetch pages", "path": []any{"fetchChapterPages"}}},
			})
			return
		}
		data = obj{"fetchChapterPages": obj{"pages": []string{"/api/v1/manga/1/chapter/10/page/0"}}}
	case "SetRead":
		data = obj{"updateChapters": obj{"chapters": patch(func(c obj) { c["isRead"] = true })}}
	case "SetUnread":
		data = obj{"updateChapters": obj{"chapters": patch(func(c obj) { c["isRead"], c["lastPageRead"] = false, 0 })}}
	case "ExistingChapters":
		var nodes []obj
		want := ids()
		for _, c := range f.chapters {
			if slices.Contains(want, c["id"].(int)) {
				nodes = append(nodes, obj{"id": c["id"]})
			}
		}
		data = obj{"chapters": obj{"nodes": nodes}}
	case "SetInLibrary":
		for _, m := range f.mangas {
			if m["id"].(int) == num("id") {
				m["inLibrary"] = req.Variables["inLibrary"]
				data = obj{"updateManga": obj{"clientMutationId": nil}}
			}
		}
	case "CreateCategory":
		c := fakeCategory(len(f.categories)+1, req.Variables["name"].(string), len(f.categories)+1)
		f.categories = append(f.categories, c)
		data = obj{"createCategory": obj{"clientMutationId": nil}}
	default:
		f.t.Errorf("unexpected operation %q", req.OperationName)
	}
	json.NewEncoder(w).Encode(obj{"data": data})
}

func (f *fakeSuwayomi) count(operation string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[operation]
}

func TestScanReadsTheWholeLibraryInPages(t *testing.T) {
	f, a := newFakeSuwayomi(t)
	f.categories = []obj{fakeCategory(0, "Default", 0), fakeCategory(3, "Reading", 1)}
	// More than one page of each, plus a series outside the library whose chapters must not be synced.
	chapterID := 0
	for id := 1; id <= scanSeriesPage+1; id++ {
		f.mangas = append(f.mangas, fakeManga(id, true, 0, 3))
		for range 11 {
			chapterID++
			f.chapters = append(f.chapters, fakeChapter(chapterID, id))
		}
	}
	outside := scanSeriesPage + 2
	f.mangas = append(f.mangas, fakeManga(outside, false))
	f.chapters = append(f.chapters, fakeChapter(chapterID+1, outside))

	snap, err := a.snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.series) != scanSeriesPage+1 {
		t.Fatalf("scanned %d series, want %d", len(snap.series), scanSeriesPage+1)
	}
	if f.count("LibrarySeries") != 2 || f.count("LibraryChapters") != 2 {
		t.Errorf("read %d series pages and %d chapter pages, want 2 and 2", f.count("LibrarySeries"), f.count("LibraryChapters"))
	}
	for _, s := range snap.series {
		if len(s.chapters) != 11 {
			t.Fatalf("series %s has %d chapters, want 11", s.series.GetId(), len(s.chapters))
		}
	}

	first := snap.series[0]
	if got := first.entry.GetCategoryIds(); !slices.Equal(got, []string{"3"}) {
		t.Errorf("categories = %v, want the default category left out", got)
	}
	if got := first.series.GetCover().GetPath(); got != "/api/v1/manga/1/thumbnail?v=100" {
		t.Errorf("cover = %q", got)
	}
	if got := first.series.GetLinks(); !slices.Equal(got, []string{"https://example.com/1"}) {
		t.Errorf("links = %v", got)
	}
	c := first.chapters[0].chapter
	if c.GetNumber() != 12.5 || c.PageCount != nil || c.GetCaption() != "Group" || !c.GetAddedAt().AsTime().Equal(time.Unix(1_700_000_100, 0)) {
		t.Errorf("chapter = %v", c)
	}

	if len(snap.categories) != 1 || snap.categories[0].GetName() != "Reading" {
		t.Errorf("categories = %v", snap.categories)
	}
	if len(snap.catalogs) != 1 || snap.catalogs[0].GetTitle() != "Source (EN)" || len(snap.catalogs[0].GetListings()) != 2 {
		t.Errorf("catalogs = %v", snap.catalogs)
	}
	if snap.refresh.GetRunning() {
		t.Errorf("refresh = %v", snap.refresh)
	}
}

func TestWritesReturnWhatChangedAndReachTheNextSync(t *testing.T) {
	f, a := newFakeSuwayomi(t)
	f.mangas = []obj{fakeManga(1, true), fakeManga(2, false)}
	f.chapters = []obj{fakeChapter(10, 1), fakeChapter(11, 1), fakeChapter(20, 2)}
	ctx := context.Background()

	first := syncPage(t, a.sync, "", 100)
	if len(first.Series) != 1 || len(first.Chapters) != 2 || len(first.ChapterStates) != 0 {
		t.Fatalf("first sync = %d series, %d chapters, %d states", len(first.Series), len(first.Chapters), len(first.ChapterStates))
	}

	ch11, err := seriesService{a}.GetChapter(ctx, connect.NewRequest(&musubiv1.GetChapterRequest{ChapterId: proto.String("11")}))
	if err != nil {
		t.Fatal(err)
	}
	if ch11.Msg.ChapterState != nil {
		t.Errorf("default chapter returned a state: %v", ch11.Msg.ChapterState)
	}

	read, err := seriesService{a}.SetChaptersRead(ctx, connect.NewRequest(&musubiv1.SetChaptersReadRequest{
		ChapterIds: []string{"11"}, Read: proto.Bool(true),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if states := read.Msg.ChapterStates; len(states) != 1 || states[0].GetChapterId() != "11" || !states[0].GetRead() {
		t.Errorf("SetChaptersRead returned %v", states)
	}

	ch11, err = seriesService{a}.GetChapter(ctx, connect.NewRequest(&musubiv1.GetChapterRequest{ChapterId: proto.String("11")}))
	if err != nil {
		t.Fatal(err)
	}
	if !ch11.Msg.GetChapterState().GetRead() {
		t.Errorf("read chapter state = %v", ch11.Msg.ChapterState)
	}

	library := libraryService{a}
	if _, err := library.SetInLibrary(ctx, connect.NewRequest(&musubiv1.SetInLibraryRequest{
		SeriesId: proto.String("2"), InLibrary: proto.Bool(true),
	})); err != nil {
		t.Fatal(err)
	}

	// The next sync follows straight away, and still sees both writes.
	second := syncPage(t, a.sync, first.GetNewState(), 100)
	if len(second.ChapterStates) != 1 || second.ChapterStates[0].GetChapterId() != "11" || len(second.Series) != 1 || second.Series[0].GetId() != "2" || len(second.Chapters) != 1 {
		t.Errorf("second sync = %v", second)
	}

	if _, err := library.SetInLibrary(ctx, connect.NewRequest(&musubiv1.SetInLibraryRequest{
		SeriesId: proto.String("2"), InLibrary: proto.Bool(false),
	})); err != nil {
		t.Fatal(err)
	}
	third := syncPage(t, a.sync, second.GetNewState(), 100)
	if !slices.Equal(third.RemovedSeriesIds, []string{"2"}) || len(third.RemovedChapterIds) != 0 {
		t.Errorf("third sync = %v", third)
	}
}

func TestCreateCategoryTwiceCreatesOne(t *testing.T) {
	f, a := newFakeSuwayomi(t)
	f.categories = []obj{fakeCategory(0, "Default", 0)}
	ctx := context.Background()

	library := libraryService{a}
	for range 2 {
		if _, err := library.CreateCategory(ctx, connect.NewRequest(&musubiv1.CreateCategoryRequest{Name: proto.String(" Reading ")})); err != nil {
			t.Fatal(err)
		}
	}
	categories, err := a.categories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(categories) != 1 || categories[0].GetName() != "Reading" || f.count("CreateCategory") != 1 {
		t.Errorf("categories = %v with %d requests to Suwayomi", categories, f.count("CreateCategory"))
	}
}

func TestRefreshLibraryReportsRunningWhileSuwayomiStarts(t *testing.T) {
	f, a := newFakeSuwayomi(t)
	library := libraryService{a}
	if _, err := library.RefreshLibrary(context.Background(), connect.NewRequest(&musubiv1.RefreshLibraryRequest{})); err != nil {
		t.Fatal(err)
	}
	if f.count("UpdateLibrary") != 1 {
		t.Errorf("started %d refreshes, want 1", f.count("UpdateLibrary"))
	}
	// The fake, like Suwayomi, still says "not running" right after being asked.
	if synced := syncPage(t, a.sync, "", 100); !synced.GetLibraryRefresh().GetRunning() {
		t.Errorf("synced refresh = %v", synced.GetLibraryRefresh())
	}
}

func TestPointChapterUpdatesSkipFullScan(t *testing.T) {
	f, a := newFakeSuwayomi(t)
	now := time.Unix(1_700_000_000, 0)
	a.now = func() time.Time { return now }
	a.sync.now = a.now
	f.mangas = []obj{fakeManga(1, true), fakeManga(2, false)}
	f.chapters = []obj{fakeChapter(10, 1), fakeChapter(11, 1), fakeChapter(20, 2)}
	ctx := context.Background()

	first := syncPage(t, a.sync, "", 100)
	scansBefore := f.count("LibraryChapters")

	svc := seriesService{a}

	// Advance past scanReuse (2s) but within watchScanInterval (30s) to simulate
	// turning pages in the reader while Watch triggers Sync.
	now = now.Add(5 * time.Second)
	if _, err := svc.SetChapterProgress(ctx, connect.NewRequest(&musubiv1.SetChapterProgressRequest{
		ChapterId: proto.String("10"), PageIndex: proto.Uint32(4),
	})); err != nil {
		t.Fatal(err)
	}
	second := syncPage(t, a.sync, first.GetNewState(), 100)
	if len(second.ChapterStates) != 1 || second.ChapterStates[0].GetLastPageIndex() != 4 {
		t.Fatalf("synced chapter states after progress = %v", second.ChapterStates)
	}
	if f.count("LibraryChapters") != scansBefore {
		t.Errorf("LibraryChapters ran %d times, want %d (no rescan on progress update)", f.count("LibraryChapters"), scansBefore)
	}

	// Updating progress on a non-library series neither scans nor emits sync changes.
	stateBefore := a.sync.currentState()
	if _, err := svc.SetChapterProgress(ctx, connect.NewRequest(&musubiv1.SetChapterProgressRequest{
		ChapterId: proto.String("20"), PageIndex: proto.Uint32(2),
	})); err != nil {
		t.Fatal(err)
	}
	if a.sync.currentState() != stateBefore || f.count("LibraryChapters") != scansBefore {
		t.Errorf("non-library chapter progress changed sync state or triggered scan")
	}
}

func TestListPagesDistinguishesMissingChapterFromSourceFailure(t *testing.T) {
	f, a := newFakeSuwayomi(t)
	f.mangas = []obj{fakeManga(1, true)}
	f.chapters = []obj{fakeChapter(10, 1)}
	ctx := context.Background()

	_, err := seriesService{a}.ListPages(ctx, connect.NewRequest(&musubiv1.ListPagesRequest{ChapterId: proto.String("999")}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("unknown chapter gave %v, want NOT_FOUND", err)
	}

	f.failPages = true
	_, err = seriesService{a}.ListPages(ctx, connect.NewRequest(&musubiv1.ListPagesRequest{ChapterId: proto.String("10")}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("source failure on existing chapter gave %v, want UNAVAILABLE", err)
	}
}

func TestHistoryMutationsValidateIDsAndNoOp(t *testing.T) {
	_, a := newFakeSuwayomi(t)
	ctx := context.Background()
	svc := historyService{a}

	if _, err := svc.DeleteHistoryEntries(ctx, connect.NewRequest(&musubiv1.DeleteHistoryEntriesRequest{
		ChapterIds: []string{"10", "20"},
	})); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteHistoryEntries(ctx, connect.NewRequest(&musubiv1.DeleteHistoryEntriesRequest{
		ChapterIds: []string{"bad"},
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("invalid chapter ID gave %v, want INVALID_ARGUMENT", err)
	}
	if _, err := svc.ClearHistory(ctx, connect.NewRequest(&musubiv1.ClearHistoryRequest{})); err != nil {
		t.Fatal(err)
	}
}

func TestFailedBatchChapterUpdateInvalidatesIndex(t *testing.T) {
	f, a := newFakeSuwayomi(t)
	now := time.Unix(1_700_000_000, 0)
	a.now = func() time.Time { return now }
	a.sync.now = a.now
	f.mangas = []obj{fakeManga(1, true)}
	f.chapters = []obj{fakeChapter(10, 1)}
	ctx := context.Background()

	first := syncPage(t, a.sync, "", 100)
	scansBefore := f.count("LibraryChapters")

	// Partial match modifies chapter 10 and returns NOT_FOUND for 999; the next
	// Sync within scanReuse must still rescan and report chapter 10's new state.
	_, err := seriesService{a}.SetChaptersRead(ctx, connect.NewRequest(&musubiv1.SetChaptersReadRequest{
		ChapterIds: []string{"10", "999"}, Read: proto.Bool(true),
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("partial match gave %v, want NOT_FOUND", err)
	}
	second := syncPage(t, a.sync, first.GetNewState(), 100)
	if f.count("LibraryChapters") != scansBefore+1 {
		t.Errorf("LibraryChapters ran %d times, want %d (invalidated on error)", f.count("LibraryChapters"), scansBefore+1)
	}
	if len(second.ChapterStates) != 1 || !second.ChapterStates[0].GetRead() {
		t.Errorf("synced chapter states after partial failure = %v", second.ChapterStates)
	}
}

func TestCreateChapterDownloads(t *testing.T) {
	dl := &fakeDownloader{}
	f, a := newFakeSuwayomi(t, WithDownloader(dl))
	f.mangas = []obj{fakeManga(1, true)}
	f.chapters = []obj{fakeChapter(10, 1), fakeChapter(11, 1)}
	ctx := context.Background()
	svc := seriesService{a}

	resp, err := svc.CreateChapterDownloads(ctx, connect.NewRequest(&musubiv1.CreateChapterDownloadsRequest{
		ChapterIds: []string{"10", "11", "10"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Msg.Downloads) != 3 {
		t.Fatalf("got %d downloads, want 3", len(resp.Msg.Downloads))
	}
	if resp.Msg.Downloads[0].GetChapterId() != "10" || resp.Msg.Downloads[0].GetDownloadPath() != "/downloads/tok-0-10" ||
		resp.Msg.Downloads[1].GetChapterId() != "11" || resp.Msg.Downloads[1].GetDownloadPath() != "/downloads/tok-1-11" ||
		resp.Msg.Downloads[2].GetChapterId() != "10" || resp.Msg.Downloads[2].GetDownloadPath() != "/downloads/tok-2-10" {
		t.Errorf("unexpected downloads: %v", resp.Msg.Downloads)
	}

	_, err = svc.CreateChapterDownloads(ctx, connect.NewRequest(&musubiv1.CreateChapterDownloadsRequest{
		ChapterIds: []string{"10", "999"},
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("missing chapter gave %v, want NOT_FOUND", err)
	}

	_, err = svc.CreateChapterDownloads(ctx, connect.NewRequest(&musubiv1.CreateChapterDownloadsRequest{}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("empty list gave %v, want INVALID_ARGUMENT", err)
	}

	_, err = svc.CreateChapterDownloads(ctx, connect.NewRequest(&musubiv1.CreateChapterDownloadsRequest{
		ChapterIds: []string{"bad"},
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("invalid ID gave %v, want INVALID_ARGUMENT", err)
	}
}
