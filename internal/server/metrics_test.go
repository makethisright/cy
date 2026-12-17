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
}

func TestNextBalloon(t *testing.T) {
	const MiB = 1 << 20
	for _, tc := range []struct {
		name       string
		cur        uint64
		maxB, minB uint64
		avail      uint64
		want       uint64
		wantChange bool
	}{
		{
			name: "idle inflates gradually",
			cur:  0, maxB: 4096 * MiB, minB: 1024 * MiB, avail: 3500 * MiB,
			want: 256 * MiB, wantChange: true,
		},
		{
			name: "caps at max minus min",
			cur:  2900 * MiB, maxB: 4096 * MiB, minB: 1024 * MiB, avail: 2000 * MiB,
			want: 3072 * MiB, wantChange: true,
		},
		{
			name: "deadband holds steady",
			cur:  1024 * MiB, maxB: 4096 * MiB, minB: 1024 * MiB, avail: 550 * MiB,
			want: 1024 * MiB, wantChange: false,
		},
		{
			name: "below headroom deflates",
			cur:  1024 * MiB, maxB: 4096 * MiB, minB: 1024 * MiB, avail: 400 * MiB,
			want: 800 * MiB, wantChange: true,
		},
		{
			name: "below half headroom drops to zero",
			cur:  1024 * MiB, maxB: 4096 * MiB, minB: 1024 * MiB, avail: 200 * MiB,
			want: 0, wantChange: true,
		},
		{
			name: "min equals max disables inflation",
			cur:  0, maxB: 1024 * MiB, minB: 1024 * MiB, avail: 900 * MiB,
			want: 0, wantChange: false,
		},
		{
			name: "min raised above current shrinks balloon",
			cur:  2048 * MiB, maxB: 4096 * MiB, minB: 3072 * MiB, avail: 1000 * MiB,
			want: 1024 * MiB, wantChange: true,
		},
		{
			name: "min raised above current in low memory respects ceiling",
			cur:  2048 * MiB, maxB: 4096 * MiB, minB: 3072 * MiB, avail: 400 * MiB,
			want: 1024 * MiB, wantChange: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, change := nextBalloon(tc.cur, tc.maxB, tc.minB, tc.avail)
			if got != tc.want || change != tc.wantChange {
				t.Errorf("nextBalloon = (%d, %v), want (%d, %v)", got, change, tc.want, tc.wantChange)
			}
		})
	}
}

type fakeBalloonVM struct {
	driver.Runtime
	hung    bool
	avail   uint64
	memSize uint64
	balloon uint64
	infoErr error
	resizes []uint64
	fail    error
}

func (*fakeBalloonVM) Name() string                 { return "vm" }
func (*fakeBalloonVM) Running(*driver.Machine) bool { return true }
func (f *fakeBalloonVM) Metrics(*driver.Machine) (api.Metrics, error) {
	if f.hung {
		return api.Metrics{}, errors.New("no answer")
	}
	return api.Metrics{MemTotal: 1024 << 20, MemAvailable: f.avail}, nil
}
func (f *fakeBalloonVM) BalloonInfo(*driver.Machine) (driver.BalloonInfo, error) {
	if f.infoErr != nil {
		return driver.BalloonInfo{}, f.infoErr
	}
	return driver.BalloonInfo{MemSize: f.memSize, BalloonSize: f.balloon}, nil
}
func (f *fakeBalloonVM) ResizeBalloon(_ *driver.Machine, bytes uint64) error {
	if f.fail != nil {
		return f.fail
	}
	f.balloon = bytes
	f.resizes = append(f.resizes, bytes)
	return nil
}

func TestPollMetricsBalloon(t *testing.T) {
	s := testServer(t)
	s.Leases = t.TempDir()
	vm := &fakeBalloonVM{avail: 900 << 20, memSize: 1024 << 20}
	s.Run.Runtimes = []driver.Runtime{vm}
	os.MkdirAll(filepath.Join(s.Run.State, "run", "a"), 0o755)
	os.WriteFile(filepath.Join(s.Run.State, "run", "a", "runtime"), []byte("vm"), 0o644)

	// Idle 1G box inflates on first poll.
	s.PollMetrics()
	if len(vm.resizes) != 1 || vm.resizes[0] == 0 {
		t.Fatalf("after idle poll: resizes = %v, want one non-zero inflate", vm.resizes)
	}

	// Transient resize error does not disable ballooning or emergency deflation.
	vm.fail = errors.New("i/o timeout")
	s.PollMetrics()
	if s.watches["a"].noBalloon {
		t.Fatalf("transient resize error should not set noBalloon")
	}

	// Agent stops answering after transient error clears: balloon deflates to 0.
	vm.fail = nil
	vm.hung = true
	s.PollMetrics()
	if len(vm.resizes) != 2 || vm.resizes[1] != 0 {
		t.Fatalf("after hung poll: resizes = %v, want deflate to 0", vm.resizes)
	}
}

