package api

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"connectrpc.com/connect"
	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"github.com/izziec/suwayomi-musubi/internal/suwayomi"
	"google.golang.org/protobuf/proto"
)

const (
	defaultMaxChanges = 5000
	maxMaxChanges     = 20000

	// Every sync scans Suwayomi, so that a change made there shows up on the
	// next sync. Syncs this close together share one scan.
	scanReuse = 2 * time.Second
	// The pages of one sync share the scan the first page ran.
	continuationReuse = 5 * time.Minute

	// While a client is watching, the refresh status is polled this often, and
	// the library is scanned whenever the status moved.
	pollInterval = 3 * time.Second
	// Otherwise, a watched library is scanned this often.
	watchScanInterval = 30 * time.Second
	pollTimeout       = 2 * time.Minute

	// A state is resent this often even when unchanged, so proxies do not close
	// an idle stream.
	watchHeartbeat = 15 * time.Second
)

// syncer keeps the index current and serves it.
type syncer struct {
	// read takes a snapshot of Suwayomi, and refresh reads just its refresh
	// status.
	read    func(context.Context) (*snapshot, error)
	refresh func(context.Context) (*musubiv1.LibraryRefresh, error)
	now     func() time.Time

	// scanMu lets one scan run at a time; callers that waited for it find its
	// result fresh and reuse it.
	scanMu sync.Mutex

	mu            sync.Mutex
	index         *index
	gen           uint64
	scannedGen    uint64
	scannedAt     time.Time
	continuations map[uint64]time.Time
	watchers      map[chan struct{}]struct{}
	polling       bool
	wake          chan struct{}
}

func newSyncer(read func(context.Context) (*snapshot, error), refresh func(context.Context) (*musubiv1.LibraryRefresh, error), now func() time.Time) *syncer {
	return &syncer{
		read:          read,
		refresh:       refresh,
		now:           now,
		index:         newIndex(),
		continuations: map[uint64]time.Time{},
		watchers:      map[chan struct{}]struct{}{},
		wake:          make(chan struct{}, 1),
	}
}

// scan brings the index up to date with Suwayomi, unless a scan newer than
// maxAge already did. If a write invalidates the index while Suwayomi is being
// read, the stale snapshot is discarded and read again.
func (s *syncer) scan(ctx context.Context, maxAge time.Duration) error {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()

	for {
		s.mu.Lock()
		gen := s.gen
		fresh := s.scannedGen == gen && !s.scannedAt.IsZero() && s.now().Sub(s.scannedAt) < maxAge
		started := s.now()
		s.mu.Unlock()
		if fresh {
			return nil
		}

		snap, err := s.read(ctx)
		if err != nil {
			return err
		}

		s.mu.Lock()
		if s.gen != gen {
			s.mu.Unlock()
			continue
		}
		changed := s.index.apply(snap)
		s.scannedGen = gen
		s.scannedAt = started
		s.mu.Unlock()
		if changed {
			s.notify()
		}
		return nil
	}
}

// invalidate makes the next sync scan again, and has a watched library scanned
// right away. Called after the connector changes something in Suwayomi.
func (s *syncer) invalidate() {
	s.mu.Lock()
	s.gen++
	s.scannedAt = time.Time{}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// setRefresh records a refresh status read outside a scan, and reports whether
// it changed.
func (s *syncer) setRefresh(refresh *musubiv1.LibraryRefresh) bool {
	s.mu.Lock()
	changed := s.index.put(key{kindRefresh, ""}, refresh, "")
	s.mu.Unlock()
	if changed {
		s.notify()
	}
	return changed
}

// updateChapters updates chapter states in place when the index has already
// been scanned and holds every affected library chapter, avoiding a full
// library scan on progress, read, and bookmark updates.
func (s *syncer) updateChapters(chapters []suwayomi.ChapterFields) {
	if len(chapters) == 0 {
		return
	}
	s.mu.Lock()
	if s.scannedGen != s.gen || s.scannedAt.IsZero() {
		s.mu.Unlock()
		s.invalidate()
		return
	}
	for i := range chapters {
		c := &chapters[i]
		seriesRec := s.index.records[key{kindSeries, formatID(c.MangaId)}]
		if seriesRec == nil || seriesRec.removed {
			continue
		}
		chRec := s.index.records[key{kindChapter, formatID(c.Id)}]
		if chRec == nil || chRec.removed {
			s.mu.Unlock()
			s.invalidate()
			return
		}
	}

	s.gen++
	s.scannedGen = s.gen
	changed := false
	for i := range chapters {
		c := &chapters[i]
		seriesID := formatID(c.MangaId)
		seriesRec := s.index.records[key{kindSeries, seriesID}]
		if seriesRec == nil || seriesRec.removed {
			continue
		}
		if s.index.putState(formatID(c.Id), chapterState(c), seriesID) {
			changed = true
		}
	}
	s.mu.Unlock()
	if changed {
		s.notify()
	}
}

func (s *syncer) notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.watchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *syncer) currentState() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.index.state(s.index.seq)
}

