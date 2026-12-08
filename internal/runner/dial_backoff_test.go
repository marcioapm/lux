package runner

import (
	"testing"
	"time"

	"github.com/marcioapm/lux/internal/proto"
)

func fixedRand(v float64) func() float64 { return func() float64 { return v } }

// schedule is the waits after n disconnects, each a wait after the last
// (now advances by the wait), welcomed per welcome(i).
func schedule(b *dialBackoff, start time.Time, n int, welcome func(i int, now time.Time) time.Time) []time.Duration {
	now := start
	var ws []time.Duration
	for i := range n {
		d := b.wait(now, welcome(i, now))
		ws = append(ws, d)
		now = now.Add(d)
	}
	return ws
}

func never(int, time.Time) time.Time { return time.Time{} }

func sec(ds ...float64) []time.Duration {
	var out []time.Duration
	for _, d := range ds {
		out = append(out, time.Duration(d*float64(time.Second)))
	}
	return out
}

func equalDurations(a, b []time.Duration) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Failed dials without a Welcome double up to MaxReconnectWait: a luxd
// that refuses is not dialed in a hot loop.
func TestDialBackoffGrowsWithoutWelcome(t *testing.T) {
	b := &dialBackoff{rand: fixedRand(0.5)}
	got := schedule(b, time.Unix(1000, 0), 7, never)
	if want := sec(0.5, 1, 2, 4, 8, 10, 10); !equalDurations(got, want) {
		t.Fatalf("waits %v, want %v", got, want)
	}
}

// After a dropped connection luxd had welcomed, however briefly, the
// schedule starts over at minBackoff: a luxd restart is met within a
// second, whatever the backoff was before (2026-12-08: a connection under
// MaxReconnectWait old started at the cap, and a refused dial pushed the
// Hello past the lease).
func TestDialBackoffResetsAfterWelcomedDisconnect(t *testing.T) {
	b := &dialBackoff{rand: fixedRand(0.5)}
	now := time.Unix(1000, 0)
	// Earlier failures grew the backoff to the cap.
	for range 6 {
		now = now.Add(b.wait(now, time.Time{}))
	}
	if b.next != proto.MaxReconnectWait {
		t.Fatalf("next %v, want the cap", b.next)
	}
	// Welcomed, connected 3 s (under MaxReconnectWait), then luxd restarts:
	// dials refused until it listens.
	welcomed := now
	now = now.Add(3 * time.Second)
	got := schedule(b, now, 5, func(i int, _ time.Time) time.Time {
		if i == 0 {
			return welcomed
		}
		return time.Time{}
	})
	if want := sec(0.5, 1, 2, 4, 8); !equalDurations(got, want) {
		t.Fatalf("waits after a welcomed disconnect %v, want %v", got, want)
	}
}

// A luxd that welcomes and drops at once, again and again, is still
// backed off from: the schedule starts over at most once per
// MaxReconnectWait.
func TestDialBackoffRepeatedWelcomeDropGrows(t *testing.T) {
	b := &dialBackoff{rand: fixedRand(0.5)}
	got := schedule(b, time.Unix(1000, 0), 7, func(_ int, now time.Time) time.Time { return now })
	// Reset at 0 s; then 1, 2, 4, 8 (15.5 s since the reset): reset again.
	if want := sec(0.5, 1, 2, 4, 8, 0.5, 1); !equalDurations(got, want) {
		t.Fatalf("waits %v, want %v", got, want)
	}
}

// Each wait is within ±20% of the schedule's, and never above
// MaxReconnectWait.
func TestDialBackoffJitterBounds(t *testing.T) {
	for _, r := range []float64{0, 0.25, 0.999999} {
		b := &dialBackoff{rand: fixedRand(r)}
		nominal := sec(0.5, 1, 2, 4, 8, 10, 10)
		got := schedule(b, time.Unix(1000, 0), len(nominal), never)
		for i, d := range got {
			lo := time.Duration(float64(nominal[i]) * 0.8)
			hi := min(time.Duration(float64(nominal[i])*1.2), proto.MaxReconnectWait)
			if d < lo || d > hi {
				t.Fatalf("rand %v: wait %d = %v, want in [%v, %v]", r, i, d, lo, hi)
			}
		}
	}
	// The low end is reached: jitter is applied, not just bounded.
	b := &dialBackoff{rand: fixedRand(0)}
	if d := b.wait(time.Unix(1000, 0), time.Time{}); d != 400*time.Millisecond {
		t.Fatalf("rand 0: first wait %v, want 400ms", d)
	}
}
