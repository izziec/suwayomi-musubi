package api

import (
	"sync"
	"time"

	musubiv1 "github.com/izziec/suwayomi-musubi/gen/musubi/v1"
	"google.golang.org/protobuf/proto"
)

// Suwayomi can report a refresh it has just been asked for as not running
// before its job starts. For this long after starting one, "not running" is
// taken as still starting.
const refreshStartGrace = 10 * time.Second

// refreshTracker builds the LibraryRefresh resource from Suwayomi's update
// status, which only describes the present: it remembers how far the last
// refresh got.
type refreshTracker struct {
	mu sync.Mutex

	running          bool
	processed, total int
	startingUntil    time.Time
}

// start notes that a refresh was just requested.
func (t *refreshTracker) start(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.startingUntil = now.Add(refreshStartGrace)
	if !t.running {
		t.running, t.processed, t.total = true, 0, 0
	}
}

// observe takes Suwayomi's current status and returns the resource.
func (t *refreshTracker) observe(now time.Time, running bool, processed, total int) *musubiv1.LibraryRefresh {
	t.mu.Lock()
	defer t.mu.Unlock()

	switch {
	case running:
		t.startingUntil = time.Time{}
		t.running, t.processed, t.total = true, processed, total
	case t.running && now.Before(t.startingUntil):
		// Still starting.
	case t.running:
		t.running = false
		if total > 0 {
			t.processed, t.total = processed, total
		}
	default:
		if t.total == 0 && total > 0 {
			t.processed, t.total = processed, total
		}
	}

	return &musubiv1.LibraryRefresh{
		Running:   proto.Bool(t.running),
		Processed: proto.Uint32(uint32(max(t.processed, 0))),
		Total:     proto.Uint32(uint32(max(t.total, 0))),
	}
}
