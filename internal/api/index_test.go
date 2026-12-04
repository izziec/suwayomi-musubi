package api

import (
	"fmt"
	"slices"
	"testing"

	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"google.golang.org/protobuf/proto"
)

func testSeries(id string, title string, chapters ...string) seriesSnapshot {
	s := seriesSnapshot{
		series: &musubiv1.Series{Id: proto.String(id), Title: proto.String(title)},
		entry:  &musubiv1.LibraryEntry{SeriesId: proto.String(id)},
	}
	for _, c := range chapters {
		s.chapters = append(s.chapters, chapterSnapshot{
			chapter: &musubiv1.Chapter{Id: proto.String(c), SeriesId: proto.String(id)},
			state:   &musubiv1.ChapterState{ChapterId: proto.String(c)},
		})
	}
	return s
}

func testSnapshot(series ...seriesSnapshot) *snapshot {
	return &snapshot{
		catalogs:   []*musubiv1.Catalog{{Id: proto.String("src")}},
		categories: []*musubiv1.Category{{Id: proto.String("1"), Name: proto.String("Reading")}},
		refresh:    &musubiv1.LibraryRefresh{Running: proto.Bool(false)},
		series:     series,
	}
}

// client is a copy of the synced state, kept the way a client would.
type client struct {
	t          *testing.T
	seq        uint64
	categories map[string]string
	series     map[string]string
	entries    map[string]bool
	chapters   map[string]string
	states     map[string]bool
	read       map[string]bool
}

func newClient(t *testing.T) *client {
	return &client{
		t:          t,
		categories: map[string]string{},
		series:     map[string]string{},
		entries:    map[string]bool{},
		chapters:   map[string]string{},
		states:     map[string]bool{},
		read:       map[string]bool{},
	}
}

// sync pages through the feed, checking on every page that nothing arrives
// before what it depends on.
func (c *client) sync(ix *index, limit int) (pages int) {
	c.t.Helper()
	for {
		page, next, more := ix.changes(c.seq, limit)
		if len(page) > limit {
			c.t.Fatalf("page of %d exceeds the limit %d", len(page), limit)
		}
		resp := response(page)
		for _, cat := range resp.Categories {
			c.categories[cat.GetId()] = cat.GetName()
		}
		for _, s := range resp.Series {
			c.series[s.GetId()] = s.GetTitle()
		}
		for _, e := range resp.LibraryEntries {
			if _, ok := c.series[e.GetSeriesId()]; !ok {
				c.t.Fatalf("library entry %s arrived before its series", e.GetSeriesId())
			}
			for _, catID := range e.GetCategoryIds() {
				if _, ok := c.categories[catID]; !ok {
					c.t.Fatalf("library entry %s arrived before category %s", e.GetSeriesId(), catID)
				}
			}
			c.entries[e.GetSeriesId()] = true
		}
		for _, ch := range resp.Chapters {
			if _, ok := c.series[ch.GetSeriesId()]; !ok {
				c.t.Fatalf("chapter %s arrived before its series", ch.GetId())
			}
			c.chapters[ch.GetId()] = ch.GetSeriesId()
		}
		for _, st := range resp.ChapterStates {
			if _, ok := c.chapters[st.GetChapterId()]; !ok {
				c.t.Fatalf("state %s arrived before its chapter", st.GetChapterId())
			}
			c.states[st.GetChapterId()] = true
			c.read[st.GetChapterId()] = st.GetRead()
		}
		for _, id := range resp.RemovedCategoryIds {
			delete(c.categories, id)
		}
		for _, id := range resp.RemovedSeriesIds {
			delete(c.series, id)
			delete(c.entries, id)
			for chapter, series := range c.chapters {
				if series == id {
					delete(c.chapters, chapter)
					delete(c.states, chapter)
					delete(c.read, chapter)
				}
			}
		}
		for _, id := range resp.RemovedChapterIds {
			delete(c.chapters, id)
			delete(c.states, id)
			delete(c.read, id)
		}
		c.seq = next
		pages++
		if !more {
			return pages
		}
	}
}

