package server

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
	"github.com/makethisright/cradle/internal/render"
	"github.com/makethisright/cradle/internal/units"
)

func (s *Server) listTenants(*http.Request) (any, error) {
	st, err := s.Objects.Load()
	if err != nil {
		return nil, err
	}
	return st.Tenants, nil
}

func (s *Server) addTenant(r *http.Request) (any, error) {
	name := r.PathValue("name")
	if _, err := s.Objects.Apply(core.Change{AddTenants: []string{name}}); err != nil {
		return nil, err
	}
	slog.Info("added tenant", "tenant", name)
	return nil, nil
}

// removeTenant removes a tenant with nothing left in it.
func (s *Server) removeTenant(r *http.Request) (any, error) {
	name := r.PathValue("name")
	if _, err := s.Objects.Apply(core.Change{RemoveTenants: []string{name}}); err != nil {
		return nil, err
	}
	slog.Info("removed tenant", "tenant", name)
	return nil, nil
}

// object is the kind and name that r is about.
func object(r *http.Request) (kind, name string, err error) {
	kind, name = r.PathValue("kind"), r.PathValue("name")
	if !conf.ValidKind(kind) {
		return "", "", fmt.Errorf("unknown kind %q", kind)
	}
	return kind, name, nil
}

// shown is o as the API shows it, with its problem, if any.
func shown(st *core.State, o conf.Object) api.Object {
	v := api.Object{Kind: o.Kind, Name: o.Name, Settings: []api.Setting{}}
	for _, set := range o.Settings {
		v.Settings = append(v.Settings, api.Setting(set))
	}
	var p conf.Problem
	if errors.As(st.Problem(o.Kind, o.Name), &p) {
		v.Error = p.Err.Error()
	}
	if sv := st.Config.Services[o.Name]; o.Kind == conf.KindService && sv != nil {
		v.Unreachable = sv.Unreachable()
	}
	return v
}

func (s *Server) listObjects(r *http.Request) (any, error) {
	kind, _, err := object(r)
	if err != nil {
		return nil, err
	}
	st, err := s.Objects.Load()
	if err != nil {
		return nil, err
	}
	tenant := r.URL.Query().Get("tenant") // "": every tenant's
	out := []api.Object{}
	for _, o := range st.Objects {
		if o.Kind == kind && (tenant == "" || conf.TenantOf(o.Name) == tenant) {
			out = append(out, shown(st, o))
		}
	}
	return out, nil
}

func (s *Server) showObject(r *http.Request) (any, error) {
	kind, name, err := object(r)
	if err != nil {
		return nil, err
	}
	st, err := s.Objects.Load()
	if err != nil {
		return nil, err
	}
	o, err := st.Object(kind, name)
	if err != nil {
		return nil, err
	}
	return shown(st, o), nil
}

// change makes the change that fn returns, and answers r's request to do so.
func (s *Server) change(r *http.Request, fn func(*core.State) (core.Change, error)) (any, error) {
	before, after, err := core.Update(s.Objects, fn)
	if after != nil {
		slog.Info("changed object", "method", r.Method, "kind", r.PathValue("kind"), "name", r.PathValue("name"))
	}
	if err != nil {
		return nil, err
	}
	return api.Changed{
		Restart:     s.outdated(before.Config, after.Config),
		Unreachable: unreachable(after.Config, r.PathValue("kind"), r.PathValue("name")),
	}, nil
}

// unreachable is what object kind/name, if it is a service, and the services
// that it has routes to can't reach.
func unreachable(c *conf.Config, kind, name string) map[string][]string {
	var services []string
	var routes []conf.Route
	switch n, sv := c.Networks[name], c.Services[name]; {
	case kind == conf.KindNetwork && n != nil:
		routes = n.Routes
	case kind == conf.KindService && sv != nil:
		services, routes = []string{name}, sv.Routes
	}
	for _, r := range routes {
		services = append(services, r.Service)
	}
	out := map[string][]string{}
	for _, s := range services {
		if hosts := c.Services[s].Unreachable(); len(hosts) > 0 {
			out[s] = hosts
		}
	}
	return out
}

// outdated lists the running boxes that a change from before to after changes,
// but that only follow once they restart.
func (s *Server) outdated(before, after *conf.Config) []string {
	setup := func(c *conf.Config, b *conf.Box) []any {
		return []any{b.Workload, b.Volumes, b.DataMB, render.Box(c, b), render.Networkd(c, b)}
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(after.Boxes)) {
		old := before.Boxes[name]
		if old == nil || s.Boxes.State(name).Phase == api.Stopped {
			continue
		}
		if !reflect.DeepEqual(setup(before, old), setup(after, after.Boxes[name])) {
			out = append(out, name)
		}
	}
	return out
}

