package boxes

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/state"
)

// A stale report doesn't overwrite a newer one, and an error stays until
// the next start.
func TestSetState(t *testing.T) {
	b := &Boxes{Run: &run.Runner{State: t.TempDir()}}
	if st := b.State("a"); st.Phase != api.Stopped {
		t.Errorf("unreported: %+v", st)
	}
	b.Report("a", api.State{Phase: api.Stopping, Op: api.OpCleanup, Error: "boom"})
	b.Recovered("box", "a", api.State{Phase: api.Running})
	b.Report("a", api.State{Phase: api.Stopped})
	if st := b.State("a"); st.Phase != api.Stopped || st.Error != "boom" {
		t.Errorf("after stop: %+v", st)
	}
	// Starting was skipped: the next start's first report is Running.
	b.Report("a", api.State{Phase: api.Running})
	if st := b.State("a"); st.Error != "" {
		t.Errorf("error outlived a start: %+v", st)
	}
}

func TestObserve(t *testing.T) {
	b := &Boxes{Run: &run.Runner{State: t.TempDir()}}
	var events []string
	b.Observe(func(name string, st api.State) {
		// Calling b.State inside an observer must not deadlock.
		got := b.State(name)
		events = append(events, name+":"+got.Phase)
	})
	b.Recovered("box", "a", api.State{Phase: api.Running})
	b.Report("a", api.State{Phase: api.Running, Op: "same-phase"})
	b.Report("a", api.State{Phase: api.Stopping})
	b.Report("a", api.State{Phase: api.Stopped})
	if want := []string{"a:running", "a:stopping", "a:stopped"}; !slices.Equal(events, want) {
		t.Errorf("events %v, want %v", events, want)
	}
}

func TestDescribeExt(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	rn := &run.Runner{State: dir, Dir: filepath.Join(dir, "run")}
	objs := &objects.Objects{
		State: st, Run: rn, Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"),
		Cradle: "/bin/cradle", Systemctl: func(...string) error { return nil },
	}
	if _, err := objs.Apply(core.Change{Put: []conf.Object{
		{Kind: conf.KindNetwork, Name: "dev"},
		{Kind: conf.KindBox, Name: "web", Settings: []conf.Setting{{Key: "Image", Value: "i"}, {Key: "Network", Value: "dev"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	bx := &Boxes{Objects: objs, Run: rn}
	type ext struct {
		Net string `json:"net"`
	}
	bx.DescribeExt("custom", func(s *core.State, b *conf.Box) (any, error) {
		if s == nil {
			t.Error("state is nil")
		}
		return ext{Net: b.Network}, nil
	})
	bx.DescribeExt("empty", func(*core.State, *conf.Box) (any, error) { return nil, nil })

	list, err := bx.List("")
	if err != nil || len(list) != 1 {
		t.Fatalf("list %+v, %v", list, err)
	}
	var got ext
	if ok, err := list[0].Extension("custom", &got); err != nil || !ok || got.Net != "dev" {
		t.Errorf("custom ext: ok=%v got=%+v err=%v", ok, got, err)
	}
	if ok, err := list[0].Extension("empty", &got); err != nil || ok {
		t.Errorf("empty ext: ok=%v err=%v", ok, err)
	}
}
