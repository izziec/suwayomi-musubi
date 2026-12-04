package api

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"

	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"google.golang.org/protobuf/proto"
)

type kind uint8

const (
	kindCatalog kind = iota
	kindCategory
	kindRefresh
	kindSeries
	kindEntry
	kindChapter
	kindState
)

type key struct {
	kind kind
	id   string
}

func (k key) hasDependents() bool {
	switch k.kind {
	case kindCatalog, kindCategory, kindSeries, kindChapter:
		return true
	default:
		return false
	}
}

// record is the latest version of one resource, or the tombstone of a removed
// one.
type record struct {
	key     key
	msg     proto.Message
	created uint64
	modseq  uint64
	removed bool
	// The series a library entry, chapter or chapter state belongs to.
	seriesID string
}

// snapshot is everything Suwayomi holds that the Musubi API syncs, read at one
// point in time.
type snapshot struct {
	catalogs   []*musubiv1.Catalog
	categories []*musubiv1.Category
	refresh    *musubiv1.LibraryRefresh
	series     []seriesSnapshot
}

type seriesSnapshot struct {
	series   *musubiv1.Series
	entry    *musubiv1.LibraryEntry
	chapters []chapterSnapshot
}

type chapterSnapshot struct {
	chapter *musubiv1.Chapter
	state   *musubiv1.ChapterState
}

// index turns successive snapshots into a change feed. Suwayomi has no change
// log, so the index remembers the last version of every resource and gives
// each change the next sequence number. The changes since a state are then the
// records with a higher number.
//
// It lives in memory. A restart starts a new epoch, which invalidates every
// state handed out before it.
type index struct {
	epoch   string
	seq     uint64
	records map[key]*record
}

func newIndex() *index {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return &index{epoch: hex.EncodeToString(b[:]), records: map[key]*record{}}
}

// put records msg as the current version of a resource, and reports whether it
// differs from the version already held.
func (ix *index) put(k key, msg proto.Message, seriesID string) bool {
	prev, ok := ix.records[k]
	if ok && !prev.removed && proto.Equal(prev.msg, msg) {
		return false
	}
	ix.seq++
	created := ix.seq
	if ok && !prev.removed && k.hasDependents() {
		created = prev.created
	}
	ix.records[k] = &record{
		key:      k,
		msg:      msg,
		created:  created,
		modseq:   ix.seq,
		seriesID: seriesID,
	}
	return true
}

func (ix *index) hasLive(k key) bool {
	r, ok := ix.records[k]
	return ok && !r.removed
}

// putState records st unless it is at the default state and has no live record
// to reset.
func (ix *index) putState(chapterID string, st *musubiv1.ChapterState, seriesID string) bool {
	k := key{kindState, chapterID}
	if isDefaultChapterState(st) && !ix.hasLive(k) {
		return false
	}
	return ix.put(k, st, seriesID)
}

// apply brings the index up to date with a snapshot, and reports whether
// anything changed.
//
// Resources are numbered in dependency order: a series before its library
// entry and chapters, and a chapter before its state. A page cut anywhere in
// the feed therefore never holds a resource without the ones it depends on.
func (ix *index) apply(snap *snapshot) bool {
	before := ix.seq
	seen := make(map[key]struct{}, len(ix.records))
	put := func(k key, msg proto.Message, seriesID string) {
		seen[k] = struct{}{}
		ix.put(k, msg, seriesID)
	}

	for _, c := range snap.catalogs {
		put(key{kindCatalog, c.GetId()}, c, "")
	}
	for _, c := range snap.categories {
		put(key{kindCategory, c.GetId()}, c, "")
	}
	if snap.refresh != nil {
		put(key{kindRefresh, ""}, snap.refresh, "")
	}
	for _, s := range snap.series {
		id := s.series.GetId()
		put(key{kindSeries, id}, s.series, "")
		put(key{kindEntry, id}, s.entry, id)
		for _, c := range s.chapters {
			chID := c.chapter.GetId()
			put(key{kindChapter, chID}, c.chapter, id)
			if ix.putState(chID, c.state, id) || ix.hasLive(key{kindState, chID}) {
				seen[key{kindState, chID}] = struct{}{}
			}
		}
	}

	var gone []*record
	for k, r := range ix.records {
		if _, ok := seen[k]; !ok && !r.removed && k.kind != kindRefresh {
			gone = append(gone, r)
		}
	}
	// Map order is random; a fixed order keeps the feed reproducible.
	slices.SortFunc(gone, func(a, b *record) int {
		return cmp.Or(cmp.Compare(a.key.kind, b.key.kind), cmp.Compare(a.key.id, b.key.id))
	})
	for _, r := range gone {
		_, seriesLives := seen[key{kindSeries, r.seriesID}]
		switch {
		case r.key.kind == kindEntry, r.key.kind == kindState:
			// Removed along with the series or chapter they belong to.
			delete(ix.records, r.key)
		case r.key.kind == kindChapter && !seriesLives:
			delete(ix.records, r.key)
		default:
			ix.seq++
			ix.records[r.key] = &record{key: r.key, modseq: ix.seq, removed: true}
		}
	}
	return ix.seq != before
}

