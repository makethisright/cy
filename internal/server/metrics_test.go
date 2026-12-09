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
	hung bool
}

func (*fakeVM) Name() string                 { return "vm" }
func (*fakeVM) Running(*driver.Machine) bool { return true }
func (f *fakeVM) Metrics(*driver.Machine) (api.Metrics, error) {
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

// The watchdog counts from when the supervisor says the run started, and
// a run that stopped, or started anew, shows none of the last one's.
func TestWatchedRun(t *testing.T) {
	s := testServer(t)
	s.Leases = t.TempDir()
	s.Run.Runtimes = []driver.Runtime{&fakeVM{hung: true}}
	os.MkdirAll(filepath.Join(s.Run.State, "run", "a"), 0o755)
	os.WriteFile(filepath.Join(s.Run.State, "run", "a", "runtime"), []byte("vm"), 0o644)
	started := time.Now().Add(-time.Minute)
	s.states = map[string]api.State{"cybox/a": {Phase: api.Running, Since: started}}

	s.PollMetrics()
	if _, unresp := s.watched("a", s.states["cybox/a"]); !unresp {
		t.Error("silent for a minute since it started: not unresponsive")
	}
	if _, unresp := s.watched("a", api.State{Phase: api.Stopped}); unresp {
		t.Error("stopped: unresponsive")
	}
	if _, unresp := s.watched("a", api.State{Phase: api.Running, Since: time.Now()}); unresp {
		t.Error("a new run: unresponsive")
	}
}