func (s *Server) addObject(r *http.Request) (any, error) {
	kind, name, err := object(r)
	if err != nil {
		return nil, err
	}
	settings, err := httpapi.Decode[[]api.Setting](r.Body)
	if err != nil {
		return nil, err
	}
	o := conf.Object{Kind: kind, Name: name}
	for _, st := range settings {
		o.Settings = append(o.Settings, conf.Setting(st))
	}
	return s.change(r, addNew(o))
}

// addNew is the change that adds o. It fails if there is one of that name.
func addNew(o conf.Object) func(*core.State) (core.Change, error) {
	return func(st *core.State) (core.Change, error) {
		if _, err := st.Object(o.Kind, o.Name); err == nil {
			return core.Change{}, fmt.Errorf("%s already exists", conf.Label(o.Kind, o.Name))
		}
		return core.Change{Put: []conf.Object{o}}, nil
	}
}

// edit is the change that fn makes of object kind/name.
func edit(kind, name string, fn func(*core.State, *conf.Object) error) func(*core.State) (core.Change, error) {
	return func(st *core.State) (core.Change, error) {
		o, err := st.Object(kind, name)
		if err != nil {
			return core.Change{}, err
		}
		if err := fn(st, &o); err != nil {
			return core.Change{}, err
		}
		return core.Change{Put: []conf.Object{o}}, nil
	}
}

func (s *Server) patchObject(r *http.Request) (any, error) {
	kind, name, err := object(r)
	if err != nil {
		return nil, err
	}
	patch, err := httpapi.Decode[api.Patch](r.Body)
	if err != nil {
		return nil, err
	}
	return s.change(r, edit(kind, name, func(_ *core.State, o *conf.Object) error {
		for _, key := range slices.Sorted(maps.Keys(patch)) {
			o.Set(key, patch[key]...)
		}
		return nil
	}))
}

func (s *Server) removeObject(r *http.Request) (any, error) {
	kind, name, err := object(r)
	if err != nil {
		return nil, err
	}
	purge := r.URL.Query().Get("purge") == "yes"
	if purge && kind != conf.KindBox {
		return nil, errors.New("only a box can be purged")
	}
	return s.change(r, func(*core.State) (core.Change, error) {
		return core.Change{Remove: []conf.Key{{Kind: kind, Name: name}}, Purge: purge}, nil
	})
}

func (s *Server) attach(r *http.Request) (any, error) {
	kind, name, err := object(r)
	if err != nil {
		return nil, err
	}
	req, err := httpapi.Decode[api.Attach](r.Body)
	if err != nil {
		return nil, err
	}
	return s.change(r, edit(kind, name, func(st *core.State, o *conf.Object) error {
		names := req.Names
		if len(names) == 0 {
			service := conf.FullName(req.Service, conf.TenantOf(name))
			sv, err := st.Object(conf.KindService, service)
			if err != nil && req.Service != conf.DirectService {
				return err
			}
			sv.Name = cmp.Or(sv.Name, service)
			names = []string{sv.RouteName()}
		}
		return o.Attach(req.Service, names, req.Replace)
	}))
}

func (s *Server) detach(r *http.Request) (any, error) {
	kind, name, err := object(r)
	if err != nil {
		return nil, err
	}
	q := r.URL.Query()
	return s.change(r, edit(kind, name, func(_ *core.State, o *conf.Object) error {
		return o.Detach(q.Get("service"), q["name"])
	}))
}

// restartService restarts the units of a service, or starts them.
func (s *Server) restartService(r *http.Request) (any, error) {
	name := r.PathValue("name")
	st, err := s.Objects.Load()
	if err != nil {
		return nil, err
	}
	if err := st.Problem(conf.KindService, name); err != nil {
		return nil, err
	}
	sv := st.Config.Services[name]
	switch {
	case sv == nil:
		return nil, fmt.Errorf("no %s", conf.Label(conf.KindService, name))
	case sv.Direct:
		return nil, fmt.Errorf("%s has nothing to restart", conf.Label(conf.KindService, name))
	}
	return nil, s.Systemctl(append([]string{"restart"}, units.OfService(sv)...)...)
}

// unitConfig answers `cradle run`, which starts unit kind/name, with every
// object that can be used, or with why this one can't.
func (s *Server) unitConfig(r *http.Request) (any, error) {
	kind, name := r.PathValue("kind"), r.PathValue("name")
	if kind == conf.KindNetns || kind == conf.KindAttach {
		kind = conf.KindService
	}
	st, err := s.Objects.Load()
	if err != nil {
		return nil, err
	}
	if err := st.Problem(kind, name); err != nil {
		return nil, err
	}
	return st.Config, nil
}

// hasBox fails if there is no box name that can be used.
func (s *Server) hasBox(name string) error {
	st, err := s.Objects.Load()
	if err != nil {
		return err
	}
	_, err = st.Box(name)
	return err
}
