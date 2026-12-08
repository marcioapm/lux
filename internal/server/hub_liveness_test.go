package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/marcioapm/lux/internal/proto"
)

// A runner that completes hello/welcome and then sends nothing, its TCP
// connection left open (an instance gone without a FIN or RST), is
// dropped after two heartbeat intervals of the lease luxd sent: its
// server-side connection closed and its host out of the hub.
func TestRunnerSilentIsDropped(t *testing.T) {
	s := testServer(t)
	s.cfg.LeaseDuration = 3 * time.Second // heartbeat 1 s: silent after 2 s
	silence := runnerSilence(s.cfg.LeaseDuration.Seconds())
	url, token, tl := runnerWSServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // a watchdog
	defer cancel()

	ws, _, hostID := dialRunner(t, ctx, url, token, "h1")
	defer ws.CloseNow()
	welcomed := time.Now()
	c := waitConn(t, s, hostID, nil)
	select {
	case <-c.done:
	case <-time.After(silence + 3*time.Second):
		t.Fatalf("a runner silent for %s is still connected (silence is %s)", time.Since(welcomed).Round(time.Millisecond), silence)
	}
	if took := time.Since(welcomed); took < silence-200*time.Millisecond {
		t.Fatalf("dropped after %s, before its %s of silence", took, silence)
	}
	if s.hub.conn(hostID) != nil {
		t.Fatal("the silent runner's host is still in the hub")
	}
	requireAllClosed(t, tl, func(int) string { return "the silent runner's" })
}

// A runner that heartbeats as it should (every third of the lease) is
// never taken for silent, however long it stays.
func TestRunnerHeartbeatingIsKept(t *testing.T) {
	s := testServer(t)
	s.cfg.LeaseDuration = 3 * time.Second
	silence := runnerSilence(s.cfg.LeaseDuration.Seconds())
	url, token, _ := runnerWSServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // a watchdog
	defer cancel()

	ws, _, hostID := dialRunner(t, ctx, url, token, "h1")
	defer ws.CloseNow()
	c := waitConn(t, s, hostID, nil)
	// The runner reads luxd's acks, as a runner does.
	go func() {
		for {
			if _, _, err := ws.Read(ctx); err != nil {
				return
			}
		}
	}()
	every := time.Duration(s.cfg.LeaseDuration / 3)
	for i, end := int64(1), time.Now().Add(3*silence); time.Now().Before(end); i++ {
		if err := writeFrame(ctx, ws, proto.Frame{Type: proto.MsgHeartbeat, ID: i, Data: proto.Marshal(proto.Heartbeat{})}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-c.done:
			t.Fatalf("a heartbeating runner was dropped after %d heartbeats", i)
		case <-time.After(every):
		}
	}
	if s.hub.conn(hostID) != c {
		t.Fatal("the heartbeating runner's connection left the hub")
	}
}

// Silence is a runner sending nothing, not a long message: one that starts
// within the silence is read to its end however long it takes (a large
// frame on a slow link), and the runner stays connected.
func TestRunnerSlowMessageIsKept(t *testing.T) {
	s := testServer(t)
	s.cfg.LeaseDuration = 3 * time.Second
	silence := runnerSilence(s.cfg.LeaseDuration.Seconds())
	url, token, _ := runnerWSServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // a watchdog
	defer cancel()

	ws, _, hostID := dialRunner(t, ctx, url, token, "h1")
	defer ws.CloseNow()
	c := waitConn(t, s, hostID, nil)
	w, err := ws.Writer(ctx, websocket.MessageText)
	if err != nil {
		t.Fatal(err)
	}
	// Incompressible, so its first frames go out at once.
	junk := make([]byte, 1<<20)
	_, _ = rand.Read(junk)
	if _, err := w.Write([]byte(`{"type":"stream.data","stream":"none","data":"` + base64.StdEncoding.EncodeToString(junk) + `"`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.done:
		t.Fatal("dropped while its message was arriving")
	case <-time.After(silence + time.Second):
	}
	if _, err := w.Write([]byte(`}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writeFrame(ctx, ws, proto.Frame{Type: proto.MsgHeartbeat, ID: 1, Data: proto.Marshal(proto.Heartbeat{})}); err != nil {
		t.Fatal(err)
	}
	var f proto.Frame
	if err := readFrame(ctx, ws, &f); err != nil || f.ID != 1 {
		t.Fatalf("no reply to the heartbeat after the slow message: %v %+v", err, f)
	}
	if s.hub.conn(hostID) != c {
		t.Fatal("the runner's connection left the hub")
	}
}
