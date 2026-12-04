package downloads

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/store"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
)

var (
	ErrNotFound = errors.New("not found")
	ErrUpstream = errors.New("upstream error")
)

const (
	defaultTokenTTL               = 24 * time.Hour
	defaultWaitHopTimeout         = 30 * time.Second
	defaultMaxWaitRedirects       = 12
	defaultBuildTimeout           = 15 * time.Minute
	defaultCleanupInterval        = time.Hour
	defaultMaxConcurrentBuilds    = 1
	defaultMaxConcurrentPageFetch = 8
)

type TokenStore interface {
	CreateDownloadTokens(ctx context.Context, sessionID string, tokens []store.NewDownloadToken, expiresAt time.Time) error
	LookupDownloadToken(ctx context.Context, hash []byte, now time.Time) (int, error)
	ActiveDownloadChapters(ctx context.Context, now time.Time) (map[int]bool, error)
}

type Upstream interface {
	FetchPages(ctx context.Context, chapterID int) ([]string, error)
	FetchImage(ctx context.Context, path string) ([]byte, error)
}

type buildState struct {
	done chan struct{}
	err  error
}

type Manager struct {
	dir        string
	store      TokenStore
	upstream   Upstream
	baseCtx    context.Context
	cancelBase context.CancelFunc
	now        func() time.Time

	tokenTTL         time.Duration
	waitHopTimeout   time.Duration
	maxWaitRedirects int
	buildTimeout     time.Duration
	cleanupInterval  time.Duration

	buildSem chan struct{}
	pageSem  chan struct{}

	mu     sync.Mutex
	builds map[int]*buildState
	closed bool
	wg     sync.WaitGroup
}

func NewManager(dir string, st TokenStore, upstream Upstream) (*Manager, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create downloads directory %s: %w", dir, err)
	}
	baseCtx, cancelBase := context.WithCancel(context.Background())
	m := &Manager{
		dir:              dir,
		store:            st,
		upstream:         upstream,
		baseCtx:          baseCtx,
		cancelBase:       cancelBase,
		now:              time.Now,
		tokenTTL:         defaultTokenTTL,
		waitHopTimeout:   defaultWaitHopTimeout,
		maxWaitRedirects: defaultMaxWaitRedirects,
		buildTimeout:     defaultBuildTimeout,
		cleanupInterval:  defaultCleanupInterval,
		buildSem:         make(chan struct{}, defaultMaxConcurrentBuilds),
		pageSem:          make(chan struct{}, defaultMaxConcurrentPageFetch),
		builds:           make(map[int]*buildState),
	}
	return m, nil
}

// Close stops all background builds and waits for them to finish.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.cancelBase()
	m.wg.Wait()
}

// IssueDownloads mints one capability token per chapter ID.
func (m *Manager) IssueDownloads(ctx context.Context, chapterIDs []int) ([]string, error) {
	tokens := make([]store.NewDownloadToken, len(chapterIDs))
	paths := make([]string, len(chapterIDs))
	for i, id := range chapterIDs {
		raw := randomToken()
		tokens[i] = store.NewDownloadToken{
			Hash:      hashToken(raw),
			ChapterID: id,
		}
		paths[i] = "/downloads/" + raw
	}

	if err := m.store.CreateDownloadTokens(ctx, SessionID(ctx), tokens, m.now().Add(m.tokenTTL)); err != nil {
		return nil, err
	}

	return paths, nil
}

