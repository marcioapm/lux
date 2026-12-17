package shim

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/marcioapm/lux/internal/proto"
)

// oomWatchEvery is how often the shim reads the Run's oom_kill counters.
const oomWatchEvery = time.Second

// oomWatch follows oom_kill in the cgroups that enforce the Run's own
// memory limit, the ones placementMemoryOOM sums: a nested container's
// limit is its own cgroup's, so its kills are not counted.
type oomWatch struct {
	paths []string
	base  int64 // at the shim's start: what an earlier start left
	last  int64
}

func (s *Shim) oomWatchPaths(root string) []string {
	paths := []string{filepath.Join(root, "memory.events.local")}
	if s.workCgroup != nil {
		paths = append(paths, filepath.Join(root, mainCgroup, "memory.events.local"))
	}
	return paths
}

func (w *oomWatch) read() (int64, error) {
	var sum int64
	for _, p := range w.paths {
		n, err := memoryEvent(p, "oom_kill")
		if err != nil {
			return 0, err
		}
		sum += n
	}
	return sum, nil
}

func newOOMWatch(paths []string) (*oomWatch, error) {
	w := &oomWatch{paths: paths}
	n, err := w.read()
	if err != nil {
		return nil, err
	}
	w.base, w.last = n, n
	return w, nil
}

// poll returns the kills since the baseline when there are more than at
// the last poll.
func (w *oomWatch) poll() (count int64, fired bool, err error) {
	n, err := w.read()
	if err != nil {
		return 0, false, err
	}
	if n <= w.last {
		return 0, false, nil
	}
	w.last = n
	return n - w.base, true, nil
}

// watchOOMKills records a memory.oom_kill event each poll the Run's
// oom_kill count has grown, until done closes. A counter it cannot read
// disables it after one warning.
func (s *Shim) watchOOMKills(root string, every time.Duration, done <-chan struct{}) {
	w, err := newOOMWatch(s.oomWatchPaths(root))
	disable := func(err error) {
		msg := "out-of-memory kills will not be reported while the Run runs: " + err.Error()
		fmt.Fprintln(os.Stderr, "lux-shim:", msg)
		s.out.Event(proto.EvWarning, map[string]any{"message": msg})
	}
	if err != nil {
		disable(err)
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		count, fired, err := w.poll()
		if err != nil {
			disable(err)
			return
		}
		if fired {
			data := map[string]any{"count": count}
			if limit, ok := memoryMax(root); ok {
				data["limitBytes"] = limit
			}
			s.out.Event(proto.EvMemoryOOMKill, data)
		}
	}
}

// memoryMax is the cgroup at root's memory.max; false for "max" or none.
func memoryMax(root string) (int64, bool) {
	b, err := os.ReadFile(filepath.Join(root, "memory.max"))
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n, err == nil && n > 0
}
