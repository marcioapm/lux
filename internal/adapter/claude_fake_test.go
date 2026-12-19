package adapter

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/marcioapm/lux/internal/proto"
)

// lux-fake speaks claude 2.1.353's interrupt (docs/agent-protocols.md §1):
// a line queued behind the interrupted turn is not cancelled but listed in
// still_queued and run as the next turn. Through the Claude adapter, the
// steer is accepted, then consumed once in the turn after the interrupted
// one; two turn ends, then idle; never failed.
func TestClaudeFakeInterruptRunsTheQueuedLineNext(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "lux-fake")
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/marcioapm/lux/cmd/lux-fake").CombinedOutput(); err != nil {
		t.Fatalf("build lux-fake: %v\n%s", err, out)
	}
	c := NewClaude()
	cfg := proto.ShimConfig{Command: []string{bin}, Workdir: t.TempDir(), Prompt: "echo first\nsleep 30\necho never"}
	argv, err := c.Command(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cfg.Workdir
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sink := &inputSink{}
	rel := &clRelays{inputSink: sink}
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		_ = c.Run(t.Context(), &Process{Cmd: cmd, Stdin: stdin, Stdout: stdout, Stderr: stderr}, cfg, rel)
	}()
	sink.wait(t, "consumed prompt")
	time.Sleep(200 * time.Millisecond) // into the sleep line
	c.Deliver(proto.Input{RequestID: "steer-1", Text: "echo steered"})
	sink.wait(t, "accepted steer-1 next_step receipt=true")
	if err := c.Interrupt(); err != nil {
		t.Fatal(err)
	}
	sink.wait(t, "consumed steer-1")
	sink.waitLast(t, "idle")
	_ = c.Stop()
	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("adapter did not return")
	}
	_ = cmd.Wait()
	l := sink.lines()
	consumed := slices.Index(l, "consumed steer-1")
	first := slices.Index(l, "turn_end")
	if first < 0 || consumed < first || !slices.Contains(l[consumed:], "turn_end") {
		t.Fatalf("the steer was not consumed in the turn after the interrupted one: %q", l)
	}
	if n := strings.Count(strings.Join(l, "\n"), "consumed steer-1"); n != 1 {
		t.Fatalf("consumed %d times: %q", n, l)
	}
	for _, s := range l {
		if strings.HasPrefix(s, "failed steer-1") {
			t.Fatalf("the steer failed: %q", l)
		}
	}
	// The wire shape, as relayed: the interrupt's still_queued names the
	// steer's line, the interrupted turn ends aborted_tools, the steer's
	// line is written once (no resend), and each turn opens with an init.
	rel.mu.Lock()
	defer rel.mu.Unlock()
	if want := `{"still_queued":["` + claudeUUID("steer-1") + `"]}`; !slices.Contains(rel.queued, want) {
		t.Errorf("control_response still_queued %q, want %s", rel.queued, want)
	}
	if !slices.Equal(rel.reasons, []string{"aborted_tools", "completed"}) {
		t.Errorf("terminal reasons %q", rel.reasons)
	}
	if rel.inits != 2 {
		t.Errorf("%d system/init lines, want one per turn (2)", rel.inits)
	}
}

// clRelays records what lux-fake's stream-json said, from the adapter's
// claude.* relays.
type clRelays struct {
	*inputSink
	mu      sync.Mutex
	queued  []string
	reasons []string
	inits   int
}

func (s *clRelays) Event(typ string, data any) {
	if raw, ok := data.(json.RawMessage); ok {
		var m struct {
			Subtype        string `json:"subtype"`
			TerminalReason string `json:"terminal_reason"`
			Response       struct {
				Response json.RawMessage `json:"response"`
			} `json:"response"`
		}
		_ = json.Unmarshal(raw, &m)
		s.mu.Lock()
		switch {
		case typ == "claude.control_response":
			s.queued = append(s.queued, string(m.Response.Response))
		case typ == "claude.result":
			s.reasons = append(s.reasons, m.TerminalReason)
		case typ == "claude.system" && m.Subtype == "init":
			s.inits++
		}
		s.mu.Unlock()
	}
	s.inputSink.Event(typ, data)
}
