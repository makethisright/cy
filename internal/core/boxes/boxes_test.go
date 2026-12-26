package boxes

import (
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/run"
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
