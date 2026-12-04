package downloads

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/store"
	"google.golang.org/protobuf/proto"
)

type fakeUpstream struct {
	mu          sync.Mutex
	pages       map[int][]string
	images      map[string][]byte
	pagesCalled map[int]int
	fetchGate   chan struct{}
	fetchSignal chan struct{}
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	fetchCalls  atomic.Int32
}

func (f *fakeUpstream) FetchPages(ctx context.Context, chapterID int) ([]string, error) {
	f.mu.Lock()
	if f.pagesCalled == nil {
		f.pagesCalled = make(map[int]int)
	}
	f.pagesCalled[chapterID]++
	pages, ok := f.pages[chapterID]
	f.mu.Unlock()
	if !ok {
		return nil, ErrNotFound
	}
	return pages, nil
}

func (f *fakeUpstream) FetchImage(ctx context.Context, path string) ([]byte, error) {
	f.fetchCalls.Add(1)
	cur := f.inFlight.Add(1)
	for {
		prev := f.maxInFlight.Load()
		if cur <= prev || f.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer f.inFlight.Add(-1)

	if f.fetchSignal != nil {
		select {
		case f.fetchSignal <- struct{}{}:
		default:
		}
	}
	if f.fetchGate != nil {
		select {
		case <-f.fetchGate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	f.mu.Lock()
	data, ok := f.images[path]
	f.mu.Unlock()
	if !ok {
		return nil, ErrUpstream
	}
	return data, nil
}

func openTestManager(t *testing.T, up Upstream, opts ...func(*Manager)) (*Manager, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "connector.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	dlDir := filepath.Join(dir, "downloads")
	m, err := NewManager(dlDir, st, up)
	if err != nil {
		t.Fatal(err)
	}
	for _, opt := range opts {
		opt(m)
	}
	t.Cleanup(m.Close)
	return m, st, dlDir
}

func TestZipStructureCoalescingAndConcurrencyCap(t *testing.T) {
	ch10Pages := make([]string, 12)
	images := make(map[string][]byte, 16)
	for i := range ch10Pages {
		p := fmt.Sprintf("/api/v1/manga/1/chapter/10/page/%d", i)
		ch10Pages[i] = p
		images[p] = bytes.Repeat([]byte{byte('A' + i)}, 128)
	}
	ch11Pages := make([]string, 4)
	for i := range ch11Pages {
		p := fmt.Sprintf("/api/v1/manga/1/chapter/11/page/%d", i)
		ch11Pages[i] = p
		images[p] = bytes.Repeat([]byte{byte('M' + i)}, 128)
	}
	up := &fakeUpstream{
		pages: map[int][]string{
			10: ch10Pages,
			11: ch11Pages,
		},
		images: images,
	}

	m, _, _ := openTestManager(t, up)
	ctx := context.Background()
	paths, err := m.IssueDownloads(ctx, []int{10, 10, 11})
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 3 {
		t.Fatalf("len(paths) = %d, want 3", len(paths))
	}

	// Serve concurrently to verify singleflight build coalescing, semaphore limit <= 8,
	// and that unrequested chapter 11 is not pre-warmed.
	var wg sync.WaitGroup
	bodies := make([][]byte, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, paths[idx], nil)
			rec := httptest.NewRecorder()
			m.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("GET[%d] status = %d", idx, rec.Code)
				return
			}
			bodies[idx] = rec.Body.Bytes()
		}(i)
	}
	wg.Wait()

	if calls := up.fetchCalls.Load(); calls != 12 {
		t.Errorf("FetchImage calls = %d, want 12", calls)
	}
	if max := up.maxInFlight.Load(); max > defaultMaxConcurrentPageFetch {
		t.Errorf("max concurrent FetchImage = %d, want <= %d", max, defaultMaxConcurrentPageFetch)
	}
	if !bytes.Equal(bodies[0], bodies[1]) {
		t.Errorf("coalesced zip downloads differ")
	}

	zr, err := zip.NewReader(bytes.NewReader(bodies[0]), int64(len(bodies[0])))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 13 {
		t.Fatalf("zip entries = %d, want 13", len(zr.File))
	}
	var pb musubiv1.ListPagesResponse
	for _, f := range zr.File {
		if f.Method != zip.Store {
			t.Errorf("entry %s method = %d, want zip.Store", f.Name, f.Method)
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if f.Name == "pages.pb" {
			if err := proto.Unmarshal(b, &pb); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(pb.Pages) != 12 || pb.Pages[0].GetImage().GetPath() != "/api/v1/manga/1/chapter/10/page/0" {
		t.Fatalf("decoded pages.pb = %v", pb.Pages)
	}
}

func TestHeadRangeAndTokenExpiry(t *testing.T) {
	payload := bytes.Repeat([]byte("X"), 4096)
	up := &fakeUpstream{
		pages: map[int][]string{
			10: {"/api/v1/manga/1/chapter/10/page/0"},
		},
		images: map[string][]byte{
			"/api/v1/manga/1/chapter/10/page/0": payload,
		},
	}

	now := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	curNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	m, _, _ := openTestManager(t, up, func(m *Manager) {
		m.now = curNow
	})

	paths, err := m.IssueDownloads(context.Background(), []int{10})
	if err != nil {
		t.Fatal(err)
	}
	path := paths[0]

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodHead, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("full GET status = %d, want 200", rec.Code)
	}
	fullBody := rec.Body.Bytes()

	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Range", "bytes=0-99")
	rec = httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("partial GET status = %d, want 206", rec.Code)
	}
	firstPart := rec.Body.Bytes()

	req = httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Range", "bytes=100-")
	rec = httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("tail partial GET status = %d, want 206", rec.Code)
	}
	reassembled := append(firstPart, rec.Body.Bytes()...)
	if !bytes.Equal(reassembled, fullBody) {
		t.Fatalf("reassembled range body differs from full GET")
	}

	// Token stays valid until defaultTokenTTL passes.
	advance(23 * time.Hour)
	rec = httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET before TTL status = %d, want 200", rec.Code)
	}

	advance(2 * time.Hour)
	rec = httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET after TTL status = %d, want 404", rec.Code)
	}
}

