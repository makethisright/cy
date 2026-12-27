package metrics

import (
	"errors"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/driver"
)

// A box is unresponsive once silentAfter passes from the start of its run
// or its last answer.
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
	} {
		if got := tc.w.unresponsive(now); got != tc.want {
			t.Errorf("%s: unresponsive = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// fakeVM has the boxes a, which runs, without a balloon, and b, which doesn't.
// a's agent answers until it hangs.
type fakeVM struct {
	core.Boxes
	hung  bool
	avail uint64
	since time.Time // of a's run
}

func (f *fakeVM) State(name string) api.State {
	if name == "a" {
		return api.State{Phase: api.Running, Since: f.since}
	}
	return api.State{Phase: api.Stopped}
}
func (*fakeVM) Describe(string, func(*core.State, *conf.Box) (any, error)) {}
func (*fakeVM) BalloonInfo(string) (driver.BalloonInfo, error) {
	return driver.BalloonInfo{}, driver.ErrNoBalloon
}
func (f *fakeVM) Metrics(string) (api.Metrics, error) {
	if f.hung {
		return api.Metrics{}, errors.New("no answer")
	}
	if f.avail > 0 {
		return api.Metrics{MemTotal: 1024 << 20, MemAvailable: f.avail}, nil
	}
	return api.Metrics{MemTotal: 2, MemAvailable: 1}, nil
}

type fakeObjects struct{ core.Objects }

func (fakeObjects) Load() (*core.State, error) {
	return &core.State{Config: &conf.Config{Boxes: map[string]*conf.Box{"a": {}, "b": {}}}}, nil
}

// poll keeps the last answer for listing, and a box that stops
// answering shows as unresponsive once silentAfter has passed.
func TestPoll(t *testing.T) {
	vm := &fakeVM{}
	p := New(fakeObjects{}, vm)
	list := func() (a, b api.BoxMetrics) {
		gotA, err := p.describe(nil, &conf.Box{Name: "a"})
		if err != nil {
			t.Fatal(err)
		}
		if gotA != nil {
			a = gotA.(api.BoxMetrics)
		}
		gotB, err := p.describe(nil, &conf.Box{Name: "b"})
		if err != nil {
			t.Fatal(err)
		}
		if gotB != nil {
			b = gotB.(api.BoxMetrics)
		}
		return a, b
	}

	p.poll()
	a, b := list()
	if a.Metrics == nil || a.Metrics.MemAvailable != 1 || a.Unresponsive {
		t.Fatalf("a = %+v", a)
	}
	if b.Metrics != nil || b.Unresponsive {
		t.Errorf("stopped b = %+v", b)
	}

	vm.hung = true
	// As if a minute passed since the run started and the agent last answered.
	p.watches["a"].since = time.Now().Add(-time.Minute)
	p.watches["a"].last.At = time.Now().Add(-time.Minute)
	p.poll()
	if a, _ := list(); !a.Unresponsive || a.Metrics == nil {
		t.Errorf("hung a = %+v", a)
	}
}

// The watchdog counts from when the supervisor says the run started, also
// when it says so only after the first poll, and a run that stopped, or
// started anew, shows none of the last one's metrics.
func TestWatchedRun(t *testing.T) {
	vm := &fakeVM{}
	p := New(fakeObjects{}, vm)

	p.poll() // before the supervisor spoke: a guessed start, now
	vm.hung = true
	vm.since = time.Now().Add(-time.Minute)
	p.watches["a"].last.At = vm.since // its one answer, a minute ago
	p.poll()
	if last, unresp := p.watched("a", vm.State("a")); last == nil || !unresp {
		t.Errorf("silent for a minute: %v, unresponsive %v", last, unresp)
	}
	if last, unresp := p.watched("a", api.State{Phase: api.Stopped}); last != nil || unresp {
		t.Errorf("stopped: %v, unresponsive %v", last, unresp)
	}
	if last, unresp := p.watched("a", api.State{Phase: api.Running, Since: time.Now()}); last != nil || unresp {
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
	fakeVM
	memSize uint64
	balloon uint64
	infoErr error
	resizes []uint64
	fail    error
}

func (f *fakeBalloonVM) BalloonInfo(string) (driver.BalloonInfo, error) {
	if f.infoErr != nil {
		return driver.BalloonInfo{}, f.infoErr
	}
	return driver.BalloonInfo{MemSize: f.memSize, BalloonSize: f.balloon}, nil
}
func (f *fakeBalloonVM) ResizeBalloon(_ string, bytes uint64) error {
	if f.fail != nil {
		return f.fail
	}
	f.balloon = bytes
	f.resizes = append(f.resizes, bytes)
	return nil
}

func TestPollMetricsBalloon(t *testing.T) {
	vm := &fakeBalloonVM{fakeVM: fakeVM{avail: 900 << 20}, memSize: 1024 << 20}
	p := New(fakeObjects{}, vm)

	// Idle 1G box inflates on first poll.
	p.poll()
	if len(vm.resizes) != 1 || vm.resizes[0] == 0 {
		t.Fatalf("after idle poll: resizes = %v, want one non-zero inflate", vm.resizes)
	}

	// Transient resize error does not disable ballooning or emergency deflation.
	vm.fail = errors.New("i/o timeout")
	p.poll()
	if p.watches["a"].noBalloon {
		t.Fatalf("transient resize error should not set noBalloon")
	}

	// Agent stops answering after transient error clears: balloon deflates to 0.
	vm.fail = nil
	vm.hung = true
	p.poll()
	if len(vm.resizes) != 2 || vm.resizes[1] != 0 {
		t.Fatalf("after hung poll: resizes = %v, want deflate to 0", vm.resizes)
	}
}

func TestPollMetricsBalloonReconcileAfterRestart(t *testing.T) {
	const MiB = 1 << 20

	t.Run("deadband then low memory deflates adopted balloon", func(t *testing.T) {
		vm := &fakeBalloonVM{fakeVM: fakeVM{avail: 550 * MiB}, memSize: 4096 * MiB, balloon: 1024 * MiB}
		p := New(fakeObjects{}, vm)
		p.poll()
		if len(vm.resizes) != 0 {
			t.Fatalf("deadband poll resized: %v", vm.resizes)
		}
		vm.avail = 200 * MiB
		p.poll()
		if len(vm.resizes) != 1 || vm.resizes[0] != 0 {
			t.Fatalf("low-memory poll resizes = %v, want [0]", vm.resizes)
		}
	})

	t.Run("failed first metrics poll deflates adopted balloon", func(t *testing.T) {
		vm := &fakeBalloonVM{fakeVM: fakeVM{hung: true}, memSize: 4096 * MiB, balloon: 1024 * MiB}
		New(fakeObjects{}, vm).poll()
		if len(vm.resizes) != 1 || vm.resizes[0] != 0 {
			t.Fatalf("hung first poll resizes = %v, want [0]", vm.resizes)
		}
	})

	t.Run("missing balloon device disables controller", func(t *testing.T) {
		vm := &fakeBalloonVM{fakeVM: fakeVM{avail: 900 * MiB}, infoErr: driver.ErrNoBalloon}
		p := New(fakeObjects{}, vm)
		p.poll()
		if !p.watches["a"].noBalloon || len(vm.resizes) != 0 {
			t.Fatalf("noBalloon=%v resizes=%v, want true and empty", p.watches["a"].noBalloon, vm.resizes)
		}
	})

	t.Run("timed-out first inflate reconciles and still deflates", func(t *testing.T) {
		vm := &fakeBalloonVM{fakeVM: fakeVM{avail: 3500 * MiB}, memSize: 4096 * MiB, fail: errors.New("i/o timeout")}
		p := New(fakeObjects{}, vm)
		p.poll()
		vm.balloon = 256 * MiB
		if p.watches["a"].balloonInit {
			t.Fatalf("balloonInit should be false after uncertain resize error")
		}
		vm.fail = nil
		vm.hung = true
		p.poll()
		if len(vm.resizes) != 1 || vm.resizes[0] != 0 {
			t.Fatalf("resizes = %v, want [0]", vm.resizes)
		}
	})

	t.Run("stale watch does not resize replacement VM run", func(t *testing.T) {
		vm := &fakeBalloonVM{fakeVM: fakeVM{avail: 3500 * MiB}, memSize: 4096 * MiB}
		p := New(fakeObjects{}, vm)
		vm.since = time.Now().Add(-time.Minute)
		p.poll()
		oldWatch := p.watches["a"]

		vm.since = time.Now()
		vm.resizes = nil
		p.adjustBalloon("a", oldWatch, 4096*MiB, 1024*MiB, api.Metrics{MemAvailable: 3500 * MiB})
		if len(vm.resizes) != 0 {
			t.Fatalf("stale watch resized replacement VM: %v", vm.resizes)
		}
	})
}
