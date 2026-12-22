package runner

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/marcioapm/lux/internal/gitws"
	"github.com/marcioapm/lux/internal/podman"
	"github.com/marcioapm/lux/internal/proto"
)

// A runner luxd refuses logs why, keeps its placements and keeps trying,
// each wait longer, over both transports.
func TestRefusedRunnerKeepsTrying(t *testing.T) {
	const reason = "the name is in use by a host registered with another token"
	for name, poll := range map[string]bool{"websocket": false, "poll": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tried := make(chan time.Time, 16)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tried <- time.Now()
				if poll {
					http.Error(w, reason, http.StatusBadRequest)
					return
				}
				ws, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer ws.CloseNow()
				var f proto.Frame
				_ = readFrame(r.Context(), ws, &f)
				ws.Close(websocket.StatusPolicyViolation, reason)
			}))
			defer srv.Close()
			var logs bytes.Buffer // read once the loop ended
			dir := t.TempDir()
			p := &placement{runID: "r1", epoch: 1}
			r := &Runner{cfg: Config{URL: srv.URL, Name: "h1", DataDir: dir, ForcePoll: poll}, log: slog.New(slog.NewTextHandler(&logs, nil)),
				pm: &podman.Podman{Bin: "/bin/false"}, placements: map[string]*placement{"r1": p}, git: gitws.New(dir)}
			r.api = newAPI(srv.URL, "tok", "h1")
			r.conn = newConn(r)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ended := make(chan struct{})
			go func() { r.conn.loop(ctx); close(ended) }()
			var at [3]time.Time
			for i := range at {
				select {
				case at[i] = <-tried:
				case <-ended:
					t.Fatal("the loop ended")
				case <-time.After(10 * time.Second):
					t.Fatal("no further attempt")
				}
			}
			cancel()
			<-ended
			if first, second := at[1].Sub(at[0]), at[2].Sub(at[1]); first < 300*time.Millisecond || second < 700*time.Millisecond {
				t.Errorf("waits %s, %s: no backoff", first, second)
			}
			if n := strings.Count(logs.String(), reason); n < 2 {
				t.Errorf("reason logged %d times:\n%s", n, logs.String())
			}
			if r.placements["r1"] != p || p.stale {
				t.Error("the placement did not stay")
			}
		})
	}
}