func TestWaitRedirect(t *testing.T) {
	gate := make(chan struct{})
	sig := make(chan struct{}, 4)
	up := &fakeUpstream{
		pages: map[int][]string{
			10: {"/api/v1/manga/1/chapter/10/page/0"},
		},
		images: map[string][]byte{
			"/api/v1/manga/1/chapter/10/page/0": []byte("img"),
		},
		fetchGate:   gate,
		fetchSignal: sig,
	}

	m, _, dlDir := openTestManager(t, up, func(m *Manager) {
		m.waitHopTimeout = 20 * time.Millisecond
	})

	paths, err := m.IssueDownloads(context.Background(), []int{10})
	if err != nil {
		t.Fatal(err)
	}

	// Slow build returns 307 redirect on hop timeout.
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, paths[0], nil))
	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("slow build status = %d, want 307", rec.Code)
	}
	loc := rec.Header().Get("Location")
	wantLoc := strings.TrimPrefix(paths[0], "/downloads/") + "?wait=1"
	if loc != wantLoc {
		t.Fatalf("redirect Location = %q, want %q", loc, wantLoc)
	}

	// Unblock upstream fetch and follow redirect.
	close(gate)
	rec = httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, paths[0]+"?wait=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("redirected GET status = %d, want 200", rec.Code)
	}

	zipFile := filepath.Join(dlDir, "chapter-10.zip")
	if _, err := os.Stat(zipFile); err != nil {
		t.Fatalf("expected zip file at %s: %v", zipFile, err)
	}

	// DELETE is not supported.
	rec = httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, paths[0], nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE status = %d, want 405", rec.Code)
	}
}

