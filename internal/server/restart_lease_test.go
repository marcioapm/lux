package server

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/marcioapm/lux/internal/proto"
	"github.com/marcioapm/lux/internal/store"
)

// restartFixture is a host registered once, then running r1 at epoch 1
// whose last renewal left leaseLeft of its lease, and a luxd that has just
// restarted after an outage shorter than aliveGap: the previous luxd's
// last alive record was 7 s before this one's, so no gap is recorded and
// heardSQL grants no grace.
func restartFixture(t *testing.T, s *Server, ctx context.Context, leaseLeft time.Duration) (tok *hostToken, hostID string) {
	t.Helper()
	tok = testHostToken(t, s, ctx)
	hostID = hello(t, s, ctx, tok, "", "")
	execSQL(t, s, ctx, `INSERT INTO tenants (id, name) VALUES ('t1', 't1')`)
	execSQL(t, s, ctx, `INSERT INTO runs (id, tenant_id, spec, state, current_epoch) VALUES ('r1', 't1', '{}', 'running', 1)`)
	execSQL(t, s, ctx, `INSERT INTO placements (id, tenant_id, run_id, host_id, epoch, state, lease_expires_at)
		VALUES ('p1', 't1', 'r1', $1, 1, 'running', now() + $2::interval)`, hostID, interval(leaseLeft))
	execSQL(t, s, ctx, `INSERT INTO luxd_alive (instance, at) VALUES ('luxd_old', now() - interval '7 seconds')`)
	if gap, err := s.recordAlive(ctx); err != nil || gap != nil {
		t.Fatalf("restart record: gap %v, err %v; want no gap (outage < aliveGap)", gap, err)
	}
	return tok, hostID
}

// elapse moves the fixture's clock forward by d: the lease and the host's
// heartbeat age by d, and luxd records itself alive as it does every
// aliveEvery (d is shorter than aliveGap, so no gap). The last record is
// put d before the clock, not moved back by d: the wall time the test
// took since does not count towards a gap.
func elapse(t *testing.T, s *Server, ctx context.Context, d time.Duration) {
	t.Helper()
	execSQL(t, s, ctx, `UPDATE placements SET lease_expires_at = lease_expires_at - $1::interval`, interval(d))
	execSQL(t, s, ctx, `UPDATE hosts SET last_heartbeat = last_heartbeat - $1::interval`, interval(d))
	execSQL(t, s, ctx, `UPDATE luxd_alive SET at = clock_timestamp() - $1::interval`, interval(d))
	if gap, err := s.recordAlive(ctx); err != nil || gap != nil {
		t.Fatalf("record after %v: gap %v, err %v; want no gap", d, gap, err)
	}
}

func p1State(t *testing.T, s *Server) (state, reason string) {
	t.Helper()
	systemScan(t, s, `SELECT state, coalesce(exit_reason, '') FROM placements WHERE id = 'p1'`, nil, &state, &reason)
	return state, reason
}

// The 2026-12-08 17:13 restart: luxd was down ~6 s (no gap), the runner's
// dial backoff brought it back 8.5 s after luxd started, with its live
// placement in the Hello and 8 s left on the lease its last heartbeat
// renewed. Its next heartbeat came a full interval after the one stuck
// while luxd was down timed out, past the lease. The runner was back and
// reported the placement live; the placement must not be lost.
func TestRestartLateReconnectKeepsLease(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	tok, _ := restartFixture(t, s, ctx, 8*time.Second)

	if _, err := s.registerHost(ctx, tok, proto.Hello{Name: "h1", ProtocolVersion: proto.Version, Arch: "arm64",
		Live: []proto.LivePlacement{{RunID: "r1", Epoch: 1, State: "running"}}}); err != nil {
		t.Fatal(err)
	}
	// 8.5 s later the reaper runs, before the runner's next heartbeat.
	elapse(t, s, ctx, 8500*time.Millisecond)
	reapHeartbeats(ctx, t, s)
	if st, reason := p1State(t, s); st != "running" {
		t.Fatalf("runner reconnected and reported r1 live, yet placement %q (%s); want running", st, reason)
	}
}

