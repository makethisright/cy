package server

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/render"
	"github.com/makethisright/cradle/internal/sh"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/units"
)

// systemctl runs systemctl; tests swap it out.
var systemctl = func(args ...string) error { return sh.Run("systemctl", args...) }

// Sync writes the units and the resolvers' zones for the saved objects. The
// first time after a boot, it also starts cradle.target. The API must be
// served before: units ask it what to start.
func (s *Server) Sync() error {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	c, probs, err := s.State.Assign(s.Run.InUse)
	if err != nil {
		return err
	}
	for _, p := range probs {
		slog.Warn("can't be used", "object", conf.Label(p.Kind, p.Name), "error", p.Err)
	}
	s.reloadDue = true // the last daemon may have stopped before it did
	if err := s.writeUnits(c, probs); err != nil {
		return err
	}
	if err := dns.Write(c, s.Zones); err != nil {
		return err
	}
	if err := s.notifyRoutes(); err != nil { // boxes may have a new address
		return err
	}

	started := filepath.Join(s.Run.Dir, "target-started") // on /run, so gone after a boot
	if _, err := os.Stat(started); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// The units wait for cradle.service, which is still starting.
	if err := systemctl("start", "--no-block", units.Target); err != nil {
		return err
	}
	if err := os.MkdirAll(s.Run.Dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(started, nil, 0o600)
}

// writeUnits makes the units on the host those for c and probs, and stops
// the ones that are gone.
func (s *Server) writeUnits(c *conf.Config, probs []conf.Problem) error {
	out := units.Generate(c, probs, s.Cradle)
	stale, err := out.Stale(s.Units)
	if err != nil {
		return err
	}
	if len(stale) > 0 {
		// stop also fails for a unit that was never loaded.
		if err := systemctl(append([]string{"stop"}, stale...)...); err != nil && systemctl(append([]string{"is-active", "--quiet"}, stale...)...) == nil {
			return err
		}
	}
	changed, err := out.Sync(s.Units)
	s.reloadDue = s.reloadDue || changed
	if err != nil || !s.reloadDue {
		return err
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	s.reloadDue = false
	return nil
}

// change saves what fn does to the objects and applies it to the host. If it
// returns an error with a Change, the change is saved but not all of it is
// applied.
func (s *Server) change(fn func(state.Objects) error) (*state.Change, error) {
	return s.save(func() (*state.Change, error) { return s.State.Change(s.Run.InUse, fn) })
}

// save is change, for a fn that saves the change itself.
func (s *Server) save(fn func() (*state.Change, error)) (*state.Change, error) {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	ch, err := fn()
	if err != nil {
		return nil, err
	}
	if err := s.apply(ch); err != nil {
		slog.Error("a change is saved but not applied", "error", err)
		return ch, httpError{http.StatusInternalServerError, fmt.Errorf("saved, but not applied: %w", err)}
	}
	return ch, nil
}

func (s *Server) apply(ch *state.Change) error {
	// Every router and service is behind until its update below succeeds.
	behind := map[string]*conf.Config{}
	note := func(kind, name string) {
		label := conf.Label(kind, name)
		behind[label] = cmp.Or(s.behind[label], ch.Before)
	}
	for _, tenant := range ch.After.RouterTenants() {
		note(conf.KindRouter, tenant)
	}
	for name := range ch.After.Services {
		note(conf.KindService, name)
	}
	s.behind = behind

	if err := s.writeUnits(ch.After, ch.Problems); err != nil {
		return err
	}
	if err := dns.Write(ch.After, s.Zones); err != nil {
		return err
	}
	var errs []error
	update := func(kind, name string, fn func(*state.Change, string) error) {
		label := conf.Label(kind, name)
		if err := fn(&state.Change{Before: behind[label], After: ch.After}, name); err != nil {
			errs = append(errs, err)
			return
		}
		delete(behind, label)
	}
	for _, tenant := range ch.After.RouterTenants() {
		update(conf.KindRouter, tenant, s.updateRouter)
	}
	for _, name := range slices.Sorted(maps.Keys(ch.After.Services)) {
		update(conf.KindService, name, s.updateService)
	}
	return errors.Join(append(errs, s.notifyRoutes())...)
}

// updateRouter gives tenant's router its new routes, or starts it if a
// running network now needs it.
func (s *Server) updateRouter(ch *state.Change, tenant string) error {
	unit := units.Name(conf.KindRouter, tenant)
	if !s.Run.Started(conf.KindRouter, tenant) {
		for name, n := range ch.After.Networks {
			if conf.TenantOf(name) == tenant && !n.Sealed() && s.Run.Started(conf.KindNetwork, name) {
				return systemctl("start", unit)
			}
		}
		return nil
	}
	switch {
	case !render.CanReload(ch.Before, ch.After, tenant):
		return systemctl("restart", unit)
	case !reflect.DeepEqual(render.ReloadRouter(ch.Before, tenant), render.ReloadRouter(ch.After, tenant)):
		return systemctl("reload", unit)
	}
	return nil
}

// updateService puts the units of service name in its netns, and starts them
// if they have their first route. It runs after updateRouter.
func (s *Server) updateService(ch *state.Change, name string) error {
	before, after := ch.Before.Services[name], ch.After.Services[name]
	if after.Direct {
		return nil // it has no units
	}
	tenant := conf.TenantOf(name)
	moved := before == nil || before.Exit != after.Exit || !slices.Equal(before.Units, after.Units)
	if moved && s.Run.Started(conf.KindNetns, name) {
		// Its units restart with it.
		if err := systemctl("restart", units.Name(conf.KindNetns, name)); err != nil {
			return err
		}
	} else if moved {
		for _, u := range after.Units {
			if systemctl("is-active", "--quiet", u) != nil {
				continue
			}
			if err := systemctl("restart", u); err != nil {
				return err
			}
		}
	}

	attached := func(c *conf.Config) bool { return slices.Contains(c.Attached(c.RoutesIn(tenant)), name) }
	attach := units.Name(conf.KindAttach, name)
	switch {
	case !s.Run.Started(conf.KindRouter, tenant):
		return nil // it starts the service
	case !after.IsExit() && s.Run.Started(conf.KindAttach, name) && !slices.Equal(ch.Before.VIPsOf(name), ch.After.VIPsOf(name)):
		return systemctl("restart", attach)
	case attached(ch.After) && (moved || !attached(ch.Before)):
		return systemctl("start", attach)
	}
	return nil
}

// outdated lists the running boxes that ch changes, but that only follow
// once they restart.
func (s *Server) outdated(ch *state.Change) []string {
	setup := func(c *conf.Config, b *conf.Box) []any {
		return []any{b.Workload, b.Volumes, b.DataMB, render.Box(c, b), render.Networkd(c, b)}
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(ch.After.Boxes)) {
		before := ch.Before.Boxes[name]
		if before == nil || s.state(conf.KindBox, name).Phase == api.Stopped {
			continue
		}
		if !reflect.DeepEqual(setup(ch.Before, before), setup(ch.After, ch.After.Boxes[name])) {
			out = append(out, name)
		}
	}
	return out
}
