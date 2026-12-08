package runner

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/marcioapm/lux/internal/proto"
)

// A Welcome asks for a heartbeat at once: the one due may have timed out
// while luxd was away, and waiting a full interval after it outlasted the
// lease of placements last renewed before a luxd restart (2026-12-08).
func TestWelcomeKicksHeartbeat(t *testing.T) {
	r := &Runner{log: slog.New(slog.NewTextHandler(io.Discard, nil)), placements: map[string]*placement{}, hbNow: make(chan struct{}, 1)}
	r.onWelcome(context.Background(), proto.Welcome{LeaseSeconds: 30})
	select {
	case <-r.hbNow:
	default:
		t.Fatal("onWelcome did not kick a heartbeat")
	}
	// A kick already pending (a heartbeat in flight) is kept, not blocked on.
	r.kickHeartbeat()
	r.onWelcome(context.Background(), proto.Welcome{LeaseSeconds: 30})
	if len(r.hbNow) != 1 {
		t.Fatalf("pending kicks = %d, want 1", len(r.hbNow))
	}
}
