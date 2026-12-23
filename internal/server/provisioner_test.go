package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/marcioapm/lux/internal/proto"
	"github.com/marcioapm/lux/internal/store"
)

// poolState must not put a draining host in terminate while it still has
// a live placement: draining (from scale-down or a plain drain) only
// cordons, and the host's Run runs to completion. Once that placement has
// exited, the host is picked up for termination.
func TestPoolStateHoldsBackADrainingHostWithALivePlacement(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	execSQL(t, s, ctx, `INSERT INTO tenants (id, name) VALUES ('t1', 't1')`)
	execSQL(t, s, ctx, `INSERT INTO pools (id, tenant_id, name, provider) VALUES ('pool1', 't1', 'burst', 'ec2')`)
	execSQL(t, s, ctx, `INSERT INTO hosts (id, tenant_id, name, pool_id, state, draining, provider_id, provision_requested_at)
		VALUES ('h1', 't1', 'h1', 'pool1', 'draining', true, 'i-123', now())`)
	execSQL(t, s, ctx, `INSERT INTO runs (id, tenant_id, spec, state, current_epoch) VALUES ('r1', 't1', '{}', 'running', 1)`)
	execSQL(t, s, ctx, `INSERT INTO placements (id, tenant_id, run_id, host_id, epoch, state) VALUES ('p1', 't1', 'r1', 'h1', 1, 'running')`)

	pl := poolRow{ID: "pool1", Name: "burst", Provider: "ec2", TenantID: new("t1")}

	var st poolState
	if err := s.db.Tx(ctx, store.System(), func(tx pgx.Tx) error { return s.poolState(ctx, tx, pl, &st) }); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(st.terminate, func(h hostRef) bool { return h.ID == "h1" }) {
		t.Error("a draining host with a live placement is in terminate; want it held back until idle")
	}
	if !slices.ContainsFunc(st.existing, func(h hostRef) bool { return h.ID == "h1" && h.Draining }) {
		t.Error("the draining host is missing from existing")
	}

	execSQL(t, s, ctx, `UPDATE placements SET state = 'exited', exited_at = now() WHERE id = 'p1'`)

	st = poolState{}
	if err := s.db.Tx(ctx, store.System(), func(tx pgx.Tx) error { return s.poolState(ctx, tx, pl, &st) }); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(st.terminate, func(h hostRef) bool { return h.ID == "h1" }) {
		t.Error("a draining, idle host (its placement exited) is not in terminate")
	}
}

// A provisioned host whose runner is silent only because no luxd could hear
// it (a gap in luxd_alive) is not settled: an incomplete listing must not
// get it terminated. Once heartbeats are heard again, silence counts.
func TestPoolStateSilentHostNotSettledAfterAGap(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	execSQL(t, s, ctx, `INSERT INTO tenants (id, name) VALUES ('t1', 't1')`)
	execSQL(t, s, ctx, `INSERT INTO pools (id, tenant_id, name, provider) VALUES ('pool1', 't1', 'burst', 'ec2')`)
	execSQL(t, s, ctx, `INSERT INTO hosts (id, tenant_id, name, pool_id, state, provider_id, provision_requested_at, tagged, last_heartbeat)
		VALUES ('h1', 't1', 'h1', 'pool1', 'ready', 'i-123', now() - interval '1 hour', true, now() - interval '10 minutes')`)
	execSQL(t, s, ctx, `INSERT INTO luxd_alive (instance, at, resumed_at) VALUES ('luxd_a', now(), now())`)
	pl := poolRow{ID: "pool1", Name: "burst", Provider: "ec2", TenantID: new("t1")}
	settled := func() bool {
		t.Helper()
		var st poolState
		if err := s.db.Tx(ctx, store.System(), func(tx pgx.Tx) error { return s.poolState(ctx, tx, pl, &st) }); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(st.existing, func(h hostRef) bool { return h.ID == "h1" })
		if i < 0 {
			t.Fatal("h1 missing from existing")
		}
		return st.existing[i].Settled
	}
	if settled() {
		t.Error("just after a gap: a silent host is settled; want not")
	}
	execSQL(t, s, ctx, `UPDATE luxd_alive SET resumed_at = now() - interval '10 minutes'`)
	if !settled() {
		t.Error("long after a gap: a silent host is not settled; want settled")
	}
}

// regionProvider lists its instances only for a template of region "a",
// and nothing at all while down.
type regionProvider struct {
	*planningProvider
	down bool
}

func (p *regionProvider) Instances(_ context.Context, tmpl json.RawMessage, _ map[string]string) (map[string]Instance, error) {
	var in struct{ Region string }
	if err := json.Unmarshal(tmpl, &in); err != nil {
		return nil, err
	}
	switch {
	case p.down:
		return nil, errors.New("listing failed")
	case in.Region != "a":
		return nil, nil
	}
	return p.instances, nil
}

// unrecordedLaunch is a pool in region "a" with waiting Runs and one host,
// launched there, whose instance id was not recorded.
func unrecordedLaunch(t *testing.T, runs int) (*Server, poolRow, *regionProvider, string) {
	t.Helper()
	s, pl, p := planningFixture(t, runs)
	pl.Template = json.RawMessage(`{"region":"a"}`)
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.launch(ctx, &cancelAfterLaunch{planningProvider: p, cancel: cancel}, pl, nil); err == nil || len(p.hosts) != 1 {
		t.Fatalf("launch: %v with %d launched, want one whose id is not recorded", err, len(p.hosts))
	}
	return s, pl, &regionProvider{planningProvider: p}, p.hosts[0]
}