func (c *client) expect(series, chapters []string, states ...string) {
	c.t.Helper()
	if states == nil {
		states = []string{}
	}
	got := sortedKeys(c.series)
	if !slices.Equal(got, series) {
		c.t.Errorf("series = %v, want %v", got, series)
	}
	if got := sortedKeys(c.entries); !slices.Equal(got, series) {
		c.t.Errorf("library entries = %v, want %v", got, series)
	}
	if got := sortedKeys(c.chapters); !slices.Equal(got, chapters) {
		c.t.Errorf("chapters = %v, want %v", got, chapters)
	}
	if got := sortedKeys(c.states); !slices.Equal(got, states) {
		c.t.Errorf("chapter states = %v, want %v", got, states)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func TestIndexFirstSyncAtEveryPageSize(t *testing.T) {
	ix := newIndex()
	s1 := testSeries("1", "One", "10", "11", "12")
	s1.chapters[1].state.Read = proto.Bool(true)
	ix.apply(testSnapshot(
		s1,
		testSeries("2", "Two", "20"),
		testSeries("3", "Three"),
	))

	for limit := 1; limit <= 20; limit++ {
		c := newClient(t)
		c.sync(ix, limit)
		c.expect([]string{"1", "2", "3"}, []string{"10", "11", "12", "20"}, "11")
		if c.seq != ix.seq {
			t.Errorf("limit %d: client ended at %d, index is at %d", limit, c.seq, ix.seq)
		}
	}
}

func TestIndexUpdatedParentStillArrivesFirst(t *testing.T) {
	ix := newIndex()
	s2 := testSeries("2", "Two", "20")
	s2.chapters[0].state.Read = proto.Bool(true)
	ix.apply(testSnapshot(
		testSeries("1", "One", "10", "11"),
		s2,
	))

	// Updating a series and a chapter moves their modseqs past their children.
	s2Updated := testSeries("2", "Two", "20")
	s2Updated.chapters[0].chapter.Title = proto.String("Twenty")
	s2Updated.chapters[0].state.Read = proto.Bool(true)
	updated := testSnapshot(
		testSeries("1", "Uno", "10", "11"),
		s2Updated,
	)
	ix.apply(updated)

	for limit := 1; limit <= 15; limit++ {
		c := newClient(t)
		c.sync(ix, limit)
		c.expect([]string{"1", "2"}, []string{"10", "11", "20"}, "20")
		if c.series["1"] != "Uno" {
			t.Errorf("limit %d: series 1 title = %q, want Uno", limit, c.series["1"])
		}
	}
}

func TestIndexEntryInNewCategoryArrivesAfterCategory(t *testing.T) {
	ix := newIndex()
	ix.apply(testSnapshot(testSeries("1", "One", "10")))
	incremental := newClient(t)
	incremental.sync(ix, 100)

	// A new category is created and an existing series is placed into it.
	s1 := testSeries("1", "One", "10")
	s1.entry.CategoryIds = []string{"99"}
	next := testSnapshot(s1)
	next.categories = append(next.categories, &musubiv1.Category{Id: proto.String("99"), Name: proto.String("New")})
	ix.apply(next)

	for limit := 1; limit <= 15; limit++ {
		fresh := newClient(t)
		fresh.sync(ix, limit)
		fresh.expect([]string{"1"}, []string{"10"})

		inc := newClient(t)
		inc.seq = incremental.seq
		inc.categories = map[string]string{"1": "Reading"}
		inc.series = map[string]string{"1": "One"}
		inc.entries = map[string]bool{"1": true}
		inc.chapters = map[string]string{"10": "1"}
		inc.states = map[string]bool{"10": true}
		inc.sync(ix, limit)
	}
}

func TestIndexUnchangedSnapshotChangesNothing(t *testing.T) {
	ix := newIndex()
	snap := func() *snapshot { return testSnapshot(testSeries("1", "One", "10")) }
	if !ix.apply(snap()) {
		t.Fatal("the first snapshot should change the index")
	}
	before := ix.seq
	if ix.apply(snap()) || ix.seq != before {
		t.Errorf("an identical snapshot moved the index from %d to %d", before, ix.seq)
	}
	if page, _, _ := ix.changes(before, 100); len(page) != 0 {
		t.Errorf("got %d changes after an identical snapshot", len(page))
	}
}

func TestIndexSendsOnlyWhatChanged(t *testing.T) {
	ix := newIndex()
	ix.apply(testSnapshot(testSeries("1", "One", "10", "11"), testSeries("2", "Two", "20")))
	c := newClient(t)
	c.sync(ix, 100)

	next := testSnapshot(testSeries("1", "One", "10", "11"), testSeries("2", "Two", "20"))
	next.series[0].chapters[1].state.Read = proto.Bool(true)
	ix.apply(next)

	page, _, _ := ix.changes(c.seq, 100)
	if len(page) != 1 || page[0].key != (key{kindState, "11"}) {
		t.Fatalf("changes = %v, want only the state of chapter 11", keysOf(page))
	}
	c.sync(ix, 100)
	if !c.read["11"] || c.read["10"] {
		t.Errorf("read = %v", c.read)
	}

	// Resetting a non-default chapter back to default sends the reset once.
	reset := func() *snapshot {
		return testSnapshot(testSeries("1", "One", "10", "11"), testSeries("2", "Two", "20"))
	}
	ix.apply(reset())
	page, _, _ = ix.changes(c.seq, 100)
	if len(page) != 1 || page[0].key != (key{kindState, "11"}) {
		t.Fatalf("changes after reset = %v, want only the reset state of chapter 11", keysOf(page))
	}
	c.sync(ix, 100)
	if c.read["11"] {
		t.Errorf("read after reset = %v", c.read)
	}
	if ix.apply(reset()) {
		t.Error("an unchanged snapshot after a reset moved the index")
	}
}

func TestIndexRemovals(t *testing.T) {
	ix := newIndex()
	ix.apply(testSnapshot(testSeries("1", "One", "10", "11"), testSeries("2", "Two", "20", "21")))
	c := newClient(t)
	c.sync(ix, 100)

	// Series 1 leaves the library, and series 2 loses a chapter.
	ix.apply(testSnapshot(testSeries("2", "Two", "20")))
	page, _, _ := ix.changes(c.seq, 100)
	resp := response(page)
	if !slices.Equal(resp.RemovedSeriesIds, []string{"1"}) {
		t.Errorf("removed series = %v, want [1]", resp.RemovedSeriesIds)
	}
	// The chapters of a removed series go with it and are not listed.
	if !slices.Equal(resp.RemovedChapterIds, []string{"21"}) {
		t.Errorf("removed chapters = %v, want [21]", resp.RemovedChapterIds)
	}
	if len(page) != 2 {
		t.Errorf("changes = %v, want two removals", keysOf(page))
	}
	c.sync(ix, 100)
	c.expect([]string{"2"}, []string{"20"})

	// A client starting from nothing is not told about removals.
	fresh := newClient(t)
	page, _, _ = ix.changes(0, 100)
	for _, r := range page {
		if r.removed {
			t.Errorf("a first sync was sent the removal of %v", r.key)
		}
	}
	fresh.sync(ix, 3)
	fresh.expect([]string{"2"}, []string{"20"})
}

func TestIndexReturningSeriesIsSentInFull(t *testing.T) {
	ix := newIndex()
	ix.apply(testSnapshot(testSeries("1", "One", "10", "11")))
	c := newClient(t)
	c.sync(ix, 100)

	ix.apply(testSnapshot())
	c.sync(ix, 100)
	c.expect([]string{}, []string{})

	ix.apply(testSnapshot(testSeries("1", "One", "10", "11")))
	for limit := 1; limit <= 6; limit++ {
		again := newClient(t)
		again.seq = c.seq
		again.sync(ix, limit)
		again.expect([]string{"1"}, []string{"10", "11"})
	}
}

func TestIndexChangesBetweenPages(t *testing.T) {
	ix := newIndex()
	ix.apply(testSnapshot(testSeries("1", "One", "10", "11", "12")))

	c := newClient(t)
	page, next, more := ix.changes(0, 4)
	if !more {
		t.Fatal("expected more than one page")
	}
	for _, s := range response(page).Series {
		c.series[s.GetId()] = s.GetTitle()
	}
	c.seq = next

	// The series is renamed after the client took the page it was on.
	ix.apply(testSnapshot(testSeries("1", "Uno", "10", "11", "12")))
	c.sync(ix, 4)
	if c.series["1"] != "Uno" {
		t.Errorf("series title = %q, want the newer one", c.series["1"])
	}
	if c.seq != ix.seq {
		t.Errorf("client ended at %d, index is at %d", c.seq, ix.seq)
	}
}

func TestIndexStates(t *testing.T) {
	ix := newIndex()
	ix.apply(testSnapshot(testSeries("1", "One", "10")))

	if seq, ok := ix.parse(""); !ok || seq != 0 {
		t.Errorf("an unset state parsed as %d, %v", seq, ok)
	}
	if seq, ok := ix.parse(ix.state(3)); !ok || seq != 3 {
		t.Errorf("own state parsed as %d, %v", seq, ok)
	}
	for _, bad := range []string{
		newIndex().state(3),
		ix.state(ix.seq + 1),
		"3",
		ix.epoch + ":x",
		fmt.Sprintf("%s:-1", ix.epoch),
	} {
		if _, ok := ix.parse(bad); ok {
			t.Errorf("state %q accepted", bad)
		}
	}
}

func keysOf(page []*record) []key {
	keys := make([]key, len(page))
	for i, r := range page {
		keys[i] = r.key
	}
	return keys
}
