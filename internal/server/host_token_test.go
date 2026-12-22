package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/marcioapm/lux/internal/ids"
	"github.com/marcioapm/lux/internal/proto"
)

const otherToken = "the name is in use by a host registered with another token"

// hostTokens adds host tokens, each its own id as its secret: two of the
// platform's pool "default" (same1, same2), and t1's and t2's.
func hostTokens(t *testing.T, s *Server, ctx context.Context) map[string]*hostToken {
	t.Helper()
	namedPools(t, s, "default")
	execSQL(t, s, ctx, `INSERT INTO tenants (id, name) VALUES ('t1', 't1'), ('t2', 't2')`)
	toks := map[string]*hostToken{
		"same1": {PoolID: new("default")}, "same2": {PoolID: new("default")},
		"t1": {TenantID: new("t1")}, "t2": {TenantID: new("t2")},
	}
	for id, tok := range toks {
		tok.ID = id
		execSQL(t, s, ctx, `INSERT INTO host_tokens (id, tenant_id, pool_id, token_hash) VALUES ($1, $2, $3, $4)`,
			id, tok.TenantID, tok.PoolID, ids.Hash(id))
	}
	return toks
}

func helloFrom(ctx context.Context, s *Server, tok *hostToken, name, providerID string) (string, error) {
	w, err := s.registerHost(ctx, tok, proto.Hello{Name: name, ProviderID: providerID, ProtocolVersion: proto.Version, Arch: "arm64"})
	return w.HostID, err
}

// hostRecord is everything stored about a host: its row, messages and events.
func hostRecord(t *testing.T, s *Server, id string) string {
	t.Helper()
	return queryOne[string](t, s, `SELECT concat(to_jsonb(h),
			(SELECT jsonb_agg(m ORDER BY m.id) FROM host_messages m WHERE m.host_id = h.id),
			(SELECT jsonb_agg(e ORDER BY e.id) FROM host_events e WHERE e.host_id = h.id),
			(SELECT count(*) FROM pool_events), (SELECT count(*) FROM hosts))
		FROM hosts h WHERE id = $1`, id)
}

// requireRefused: a hello with tok for name is refused, host id unchanged.
func requireRefused(t *testing.T, s *Server, ctx context.Context, tok *hostToken, id, name, providerID string) {
	t.Helper()
	before := hostRecord(t, s, id)
	if got, err := helloFrom(ctx, s, tok, name, providerID); err == nil || !strings.Contains(err.Error(), otherToken) {
		t.Errorf("token %s: host %q, %v; want refused", tok.ID, got, err)
	}
	if after := hostRecord(t, s, id); after != before {
		t.Errorf("token %s's refused hello changed the host:\n%s\n%s", tok.ID, before, after)
	}
}

