package server

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/driver"
)

// A box is unresponsive once silentAfter passes from the start of its run
// or its last answer; one with no agent never is.
func TestUnresponsive(t *testing.T) {
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, tc := range []struct {
		name string
		w    watch
		want bool
	}{
		{"booting", watch{since: ago(10 * time.Second)}, false},
		{"never answered", watch{since: ago(time.Minute)}, true},
		{"answered lately", watch{since: ago(time.Hour), last: &api.Metrics{At: ago(10 * time.Second)}}, false},
		{"silent since", watch{since: ago(time.Hour), last: &api.Metrics{At: ago(time.Minute)}}, true},
		{"no agent", watch{since: ago(time.Hour), noAgent: true}, false},
	} {
		if got := tc.w.unresponsive(now); got != tc.want {
			t.Errorf("%s: unresponsive = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// fakeVM runs every box; its agent answers until it hangs.
type fakeVM struct {
	driver.Runtime
	hung   bool
	during func() // runs while it answers
}

func (*fakeVM) Name() string                 { return "vm" }
func (*fakeVM) Running(*driver.Machine) bool { return true }
func (f *fakeVM) Metrics(*driver.Machine) (api.Metrics, error) {
	if f.during != nil {
		f.during()
	}
	if f.hung {
		return api.Metrics{}, errors.New("no answer")
	}
	return api.Metrics{MemTotal: 2, MemAvailable: 1}, nil
}

// PollMetrics keeps the last answer for listing, and a box that stops
// answering shows as unresponsive once silentAfter has passed.
func TestPollMetrics(t *testing.T) {
	s := testServer(t)
	s.Leases = t.TempDir()
	vm := &fakeVM{}
	s.Run.Runtimes = []driver.Runtime{vm}
	os.MkdirAll(filepath.Join(s.Run.State, "run", "a"), 0o755)
	os.WriteFile(filepath.Join(s.Run.State, "run", "a", "runtime"), []byte("vm"), 0o644)

	s.PollMetrics()
	var boxes []api.Box
	call(t, s.Handler(), "GET", "/v1/boxes", nil, &boxes)
	if a := boxes[0]; a.Name != "a" || a.Metrics == nil || a.Metrics.MemAvailable != 1 || a.Unresponsive {
		t.Fatalf("a = %+v", a)
	}
	if b := boxes[1]; b.Metrics != nil || b.Unresponsive {
		t.Errorf("stopped b = %+v", b)
	}

	vm.hung = true
	// As if a minute passed since the run started and the agent last answered.
	s.watches["a"].since = time.Now().Add(-time.Minute)
	s.watches["a"].last.At = time.Now().Add(-time.Minute)
	s.PollMetrics()
	call(t, s.Handler(), "GET", "/v1/boxes", nil, &boxes)
	if a := boxes[0]; !a.Unresponsive || a.Metrics == nil {
		t.Errorf("hung a = %+v", a)
	}
}

// The watchdog counts from when the supervisor says the run started, also
// when it says so only after the first poll, and a run that stopped, or
// started anew, shows none of the last one's metrics.
func TestWatchedRun(t *testing.T) {
	s := testServer(t)
	s.Leases = t.TempDir()
	vm := &fakeVM{}
	s.Run.Runtimes = []driver.Runtime{vm}
	os.MkdirAll(filepath.Join(s.Run.State, "run", "a"), 0o755)
	os.WriteFile(filepath.Join(s.Run.State, "run", "a", "runtime"), []byte("vm"), 0o644)

	s.PollMetrics() // before the supervisor spoke: a guessed start, now
	vm.hung = true
	started := time.Now().Add(-time.Minute)
	run := api.State{Phase: api.Running, Since: started}
	s.states = map[string]api.State{"cybox/a": run}
	s.watches["a"].last.At = started // its one answer, a minute ago
	s.PollMetrics()
	if last, unresp := s.watched("a", run); last == nil || !unresp {
		t.Errorf("silent for a minute: %v, unresponsive %v", last, unresp)
	}
	if last, unresp := s.watched("a", api.State{Phase: api.Stopped}); last != nil || unresp {
		t.Errorf("stopped: %v, unresponsive %v", last, unresp)
	}
	if last, unresp := s.watched("a", api.State{Phase: api.Running, Since: time.Now()}); last != nil || unresp {
		t.Errorf("a new run: %v, unresponsive %v", last, unresp)
	}

	// An answer to `cyac metrics` counts too.
	vm.hung = false
	call(t, s.Handler(), "GET", "/v1/boxes/a/metrics", nil, nil)
	if last, unresp := s.watched("a", run); last == nil || unresp {
		t.Errorf("after answering: %v, unresponsive %v", last, unresp)
	}

	// An answer that comes after the box restarted is the old run's.
	vm.during = func() {
		s.watchMu.Lock()
		s.watches["a"] = &watch{since: time.Now()}
		s.watchMu.Unlock()
	}
	call(t, s.Handler(), "GET", "/v1/boxes/a/metrics", nil, nil)
	if s.watches["a"].last != nil {
		t.Error("the new run took the old run's answer")
	}
}
