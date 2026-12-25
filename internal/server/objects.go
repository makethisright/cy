package server

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/units"
)

func (s *Server) listTenants(*http.Request) (any, error) { return s.State.Tenants() }

func (s *Server) addTenant(r *http.Request) (any, error) {
	name := r.PathValue("name")
	if err := s.State.AddTenant(name); err != nil {
		return nil, err
	}
	slog.Info("added tenant", "tenant", name)
	return nil, nil
}

// removeTenant removes a tenant with nothing left in it. Its tokens and
// credentials would otherwise be those of a later tenant of that name.
func (s *Server) removeTenant(r *http.Request) (any, error) {
	name := r.PathValue("name")
	s.mu.Lock()
	defer s.mu.Unlock()
	toks, err := s.Tokens.List()
	if err != nil {
		return nil, err
	}
	for _, t := range toks {
		if t.Tenant == name {
			return nil, fmt.Errorf("tenant %s still has token %d", name, t.ID)
		}
	}
	if err := s.hasTenant(name); err != nil {
		return nil, err
	}
	creds, err := s.Credentials.List(name)
	if err != nil {
		return nil, err
	}
	if len(creds) > 0 {
		return nil, fmt.Errorf("tenant %s still has credential %s", name, creds[0].Name)
	}
	if err := s.State.RemoveTenant(name); err != nil {
		return nil, err
	}
	slog.Info("removed tenant", "tenant", name)
	return nil, nil
}

// hasTenant fails if there is no tenant name.
func (s *Server) hasTenant(name string) error {
	all, err := s.State.Tenants()
	if err != nil {
		return err
	}
	if !slices.Contains(all, name) {
		return fmt.Errorf("no tenant %q", name)
	}
	return nil
}

// scopeTenant checks the scope a request names, a box that exists or a
// tenant there is, and returns its tenant. A box's tenant comes from its
// name; a tenant given with it must be the same.
func (s *Server) scopeTenant(tenant, box string) (string, error) {
	switch {
	case box != "":
		if _, err := s.box(box); err != nil {
			return "", err
		}
		t := conf.TenantOf(box)
		if tenant != "" && tenant != t {
			return "", fmt.Errorf("box %s is in tenant %q", box, t)
		}
		return t, nil
	case tenant == "":
		return "", errors.New("name a box, or the tenant for every box")
	}
	return tenant, s.hasTenant(tenant)
}

// object is the kind and name that r is about.
func object(r *http.Request) (kind, name string, err error) {
	kind, name = r.PathValue("kind"), r.PathValue("name")
	if !conf.ValidKind(kind) {
		return "", "", fmt.Errorf("unknown kind %q", kind)
	}
	return kind, name, nil
}