// The Hello's renewal is a single lease: a runner that reconnects and then
// stops heartbeating still has its placement lost once that lease runs out.
func TestRestartHelloRenewalStillExpires(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	tok, _ := restartFixture(t, s, ctx, 8*time.Second)
	if _, err := s.registerHost(ctx, tok, proto.Hello{Name: "h1", ProtocolVersion: proto.Version, Arch: "arm64",
		Live: []proto.LivePlacement{{RunID: "r1", Epoch: 1, State: "running"}}}); err != nil {
		t.Fatal(err)
	}
	// 24 s of the 30 s lease, leaving the wall time the test takes 6 s.
	for range 3 {
		elapse(t, s, ctx, 8*time.Second)
		reapHeartbeats(ctx, t, s)
		if st, reason := p1State(t, s); st != "running" {
			t.Fatalf("within the lease the Hello renewed: placement %q (%s)", st, reason)
		}
	}
	elapse(t, s, ctx, 8*time.Second)
	reapHeartbeats(ctx, t, s)
	if st, reason := p1State(t, s); st != "lost" || reason != "lease expired: host stopped heartbeating" {
		t.Fatalf("no heartbeat for a lease after the Hello: placement %q (%s); want lost by lease expiry", st, reason)
	}
}

// A Hello renews only what the host holds live at the epoch it reports:
// not a placement at a newer epoch than the runner has, nor one it holds
// at that epoch no longer live, nor one on another host the runner lists
// in error. Each is excluded twice over (reconciliation offers only the
// host's live placements at the reported epoch, and the UPDATE filters on
// host and state again), so this test fails only if both go;
// TestRenewHeldLeasesOnlyOnTheHost checks the UPDATE's filters alone.
func TestRestartHelloRenewsOnlyHeldEpoch(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	tok, h1 := restartFixture(t, s, ctx, 8*time.Second)
	// r1 has moved on to epoch 2 on h1, assigned (not yet taken up), so
	// reconciliation leaves it alone; the runner still reports epoch 1.
	// p1, lost, keeps a lease so that a renewal of it would show.
	execSQL(t, s, ctx, `UPDATE placements SET state = 'lost', ended_at = now() WHERE id = 'p1'`)
	execSQL(t, s, ctx, `UPDATE runs SET current_epoch = 2 WHERE id = 'r1'`)
	execSQL(t, s, ctx, `INSERT INTO placements (id, tenant_id, run_id, host_id, epoch, state, lease_expires_at)
		VALUES ('p2', 't1', 'r1', $1, 2, 'assigned', now() + interval '8 seconds')`, h1)
	// r2 runs on another host.
	execSQL(t, s, ctx, `INSERT INTO hosts (id, tenant_id, name, state, last_heartbeat) VALUES ('h2', 't1', 'h2', 'ready', now())`)
	execSQL(t, s, ctx, `INSERT INTO runs (id, tenant_id, spec, state, current_epoch) VALUES ('r2', 't1', '{}', 'running', 1)`)
	execSQL(t, s, ctx, `INSERT INTO placements (id, tenant_id, run_id, host_id, epoch, state, lease_expires_at)
		VALUES ('p3', 't1', 'r2', 'h2', 1, 'running', now() + interval '8 seconds')`)

	if _, err := s.registerHost(ctx, tok, proto.Hello{Name: "h1", ProtocolVersion: proto.Version, Arch: "arm64",
		Live: []proto.LivePlacement{{RunID: "r1", Epoch: 1, State: "running"}, {RunID: "r2", Epoch: 1, State: "running"}}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"p2", "p3"} {
		if left := leaseLeft(t, s, id); left > 8 {
			t.Fatalf("%s: lease %.1fs left after the Hello; want it unrenewed (≤ 8s)", id, left)
		}
	}
	// p1 is at the epoch reported, but no longer live: left alone.
	if st, reason := p1State(t, s); st != "lost" {
		t.Fatalf("p1: %q (%s) after the Hello; want still lost", st, reason)
	}
	if left := leaseLeft(t, s, "p1"); left > 8 {
		t.Fatalf("p1 (lost): lease %.1fs left after the Hello; want it unrenewed (≤ 8s)", left)
	}
}

func leaseLeft(t *testing.T, s *Server, id string) float64 {
	t.Helper()
	var left float64
	systemScan(t, s, `SELECT extract(epoch FROM lease_expires_at - now()) FROM placements WHERE id = $1`, []any{id}, &left)
	return left
}

// The renewal UPDATE renews only live placements on the host it is given
// at the candidate's epoch: a candidate (run, epoch) held on another host
// keeps that host's lease, one the host holds no longer live keeps its
// own, and so does the host's placement of a Run at another epoch.
func TestRenewHeldLeasesOnlyOnTheHost(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	_, h1 := restartFixture(t, s, ctx, 8*time.Second)
	execSQL(t, s, ctx, `INSERT INTO hosts (id, tenant_id, name, state, last_heartbeat) VALUES ('h2', 't1', 'h2', 'ready', now())`)
	execSQL(t, s, ctx, `INSERT INTO runs (id, tenant_id, spec, state, current_epoch) VALUES ('r2', 't1', '{}', 'running', 1)`)
	execSQL(t, s, ctx, `INSERT INTO placements (id, tenant_id, run_id, host_id, epoch, state, lease_expires_at)
		VALUES ('p3', 't1', 'r2', 'h2', 1, 'running', now() + interval '8 seconds')`)
	// r3 ended on h1: a candidate no longer live is not renewed either.
	execSQL(t, s, ctx, `INSERT INTO runs (id, tenant_id, spec, state, current_epoch) VALUES ('r3', 't1', '{}', 'running', 1)`)
	execSQL(t, s, ctx, `INSERT INTO placements (id, tenant_id, run_id, host_id, epoch, state, ended_at, lease_expires_at)
		VALUES ('p4', 't1', 'r3', $1, 1, 'lost', now(), now() + interval '8 seconds')`, h1)
	// r4 runs on h1 at epoch 2: a candidate at epoch 1 is not it.
	execSQL(t, s, ctx, `INSERT INTO runs (id, tenant_id, spec, state, current_epoch) VALUES ('r4', 't1', '{}', 'running', 2)`)
	execSQL(t, s, ctx, `INSERT INTO placements (id, tenant_id, run_id, host_id, epoch, state, lease_expires_at)
		VALUES ('p5', 't1', 'r4', $1, 2, 'running', now() + interval '8 seconds')`, h1)
	if err := s.db.Tx(ctx, store.System(), func(tx pgx.Tx) error {
		return s.renewHeldLeases(ctx, tx, h1, []string{"r1", "r2", "r3", "r4"}, []int{1, 1, 1, 1})
	}); err != nil {
		t.Fatal(err)
	}
	if left := leaseLeft(t, s, "p1"); left < 20 {
		t.Fatalf("p1 (on h1): lease %.1fs left; want renewed", left)
	}
	if left := leaseLeft(t, s, "p3"); left > 8 {
		t.Fatalf("p3 (on h2): lease %.1fs left; want unrenewed (≤ 8s)", left)
	}
	if left := leaseLeft(t, s, "p4"); left > 8 {
		t.Fatalf("p4 (lost, on h1): lease %.1fs left; want unrenewed (≤ 8s)", left)
	}
	if left := leaseLeft(t, s, "p5"); left > 8 {
		t.Fatalf("p5 (on h1 at epoch 2, candidate at 1): lease %.1fs left; want unrenewed (≤ 8s)", left)
	}
}

// The Hello renews in the reconciliation transaction, under the Run locks
// the reaper takes: a reap that found r1's lease expired, and waits for
// r1's lock behind the Hello, rechecks the lease the Hello renewed and
// leaves r1 running. A renewal after the Hello's locks are let go would
// let the reap judge the old lease.
func TestRestartHelloRenewsUnderTheRunLock(t *testing.T) {
	s := testServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tok, _ := restartFixture(t, s, ctx, 8*time.Second)
	execSQL(t, s, ctx, `UPDATE placements SET lease_expires_at = now() - interval '1 second' WHERE id = 'p1'`)

	locked, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- s.db.Tx(ctx, store.System(), func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM runs WHERE id = 'r1' FOR UPDATE`); err != nil {
				return err
			}
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	helloed := make(chan error, 1)
	go func() {
		_, err := s.registerHost(ctx, tok, proto.Hello{Name: "h1", ProtocolVersion: proto.Version, Arch: "arm64",
			Live: []proto.LivePlacement{{RunID: "r1", Epoch: 1, State: "running"}}})
		helloed <- err
	}()
	waitLockWaiters(t, ctx, s, 1)
	reaped := make(chan error, 1)
	go func() { reaped <- s.reapLeases(ctx) }()
	waitLockWaiters(t, ctx, s, 2)
	close(release)
	for _, c := range []chan error{held, helloed, reaped} {
		if err := <-c; err != nil {
			t.Fatal(err)
		}
	}
	if st, reason := p1State(t, s); st != "running" {
		t.Fatalf("the Hello renewed r1's lease before the reap had r1, yet placement %q (%s); want running", st, reason)
	}
}