func TestPollMetricsBalloonReconcileAfterRestart(t *testing.T) {
	const MiB = 1 << 20

	t.Run("deadband then low memory deflates adopted balloon", func(t *testing.T) {
		s := testServer(t)
		s.Leases = t.TempDir()
		vm := &fakeBalloonVM{memSize: 4096 * MiB, balloon: 1024 * MiB, avail: 550 * MiB}
		s.Run.Runtimes = []driver.Runtime{vm}
		os.MkdirAll(filepath.Join(s.Run.State, "run", "a"), 0o755)
		os.WriteFile(filepath.Join(s.Run.State, "run", "a", "runtime"), []byte("vm"), 0o644)

		// First poll in deadband reconciles balloon=1024 MiB without resizing.
		s.PollMetrics()
		if len(vm.resizes) != 0 {
			t.Fatalf("deadband poll resized: %v", vm.resizes)
		}
		// Subsequent low-memory poll deflates the adopted balloon to 0.
		vm.avail = 200 * MiB
		s.PollMetrics()
		if len(vm.resizes) != 1 || vm.resizes[0] != 0 {
			t.Fatalf("low-memory poll resizes = %v, want [0]", vm.resizes)
		}
	})

	t.Run("failed first metrics poll deflates adopted balloon", func(t *testing.T) {
		s := testServer(t)
		s.Leases = t.TempDir()
		vm := &fakeBalloonVM{memSize: 4096 * MiB, balloon: 1024 * MiB, hung: true}
		s.Run.Runtimes = []driver.Runtime{vm}
		os.MkdirAll(filepath.Join(s.Run.State, "run", "a"), 0o755)
		os.WriteFile(filepath.Join(s.Run.State, "run", "a", "runtime"), []byte("vm"), 0o644)

		s.PollMetrics()
		if len(vm.resizes) != 1 || vm.resizes[0] != 0 {
			t.Fatalf("hung first poll resizes = %v, want [0]", vm.resizes)
		}
	})

	t.Run("missing balloon device disables controller", func(t *testing.T) {
		s := testServer(t)
		s.Leases = t.TempDir()
		vm := &fakeBalloonVM{avail: 900 * MiB, infoErr: driver.ErrNoBalloon}
		s.Run.Runtimes = []driver.Runtime{vm}
		os.MkdirAll(filepath.Join(s.Run.State, "run", "a"), 0o755)
		os.WriteFile(filepath.Join(s.Run.State, "run", "a", "runtime"), []byte("vm"), 0o644)

		s.PollMetrics()
		if !s.watches["a"].noBalloon || len(vm.resizes) != 0 {
			t.Fatalf("noBalloon=%v resizes=%v, want true and empty", s.watches["a"].noBalloon, vm.resizes)
		}
	})

	t.Run("timed-out first inflate reconciles and still deflates", func(t *testing.T) {
		s := testServer(t)
		s.Leases = t.TempDir()
		vm := &fakeBalloonVM{memSize: 4096 * MiB, avail: 3500 * MiB, fail: errors.New("i/o timeout")}
		s.Run.Runtimes = []driver.Runtime{vm}
		os.MkdirAll(filepath.Join(s.Run.State, "run", "a"), 0o755)
		os.WriteFile(filepath.Join(s.Run.State, "run", "a", "runtime"), []byte("vm"), 0o644)

		// First inflate errors after the VMM actually applied 256 MiB.
		s.PollMetrics()
		vm.balloon = 256 * MiB
		if s.watches["a"].balloonInit {
			t.Fatalf("balloonInit should be false after uncertain resize error")
		}

		// Agent goes silent: deflateBalloon reconciles via BalloonInfo and sends 0.
		vm.fail = nil
		vm.hung = true
		s.PollMetrics()
		if len(vm.resizes) != 1 || vm.resizes[0] != 0 {
			t.Fatalf("resizes = %v, want [0]", vm.resizes)
		}
	})

	t.Run("stale watch does not resize replacement VM run", func(t *testing.T) {
		s := testServer(t)
		s.Leases = t.TempDir()
		vm := &fakeBalloonVM{memSize: 4096 * MiB, avail: 3500 * MiB}
		s.Run.Runtimes = []driver.Runtime{vm}
		os.MkdirAll(filepath.Join(s.Run.State, "run", "a"), 0o755)
		os.WriteFile(filepath.Join(s.Run.State, "run", "a", "runtime"), []byte("vm"), 0o644)

		t1 := time.Now().Add(-time.Minute)
		s.states = map[string]api.State{"cybox/a": {Phase: api.Running, Since: t1}}
		s.PollMetrics()
		oldWatch := s.watches["a"]

		// Box restarts with a newer Since before a stale adjustBalloon runs.
		s.states["cybox/a"] = api.State{Phase: api.Running, Since: time.Now()}
		vm.resizes = nil
		s.adjustBalloon("a", vm, &driver.Machine{Name: "a"}, oldWatch, 4096*MiB, 1024*MiB, api.Metrics{MemAvailable: 3500 * MiB})
		if len(vm.resizes) != 0 {
			t.Fatalf("stale watch resized replacement VM: %v", vm.resizes)
		}
	})
}