func (s *syncer) Sync(ctx context.Context, req *connect.Request[musubiv1.SyncRequest]) (*connect.Response[musubiv1.SyncResponse], error) {
	limit := int(req.Msg.GetMaxChanges())
	if limit <= 0 {
		limit = defaultMaxChanges
	}
	limit = min(limit, maxMaxChanges)

	now := s.now()
	s.mu.Lock()
	for seq, at := range s.continuations {
		if now.Sub(at) >= continuationReuse {
			delete(s.continuations, seq)
		}
	}
	since, ok := s.index.parse(req.Msg.GetSinceState())
	_, continuation := s.continuations[since]
	pending := ok && since > 0 && since < s.index.seq
	s.mu.Unlock()
	if !ok {
		return connect.NewResponse(&musubiv1.SyncResponse{
			Result: &musubiv1.SyncResponse_Resync_{Resync: &musubiv1.SyncResponse_Resync{}},
		}), nil
	}

	maxAge := scanReuse
	switch {
	case continuation:
		maxAge = continuationReuse
	case pending:
		maxAge = watchScanInterval
	}
	if err := s.scan(ctx, maxAge); err != nil {
		return nil, upstream(err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	page, next, more := s.index.changes(since, limit)
	out := response(page)
	out.NewState = proto.String(s.index.state(next))
	out.HasMore = proto.Bool(more)
	if more {
		s.continuations[next] = s.now()
	}
	return connect.NewResponse(&musubiv1.SyncResponse{
		Result: &musubiv1.SyncResponse_Page_{Page: out},
	}), nil
}

func (s *syncer) Watch(ctx context.Context, _ *connect.Request[musubiv1.WatchRequest], stream *connect.ServerStream[musubiv1.WatchResponse]) error {
	if err := s.scan(ctx, watchScanInterval); err != nil {
		return upstream(err)
	}

	changed := make(chan struct{}, 1)
	s.mu.Lock()
	s.watchers[changed] = struct{}{}
	if !s.polling {
		s.polling = true
		go s.poll()
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.watchers, changed)
		s.mu.Unlock()
	}()

	heartbeat := time.NewTicker(watchHeartbeat)
	defer heartbeat.Stop()
	for {
		if err := stream.Send(&musubiv1.WatchResponse{State: proto.String(s.currentState())}); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		case <-heartbeat.C:
		}
	}
}

// poll keeps the index current while clients are watching, since nothing else
// tells the connector that Suwayomi changed. It stops when the last watcher
// leaves.
func (s *syncer) poll() {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-s.wake:
		}

		s.mu.Lock()
		if len(s.watchers) == 0 {
			s.polling = false
			s.mu.Unlock()
			return
		}
		due := s.scannedGen != s.gen || s.scannedAt.IsZero() || s.now().Sub(s.scannedAt) >= watchScanInterval
		s.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), pollTimeout)
		if !due {
			refresh, err := s.refresh(ctx)
			if err != nil {
				slog.Warn("polling the refresh status failed", "error", err)
			} else {
				// A refresh that moved has probably changed chapters too.
				due = s.setRefresh(refresh)
			}
		}
		if due {
			if err := s.scan(ctx, 0); err != nil {
				slog.Warn("scanning the library failed", "error", err)
			}
		}
		cancel()
	}
}
