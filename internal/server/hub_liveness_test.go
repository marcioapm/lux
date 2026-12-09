package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/marcioapm/lux/internal/proto"
)

// The silence window, pinned: a lease's two heartbeat intervals plus the
// runner's wait for each ack, never less than the lease itself.
func TestRunnerSilenceWindow(t *testing.T) {
	for _, c := range []struct {
		lease float64
		want  time.Duration
	}{
		{0, 30 * time.Second},    // unset: a 30 s lease, every 10 s
		{-1, 30 * time.Second},   // nonsense: as unset
		{1.5, 12 * time.Second},  // every 1 s (the floor): 2 + 10
		{3, 12 * time.Second},    // every 1 s: 2 + 10
		{15, 20 * time.Second},   // every 5 s: 10 + 10
		{30, 30 * time.Second},   // every 10 s: 20 + 10, the lease
		{60, 60 * time.Second},   // every 20 s: 40 + 10 < the lease
		{120, 120 * time.Second}, // the lease
	} {
		if got := runnerSilence(c.lease); got != c.want {
			t.Errorf("runnerSilence(%v) = %s, want %s", c.lease, got, c.want)
		}
	}
}

// A runner that completes hello/welcome and then sends nothing, its TCP
// connection left open (an instance gone without a FIN or RST), is
// dropped once the silence window passes: its server-side connection
// closed and its host out of the hub.
func TestRunnerSilentIsDropped(t *testing.T) {
	t.Parallel()
	s := testServer(t)
	s.cfg.LeaseDuration = 3 * time.Second // silent after 12 s
	const silence = 12 * time.Second
	url, token, tl := runnerWSServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // a watchdog
	defer cancel()

	// luxd's wait starts once it wrote welcome: before dialRunner returns.
	dialed := time.Now()
	ws, _, hostID := dialRunner(t, ctx, url, token, "h1")
	defer ws.CloseNow()
	welcomed := time.Now()
	c := waitConn(t, s, hostID, nil)
	select {
	case <-c.done:
	case <-time.After(silence + 5*time.Second):
		t.Fatalf("a runner silent for %s is still connected (silence is %s)", time.Since(welcomed).Round(time.Millisecond), silence)
	}
	if took := time.Since(dialed); took < silence-500*time.Millisecond {
		t.Fatalf("dropped after %s, before its %s of silence", took, silence)
	}
	if s.hub.conn(hostID) != nil {
		t.Fatal("the silent runner's host is still in the hub")
	}
	requireAllClosed(t, tl, func(int) string { return "the silent runner's" })
}

// A runner heartbeating as the real one does (internal/runner
// heartbeatLoop: each heartbeat's interval starts once luxd acked the
// last, or heartbeatAckWait passed) is kept while luxd's acks queue
// behind a backlog of live frames it reads slowly: its heartbeats then
// come further apart than two intervals.
func TestRunnerHeartbeatingIsKept(t *testing.T) {
	t.Parallel()
	s := testServer(t)
	s.cfg.LeaseDuration = 6 * time.Second // every 2 s, silent after 14 s
	silence := runnerSilence(s.cfg.LeaseDuration.Seconds())
	every := max(s.cfg.LeaseDuration/3, time.Second)
	const gather = 50 * time.Millisecond // the runner reading its usage
	url, token, _ := runnerWSServer(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second) // a watchdog
	defer cancel()

	ws, _, hostID := dialRunner(t, ctx, url, token, "h1")
	defer ws.CloseNow()
	ws.SetReadLimit(64 << 20) // as the runner's
	start := time.Now()
	c := waitConn(t, s, hostID, nil)

	// luxd has a tunnel's worth of stream.data for it, at all times: the
	// connection's send queue (256 frames) stays full.
	chunk := make([]byte, 32<<10)
	_, _ = rand.Read(chunk) // incompressible
	data := proto.Marshal(base64.StdEncoding.EncodeToString(chunk))
	stop := make(chan struct{})
	var feeders sync.WaitGroup
	defer feeders.Wait()
	defer close(stop)
	feeders.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := s.hub.SendLive(hostID, proto.Frame{Type: proto.MsgStreamData, Stream: "tunnel", Data: data}); err != nil {
				return
			}
		}
	})
	waitUntil(t, func() bool { return len(c.send) == cap(c.send) }, "the send queue full")

	// The runner reads slowly (a busy host, a slow link): luxd's acks
	// arrive behind everything queued ahead of them.
	acks := make(chan int64, 16)
	go func() {
		for {
			var f proto.Frame
			if err := readFrame(ctx, ws, &f); err != nil {
				return
			}
			if f.Type == proto.MsgAck {
				select {
				case acks <- f.ID:
				case <-ctx.Done():
					return
				}
			}
			time.Sleep(10 * time.Millisecond) // 256 frames ahead: an ack ~2.6 s late
		}
	}()

	var widest time.Duration
	last := time.Now()
	for id := int64(1); time.Since(start) < silence+every; id++ {
		if gap := time.Since(last); gap > widest {
			widest = gap
		}
		last = time.Now()
		if err := writeFrame(ctx, ws, proto.Frame{Type: proto.MsgHeartbeat, ID: id, Data: proto.Marshal(proto.Heartbeat{})}); err != nil {
			t.Fatalf("heartbeat %d: %v", id, err)
		}
		// As sendHeartbeat: wait for its ack, at most heartbeatAckWait.
		ackWait := time.After(heartbeatAckWait)
	ack:
		for {
			select {
			case got := <-acks:
				if got == id {
					break ack
				}
			case <-ackWait:
				break ack
			case <-c.done:
				t.Fatalf("a heartbeating runner was dropped waiting for heartbeat %d's ack, %s after it (silence %s)",
					id, time.Since(last).Round(time.Millisecond), silence)
			}
		}
		select {
		case <-c.done:
			t.Fatalf("a heartbeating runner was dropped after heartbeat %d", id)
		case <-time.After(every + gather):
		}
	}
	if s.hub.conn(hostID) != c {
		t.Fatal("the heartbeating runner's connection left the hub")
	}
	if widest <= 2*every {
		t.Fatalf("heartbeats at most %s apart: the backlog delayed no ack, the test measured nothing", widest.Round(time.Millisecond))
	}
	t.Logf("heartbeats up to %s apart, silence %s", widest.Round(time.Millisecond), silence)
}

// Silence is a runner sending nothing, not a long message: one that starts
// within the silence is read to its end however long it takes (a large
// frame on a slow link), and the runner stays connected.
func TestRunnerSlowMessageIsKept(t *testing.T) {
	t.Parallel()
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
