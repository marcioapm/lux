package runner

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marcioapm/lux/internal/gitws"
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
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.onWelcome(context.Background(), proto.Welcome{LeaseSeconds: 30})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("onWelcome blocked on a kick already pending")
	}
	if len(r.hbNow) != 1 {
		t.Fatalf("pending kicks = %d, want 1", len(r.hbNow))
	}
}

// heartbeatLoop sends one heartbeat per interval, and one more per kick:
// a heartbeat does not kick the next (a hot loop of heartbeats).
func TestHeartbeatCadence(t *testing.T) {
	dir := t.TempDir()
	r := &Runner{cfg: Config{DataDir: dir}, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		placements: map[string]*placement{}, hbNow: make(chan struct{}, 1), git: gitws.New(filepath.Join(dir, "git"))}
	r.conn = newConn(r)
	r.conn.polling = true
	r.lease.Store(int64(3 * time.Second)) // a heartbeat every second

	ctx, cancel := context.WithCancel(context.Background())
	var sent atomic.Int64
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	wg.Go(func() { // a luxd that acks every report at once
		for ctx.Err() == nil {
			r.conn.mu.Lock()
			reports := r.conn.pollReports
			r.conn.pollReports = nil
			r.conn.mu.Unlock()
			for _, f := range reports {
				if f.Type == proto.MsgHeartbeat {
					sent.Add(1)
				}
				r.conn.dispatch(ctx, proto.Frame{Type: proto.MsgAck, ID: f.ID})
			}
			time.Sleep(time.Millisecond)
		}
	})
	r.kickHeartbeat()
	wg.Go(func() { r.heartbeatLoop(ctx) })
	// The kick at once, then at ~1 s and ~2 s.
	time.Sleep(2500 * time.Millisecond)
	if n := sent.Load(); n < 2 || n > 4 {
		t.Fatalf("%d heartbeats in 2.5 s at one a second plus a kick; want 3", n)
	}
}
