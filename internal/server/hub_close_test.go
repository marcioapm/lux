package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/marcioapm/lux/internal/ids"
	"github.com/marcioapm/lux/internal/proto"
)

// closeTrackingListener records every connection it accepts and whether
// the server closed it.
type closeTrackingListener struct {
	net.Listener
	mu    sync.Mutex
	conns []*closeTrackingConn
}

type closeTrackingConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *closeTrackingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (l *closeTrackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tc := &closeTrackingConn{Conn: c, closed: make(chan struct{})}
	l.mu.Lock()
	l.conns = append(l.conns, tc)
	l.mu.Unlock()
	return tc, nil
}

func (l *closeTrackingListener) accepted() []*closeTrackingConn {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*closeTrackingConn(nil), l.conns...)
}

// runnerWSServer serves s with a listener that tracks its connections, and
// a pool and host token a runner can connect with.
func runnerWSServer(t *testing.T, s *Server) (url, token string, tl *closeTrackingListener) {
	t.Helper()
	namedPools(t, s, "default")
	token = ids.Secret("luxh")
	execSQL(t, s, context.Background(), `INSERT INTO host_tokens (id, pool_id, token_hash) VALUES ('tok1', $1, $2)`,
		poolID(t, s, "default", ""), ids.Hash(token))
	srv := httptest.NewUnstartedServer(s.Handler())
	tl = &closeTrackingListener{Listener: srv.Listener}
	srv.Listener = tl
	srv.Start()
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/runner/v1/ws", token, tl
}

// dialRunner connects a runner named name and completes hello/welcome. It
// returns the connection, the client's TCP connection under it, and the
// host's id.
func dialRunner(t *testing.T, ctx context.Context, url, token, name string) (*websocket.Conn, *net.TCPConn, string) {
	t.Helper()
	var mu sync.Mutex
	var tcp *net.TCPConn
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err == nil {
			mu.Lock()
			tcp = c.(*net.TCPConn)
			mu.Unlock()
		}
		return c, err
	}}}
	ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPClient:      hc,
		HTTPHeader:      http.Header{"Authorization": {"Bearer " + token}},
		CompressionMode: websocket.CompressionContextTakeover,
	})
	if err != nil {
		t.Fatal(err)
	}
	hello := proto.Hello{Name: name, ProtocolVersion: proto.Version,
		Capacity: proto.Capacity{Runs: 1, CPUs: 1, Memory: 1 << 30, Disk: 1 << 30}}
	if err := writeFrame(ctx, ws, proto.Frame{Type: proto.MsgHello, Data: proto.Marshal(hello)}); err != nil {
		t.Fatal(err)
	}
	for {
		var f proto.Frame
		if err := readFrame(ctx, ws, &f); err != nil {
			t.Fatalf("no welcome: %v", err)
		}
		if f.Type == proto.MsgWelcome {
			var w proto.Welcome
			if err := json.Unmarshal(f.Data, &w); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			return ws, tcp, w.HostID
		}
	}
}

// waitGone waits until the hub has no connection for hostID.
func waitGone(t *testing.T, s *Server, hostID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for s.hub.conn(hostID) != nil {
		if time.Now().After(deadline) {
			t.Fatalf("host %s still connected", hostID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// requireAllClosed fails unless luxd closed every connection it accepted.
func requireAllClosed(t *testing.T, tl *closeTrackingListener) {
	t.Helper()
	conns := tl.accepted()
	if len(conns) == 0 {
		t.Fatal("no connection accepted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	open := 0
	for _, c := range conns {
		select {
		case <-c.closed:
		case <-ctx.Done():
			open++
		}
	}
	if open > 0 {
		t.Fatalf("luxd left %d of %d runner connections open", open, len(conns))
	}
}

// A runner that vanishes without a WebSocket close frame (a spot
// termination, a lost network: its TCP connection just ends) must not
// leave luxd holding the socket and its compression state: once the runner
// is disconnected, luxd has closed its side of the connection.
func TestRunnerAbruptDisconnectClosesServerConn(t *testing.T) {
	s := testServer(t)
	url, token, tl := runnerWSServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // a watchdog
	defer cancel()
	const n = 6
	for i := range n {
		_, tcp, hostID := dialRunner(t, ctx, url, token, "h1")
		if s.hub.conn(hostID) == nil {
			t.Fatal("not connected after welcome")
		}
		// No close frame: a reset (the host vanished) or a bare FIN.
		if i%2 == 0 {
			_ = tcp.SetLinger(0)
		}
		_ = tcp.Close()
		waitGone(t, s, hostID)
	}
	if got := len(tl.accepted()); got != n {
		t.Fatalf("accepted %d connections, want %d", got, n)
	}
	requireAllClosed(t, tl)
}

// A clean disconnect (a close frame) and a reconnect that replaces a live
// connection both leave no server-side connection open.
func TestRunnerCleanDisconnectAndReplaceCloseServerConn(t *testing.T) {
	s := testServer(t)
	url, token, tl := runnerWSServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // a watchdog
	defer cancel()

	ws1, _, hostID := dialRunner(t, ctx, url, token, "h1")
	first := s.hub.conn(hostID)
	// The old runner keeps reading, as a live one does, so it answers the
	// close handshake.
	replaced := make(chan error, 1)
	go func() {
		for {
			if _, _, err := ws1.Read(ctx); err != nil {
				replaced <- err
				return
			}
		}
	}()
	// The same host again, while the first is still connected.
	ws2, _, hostID2 := dialRunner(t, ctx, url, token, "h1")
	if hostID2 != hostID {
		t.Fatalf("reconnect registered %s, want %s", hostID2, hostID)
	}
	if c := s.hub.conn(hostID); c == nil || c == first {
		t.Fatal("the new connection did not replace the old one")
	}
	// The replaced connection got its close frame.
	if err := <-replaced; websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("replaced connection read %v, want policy violation", err)
	}
	select {
	case <-first.done:
	case <-time.After(10 * time.Second):
		t.Fatal("replaced connection's handler did not end")
	}
	if s.hub.conn(hostID) == nil {
		t.Fatal("ending the replaced connection dropped the new one")
	}
	// A clean close of the live one.
	if err := ws2.Close(websocket.StatusNormalClosure, "bye"); err != nil {
		t.Fatal(err)
	}
	waitGone(t, s, hostID)
	requireAllClosed(t, tl)
}