func runnerCall(s *Server, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

// Over the WebSocket: another token's hello for a connected host's name is
// closed with the reason, the host's connection and messages as they were.
// In another scope the name is another host's.
func TestAnotherTokensHelloIsRefused(t *testing.T) {
	s := testServer(t)
	logs := captureLog(s)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	toks := hostTokens(t, s, ctx)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/runner/v1/ws"
	id, err := helloFrom(ctx, s, toks["same1"], "h1", "")
	if err != nil {
		t.Fatal(err)
	}
	const queue = `INSERT INTO host_messages (host_id, type, payload) VALUES ($1, 'exit', '{}')`
	execSQL(t, s, ctx, queue, id)
	ws, _, _ := dialRunner(t, ctx, url, "same1", "h1")
	defer ws.CloseNow()
	conn := waitConn(t, s, id, nil)
	var sent proto.Frame
	if err := readFrame(ctx, ws, &sent); err != nil {
		t.Fatal(err)
	}
	// One message sent on this connection, not acked; now one that nothing
	// has sent (no notify).
	execSQL(t, s, ctx, queue, id)

	const tok = "same2"
	requireRefused(t, s, ctx, toks[tok], id, "h1", "")
	before := hostRecord(t, s, id)
	ws2, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}}})
	if err != nil {
		t.Fatal(err)
	}
	hello := proto.Hello{Name: "h1", ProtocolVersion: proto.Version}
	if err := writeFrame(ctx, ws2, proto.Frame{Type: proto.MsgHello, Data: proto.Marshal(hello)}); err != nil {
		t.Fatal(err)
	}
	var f proto.Frame
	if err := readFrame(ctx, ws2, &f); websocket.CloseStatus(err) != websocket.StatusPolicyViolation || !strings.Contains(err.Error(), otherToken) {
		t.Errorf("token %s: frame %q, %v; want closed with the reason", tok, f.Type, err)
	}
	if got := logs.String(); strings.Count(got, `level=WARN msg="runner refused" name="\"h1\""`) != 1 || !strings.Contains(got, otherToken) || strings.Contains(got, tok) {
		t.Errorf("logged %q; want one warning with the name and the reason, not the token", got)
	}
	if w := runnerCall(s, http.MethodPost, "/runner/v1/poll?name=h1", tok, `{"hello": `+string(proto.Marshal(hello))+`}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), otherToken) {
		t.Errorf("token %s by poll: %d %s", tok, w.Code, w.Body)
	}
	if after := hostRecord(t, s, id); after != before {
		t.Errorf("token %s changed the host:\n%s\n%s", tok, before, after)
	}
	for _, tok := range []string{"t1", "t2"} {
		if got, err := helloFrom(ctx, s, toks[tok], "h1", ""); err != nil || got == id {
			t.Errorf("%s's own h1: %q %v", tok, got, err)
		}
	}
	if s.hub.conn(id) != conn {
		t.Error("the host's connection was replaced")
	}

	// Its own token again, as a restarted runner: the same host, its
	// connection replaced, what it had not acked sent again.
	ws3, _, again := dialRunner(t, ctx, url, "same1", "h1")
	defer ws3.CloseNow()
	if again != id {
		t.Fatalf("restarted as %s, want %s", again, id)
	}
	waitConn(t, s, id, conn)
	for range 2 {
		var f proto.Frame
		if err := readFrame(ctx, ws3, &f); err != nil || f.Type != proto.MsgExit {
			t.Fatalf("redelivery: %+v %v", f, err)
		}
	}
}

// The warning for a refused hello quotes the name, cut.
func TestRefusedHelloLogsTheNameCut(t *testing.T) {
	s := testServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	logs := captureLog(s)
	hostTokens(t, s, ctx)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/runner/v1/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer same1"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	hello := proto.Hello{Name: "a\nb" + strings.Repeat("x", 1000), ProtocolVersion: proto.Version + 1}
	if err := writeFrame(ctx, ws, proto.Frame{Type: proto.MsgHello, Data: proto.Marshal(hello)}); err != nil {
		t.Fatal(err)
	}
	var f proto.Frame
	if err := readFrame(ctx, ws, &f); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("frame %q, %v; want closed", f.Type, err)
	}
	if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, strings.Repeat("x", 61)) || strings.Contains(got, strings.Repeat("x", 62)) ||
		!strings.Contains(got, "incompatible runner") || strings.Contains(got, "same1") {
		t.Errorf("logged %q; want one line with 64 bytes of the name and the reason", got)
	}
}

// Another token of the scope and pool is refused in every state a host can
// be in, static or launched by luxd; its own is accepted again, from lost too.
func TestHostKeepsItsTokenInEveryState(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	toks := hostTokens(t, s, ctx)
	execSQL(t, s, ctx, `INSERT INTO hosts (id, name, pool_id, state, token_id, provision_requested_at) VALUES
		('static', 'static', 'default', 'ready', 'same1', NULL), ('launched', 'launched', 'default', 'ready', 'same1', now()),
		('none', 'none', 'default', 'lost', NULL, NULL)`)
	for _, id := range []string{"static", "launched"} {
		for _, state := range []string{"provisioning", "ready", "draining", "lost"} {
			execSQL(t, s, ctx, `UPDATE hosts SET state = $2 WHERE id = $1`, id, state)
			requireRefused(t, s, ctx, toks["same2"], id, id, "")
		}
		if got, err := helloFrom(ctx, s, toks["same1"], id, ""); err != nil || got != id {
			t.Errorf("%s: its own token from lost: %q %v", id, got, err)
		}
		if got := queryOne[string](t, s, `SELECT concat_ws(' ', state, token_id) FROM hosts WHERE id = $1`, id); got != "ready same1" {
			t.Errorf("%s after: %s", id, got)
		}
	}
	// A host without a token is no token's.
	requireRefused(t, s, ctx, toks["same1"], "none", "none", "")
}

// A machine started again under a new name with a new token is a new host:
// what is queued for the old one stays the old one's.
func TestNewNameWithANewTokenIsANewHost(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	toks := hostTokens(t, s, ctx)
	old, err := helloFrom(ctx, s, toks["same1"], "h1", "i-1")
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, s, ctx, `INSERT INTO host_messages (host_id, type, payload) VALUES ($1, 'exit', '{}')`, old)
	execSQL(t, s, ctx, `UPDATE hosts SET state = 'lost', lost_at = now() WHERE id = $1`, old)
	before := queryOne[string](t, s, `SELECT to_jsonb(h)::text FROM hosts h WHERE id = $1`, old)

	poll := func(tok, name string) (host string, messages int) {
		t.Helper()
		hello := proto.Hello{Name: name, ProviderID: "i-1", ProtocolVersion: proto.Version}
		w := runnerCall(s, http.MethodPost, "/runner/v1/poll?name="+name, tok, `{"hello": `+string(proto.Marshal(hello))+`}`)
		var resp proto.PollResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); w.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: %d %s %v", name, w.Code, w.Body, err)
		}
		for _, f := range resp.Replies {
			if f.Type == proto.MsgWelcome {
				var welcome proto.Welcome
				if err := json.Unmarshal(f.Data, &welcome); err != nil {
					t.Fatal(err)
				}
				host = welcome.HostID
			}
		}
		return host, len(resp.Messages)
	}
	if host, n := poll("same2", "h2"); host == "" || host == old || n != 0 {
		t.Errorf("the new name: host %q with %d messages, want a new host with none", host, n)
	}
	if after := queryOne[string](t, s, `SELECT to_jsonb(h)::text FROM hosts h WHERE id = $1`, old); after != before {
		t.Errorf("the old host changed:\n%s\n%s", before, after)
	}
	if host, n := poll("same1", "h1"); host != old || n != 1 {
		t.Errorf("the old name: host %q with %d messages, want %s with 1", host, n, old)
	}
}

// A launched host is found by its instance id only with the token it was
// launched with and only until it registers, and never takes an instance id
// from its runner; a static host does.
func TestLaunchedHostKeepsItsInstance(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	toks := hostTokens(t, s, ctx)
	execSQL(t, s, ctx, `INSERT INTO hosts (id, name, pool_id, state, token_id, provision_requested_at, provider_id) VALUES
		('l1', 'l1', 'default', 'provisioning', 'same1', now(), 'i-1'), ('l2', 'l2', 'default', 'provisioning', 'same1', now(), NULL),
		('s1', 's1', 'default', 'ready', 'same1', NULL, 'i-3')`)

	// By provider id: only its own token finds the row.
	const row = `SELECT to_jsonb(h)::text FROM hosts h WHERE id = 'l1'`
	before := queryOne[string](t, s, row)
	got, err := helloFrom(ctx, s, toks["same2"], "renamed", "i-1")
	if err != nil || got == "l1" {
		t.Fatalf("another token by provider id: %q %v", got, err)
	}
	execSQL(t, s, ctx, `UPDATE hosts SET state = 'terminated' WHERE id = $1`, got) // frees the name
	if after := queryOne[string](t, s, row); after != before {
		t.Errorf("the launched host changed:\n%s\n%s", before, after)
	}
	if got, err := helloFrom(ctx, s, toks["same1"], "renamed", "i-1"); err != nil || got != "l1" {
		t.Fatalf("its own token by provider id: %q %v", got, err)
	}
	// Registered now, it is found by name only.
	if got, err := helloFrom(ctx, s, toks["same1"], "third", "i-1"); err != nil || got == "l1" {
		t.Fatalf("a third name with a ready host's provider id: %q %v; want a new host", got, err)
	}

	for _, c := range []struct{ host, name, said, want string }{
		{"l1", "renamed", "i-said", "i-1"},
		{"l1", "renamed", "", "i-1"},
		{"l2", "l2", "", ""},
		{"l2", "l2", "i-2", ""}, // luxd has not recorded one yet
		{"l2", "l2", "i-said", ""},
		{"s1", "s1", "i-said", "i-said"}, // static: a machine replaced under its name
	} {
		if got, err := helloFrom(ctx, s, toks["same1"], c.name, c.said); err != nil || got != c.host {
			t.Fatalf("%+v: %q %v", c, got, err)
		}
		if got := queryOne[string](t, s, `SELECT coalesce(provider_id, '') FROM hosts WHERE id = $1`, c.host); got != c.want {
			t.Errorf("%s said %q: provider id %q, want %q", c.host, c.said, got, c.want)
		}
	}
}

// A launch cut short before its instance id is recorded: the host gets the
// id from the provider's listing, whatever its runner says, and ending the
// host ends that instance alone.
func TestInterruptedLaunchTakesItsInstanceFromTheListing(t *testing.T) {
	s, pl, p := planningFixture(t, 0)
	ctx := context.Background()
	launchCtx, cancel := context.WithCancel(ctx)
	if err := s.launch(launchCtx, &cancelAfterLaunch{planningProvider: p, cancel: cancel}, pl, nil); err == nil || len(p.hosts) != 1 {
		t.Fatalf("launch: %v with %d launched, want one whose id is not recorded", err, len(p.hosts))
	}
	id, own := p.hosts[0], "i-1"
	// Another host of the pool, with its instance.
	observePlanningHost(t, s, "i-other", "ready", proto.Capacity{}, map[string]string{})
	p.instances["i-other"] = Instance{State: "running", Tags: map[string]string{tagHost: "i-other"}}
	providerID := func() string {
		t.Helper()
		return queryOne[string](t, s, `SELECT coalesce(provider_id, '') FROM hosts WHERE id = $1`, id)
	}

	tok := &hostToken{ID: queryOne[string](t, s, `SELECT token_id FROM hosts WHERE id = $1`, id), TenantID: pl.TenantID, PoolID: &pl.ID}
	name := queryOne[string](t, s, `SELECT name FROM hosts WHERE id = $1`, id)
	if got, err := helloFrom(ctx, s, tok, name, "i-other"); err != nil || got != id {
		t.Fatalf("registered as %q, %v; want %s", got, err, id)
	}
	if got := providerID(); got != "" {
		t.Errorf("provider id %q from the runner, want none yet", got)
	}
	planningTick(t, s, pl, p, true)
	if got := providerID(); got != own {
		t.Errorf("provider id %q after a listing, want %s", got, own)
	}

	admin := context.WithValue(ctx, principalKey, Principal{TenantID: "t1", Scopes: []string{"admin"}})
	if _, err := s.drainHost(admin, &drainHostInput{HostPath: HostPath{ID: id}, Body: &drainHostRequest{}}); err != nil {
		t.Fatal(err)
	}
	planningTick(t, s, pl, p, true)
	if got := queryOne[string](t, s, `SELECT string_agg(name || ' ' || state, ', ' ORDER BY name = 'i-other') FROM hosts`); got != name+" terminated, i-other ready" {
		t.Errorf("hosts after the drain: %s", got)
	}
	if _, left := p.instances["i-other"]; !left || len(p.instances) != 1 {
		t.Errorf("instances left %v, want i-other alone", p.instances)
	}
}
