// Package objects is core.Objects. It saves the tenants, networks, services and
// boxes, writes their units, and asks systemd to start, stop and reload those.
// The units do the work.
package objects

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/internalproxy"
	"github.com/makethisright/cradle/internal/render"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/units"
)

// Objects is core.Objects.
type Objects struct {
	State     *state.Store
	Run       *run.Runner // to see what runs, and destroy disks
	Units         string                   // where the units go: units.Dir
	Zones         string                   // where the resolvers' zones go: dns.Dir
	InternalDir   string                   // where internal proxy tables go: internalproxy.Dir
	InternalCADir string                   // where internal CA cert/key live
	Endpoints     []internalproxy.Endpoint // configured endpoints, for internal exposition reachability
	Cradle        string                   // the binary that the units run
	Systemctl units.Systemctl
	States    func(units ...string) ([]string, error) // units.States

	observers []core.Observer

	// mu serializes changes. The units that a change starts ask the API for the
	// objects, so nothing that answers those may take it.
	mu        sync.Mutex
	reloadDue bool // systemd hasn't read the units since they changed
	// behind has the routers and services (conf.Label) that the last change
	// failed to update, with the Config they still follow, and then any that
	// failed since.
	behind map[string][]*conf.Config
}

func (o *Objects) enrich(st *core.State) {
	if st == nil || st.Config == nil || len(o.Endpoints) == 0 {
		return
	}
	st.Config.ExposePorts = internalproxy.FirewallPorts(o.Endpoints)
	st.Config.InternalCADir = o.InternalCADir
}

func (o *Objects) writeDNSAndInternal(st *core.State) error {
	exposed := internalproxy.ExposedByNetwork(st.Config, st.Exposed(""), o.Endpoints)
	if err := dns.WriteWithExposures(st.Config, o.Zones, exposed); err != nil {
		return err
	}
	if o.InternalDir != "" && len(o.Endpoints) > 0 {
		if err := internalproxy.Write(st.Config, st.Exposed(""), o.Endpoints, o.InternalDir); err != nil {
			return err
		}
	}
	return nil
}

func (o *Objects) Load() (*core.State, error) {
	st, err := o.State.Load()
	if err != nil {
		return nil, err
	}
	o.enrich(st)
	return st, nil
}

func (o *Objects) Observe(ob core.Observer) { o.observers = append(o.observers, ob) }

func (o *Objects) View(fn func(*core.State) error) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	st, err := o.State.Load()
	if err != nil {
		return err
	}
	return fn(st)
}

func (o *Objects) Check(c core.Change) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, err := o.check(c)
	return err
}

func (o *Objects) check(c core.Change) (*core.Event, error) {
	ev, err := o.State.Check(o.Run.InUse, c)
	if err != nil {
		return nil, err
	}
	for _, ob := range o.observers {
		if ob.Check == nil {
			continue
		}
		if err := ob.Check(ev); err != nil {
			return nil, err
		}
	}
	return ev, nil
}

// Apply is core.Objects.Apply. It removes boxes from the state last, so that a
// purge that failed can be repeated.
func (o *Objects) Apply(c core.Change) (*core.State, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ev, err := o.check(c)
	if err != nil {
		return nil, err
	}
	if c.Purge {
		for _, k := range c.Remove {
			if k.Kind != conf.KindBox {
				continue
			}
			if err := o.purge(k.Name); err != nil {
				return nil, err
			}
		}
	}
	for _, ob := range o.observers {
		if ob.Remove == nil {
			continue
		}
		if err := ob.Remove(ev); err != nil {
			return nil, err
		}
	}
	if ev, err = o.State.Change(o.Run.InUse, c); err != nil {
		return nil, err
	}
	if err := errors.Join(o.apply(ev), o.changed(ev)); err != nil {
		slog.Error("a change is saved but not applied", "error", err)
		return ev.After, fmt.Errorf("%w: %w", core.ErrNotApplied, err)
	}
	return ev.After, nil
}

func (o *Objects) changed(ev *core.Event) error {
	var errs []error
	for _, ob := range o.observers {
		if ob.Changed != nil {
			errs = append(errs, ob.Changed(ev))
		}
	}
	return errors.Join(errs...)
}

