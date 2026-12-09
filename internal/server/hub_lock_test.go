package server

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// promptly fails unless fn returns well under a second.
func promptly(t *testing.T, what string, fn func()) {
	t.Helper()
	start := time.Now()
	fn()
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("%s took %s: it waited on a close handshake", what, took.Round(time.Millisecond))
	}
}

// dialDeafRunners connects runners that then read nothing: luxd's close
// frames go unanswered, as a dead peer's do. It returns their host ids.
func dialDeafRunners(t *testing.T, ctx context.Context, s *Server, url, token string, names ...string) (hosts []string) {
	t.Helper()
	for _, name := range names {
		ws, _, id := dialRunner(t, ctx, url, token, name)
		t.Cleanup(func() { ws.CloseNow() })
		waitConn(t, s, id, nil)
		hosts = append(hosts, id)
	}
	return hosts
}

// Replacing a runner whose old connection no longer reads (its close
// handshake waits out its timeouts, as a dead peer's does) blocks no hub
// operation: the new connection registers, and other hosts' are served,
// while the old one's close is still in progress. The old runner is still
// told it was replaced.
func TestRunnerReplaceDoesNotHoldHub(t *testing.T) {
	t.Parallel()
	s := testServer(t)
	url, token, _ := runnerWSServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // a watchdog
	defer cancel()

	other, _, otherID := dialRunner(t, ctx, url, token, "h2")
	defer other.CloseNow()
	waitConn(t, s, otherID, nil)
	ws1, _, hostID := dialRunner(t, ctx, url, token, "h1")
	defer ws1.CloseNow()
	first := waitConn(t, s, hostID, nil)
	// ws1 reads nothing from here: luxd's close frame goes unanswered.

	ws2, _, _ := dialRunner(t, ctx, url, token, "h1")
	defer ws2.CloseNow()
	promptly(t, "registering the replacing connection", func() {
		deadline := time.Now().Add(time.Second)
		for c := s.hub.conn(hostID); c == first || c == nil; c = s.hub.conn(hostID) {
			if time.Now().After(deadline) {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	promptly(t, "conn for another host", func() { _ = s.hub.conn(otherID) })
	promptly(t, "Notify for another host", func() { s.hub.Notify(otherID) })
	select {
	case <-first.done:
		t.Fatal("the old connection's close already ended: the test measured nothing")
	default:
	}
	// The old runner hears why, once it reads again.
	_, _, err := ws1.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("replaced connection read %v, want policy violation", err)
	}
	select {
	case <-first.done:
	case <-time.After(15 * time.Second):
		t.Fatal("replaced connection's handler did not end")
	}
	if s.hub.conn(hostID) == nil {
		t.Fatal("ending the replaced connection dropped the new one")
	}
}

// Shutdown closes runners' connections outside the hub lock and all at
// once: runners that no longer read hold neither the hub nor each other.
func TestHubCloseAllDoesNotHoldHub(t *testing.T) {
	t.Parallel()
	s := testServer(t)
	url, token, tl := runnerWSServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // a watchdog
	defer cancel()
	hosts := dialDeafRunners(t, ctx, s, url, token, "h1", "h2", "h3")
	var wg sync.WaitGroup
	start := time.Now()
	wg.Go(func() { s.hub.closeAll(ctx) })
	time.Sleep(200 * time.Millisecond)
	promptly(t, "conn during closeAll", func() { _ = s.hub.conn(hosts[0]) })
	promptly(t, "Notify during closeAll", func() { s.hub.Notify(hosts[1]) })
	wg.Wait()
	// Each close waits out its handshake (about 5 s): in turn, three
	// would take 15 s.
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("closeAll took %s: it closed one connection at a time", took.Round(time.Millisecond))
	}
	requireAllClosed(t, tl, func(i int) string { return hosts[i] })
}

// closeAll returns when its context ends, closes still waiting on peers
// that no longer read: shutdown is not held past its deadline.
func TestHubCloseAllBoundedByContext(t *testing.T) {
	t.Parallel()
	s := testServer(t)
	url, token, tl := runnerWSServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // a watchdog
	defer cancel()
	hosts := dialDeafRunners(t, ctx, s, url, token, "h1", "h2")
	sctx, scancel := context.WithTimeout(ctx, time.Second)
	defer scancel()
	start := time.Now()
	s.hub.closeAll(sctx)
	// Each close waits out its handshake (about 5 s).
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("closeAll took %s with a 1 s context", took.Round(time.Millisecond))
	}
	// The closes go on without it, and end.
	for i, c := range tl.accepted() {
		select {
		case <-c.closed:
		case <-time.After(15 * time.Second):
			t.Fatalf("%s's connection was never closed", hosts[i])
		}
	}
}