// Handler serves unauthenticated, token-protected GET and HEAD requests under /downloads/{token}.
func (m *Manager) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.URL.Path, "/downloads/")
		if !ok || token == "" || strings.Contains(token, "/") {
			http.NotFound(w, r)
			return
		}

		switch r.Method {
		case http.MethodGet, http.MethodHead:
			m.handleGet(w, r, token)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

func (m *Manager) handleGet(w http.ResponseWriter, r *http.Request, token string) {
	hash := hashToken(token)
	chapterID, err := m.store.LookupDownloadToken(r.Context(), hash, m.now())
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		slog.Error("failed to look up download token", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	f, modTime, timedOut, err := m.acquireChapterFile(r.Context(), chapterID)
	if timedOut {
		wait := 0
		if raw := r.URL.Query().Get("wait"); raw != "" {
			if n, convErr := strconv.Atoi(raw); convErr == nil && n >= 0 {
				wait = n
			}
		}
		if wait >= m.maxWaitRedirects {
			http.Error(w, "chapter preparation timed out", http.StatusGatewayTimeout)
			return
		}
		w.Header().Set("Location", token+"?wait="+strconv.Itoa(wait+1))
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		slog.Error("chapter download build failed", "chapter_id", chapterID, "error", err)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	defer f.Close()

	http.ServeContent(w, r, fmt.Sprintf("chapter-%d.zip", chapterID), modTime, f)
}

// RunCleanup clears stale temp files at startup and runs periodic orphan cleanup until ctx is done.
func (m *Manager) RunCleanup(ctx context.Context) error {
	m.cleanStaleTempFiles()
	ticker := time.NewTicker(m.cleanupInterval)
	defer ticker.Stop()

	for {
		if err := m.Cleanup(ctx); err != nil && ctx.Err() == nil {
			slog.Error("failed to clean up downloads", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Cleanup deletes leftover temp files and chapter archives with no live download tokens.
func (m *Manager) Cleanup(ctx context.Context) error {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return err
	}
	active, err := m.store.ActiveDownloadChapters(ctx, m.now())
	if err != nil {
		return err
	}

	cutoff := m.now().Add(-m.buildTimeout)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		full := filepath.Join(m.dir, name)
		if strings.HasSuffix(name, ".tmp") {
			if info, infoErr := entry.Info(); infoErr == nil && info.ModTime().Before(cutoff) {
				_ = os.Remove(full)
			}
			continue
		}
		id, ok := parseZipChapterID(name)
		if !ok || active[id] {
			continue
		}
		m.mu.Lock()
		building := m.builds[id] != nil
		m.mu.Unlock()
		if !building {
			_ = os.Remove(full)
		}
	}
	return nil
}

func (m *Manager) cleanStaleTempFiles() {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".tmp") {
			_ = os.Remove(filepath.Join(m.dir, entry.Name()))
		}
	}
}

func (m *Manager) zipPath(chapterID int) string {
	return filepath.Join(m.dir, fmt.Sprintf("chapter-%d.zip", chapterID))
}

func parseZipChapterID(name string) (int, bool) {
	if !strings.HasPrefix(name, "chapter-") || !strings.HasSuffix(name, ".zip") {
		return 0, false
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(name, "chapter-"), ".zip")
	id, err := strconv.Atoi(raw)
	if err != nil || id < 0 {
		return 0, false
	}
	return id, true
}

func (m *Manager) runBuild(chapterID int, b *buildState) {
	defer m.wg.Done()

	var err error
	select {
	case m.buildSem <- struct{}{}:
		ctx, cancel := context.WithTimeout(m.baseCtx, m.buildTimeout)
		err = m.buildZip(ctx, chapterID)
		cancel()
		<-m.buildSem
	case <-m.baseCtx.Done():
		err = m.baseCtx.Err()
	}

	m.mu.Lock()
	b.err = err
	if m.builds[chapterID] == b {
		delete(m.builds, chapterID)
	}
	close(b.done)
	m.mu.Unlock()
}

func (m *Manager) buildZip(ctx context.Context, chapterID int) error {
	pages, err := m.upstream.FetchPages(ctx, chapterID)
	if err != nil {
		return err
	}
	if len(pages) == 0 {
		return fmt.Errorf("%w: empty page list for chapter %d", ErrUpstream, chapterID)
	}

	resp := &musubiv1.ListPagesResponse{
		Pages: make([]*musubiv1.Page, len(pages)),
	}
	for i, p := range pages {
		if p == "" {
			return fmt.Errorf("%w: empty page path at index %d", ErrUpstream, i)
		}
		resp.Pages[i] = &musubiv1.Page{
			Image: &musubiv1.ImageRef{Path: proto.String(p)},
		}
	}
	manifestBytes, err := proto.Marshal(resp)
	if err != nil {
		return err
	}

	images := make([][]byte, len(pages))
	eg, gctx := errgroup.WithContext(ctx)
	for i, p := range pages {
		eg.Go(func() error {
			select {
			case m.pageSem <- struct{}{}:
			case <-gctx.Done():
				return gctx.Err()
			}
			defer func() { <-m.pageSem }()

			img, err := m.upstream.FetchImage(gctx, p)
			if err != nil {
				return err
			}
			images[i] = img
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return err
	}

	tmpName := fmt.Sprintf("chapter-%d-%s.tmp", chapterID, randomToken()[:12])
	tmpPath := filepath.Join(m.dir, tmpName)
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}

	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = f.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	zw := zip.NewWriter(f)
	now := m.now()
	if err := writeStoredEntry(zw, "pages.pb", manifestBytes, now); err != nil {
		return err
	}
	for i, data := range images {
		if err := writeStoredEntry(zw, fmt.Sprintf("pages/%d", i), data, now); err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, m.zipPath(chapterID)); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}

func writeStoredEntry(zw *zip.Writer, name string, data []byte, modified time.Time) error {
	w, err := zw.CreateHeader(&zip.FileHeader{
		Name:     name,
		Method:   zip.Store,
		Modified: modified,
	})
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func (m *Manager) acquireChapterFile(ctx context.Context, chapterID int) (file *os.File, modTime time.Time, timedOut bool, err error) {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, time.Time{}, false, errors.New("manager closed")
		}
		b := m.builds[chapterID]
		if b == nil {
			f, openErr := os.Open(m.zipPath(chapterID))
			if openErr == nil {
				stat, statErr := f.Stat()
				m.mu.Unlock()
				if statErr != nil {
					_ = f.Close()
					return nil, time.Time{}, false, statErr
				}
				return f, stat.ModTime(), false, nil
			}
			if !errors.Is(openErr, os.ErrNotExist) {
				m.mu.Unlock()
				return nil, time.Time{}, false, openErr
			}
			b = &buildState{done: make(chan struct{})}
			m.builds[chapterID] = b
			m.wg.Add(1)
			go m.runBuild(chapterID, b)
		}
		m.mu.Unlock()

		timer := time.NewTimer(m.waitHopTimeout)
		select {
		case <-b.done:
			timer.Stop()
			if b.err != nil {
				return nil, time.Time{}, false, b.err
			}
		case <-ctx.Done():
			timer.Stop()
			return nil, time.Time{}, false, ctx.Err()
		case <-timer.C:
			return nil, time.Time{}, true, nil
		}
	}
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}