// purge stops a box and destroys its disks.
func (o *Objects) purge(box string) error {
	if err := o.Systemctl("stop", units.Name(conf.KindBox, box)); err != nil {
		return err
	}
	if err := o.Run.DestroyDisks(box); err != nil {
		return err
	}
	slog.Info("purged box", "box", box)
	return nil
}

// Sync writes the units and the resolvers' zones for the saved objects. The
// first time after a boot, it also starts cradle.target. The API must be
// served before: units ask it what to start.
func (o *Objects) Sync() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	st, err := o.State.Assign(o.Run.InUse)
	if err != nil {
		return err
	}
	o.enrich(st)
	for _, p := range st.Problems {
		slog.Warn("can't be used", "object", conf.Label(p.Kind, p.Name), "error", p.Err)
	}
	o.reloadDue = true // the last daemon may have stopped before it did
	if err := o.writeUnits(st); err != nil {
		return err
	}
	if err := o.writeDNSAndInternal(st); err != nil {
		return err
	}
	if err := o.changed(&core.Event{Before: st, After: st}); err != nil { // boxes may have a new address
		return err
	}

	started := filepath.Join(o.Run.Dir, "target-started") // on /run, so gone after a boot
	if _, err := os.Stat(started); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// The units wait for cradle.service, which is still starting.
	if err := o.Systemctl("start", "--no-block", units.Target); err != nil {
		return err
	}
	if err := os.MkdirAll(o.Run.Dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(started, nil, 0o600)
}

// writeUnits makes the units on the host those for st, and stops the ones that
// are gone.
func (o *Objects) writeUnits(st *core.State) error {
	out := units.Generate(st.Config, st.Problems, o.Cradle)
	stale, err := out.Stale(o.Units)
	if err != nil {
		return err
	}
	if len(stale) > 0 {
		// stop also fails for a unit that was never loaded.
		if err := o.Systemctl(append([]string{"stop"}, stale...)...); err != nil && o.Systemctl(append([]string{"is-active", "--quiet"}, stale...)...) == nil {
			return err
		}
	}
	changed, err := out.Sync(o.Units)
	o.reloadDue = o.reloadDue || changed
	if err != nil || !o.reloadDue {
		return err
	}
	if err := o.Systemctl("daemon-reload"); err != nil {
		return err
	}
	o.reloadDue = false
	return nil
}

func (o *Objects) apply(ev *core.Event) error {
	o.enrich(ev.Before)
	o.enrich(ev.After)
	after := ev.After.Config
	// Every router and service is behind until its update below succeeds.
	behind := map[string][]*conf.Config{}
	note := func(kind, name string) {
		label := conf.Label(kind, name)
		behind[label] = append(o.behind[label], ev.Before.Config)
	}
	for _, tenant := range after.RouterTenants() {
		note(conf.KindRouter, tenant)
	}
	for name := range after.Services {
		note(conf.KindService, name)
	}
	o.behind = behind

	if err := o.writeUnits(ev.After); err != nil {
		return err
	}
	if err := o.writeDNSAndInternal(ev.After); err != nil {
		return err
	}
	var errs []error
	update := func(kind, name string, fn func(before []*conf.Config, after *conf.Config, name string) error) {
		label := conf.Label(kind, name)
		if err := fn(behind[label], after, name); err != nil {
			errs = append(errs, err)
			return
		}
		delete(behind, label)
	}
	for _, tenant := range after.RouterTenants() {
		update(conf.KindRouter, tenant, func(before []*conf.Config, after *conf.Config, tenant string) error {
			return o.updateRouter(before[0], after, tenant)
		})
	}
	for _, name := range slices.Sorted(maps.Keys(after.Services)) {
		update(conf.KindService, name, o.updateService)
	}
	return errors.Join(errs...)
}

