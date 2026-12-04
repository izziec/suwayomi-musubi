package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/gen/musubi/v1/musubiv1connect"
	"google.golang.org/protobuf/proto"
)

// fakeUpstream stands in for Suwayomi: it serves whatever snapshot it holds,
// and counts how often it is read.
type fakeUpstream struct {
	mu    sync.Mutex
	snap  *snapshot
	err   error
	reads int
	clock time.Time
}

func (f *fakeUpstream) read(context.Context) (*snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.snap, f.err
}

func (f *fakeUpstream) refresh(context.Context) (*musubiv1.LibraryRefresh, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap.refresh, f.err
}

func (f *fakeUpstream) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clock
}

func (f *fakeUpstream) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clock = f.clock.Add(d)
}

func (f *fakeUpstream) set(snap *snapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snap = snap
}

func (f *fakeUpstream) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func newTestSyncer(series ...seriesSnapshot) (*syncer, *fakeUpstream) {
	up := &fakeUpstream{snap: testSnapshot(series...), clock: time.Unix(1_700_000_000, 0)}
	return newSyncer(up.read, up.refresh, up.now), up
}

func syncOnce(t *testing.T, s *syncer, since string, limit uint32) *musubiv1.SyncResponse {
	t.Helper()
	req := &musubiv1.SyncRequest{MaxChanges: proto.Uint32(limit)}
	if since != "" {
		req.SinceState = proto.String(since)
	}
	resp, err := s.Sync(context.Background(), connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	return resp.Msg
}

func syncPage(t *testing.T, s *syncer, since string, limit uint32) *musubiv1.SyncResponse_Page {
	t.Helper()
	resp := syncOnce(t, s, since, limit)
	if resp.GetPage() == nil {
		t.Fatalf("expected a sync page, got %v", resp)
	}
	return resp.GetPage()
}

func TestSyncPagesShareOneScan(t *testing.T) {
	s, up := newTestSyncer(testSeries("1", "One", "10", "11", "12"), testSeries("2", "Two", "20"))

	var state string
	var series, chapters, pages int
	for {
		resp := syncPage(t, s, state, 3)
		series += len(resp.Series)
		chapters += len(resp.Chapters)
		state = resp.GetNewState()
		pages++
		// A client takes its time applying a page.
		up.advance(30 * time.Second)
		if !resp.GetHasMore() {
			break
		}
	}
	if series != 2 || chapters != 4 {
		t.Errorf("synced %d series and %d chapters, want 2 and 4", series, chapters)
	}
	if pages < 3 {
		t.Errorf("synced in %d pages, want several", pages)
	}
	if up.readCount() != 1 {
		t.Errorf("Suwayomi was scanned %d times for one sync, want 1", up.readCount())
	}
	if state != s.currentState() {
		t.Errorf("sync ended at %q, the server is at %q", state, s.currentState())
	}
}

func TestSyncContinuationSurvivesRetry(t *testing.T) {
	s, up := newTestSyncer(testSeries("1", "One", "10", "11", "12"), testSeries("2", "Two", "20"))
	first := syncPage(t, s, "", 3)
	up.advance(30 * time.Second)

	// A retry or concurrent client using the same continuation state still reuses the scan.
	for range 2 {
		syncPage(t, s, first.GetNewState(), 3)
	}
	if up.readCount() != 1 {
		t.Errorf("Suwayomi was scanned %d times across retried continuation, want 1", up.readCount())
	}
}

func TestSyncScansAgainForChangesMadeInSuwayomi(t *testing.T) {
	s, up := newTestSyncer(testSeries("1", "One", "10"))
	first := syncPage(t, s, "", 100)

	// Syncs close together share a scan.
	if resp := syncPage(t, s, first.GetNewState(), 100); len(resp.Series) != 0 || up.readCount() != 1 {
		t.Errorf("a second sync straight away rescanned (%d scans) or returned changes", up.readCount())
	}

	up.set(testSnapshot(testSeries("1", "Uno", "10")))
	up.advance(scanReuse)
	resp := syncPage(t, s, first.GetNewState(), 100)
	if len(resp.Series) != 1 || resp.Series[0].GetTitle() != "Uno" {
		t.Errorf("series after the change = %v", resp.Series)
	}
	if len(resp.Chapters) != 0 || len(resp.ChapterStates) != 0 {
		t.Errorf("unchanged chapters were sent again: %v %v", resp.Chapters, resp.ChapterStates)
	}
}

func TestSyncAfterWriteScansStraightAway(t *testing.T) {
	s, up := newTestSyncer(testSeries("1", "One", "10"))
	first := syncPage(t, s, "", 100)

	next := testSnapshot(testSeries("1", "One", "10"))
	next.series[0].chapters[0].state.Read = proto.Bool(true)
	up.set(next)
	s.invalidate()

	resp := syncPage(t, s, first.GetNewState(), 100)
	if len(resp.ChapterStates) != 1 || !resp.ChapterStates[0].GetRead() {
		t.Errorf("chapter states after a write = %v", resp.ChapterStates)
	}
}

func TestSyncWriteDuringScanDiscardsStaleSnapshot(t *testing.T) {
	up := &fakeUpstream{
		snap:  testSnapshot(testSeries("1", "One", "10")),
		clock: time.Unix(1_700_000_000, 0),
	}
	reading := make(chan struct{})
	release := make(chan struct{})
	var intercept sync.Once

	read := func(ctx context.Context) (*snapshot, error) {
		snap, err := up.read(ctx)
		if snap != nil && len(snap.series) == 0 {
			intercept.Do(func() {
				close(reading)
				<-release
			})
		}
		return snap, err
	}
	s := newSyncer(read, up.refresh, up.now)
	first := syncPage(t, s, "", 100)

	// Series 1 is removed and a background scan starts reading that removal.
	up.set(testSnapshot())
	s.invalidate()
	scanDone := make(chan error, 1)
	go func() {
		scanDone <- s.scan(context.Background(), 0)
	}()
	<-reading

	// Before that scan finishes, series 1 is added back and invalidates again.
	returned := testSeries("1", "One", "10")
	returned.entry.CategoryIds = []string{"1"}
	up.set(testSnapshot(returned))
	s.invalidate()
	close(release)

	if err := <-scanDone; err != nil {
		t.Fatal(err)
	}

	resp := syncPage(t, s, first.GetNewState(), 100)
	if len(resp.RemovedSeriesIds) != 0 {
		t.Fatalf("removed series = %v, want none", resp.RemovedSeriesIds)
	}
	if len(resp.LibraryEntries) != 1 || resp.LibraryEntries[0].GetSeriesId() != "1" {
		t.Errorf("library entries = %v, want updated entry for series 1", resp.LibraryEntries)
	}
	if len(resp.Chapters) != 0 {
		t.Errorf("unchanged chapters were resent after discarded removal: %v", resp.Chapters)
	}
}

func TestSyncUnknownStateRequiresResync(t *testing.T) {
	s, _ := newTestSyncer(testSeries("1", "One", "10"))
	syncPage(t, s, "", 100)

	resp := syncOnce(t, s, newIndex().state(1), 100)
	if resp.GetResync() == nil {
		t.Fatal("a state from another epoch was accepted")
	}
	if resp.GetPage() != nil {
		t.Errorf("a resync response carried data: %v", resp)
	}
}

func TestSyncReportsUpstreamFailure(t *testing.T) {
	s, up := newTestSyncer()
	up.err = errors.New("boom")
	_, err := s.Sync(context.Background(), connect.NewRequest(&musubiv1.SyncRequest{}))
	if err == nil {
		t.Fatal("a failed scan was reported as success")
	}
}

func TestWatchSendsStateChanges(t *testing.T) {
	s, _ := newTestSyncer(testSeries("1", "One", "10"))
	mux := http.NewServeMux()
	mux.Handle(musubiv1connect.NewSyncServiceHandler(s))
	server := httptest.NewServer(mux)
	defer server.Close()
	client := musubiv1connect.NewSyncServiceClient(server.Client(), server.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := client.Watch(ctx, connect.NewRequest(&musubiv1.WatchRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	if !stream.Receive() {
		t.Fatalf("no first state: %v", stream.Err())
	}
	first := stream.Msg().GetState()
	if first == s.index.state(0) {
		t.Errorf("Watch sent unscanned zero state %q on cold start", first)
	}
	if first != s.currentState() {
		t.Errorf("first state = %q, want %q", first, s.currentState())
	}

	s.setRefresh(&musubiv1.LibraryRefresh{Running: proto.Bool(true), Processed: proto.Uint32(1)})
	for {
		if !stream.Receive() {
			t.Fatalf("no state after a change: %v", stream.Err())
		}
		if got := stream.Msg().GetState(); got != first {
			if got != s.currentState() {
				t.Errorf("state after a change = %q, want %q", got, s.currentState())
			}
			break
		}
	}

	// The state Watch reports is the one a sync ends at.
	var state string
	for {
		resp, err := client.Sync(ctx, connect.NewRequest(&musubiv1.SyncRequest{SinceState: optional(state), MaxChanges: proto.Uint32(2)}))
		if err != nil {
			t.Fatal(err)
		}
		page := resp.Msg.GetPage()
		if page == nil {
			t.Fatalf("expected a sync page, got %v", resp.Msg)
		}
		state = page.GetNewState()
		if !page.GetHasMore() {
			break
		}
	}
	if state != s.currentState() {
		t.Errorf("sync ended at %q, Watch reports %q", state, s.currentState())
	}
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func TestRefreshTracker(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var tr refreshTracker

	idle := tr.observe(now, false, 0, 0)
	if idle.GetRunning() {
		t.Errorf("idle = %v", idle)
	}

	// Suwayomi says "not running" for a moment after a refresh is requested.
	tr.start(now)
	starting := tr.observe(now.Add(time.Second), false, 0, 0)
	if !starting.GetRunning() {
		t.Errorf("starting = %v", starting)
	}

	running := tr.observe(now.Add(2*time.Second), true, 3, 10)
	if !running.GetRunning() || running.GetProcessed() != 3 || running.GetTotal() != 10 {
		t.Errorf("running = %v", running)
	}

	end := now.Add(time.Minute)
	done := tr.observe(end, false, 10, 10)
	if done.GetRunning() || done.GetProcessed() != 10 || done.GetTotal() != 10 {
		t.Errorf("done = %v", done)
	}

	// A refresh that never starts stops being reported once the grace runs out.
	tr.start(end)
	if stuck := tr.observe(end.Add(refreshStartGrace), false, 0, 0); stuck.GetRunning() {
		t.Errorf("a refresh that never started is still running: %v", stuck)
	}
}

func TestHistoryCursor(t *testing.T) {
	cursor := historyCursor{readAt: "1700000000", id: 42}
	got, err := parseHistoryCursor(cursor.token())
	if err != nil || got != cursor {
		t.Errorf("round trip = %v, %v", got, err)
	}
	for _, bad := range []string{"", "!!", "MQ", "djI6MTox"} {
		if _, err := parseHistoryCursor(bad); err == nil {
			t.Errorf("token %q accepted", bad)
		}
	}
}
