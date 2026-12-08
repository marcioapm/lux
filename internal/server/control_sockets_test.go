package server

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/marcioapm/lux/internal/hoststat"
	"github.com/marcioapm/lux/internal/ids"
)

// The system tick records luxd's open file descriptors and the runner
// WebSockets in its hub on its control sample, and GET /v1/history serves
// them with luxd's process: the count of sockets follows the runners
// connected, and the fds hold at least both ends of each (this test's
// process is the runners too).
func TestControlSamplesRunnerSockets(t *testing.T) {
	t.Parallel()
	s := testServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // a watchdog
	defer cancel()
	s.cfg.DiskPaths = []string{}
	opKey := ids.Secret("luxk")
	execSQL(t, s, ctx, `INSERT INTO api_keys (id, tenant_id, name, key_hash, scopes) VALUES ('ko', NULL, 'o', $1, ARRAY['operator'])`, ids.Hash(opKey))
	wsURL, token, _ := runnerWSServer(t, s)

	const n = 3
	var hosts []string
	for i := range n {
		ws, _, id := dialRunner(t, ctx, wsURL, token, "h"+string(rune('1'+i)))
		defer ws.CloseNow()
		// It reads, as a runner does: luxd's close handshake is answered.
		go func() {
			for {
				if _, _, err := ws.Read(ctx); err != nil {
					return
				}
			}
		}()
		waitConn(t, s, id, nil)
		hosts = append(hosts, id)
	}
	sample := func() {
		t.Helper()
		if err := s.sampleSystem(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := hoststat.OpenFDs(); err != nil {
		t.Fatalf("this test needs /proc/self/fd: %v", err)
	}
	sample()
	first := time.Now()
	// One runner leaves: the next sample has one socket fewer. Samples are
	// a second apart at least: `at` is the transaction's start, and the
	// read below tells them apart by it.
	s.hub.Disconnect(hosts[0])
	waitGone(t, s, hosts[0])
	time.Sleep(time.Until(first.Add(time.Second)))
	sample()

	q := url.Values{"res": {"0"}, "from": {time.Now().Add(-time.Hour).Format(time.RFC3339Nano)},
		"to": {time.Now().Add(time.Minute).Format(time.RFC3339Nano)}}.Encode()
	ctl := historyRequest(t, s, opKey, "/v1/history?"+q).Control
	if ctl == nil || len(ctl.Luxd) != 1 || len(ctl.Luxd[0].Samples) != 2 {
		t.Fatalf("control: %+v", ctl)
	}
	got := ctl.Luxd[0].Samples
	for i, want := range []int{n, n - 1} {
		if got[i].RunnerSockets == nil || *got[i].RunnerSockets != want {
			t.Fatalf("sample %d: runnerSockets %v, want %d", i, derefInt(got[i].RunnerSockets), want)
		}
	}
	// Both ends of each runner's connection are this process's (the rest,
	// Postgres connections and listeners, come and go with other tests).
	if f := got[0].OpenFDs; f == nil || *f < 2*n {
		t.Fatalf("openFds %s, want at least %d", fmtPtr(f), 2*n)
	}
}

// A rollup keeps the bucket's mean of each: they are levels.
func TestControlRunnerSocketsRollup(t *testing.T) {
	t.Parallel()
	s := testServer(t)
	ctx := context.Background()
	opKey := ids.Secret("luxk")
	execSQL(t, s, ctx, `INSERT INTO api_keys (id, tenant_id, name, key_hash, scopes) VALUES ('ko', NULL, 'o', $1, ARRAY['operator'])`, ids.Hash(opKey))
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	started := hour.Add(-time.Hour)
	for i, p := range []struct {
		fds     int64
		sockets int
	}{{100, 2}, {120, 5}} {
		at := hour.Add(time.Duration(10+20*i) * time.Second)
		execSQL(t, s, ctx, `INSERT INTO system_samples (tenant_id, res, at) VALUES ('', 0, $1)`, at)
		execSQL(t, s, ctx, `INSERT INTO control_samples (instance, hostname, res, at, luxd_fds, runner_sockets, `+procCols+`)
			VALUES ('luxd_1', 'ctl', 0, $1, $2, $3, $4, 1, 100, 100, 50, 7)`, at, p.fds, p.sockets, started)
	}
	if err := s.rollupHistory(ctx); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"res": {"60"}, "from": {hour.Add(-time.Second).Format(time.RFC3339Nano)}, "to": {hour.Add(time.Hour).Format(time.RFC3339Nano)}}.Encode()
	ctl := historyRequest(t, s, opKey, "/v1/history?"+q).Control
	if ctl == nil || len(ctl.Luxd) != 1 || len(ctl.Luxd[0].Samples) != 1 {
		t.Fatalf("control: %+v", ctl)
	}
	sm := ctl.Luxd[0].Samples[0]
	if sm.OpenFDs == nil || *sm.OpenFDs != 110 || sm.RunnerSockets == nil || *sm.RunnerSockets != 4 {
		t.Fatalf("minute: openFds %s runnerSockets %v, want 110 and 4 (3.5 rounded, not the max 5)", fmtPtr(sm.OpenFDs), derefInt(sm.RunnerSockets))
	}
}
