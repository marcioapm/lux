package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"

	"github.com/marcioapm/lux/internal/ids"
	"github.com/marcioapm/lux/internal/proto"
)

const (
	otherToken    = "the name is in use by a host registered with another token"
	launchedToken = "the token is a launched host's and registers no other host"
)

// hostTokens is a server with host tokens, each its own id as its secret: two
// of the platform's pool "default" (same1, same2), and t1's and t2's.
func hostTokens(t *testing.T) (*Server, context.Context, map[string]*hostToken) {
	t.Helper()
	s := testServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // a watchdog
	t.Cleanup(cancel)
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
	return s, ctx, toks
}

// registerAs is an accepted hello's host.
func registerAs(t *testing.T, s *Server, ctx context.Context, tok *hostToken, name, providerID string) string {
	t.Helper()
	w, err := s.registerHost(ctx, tok, proto.Hello{Name: name, ProviderID: providerID, ProtocolVersion: proto.Version, Arch: "arm64"})
	if err != nil {
		t.Fatalf("token %s, name %s: %v", tok.ID, name, err)
	}
	return w.HostID
}

func hostRow(t *testing.T, s *Server, id string) string {
	t.Helper()
	return queryOne[string](t, s, `SELECT to_jsonb(h)::text FROM hosts h WHERE id = $1`, id)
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

// requireRefused: a hello with tok under name is refused, saying why, and
// changes nothing: not host id, and no host is added.
func requireRefused(t *testing.T, s *Server, ctx context.Context, tok *hostToken, id, name, providerID, why string) {
	t.Helper()
	before := hostRecord(t, s, id)
	w, err := s.registerHost(ctx, tok, proto.Hello{Name: name, ProviderID: providerID, ProtocolVersion: proto.Version})
	if err == nil || !strings.Contains(err.Error(), why) {
		t.Errorf("token %s, name %s: host %q, %v; want refused: %s", tok.ID, name, w.HostID, err, why)
	}
	if after := hostRecord(t, s, id); after != before {
		t.Errorf("token %s's refused hello changed the host:\n%s\n%s", tok.ID, before, after)
	}
}

// closedHello sends hello over a WebSocket and returns the error luxd closed it with.
func closedHello(t *testing.T, ctx context.Context, url, token string, hello proto.Hello) error {
	t.Helper()
	ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if err := writeFrame(ctx, ws, proto.Frame{Type: proto.MsgHello, Data: proto.Marshal(hello)}); err != nil {
		t.Fatal(err)
	}
	var f proto.Frame
	err = readFrame(ctx, ws, &f)
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("frame %q, %v; want closed", f.Type, err)
	}
	return err
}

func pollHello(s *Server, token string, hello proto.Hello) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/runner/v1/poll?name="+hello.Name, strings.NewReader(`{"hello": `+string(proto.Marshal(hello))+`}`))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