type change struct {
	rec *record
	seq uint64
}

// changes returns up to limit records changed after since, oldest change first,
// the sequence number the caller is at after applying them, and whether more
// remain. A live resource the caller has not seen yet is ordered by when it was
// created so it still arrives before its dependents if updated later.
func (ix *index) changes(since uint64, limit int) (page []*record, next uint64, more bool) {
	var changed []change
	for _, r := range ix.records {
		// A client starting from nothing has nothing to remove.
		if r.modseq <= since || (r.removed && since == 0) {
			continue
		}
		seq := r.modseq
		if !r.removed && r.created > since {
			seq = r.created
		}
		changed = append(changed, change{r, seq})
	}
	slices.SortFunc(changed, func(a, b change) int { return cmp.Compare(a.seq, b.seq) })
	more = len(changed) > limit
	if more {
		changed = changed[:limit]
	}
	page = make([]*record, len(changed))
	for i, c := range changed {
		page[i] = c.rec
	}
	if more {
		return page, changed[len(changed)-1].seq, true
	}
	return page, ix.seq, false
}

func (ix *index) state(seq uint64) string {
	return fmt.Sprintf("%s:%d", ix.epoch, seq)
}

// parse reads a state this index handed out. It fails for a state from another
// epoch, which the index knows nothing about.
func (ix *index) parse(state string) (uint64, bool) {
	if state == "" {
		return 0, true
	}
	epoch, number, ok := strings.Cut(state, ":")
	if !ok || epoch != ix.epoch {
		return 0, false
	}
	seq, err := strconv.ParseUint(number, 10, 64)
	if err != nil || seq > ix.seq {
		return 0, false
	}
	return seq, true
}

// response lays a page of records out as a sync response page.
func response(page []*record) *musubiv1.SyncResponse_Page {
	resp := &musubiv1.SyncResponse_Page{}
	for _, r := range page {
		if r.removed {
			switch r.key.kind {
			case kindCatalog:
				resp.RemovedCatalogIds = append(resp.RemovedCatalogIds, r.key.id)
			case kindCategory:
				resp.RemovedCategoryIds = append(resp.RemovedCategoryIds, r.key.id)
			case kindSeries:
				resp.RemovedSeriesIds = append(resp.RemovedSeriesIds, r.key.id)
			case kindChapter:
				resp.RemovedChapterIds = append(resp.RemovedChapterIds, r.key.id)
			}
			continue
		}
		switch msg := r.msg.(type) {
		case *musubiv1.Catalog:
			resp.Catalogs = append(resp.Catalogs, msg)
		case *musubiv1.Category:
			resp.Categories = append(resp.Categories, msg)
		case *musubiv1.LibraryRefresh:
			resp.LibraryRefresh = msg
		case *musubiv1.Series:
			resp.Series = append(resp.Series, msg)
		case *musubiv1.LibraryEntry:
			resp.LibraryEntries = append(resp.LibraryEntries, msg)
		case *musubiv1.Chapter:
			resp.Chapters = append(resp.Chapters, msg)
		case *musubiv1.ChapterState:
			resp.ChapterStates = append(resp.ChapterStates, msg)
		}
	}
	return resp
}