func registerLaunched(t *testing.T, s *Server, pl poolRow, id string) {
	t.Helper()
	tok := &hostToken{ID: queryOne[string](t, s, `SELECT token_id FROM hosts WHERE id = $1`, id), TenantID: pl.TenantID, PoolID: &pl.ID}
	w, err := s.registerHost(context.Background(), tok, proto.Hello{ProtocolVersion: proto.Version, Arch: "arm64",
		Name:     queryOne[string](t, s, `SELECT name FROM hosts WHERE id = $1`, id),
		Capacity: proto.Capacity{CPUs: 4, Memory: 100, Disk: 100, Runs: 4}})
	if err != nil || w.HostID != id {
		t.Fatalf("registered as %q, %v; want %s", w.HostID, err, id)
	}
	s.hub.polled(id)
}

// requireHost reconciles pl with a listing, then compares the host's state,
// instance id, whether its token is valid, and how many instances are left.
func requireHost(t *testing.T, s *Server, pl poolRow, p *regionProvider, id, when, want string, instances int) {
	t.Helper()
	if err := s.reconcilePool(context.Background(), p, pl, true); err != nil {
		t.Fatal(err)
	}
	got := queryOne[string](t, s, `SELECT concat_ws(' ', h.state, coalesce(h.provider_id, '-'), CASE WHEN k.revoked_at IS NULL THEN 'valid' ELSE 'revoked' END)
		FROM hosts h JOIN host_tokens k ON k.id = h.token_id WHERE h.id = $1`, id)
	if got != want || len(p.instances) != instances {
		t.Fatalf("%s: host %q with %d instances, want %q with %d", when, got, len(p.instances), want, instances)
	}
}

const pastLaunchTimeout = `UPDATE hosts SET provision_requested_at = now() - interval '1 hour' WHERE id = $1`

// A registered host outlives a provider whose listings fail for longer than
// the launch timeout, and gets its instance id from the first that works.
func TestRegisteredHostWithoutInstanceIDOutlivesFailedListings(t *testing.T) {
	s, pl, p, id := unrecordedLaunch(t, 1)
	ctx := context.Background()
	registerLaunched(t, s, pl, id)
	if err := s.scheduleOnce(ctx); err != nil {
		t.Fatal(err)
	}
	execSQL(t, s, ctx, pastLaunchTimeout, id)
	p.down = true
	requireHost(t, s, pl, p, id, "listings fail", "ready - valid", 1)

	// Lost for longer than the grace, then back by a heartbeat.
	execSQL(t, s, ctx, `UPDATE hosts SET state = 'lost', lost_at = now() - interval '1 hour' WHERE id = $1`, id)
	var version string
	if err := s.heartbeatVersion(ctx, id, proto.Heartbeat{}, &version); err != nil {
		t.Fatal(err)
	}
	requireHost(t, s, pl, p, id, "back from lost", "ready - valid", 1)

	p.down = false
	requireHost(t, s, pl, p, id, "listings work", "ready i-1 valid", 1)
	if n := queryOne[int](t, s, `SELECT count(*) FROM placements WHERE host_id = $1 AND state IN `+livePlacementStates, id); n != 1 {
		t.Errorf("%d live placements on the host, want its Run's", n)
	}
}

// The pool moves to another region after the launch: the instance is still
// looked for where it was launched.
func TestInstanceIDFoundAfterThePoolChangesRegion(t *testing.T) {
	s, pl, p, id := unrecordedLaunch(t, 0)
	registerLaunched(t, s, pl, id)
	pl.Template = json.RawMessage(`{"region":"b"}`)
	requireHost(t, s, pl, p, id, "region changed", "ready i-1 valid", 1)
}

// Without an instance id, a host that never registered is written off at
// the launch timeout and a lost one after its grace, even while listings
// fail; the next listing that works ends the instance.
func TestHostWithoutInstanceIDOrRunnerIsWrittenOff(t *testing.T) {
	for _, tc := range []struct{ name, waiting, before, after string }{
		{"never registered", "provisioning - valid", `UPDATE hosts SET provision_requested_at = now() WHERE id = $1`, pastLaunchTimeout},
		{"lost", "lost - valid", `UPDATE hosts SET state = 'lost', lost_at = now(), provision_requested_at = now() - interval '1 hour' WHERE id = $1`,
			`UPDATE hosts SET lost_at = now() - interval '1 hour' WHERE id = $1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, pl, p, id := unrecordedLaunch(t, 0)
			ctx := context.Background()
			if tc.name == "lost" {
				registerLaunched(t, s, pl, id)
			}
			p.down = true
			execSQL(t, s, ctx, tc.before, id)
			requireHost(t, s, pl, p, id, "in time", tc.waiting, 1)
			execSQL(t, s, ctx, tc.after, id)
			requireHost(t, s, pl, p, id, "too late", "terminated - revoked", 1)
			p.down = false
			requireHost(t, s, pl, p, id, "listings work", "terminated - revoked", 0)
		})
	}
}