func TestCleanupRemovesOrphanedZips(t *testing.T) {
	up := &fakeUpstream{
		pages: map[int][]string{
			10: {"/api/v1/manga/1/chapter/10/page/0"},
		},
		images: map[string][]byte{
			"/api/v1/manga/1/chapter/10/page/0": []byte("img"),
		},
	}
	now := time.Unix(1_800_000_000, 0)
	m, _, dlDir := openTestManager(t, up, func(m *Manager) {
		m.now = func() time.Time { return now }
	})

	paths, err := m.IssueDownloads(context.Background(), []int{10})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, paths[0], nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}

	activeZip := filepath.Join(dlDir, "chapter-10.zip")
	orphanZip := filepath.Join(dlDir, "chapter-999.zip")
	if err := os.WriteFile(orphanZip, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphanZip); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan zip not deleted: %v", err)
	}
	if _, err := os.Stat(activeZip); err != nil {
		t.Fatalf("active zip removed unexpectedly: %v", err)
	}

	now = now.Add(defaultTokenTTL)
	if err := m.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(activeZip); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired zip not deleted: %v", err)
	}
}

func TestConcurrentChaptersBuildSequentially(t *testing.T) {
	gate := make(chan struct{})
	sig := make(chan struct{}, 2)
	up := &fakeUpstream{
		pages: map[int][]string{
			10: {"/api/v1/manga/1/chapter/10/page/0"},
			11: {"/api/v1/manga/1/chapter/11/page/0"},
		},
		images: map[string][]byte{
			"/api/v1/manga/1/chapter/10/page/0": []byte("a"),
			"/api/v1/manga/1/chapter/11/page/0": []byte("b"),
		},
		fetchGate:   gate,
		fetchSignal: sig,
	}

	m, _, _ := openTestManager(t, up)
	paths, err := m.IssueDownloads(context.Background(), []int{10, 11})
	if err != nil {
		t.Fatal(err)
	}

	codes := make([]int, 2)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		rec := httptest.NewRecorder()
		m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, paths[0], nil))
		codes[0] = rec.Code
	}()

	<-sig

	wg.Add(1)
	go func() {
		defer wg.Done()
		rec := httptest.NewRecorder()
		m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, paths[1], nil))
		codes[1] = rec.Code
	}()

	// Wait until chapter 11's build has been registered, then confirm it has not started fetching yet.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		queued := m.builds[11] != nil
		m.mu.Unlock()
		if queued {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)

	up.mu.Lock()
	ch11PagesBefore := up.pagesCalled[11]
	up.mu.Unlock()
	if ch11PagesBefore != 0 {
		close(gate)
		wg.Wait()
		t.Fatalf("chapter 11 FetchPages calls while chapter 10 building = %d, want 0", ch11PagesBefore)
	}

	close(gate)
	wg.Wait()

	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("GET[%d] status = %d, want 200", i, code)
		}
	}
	up.mu.Lock()
	ch11PagesAfter := up.pagesCalled[11]
	up.mu.Unlock()
	if ch11PagesAfter != 1 {
		t.Fatalf("chapter 11 FetchPages calls after completion = %d, want 1", ch11PagesAfter)
	}

	// Verify Close() unblocks a build waiting on buildSem.
	gate2 := make(chan struct{})
	sig2 := make(chan struct{}, 2)
	up2 := &fakeUpstream{
		pages: map[int][]string{
			10: {"/api/v1/manga/1/chapter/10/page/0"},
			11: {"/api/v1/manga/1/chapter/11/page/0"},
		},
		images: map[string][]byte{
			"/api/v1/manga/1/chapter/10/page/0": []byte("a"),
			"/api/v1/manga/1/chapter/11/page/0": []byte("b"),
		},
		fetchGate:   gate2,
		fetchSignal: sig2,
	}
	m2, _, _ := openTestManager(t, up2)
	paths2, err := m2.IssueDownloads(context.Background(), []int{10, 11})
	if err != nil {
		t.Fatal(err)
	}

	var wg2 sync.WaitGroup
	wg2.Add(1)
	go func() {
		defer wg2.Done()
		m2.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, paths2[0], nil))
	}()
	<-sig2

	wg2.Add(1)
	go func() {
		defer wg2.Done()
		m2.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, paths2[1], nil))
	}()
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		m2.mu.Lock()
		queued := m2.builds[11] != nil
		m2.mu.Unlock()
		if queued {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	closed := make(chan struct{})
	go func() {
		m2.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() timed out waiting for queued build on buildSem")
	}
	wg2.Wait()
}