// objects lists the objects that match, each with its problem, if any.
func (s *Server) objects(match func(conf.Object) bool) ([]api.Object, error) {
	objs, err := s.State.Objects()
	if err != nil {
		return nil, err
	}
	_, probs := conf.Build(objs)
	out := []api.Object{}
	for _, o := range objs {
		if !match(o) {
			continue
		}
		v := api.Object{Kind: o.Kind, Name: o.Name, Settings: []api.Setting{}}
		for _, st := range o.Settings {
			v.Settings = append(v.Settings, api.Setting(st))
		}
		for _, p := range probs {
			if p.Kind == o.Kind && p.Name == o.Name {
				v.Error = p.Err.Error()
			}
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) listObjects(r *http.Request) (any, error) {
	kind, _, err := object(r)
	if err != nil {
		return nil, err
	}
	tenant := r.URL.Query().Get("tenant") // "": every tenant's
	return s.objects(func(o conf.Object) bool {
		return o.Kind == kind && (tenant == "" || conf.TenantOf(o.Name) == tenant)
	})
}

func (s *Server) showObject(r *http.Request) (any, error) {
	kind, name, err := object(r)
	if err != nil {
		return nil, err
	}
	objs, err := s.objects(func(o conf.Object) bool { return o.Kind == kind && o.Name == name })
	if err != nil {
		return nil, err
	}
	if len(objs) == 0 {
		return nil, fmt.Errorf("no %s", conf.Label(kind, name))
	}
	return objs[0], nil
}

// changed applies fn to the objects and answers r's request to do so.
func (s *Server) changed(r *http.Request, fn func(state.Objects) error) (any, error) {
	ch, err := s.change(fn)
	if ch != nil {
		slog.Info("changed object", "method", r.Method, "kind", r.PathValue("kind"), "name", r.PathValue("name"))
	}
	if err != nil {
		return nil, err
	}
	return api.Changed{Restart: s.outdated(ch)}, nil
}

func (s *Server) addObject(r *http.Request) (any, error) {
	kind, name, err := object(r)
	if err != nil {
		return nil, err
	}
	settings, err := decodeJSON[[]api.Setting](r.Body)
	if err != nil {
		return nil, err
	}
	o := conf.Object{Kind: kind, Name: name}
	for _, st := range settings {
		o.Settings = append(o.Settings, conf.Setting(st))
	}
	return s.changed(r, func(objs state.Objects) error { return objs.Add(o) })
}

func (s *Server) patchObject(r *http.Request) (any, error) {
	kind, name, err := object(r)
	if err != nil {
		return nil, err
	}
	patch, err := decodeJSON[api.Patch](r.Body)
	if err != nil {
		return nil, err
	}
	return s.changed(r, func(objs state.Objects) error {
		o, err := objs.Get(kind, name)
		if err != nil {
			return err
		}
		for _, key := range slices.Sorted(maps.Keys(patch)) {
			o.Set(key, patch[key]...)
		}
		objs.Put(o)
		return nil
	})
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
	if _, err := s.showObject(r); err != nil {
		return nil, err
	}
	// The box goes last, so that a removal that failed can be repeated.
	if purge {
		if err := s.purge(name); err != nil {
			return nil, err
		}
	}
	if kind == conf.KindBox {
		if err := s.unexposeAll(name); err != nil {
			return nil, err
		}
	}
	return s.changed(r, func(objs state.Objects) error { return objs.Remove(kind, name) })
}

// unexposeAll removes the exposed ports of box name, if it has any.
func (s *Server) unexposeAll(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	exposed, err := s.State.Exposed()
	if err != nil {
		return err
	}
	if _, ok := exposed[name]; !ok {
		return nil
	}
	return s.removePorts(name, nil, nil)
}

// purge stops box name and destroys its disks, credentials and tokens.
func (s *Server) purge(name string) error {
	if err := systemctl("stop", units.Name(conf.KindBox, name)); err != nil {
		return err
	}
	if err := s.Run.DestroyDisks(name); err != nil {
		return err
	}
	tenant := conf.TenantOf(name)
	creds, err := s.Credentials.List(tenant)
	if err != nil {
		return err
	}
	for _, c := range creds {
		if c.Box != name {
			continue
		}
		if err := s.Credentials.Remove(credential.Scope{Tenant: tenant, Box: name}, c.Name); err != nil {
			return err
		}
	}
	if err := s.Tokens.DropBox(name); err != nil {
		return err
	}
	slog.Info("purged box", "box", name)
	return nil
}

func (s *Server) attach(r *http.Request) (any, error) {
	kind, name, err := object(r)
	if err != nil {
		return nil, err
	}
	req, err := decodeJSON[api.Attach](r.Body)
	if err != nil {
		return nil, err
	}
	return s.changed(r, func(objs state.Objects) error {
		o, err := objs.Get(kind, name)
		if err != nil {
			return err
		}
		names := req.Names
		if len(names) == 0 {
			service := conf.FullName(req.Service, conf.TenantOf(name))
			sv, err := objs.Get(conf.KindService, service)
			if err != nil && req.Service != conf.DirectService {
				return err
			}
			sv.Name = cmp.Or(sv.Name, service)
			names = []string{sv.RouteName()}
		}
		if err := o.Attach(req.Service, names, req.Replace); err != nil {
			return err
		}
		objs.Put(o)
		return nil
	})
}

func (s *Server) detach(r *http.Request) (any, error) {
	kind, name, err := object(r)
	if err != nil {
		return nil, err
	}
	q := r.URL.Query()
	return s.changed(r, func(objs state.Objects) error {
		o, err := objs.Get(kind, name)
		if err != nil {
			return err
		}
		if err := o.Detach(q.Get("service"), q["name"]); err != nil {
			return err
		}
		objs.Put(o)
		return nil
	})
}

// unitConfig answers `cradle run`, which starts unit kind/name, with every
// object that can be used, or with why this one can't.
func (s *Server) unitConfig(r *http.Request) (any, error) {
	kind, name := r.PathValue("kind"), r.PathValue("name")
	if kind == conf.KindNetns || kind == conf.KindAttach {
		kind = conf.KindService
	}
	c, probs, err := s.State.Load()
	if err != nil {
		return nil, err
	}
	for _, p := range probs {
		if p.Kind == kind && p.Name == name {
			return nil, p
		}
	}
	return c, nil
}

// box returns the box name.
func (s *Server) box(name string) (*conf.Box, error) {
	_, b, err := s.loadBox(name)
	return b, err
}

// loadBox is box, with the Config that has it, and so also its network.
func (s *Server) loadBox(name string) (*conf.Config, *conf.Box, error) {
	c, probs, err := s.State.Load()
	if err != nil {
		return nil, nil, err
	}
	for _, p := range probs {
		if p.Kind == conf.KindBox && p.Name == name {
			return nil, nil, p
		}
	}
	if b := c.Boxes[name]; b != nil {
		return c, b, nil
	}
	return nil, nil, fmt.Errorf("no box %q", name)
}
