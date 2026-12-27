// Package boxes is core.Boxes. It keeps what the boxes' supervisors report, and
// reaches into the boxes that run.
package boxes

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os/exec"
	"slices"
	"sync"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/driver"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/sh"
	"github.com/makethisright/cradle/internal/units"
)

// Boxes is core.Boxes.
type Boxes struct {
	Objects   core.Objects
	Run       *run.Runner
	Systemctl units.Systemctl

	addFiles    []func(box string) ([]core.File, error)
	describe    []func([]api.Box) error
	describeExt []boxExt
	observe     []func(box string, st api.State)

	syncMu sync.Mutex // serializes SyncFiles

	mu     sync.Mutex
	states map[string]api.State // by box, as supervisors report them
	// files is what SyncFiles last wrote into each running box, by box and
	// path; a box that starts or stops loses its entry.
	files map[string]map[string]write
}

func (b *Boxes) List(tenant string) ([]api.Box, error) {
	st, err := b.Objects.Load()
	if err != nil {
		return nil, err
	}
	out := []api.Box{}
	for _, name := range slices.Sorted(maps.Keys(st.Config.Boxes)) {
		if tenant != "" && conf.TenantOf(name) != tenant {
			continue
		}
		c := st.Config.Boxes[name]
		v := api.Box{Name: name, Image: c.Workload.Image, Network: c.Network, State: b.State(name)}
		if c.Address.IsValid() {
			v.IP = c.Address.String()
		}
		for _, ext := range b.describeExt {
			val, err := ext.fn(st, c)
			if err != nil {
				return nil, err
			}
			if val == nil {
				continue
			}
			raw, err := json.Marshal(val)
			if err != nil {
				return nil, err
			}
			if v.Extensions == nil {
				v.Extensions = map[string]json.RawMessage{}
			}
			v.Extensions[ext.name] = raw
		}
		out = append(out, v)
	}
	for _, fn := range b.describe {
		if err := fn(out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type boxExt struct {
	name string
	fn   func(st *core.State, b *conf.Box) (any, error)
}

func (b *Boxes) Describe(fn func([]api.Box) error) { b.describe = append(b.describe, fn) }

func (b *Boxes) DescribeExt(name string, fn func(st *core.State, b *conf.Box) (any, error)) {
	b.describeExt = append(b.describeExt, boxExt{name: name, fn: fn})
}

func (b *Boxes) Observe(fn func(box string, st api.State)) { b.observe = append(b.observe, fn) }

// Report takes a supervisor's word for what its box is doing.
func (b *Boxes) Report(name string, st api.State) { b.setState(name, st, true) }

// Recovered takes a state the daemon asked a supervisor for when it
// started (see run.Runner.Supervised). A report that arrived meanwhile is
// newer, so it wins.
func (b *Boxes) Recovered(_, name string, st api.State) { b.setState(name, st, false) }

// setState records st for box name; a recovered one only if there is none yet.
// An Error stays while the box stops, until it starts again.
func (b *Boxes) setState(name string, st api.State, reported bool) {
	b.mu.Lock()
	if b.states == nil {
		b.states = map[string]api.State{}
	}
	old, ok := b.states[name]
	if ok && !reported {
		b.mu.Unlock()
		return
	}
	if st.Error == "" && (st.Phase == api.Stopping || st.Phase == api.Stopped) {
		st.Error = old.Error
	}
	changed := !ok || st.Phase != old.Phase
	if st.Phase != old.Phase {
		delete(b.files, name) // a new run has a new /run
		slog.Info("state", "kind", conf.KindBox, "name", name, "phase", st.Phase, "error", st.Error)
	}
	b.states[name] = st
	observers := b.observe
	b.mu.Unlock()
	if changed {
		for _, fn := range observers {
			fn(name, st)
		}
	}
}

// State is box name's last reported state. One no supervisor has spoken for is
// stopped, unless its runtime says it runs: a box started before its
// supervisor could report.
func (b *Boxes) State(name string) api.State {
	b.mu.Lock()
	st, ok := b.states[name]
	b.mu.Unlock()
	if ok {
		return st
	}
	if rt, _ := b.Run.Running(name); rt != nil {
		return api.State{Phase: api.Running}
	}
	return api.State{Phase: api.Stopped}
}

func (b *Boxes) Start(name string, wait bool) error { return b.unit("start", name, wait) }

func (b *Boxes) Stop(name string, wait bool) error { return b.unit("stop", name, wait) }

func (b *Boxes) Restart(name string, wait bool) error { return b.unit("restart", name, wait) }

// Reseed marks the box's disk for reseeding on next start, and restarts it
// immediately if running.
func (b *Boxes) Reseed(name string, req api.Reseed) error {
	if err := b.has(name); err != nil {
		return err
	}
	if err := b.Run.MarkReseed(name, req); err != nil {
		return err
	}
	return b.unit("try-restart", name, true)
}

// unit runs systemctl verb on the unit for box name.
func (b *Boxes) unit(verb, name string, wait bool) error {
	if err := b.has(name); err != nil {
		return err
	}
	return b.Systemctl.Do(verb, wait, units.Name(conf.KindBox, name))
}

// has returns an error if box name doesn't exist or isn't usable.
func (b *Boxes) has(name string) error {
	st, err := b.Objects.Load()
	if err != nil {
		return err
	}
	_, err = st.Box(name)
	return err
}

func (b *Boxes) Image(name string) *box.Record { return b.Run.Image(name) }

func (b *Boxes) Export(name string) (*run.Export, error) { return b.Run.ExportBox(name) }

func (b *Boxes) Import(name string) (*run.Import, error) { return b.Run.ImportBox(name) }

func (b *Boxes) Dial(name string, port uint16) (c net.Conn, err error) {
	st, err := b.Objects.Load()
	if err != nil {
		return nil, err
	}
	box, err := st.Box(name)
	if err != nil {
		return nil, err
	}
	err = b.reach(name, func(rt driver.Runtime, vm *driver.Machine) (err error) {
		c, err = rt.Dial(vm, netip.AddrPortFrom(box.Address, port))
		return err
	})
	return c, err
}

func (b *Boxes) Listen(name string, port uint32) (ln net.Listener, err error) {
	err = b.reach(name, func(rt driver.Runtime, vm *driver.Machine) (err error) {
		ln, err = rt.Listen(vm, port)
		return err
	})
	return ln, err
}

func (b *Boxes) Metrics(name string) (m api.Metrics, err error) {
	err = b.reach(name, func(rt driver.Runtime, vm *driver.Machine) (err error) {
		m, err = rt.Metrics(vm)
		return err
	})
	return m, err
}

func (b *Boxes) Command(name string, args []string, root bool, term string) (cmd *exec.Cmd, err error) {
	err = b.reach(name, func(rt driver.Runtime, vm *driver.Machine) (err error) {
		if img := b.Run.Image(name); img != nil && img.User != "" && !root {
			args = []string{"runuser", "--pty", "-l", img.User, "-c", sh.Quote(args)}
		}
		if term != "" {
			args = append([]string{"env", "TERM=" + term}, args...)
		}
		cmd, err = rt.Command(vm, args)
		return err
	})
	return cmd, err
}

func (b *Boxes) BalloonInfo(name string) (info driver.BalloonInfo, err error) {
	err = b.reach(name, func(rt driver.Runtime, vm *driver.Machine) (err error) {
		info, err = rt.BalloonInfo(vm)
		return err
	})
	return info, err
}

func (b *Boxes) ResizeBalloon(name string, bytes uint64) error {
	return b.reach(name, func(rt driver.Runtime, vm *driver.Machine) error { return rt.ResizeBalloon(vm, bytes) })
}

// reach calls fn with what reaches box name, if it runs.
func (b *Boxes) reach(name string, fn func(driver.Runtime, *driver.Machine) error) error {
	rt, vm := b.Run.Running(name)
	if rt == nil {
		return fmt.Errorf("%s: %w", name, core.ErrNotRunning)
	}
	return fn(rt, vm)
}

var _ core.Boxes = (*Boxes)(nil)