// updateRouter gives tenant's router its new routes, or starts it if a
// running network now needs it.
func (o *Objects) updateRouter(before, after *conf.Config, tenant string) error {
	unit := units.Name(conf.KindRouter, tenant)
	if !o.Run.Started(conf.KindRouter, tenant) {
		for name, n := range after.Networks {
			if conf.TenantOf(name) == tenant && !n.Sealed() && o.Run.Started(conf.KindNetwork, name) {
				return o.Systemctl("start", unit)
			}
		}
		return nil
	}
	switch {
	case !render.CanReload(before, after, tenant):
		return o.Systemctl("restart", unit)
	case !reflect.DeepEqual(render.ReloadRouter(before, tenant), render.ReloadRouter(after, tenant)):
		return o.Systemctl("reload", unit)
	}
	return nil
}

// updateService puts the units of service name in its netns, and starts them
// if they have their first route. It runs after updateRouter. before has more
// than one Config if changes failed: each may have left the units partly updated.
func (o *Objects) updateService(before []*conf.Config, after *conf.Config, name string) error {
	is := after.Services[name]
	if is.Direct {
		return nil // it has no units
	}
	tenant := conf.TenantOf(name)
	attached := func(c *conf.Config) bool { return slices.Contains(c.Attached(c.RoutesIn(tenant)), name) }
	var moved, changed, readdressed, unattached bool
	for _, c := range before {
		was := c.Services[name]
		moved = moved || was == nil || was.Exit != is.Exit || !slices.Equal(units.OfService(was), units.OfService(is))
		changed = moved || changed || !reflect.DeepEqual(was.Process, is.Process)
		readdressed = readdressed || !is.IsExit() && !slices.Equal(c.VIPsOf(name), after.VIPsOf(name))
		unattached = unattached || !attached(c)
	}
	if moved && o.Run.Started(conf.KindNetns, name) {
		// Its units restart with it.
		if err := o.Systemctl("restart", units.Name(conf.KindNetns, name)); err != nil {
			return err
		}
	} else if changed {
		for _, u := range units.OfService(is) {
			if o.Systemctl("is-active", "--quiet", u) != nil {
				continue
			}
			if err := o.Systemctl("restart", u); err != nil {
				return err
			}
		}
	}

	attach := units.Name(conf.KindAttach, name)
	switch {
	case !o.Run.Started(conf.KindRouter, tenant):
		return nil // it starts the service
	case readdressed && o.Run.Started(conf.KindAttach, name):
		return o.Systemctl("restart", attach)
	case attached(after) && (changed || unattached || readdressed && len(before) > 1): // a failed restart leaves it stopped
		return o.Systemctl("start", attach)
	}
	return nil
}

// RestartService implements core.Services.RestartService. Safe to call during
// Apply or View.
func (o *Objects) RestartService(name string, onlyRunning, wait bool) error {
	st, err := o.State.Load()
	if err != nil {
		return err
	}
	if err := st.Problem(conf.KindService, name); err != nil {
		return err
	}
	s := st.Config.Services[name]
	switch {
	case s == nil:
		return fmt.Errorf("no %s", conf.Label(conf.KindService, name))
	case s.Direct:
		return fmt.Errorf("%s has nothing to restart", conf.Label(conf.KindService, name))
	}
	verb := "restart"
	if onlyRunning {
		verb = "try-restart"
	}
	return o.Systemctl.Do(verb, wait, units.OfService(s)...)
}

// ServiceUnits implements core.Services.ServiceUnits.
func (o *Objects) ServiceUnits(tenant string) (map[string][]core.Unit, error) {
	st, err := o.State.Load()
	if err != nil {
		return nil, err
	}
	var services, names []string // of each unit
	for name, s := range st.Config.Services {
		if conf.TenantOf(name) != tenant {
			continue
		}
		for _, u := range units.OfService(s) {
			services, names = append(services, name), append(names, u)
		}
	}
	states, err := o.States(names...)
	if err != nil {
		return nil, err
	}
	out := map[string][]core.Unit{}
	for i, s := range services {
		out[s] = append(out[s], core.Unit{Name: names[i], State: states[i]})
	}
	return out, nil
}

var (
	_ core.Objects  = (*Objects)(nil)
	_ core.Services = (*Objects)(nil)
)
