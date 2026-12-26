package secret

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

// Plugin manages the secrets, and checks that those that services use exist.
type Plugin struct {
	store    Store
	objects  core.Objects
	services core.Services
}

func New(store Store, objects core.Objects, services core.Services) *Plugin {
	p := &Plugin{store, objects, services}
	objects.Observe(core.Observer{Check: p.check})
	return p
}

func (p *Plugin) Routes(api, _ *http.ServeMux) {
	api.HandleFunc("GET /v1/secrets", httpapi.JSON(p.list))
	api.HandleFunc("PUT /v1/secrets/{name}", p.put)
	api.HandleFunc("DELETE /v1/secrets/{name}", httpapi.JSON(p.delete))
}

func (p *Plugin) Run(context.Context) error { return nil }

// check refuses a service with a secret that doesn't exist, and to remove a
// tenant with secrets, which would otherwise be those of a later tenant of that
// name.
func (p *Plugin) check(e *core.Event) error {
	for _, o := range e.Put {
		for _, name := range o.Secrets() {
			ok, err := p.store.Has(name)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("no secret %s: set it with cradle secret set", name)
			}
		}
	}
	for _, tenant := range e.RemoveTenants {
		secrets, err := p.store.List(tenant)
		if err != nil {
			return err
		}
		if len(secrets) > 0 {
			return fmt.Errorf("tenant %s still has secret %s", tenant, conf.NameOf(secrets[0].Name))
		}
	}
	return nil
}

// users are the services that use secret name.
func users(st *core.State, name string) []string {
	var out []string
	for _, o := range st.Objects {
		if slices.Contains(o.Secrets(), name) {
			out = append(out, o.Name)
		}
	}
	return out
}

// List has the secrets of tenant, or of every tenant if it is empty.
func (p *Plugin) List(tenant string) ([]api.Secret, error) {
	st, err := p.objects.Load()
	if err != nil {
		return nil, err
	}
	tenants := st.Tenants
	if tenant != "" {
		if err := st.HasTenant(tenant); err != nil {
			return nil, err
		}
		tenants = []string{tenant}
	}
	out := []api.Secret{}
	for _, t := range tenants {
		secrets, err := p.store.List(t)
		if err != nil {
			return nil, err
		}
		for _, s := range secrets {
			out = append(out, api.Secret{Name: s.Name, Modified: s.Modified, Services: users(st, s.Name)})
		}
	}
	return out, nil
}

// Set stores value as secret name, and restarts the running services that use
// it.
func (p *Plugin) Set(name string, value []byte) error {
	return p.set(name, value, true, func(bool) error { return nil })
}

// Add is Set for a new secret. It fails if there is one of that name.
func (p *Plugin) Add(name string, value []byte) error {
	return p.set(name, value, true, func(exists bool) error {
		if exists {
			return fmt.Errorf("secret %s already exists", name)
		}
		return nil
	})
}

// Replace is Set for a secret that exists. It returns when systemd has accepted
// the restarts.
func (p *Plugin) Replace(name string, value []byte) error {
	return p.set(name, value, false, func(exists bool) error {
		if !exists {
			return fmt.Errorf("no secret %s", name)
		}
		return nil
	})
}

func (p *Plugin) set(name string, value []byte, wait bool, check func(exists bool) error) error {
	_, tenant, ok := conf.SplitName(name)
	if !ok {
		return fmt.Errorf("invalid name %q", name)
	}
	return p.objects.View(func(st *core.State) error {
		if err := st.HasTenant(tenant); err != nil {
			return err
		}
		exists, err := p.store.Has(name)
		if err != nil {
			return err
		}
		if err := check(exists); err != nil {
			return err
		}
		if err := p.store.Set(name, value); err != nil {
			return err
		}
		var errs []error
		for _, s := range users(st, name) {
			if st.Problem(conf.KindService, s) == nil {
				errs = append(errs, p.services.RestartService(s, true, wait))
			}
		}
		if err := errors.Join(errs...); err != nil {
			return fmt.Errorf("%w: a service may still use the old value until cradle service restart: %w", core.ErrNotApplied, err)
		}
		return nil
	})
}

// Remove deletes secret name, if no service uses it.
func (p *Plugin) Remove(name string) error {
	return p.objects.View(func(st *core.State) error {
		if in := users(st, name); len(in) > 0 {
			return fmt.Errorf("secret %s is used by service %s", name, strings.Join(in, ", "))
		}
		return p.store.Remove(name)
	})
}

func (p *Plugin) list(r *http.Request) (any, error) { return p.List(r.URL.Query().Get("tenant")) }

func (p *Plugin) put(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	req, err := httpapi.Decode[api.SetSecret](http.MaxBytesReader(w, r.Body, 2*MaxSize))
	if err == nil {
		err = p.Set(name, req.Value)
	}
	if err == nil || errors.Is(err, core.ErrNotApplied) {
		slog.Info("set secret", "name", name)
	}
	httpapi.Reply(w, nil, err)
}

func (p *Plugin) delete(r *http.Request) (any, error) {
	name := r.PathValue("name")
	if err := p.Remove(name); err != nil {
		return nil, err
	}
	slog.Info("removed secret", "name", name)
	return nil, nil
}