// Over both transports, another token's hello for a connected host's name is
// answered with the reason, the host's connection and messages as they were.
// In another scope the name is another host's.
func TestAnotherTokensHelloIsRefused(t *testing.T) {
	s, ctx, toks := hostTokens(t)
	url, _, _ := runnerWSServer(t, s)
	id := registerAs(t, s, ctx, toks["same1"], "h1", "")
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

	before := hostRecord(t, s, id)
	hello := proto.Hello{Name: "h1", ProtocolVersion: proto.Version}
	if err := closedHello(t, ctx, url, "same2", hello); !strings.Contains(err.Error(), otherToken) {
		t.Errorf("closed with %v, want the reason", err)
	}
	if w := pollHello(s, "same2", hello); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), otherToken) {
		t.Errorf("by poll: %d %s", w.Code, w.Body)
	}
	if after := hostRecord(t, s, id); after != before {
		t.Errorf("the host changed:\n%s\n%s", before, after)
	}
	for _, tok := range []string{"t1", "t2"} {
		if registerAs(t, s, ctx, toks[tok], "h1", "") == id {
			t.Errorf("%s's own h1 is the platform's", tok)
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

// The warning for a refused hello: the reason, and the name quoted and cut
// to 64 bytes.
func TestRefusedHelloIsLogged(t *testing.T) {
	s, ctx, _ := hostTokens(t)
	logs := captureLog(s)
	url, _, _ := runnerWSServer(t, s)
	closedHello(t, ctx, url, "same1", proto.Hello{Name: "a\nb" + strings.Repeat("x", 1000), ProtocolVersion: proto.Version + 1})
	want := fmt.Sprintf(`level=WARN msg="runner refused" name=%q why="incompatible runner: protocol %d, luxd speaks %d"`+"\n",
		`"a\nb`+strings.Repeat("x", 61)+`"`, proto.Version+1, proto.Version)
	if _, got, _ := strings.Cut(logs.String(), " "); got != want { // after the time
		t.Errorf("logged %q, want %q", got, want)
	}
}

// A name of 255 bytes registers. One of 256 is refused over both transports
// before any other reason, whose text would hold the name.
func TestHostNameHasAMaximumLength(t *testing.T) {
	s, ctx, toks := hostTokens(t)
	url, _, _ := runnerWSServer(t, s)
	// same1 is a launched host's token, which registers no other name.
	execSQL(t, s, ctx, `INSERT INTO hosts (id, name, pool_id, state, token_id, provision_requested_at) VALUES
		('l1', 'l1', 'default', 'ready', 'same1', now())`)
	longest := "x" + strings.Repeat("é", 127) // bytes count, not characters
	registerAs(t, s, ctx, toks["same2"], longest, "")

	const why = "the runner's name is longer than 255 bytes"
	hello := proto.Hello{Name: longest + "x", ProtocolVersion: proto.Version}
	for _, tok := range []string{"same1", "same2"} {
		var closed websocket.CloseError
		if err := closedHello(t, ctx, url, tok, hello); !errors.As(err, &closed) || closed.Reason != why {
			t.Errorf("%s: closed with %v, want %q", tok, err, why)
		}
		w := pollHello(s, tok, hello)
		if w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != `{"error":{"code":"rejected","message":"`+why+`"}}` {
			t.Errorf("%s by poll: %d %s, want %q", tok, w.Code, w.Body, why)
		}
	}
	if n := queryOne[int](t, s, `SELECT count(*) FROM hosts`); n != 2 {
		t.Errorf("%d hosts, want the 2 from before", n)
	}
}

// Another token of the scope and pool is refused in every state a host can
// be in, static or launched by luxd; its own is accepted again, from lost too.
func TestHostKeepsItsTokenInEveryState(t *testing.T) {
	s, ctx, toks := hostTokens(t)
	execSQL(t, s, ctx, `INSERT INTO hosts (id, name, pool_id, state, token_id, provision_requested_at) VALUES
		('static', 'static', 'default', 'ready', 'same1', NULL), ('launched', 'launched', 'default', 'ready', 'same1', now()),
		('none', 'none', 'default', 'lost', NULL, NULL)`)
	for _, id := range []string{"static", "launched"} {
		for _, state := range []string{"provisioning", "ready", "draining", "lost"} {
			execSQL(t, s, ctx, `UPDATE hosts SET state = $2 WHERE id = $1`, id, state)
			requireRefused(t, s, ctx, toks["same2"], id, id, "", otherToken)
		}
		if got := registerAs(t, s, ctx, toks["same1"], id, ""); got != id {
			t.Errorf("%s: its own token from lost: %s", id, got)
		}
		if got := queryOne[string](t, s, `SELECT concat_ws(' ', state, token_id) FROM hosts WHERE id = $1`, id); got != "ready same1" {
			t.Errorf("%s after: %s", id, got)
		}
	}
	// A host without a token is no token's.
	requireRefused(t, s, ctx, toks["same1"], "none", "none", "", otherToken)
}

// The token of a launched host registers that host only, whatever its state;
// a token no launched host has registers several.
func TestLaunchedHostsTokenRegistersNoOther(t *testing.T) {
	s, ctx, toks := hostTokens(t)
	execSQL(t, s, ctx, `INSERT INTO hosts (id, name, pool_id, state, token_id, provision_requested_at) VALUES
		('l1', 'l1', 'default', 'provisioning', 'same1', now())`)
	for _, state := range []string{"provisioning", "ready", "draining", "lost"} {
		execSQL(t, s, ctx, `UPDATE hosts SET state = $1 WHERE id = 'l1'`, state)
		requireRefused(t, s, ctx, toks["same1"], "l1", "other", "", launchedToken)
		if got := registerAs(t, s, ctx, toks["same1"], "l1", ""); got != "l1" {
			t.Errorf("%s: its own name registered %s", state, got)
		}
	}

	// Terminated, its token is revoked; a hello authenticated just before
	// that is refused too, under either name.
	s.markTerminated(ctx, "l1", "test")
	for _, name := range []string{"other", "l1"} {
		requireRefused(t, s, ctx, toks["same1"], "l1", name, "", launchedToken)
		if w := pollHello(s, "same1", proto.Hello{Name: name, ProtocolVersion: proto.Version}); w.Code != http.StatusUnauthorized {
			t.Errorf("terminated, name %s: %d %s", name, w.Code, w.Body)
		}
	}

	if a, b := registerAs(t, s, ctx, toks["same2"], "s1", ""), registerAs(t, s, ctx, toks["same2"], "s2", ""); a == b {
		t.Errorf("two static hosts are both %s", a)
	}
}

// A hello that found its host and waits for the row while a termination
// commits is refused, and the host stays terminated. The runner's next hello
// makes a static host anew; a launched host's token is revoked.
func TestHelloDoesNotReviveATerminatedHost(t *testing.T) {
	s, ctx, toks := hostTokens(t)
	execSQL(t, s, ctx, `INSERT INTO hosts (id, name, pool_id, state, token_id, provision_requested_at) VALUES
		('l1', 'launched', 'default', 'provisioning', 'same1', now())`)
	for tok, name := range map[string]string{"same1": "launched", "same2": "static"} {
		id := registerAs(t, s, ctx, toks[tok], name, "")
		h := hold(t, ctx, s, lockRow("hosts", id, "FOR NO KEY UPDATE"))
		xid := xidOf(t, ctx, s, h)
		hello := make(chan error, 1)
		go func() {
			_, err := s.registerHost(ctx, toks[tok], proto.Hello{Name: name, ProtocolVersion: proto.Version})
			hello <- err
		}()
		waitWaitingOn(t, s, xid)
		h.release <- func(tx pgx.Tx) error { return s.markTerminatedTx(ctx, tx, id, "test") }
		if err := <-h.done; err != nil {
			t.Fatal(err)
		}
		if err := <-hello; err == nil || err.Error() != "the host is terminated" {
			t.Errorf("%s: %v, want refused as terminated", name, err)
		}
		if got := queryOne[string](t, s, `SELECT concat_ws(' ', state, terminated_at IS NOT NULL,
				(SELECT string_agg(type, ' ' ORDER BY id) FROM host_events WHERE host_id = h.id))
			FROM hosts h WHERE id = $1`, id); got != "terminated t host.registered host.ready host.terminated" {
			t.Errorf("%s after: %s", name, got)
		}
	}

	if w := pollHello(s, "same1", proto.Hello{Name: "launched", ProtocolVersion: proto.Version}); w.Code != http.StatusUnauthorized {
		t.Errorf("the launched host's next hello: %d %s", w.Code, w.Body)
	}
	registerAs(t, s, ctx, toks["same2"], "static", "")
	if got := queryOne[string](t, s, `SELECT string_agg(state, ' ' ORDER BY created_at) FROM hosts WHERE name = 'static'`); got != "terminated ready" {
		t.Errorf("the static host's rows after its next hello: %s", got)
	}
}

// A machine started again under a new name with a new token is a new host:
// what is queued for the old one stays the old one's.
func TestNewNameWithANewTokenIsANewHost(t *testing.T) {
	s, ctx, toks := hostTokens(t)
	old := registerAs(t, s, ctx, toks["same1"], "h1", "i-1")
	execSQL(t, s, ctx, `INSERT INTO host_messages (host_id, type, payload) VALUES ($1, 'exit', '{}')`, old)
	execSQL(t, s, ctx, `UPDATE hosts SET state = 'lost', lost_at = now() WHERE id = $1`, old)
	before := hostRow(t, s, old)

	poll := func(tok, name string) (host string, messages int) {
		t.Helper()
		w := pollHello(s, tok, proto.Hello{Name: name, ProviderID: "i-1", ProtocolVersion: proto.Version})
		var resp proto.PollResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || len(resp.Replies) != 1 || resp.Replies[0].Type != proto.MsgWelcome {
			t.Fatalf("%s: %d %s %v; want a welcome", name, w.Code, w.Body, err)
		}
		var welcome proto.Welcome
		if err := json.Unmarshal(resp.Replies[0].Data, &welcome); err != nil {
			t.Fatal(err)
		}
		return welcome.HostID, len(resp.Messages)
	}
	if host, n := poll("same2", "h2"); host == "" || host == old || n != 0 {
		t.Errorf("the new name: host %q with %d messages, want a new host with none", host, n)
	}
	if after := hostRow(t, s, old); after != before {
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
	s, ctx, toks := hostTokens(t)
	execSQL(t, s, ctx, `INSERT INTO hosts (id, name, pool_id, state, token_id, provision_requested_at, provider_id) VALUES
		('l1', 'l1', 'default', 'provisioning', 'same1', now(), 'i-1'), ('l2', 'l2', 'default', 'provisioning', 'same1', now(), NULL),
		('s1', 's1', 'default', 'ready', 'same1', NULL, 'i-3')`)

	// By provider id: only its own token finds the row.
	before := hostRow(t, s, "l1")
	got := registerAs(t, s, ctx, toks["same2"], "renamed", "i-1")
	if got == "l1" {
		t.Fatal("another token found the host by provider id")
	}
	execSQL(t, s, ctx, `UPDATE hosts SET state = 'terminated' WHERE id = $1`, got) // frees the name
	if after := hostRow(t, s, "l1"); after != before {
		t.Errorf("the launched host changed:\n%s\n%s", before, after)
	}
	if got := registerAs(t, s, ctx, toks["same1"], "renamed", "i-1"); got != "l1" {
		t.Fatalf("its own token by provider id: %s", got)
	}
	// Registered now, it is found by name only.
	requireRefused(t, s, ctx, toks["same1"], "l1", "third", "i-1", launchedToken)

	for _, c := range []struct{ host, name, said, want string }{
		{"l1", "renamed", "i-said", "i-1"},
		{"l1", "renamed", "", "i-1"},
		{"l2", "l2", "i-said", ""},       // luxd has not recorded one yet
		{"s1", "s1", "i-said", "i-said"}, // static: a machine replaced under its name
	} {
		if got := registerAs(t, s, ctx, toks["same1"], c.name, c.said); got != c.host {
			t.Fatalf("%+v: %s", c, got)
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
	if got := registerAs(t, s, ctx, tok, name, "i-other"); got != id {
		t.Fatalf("registered as %s, want %s", got, id)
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
