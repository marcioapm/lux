package runner

import (
	"encoding/json"
	"testing"

	"github.com/marcioapm/lux/internal/proto"
)

// oomKillReports are the memory.oom_kill reports luxd got, with their
// frames' epochs.
func (f *finishFixture) oomKillReports() (evs []proto.RunEvent, epochs []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, fr := range f.reports {
		var ev proto.RunEvent
		if fr.Type == proto.MsgRunEvent && json.Unmarshal(fr.Data, &ev) == nil && ev.Type == proto.EvMemoryOOMKill {
			evs, epochs = append(evs, ev), append(epochs, fr.Epoch)
		}
	}
	return evs, epochs
}

// The shim's memory.oom_kill records reach luxd as the placement's Run
// events, with its epoch, count and limit, once per count: a runner that
// reads the output file again (a restart re-adopting the container)
// reports none of them twice.
func TestOOMKillRecordsAreReportedOnce(t *testing.T) {
	f := newFinishFixture(t)
	appendEvent(t, f, proto.EvMemoryOOMKill, map[string]any{"count": 1, "limitBytes": 8116629504})
	appendEvent(t, f, proto.EvMemoryOOMKill, map[string]any{"count": 3, "limitBytes": 8116629504})
	tailToEnd(f)
	evs, epochs := f.oomKillReports()
	if len(evs) != 2 || epochs[0] != 1 || epochs[1] != 1 {
		t.Fatalf("reports %+v epochs %v", evs, epochs)
	}
	if evs[0].Data["count"] != 1.0 || evs[1].Data["count"] != 3.0 || evs[1].Data["limitBytes"] != 8116629504.0 {
		t.Fatalf("data %+v", evs)
	}
	if st, err := readRunState(f.p.dir); err != nil || st.OOMKillsReported != 3 {
		t.Fatalf("state %+v %v", st, err)
	}

	// A re-adopted placement starts from state.json.
	st, err := readRunState(f.p.dir)
	if err != nil {
		t.Fatal(err)
	}
	f.p.mu.Lock()
	f.p.state, f.p.oomKills = st, 0
	f.p.mu.Unlock()
	appendEvent(t, f, proto.EvMemoryOOMKill, map[string]any{"count": 4})
	tailToEnd(f)
	evs, _ = f.oomKillReports()
	if len(evs) != 3 || evs[2].Data["count"] != 4.0 {
		t.Fatalf("after the re-read: %+v", evs)
	}
	// Without the shim's limit, the runner's own.
	if _, ok := evs[2].Data["limitBytes"]; ok {
		t.Fatalf("a limit with neither known: %+v", evs[2])
	}
	f.p.mu.Lock()
	f.p.memoryLimit = 1 << 30
	f.p.mu.Unlock()
	appendEvent(t, f, proto.EvMemoryOOMKill, map[string]any{"count": 5})
	tailToEnd(f)
	if evs, _ = f.oomKillReports(); len(evs) != 4 || evs[3].Data["limitBytes"] != float64(1<<30) {
		t.Fatalf("runner's limit: %+v", evs)
	}
}
