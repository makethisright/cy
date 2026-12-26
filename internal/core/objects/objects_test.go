package objects

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/state"
)

func testObjects(t *testing.T) *Objects {
	t.Helper()
	dir := t.TempDir()
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &Objects{
		State: st, Run: &run.Runner{State: dir, Dir: filepath.Join(dir, "run")},
		Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"), Cradle: "/bin/cradle",
		Systemctl: func(...string) error { return nil },
	}
}

func lab(st *core.State) bool { return slices.Contains(st.Tenants, "lab") }

// Every Check runs before any Remove, and both before the change is saved. If
// one fails, nothing is saved.
func TestObservers(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		fail  string
		saved bool
		want  []string
	}{
		{"nothing", true, []string{"check 1", "check 2", "remove 1", "remove 2", "changed 1", "changed 2"}},
		{"check 2", false, []string{"check 1", "check 2"}},
		{"remove 1", false, []string{"check 1", "check 2", "remove 1"}},
		{"changed 1", true, []string{"check 1", "check 2", "remove 1", "remove 2", "changed 1", "changed 2"}},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			o := testObjects(t)
			var calls []string
			step := func(name string, saved bool) func(*core.Event) error {
				return func(e *core.Event) error {
					calls = append(calls, name)
					if st, err := o.Load(); err != nil || lab(st) != saved || lab(e.Before) || !lab(e.After) {
						t.Errorf("%s: %+v, %v, event %+v", name, st, err, e)
					}
					if name == tc.fail {
						return boom
					}
					return nil
				}
			}
			for _, n := range []string{" 1", " 2"} {
				o.Observe(core.Observer{Check: step("check"+n, false), Remove: step("remove"+n, false), Changed: step("changed"+n, true)})
			}
			st, err := o.Apply(core.Change{AddTenants: []string{"lab"}})
			fails := tc.fail != "nothing"
			if errors.Is(err, boom) != fails || (st != nil) != tc.saved || errors.Is(err, core.ErrNotApplied) != (fails && tc.saved) {
				t.Errorf("%+v, %v", st, err)
			}
			if st, err := o.Load(); err != nil || lab(st) != tc.saved {
				t.Errorf("saved %+v, %v", st, err)
			}
			if !slices.Equal(calls, tc.want) {
				t.Errorf("calls %q, want %q", calls, tc.want)
			}
		})
	}
}

// Update asks again for its change if another one comes between.
func TestUpdate(t *testing.T) {
	o := testObjects(t)
	tries := 0
	before, after, err := core.Update(o, func(st *core.State) (core.Change, error) {
		if tries++; tries == 1 {
			if _, err := o.Apply(core.Change{AddTenants: []string{"lab"}}); err != nil {
				t.Fatal(err)
			}
		}
		return core.Change{Put: []conf.Object{{Kind: conf.KindNetwork, Name: "dev"}}}, nil
	})
	if err != nil || tries != 2 || !lab(before) || after.Config.Networks["dev"] == nil {
		t.Errorf("%d tries, %+v, %+v, %v", tries, before, after, err)
	}
}
