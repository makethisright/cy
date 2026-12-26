package credential

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

// dir is where a box finds its credentials.
const dir = "/run/cyac/credentials"

// Plugin gives boxes the credentials that their images ask for.
type Plugin struct {
	store   Store
	objects core.Objects
	boxes   core.Boxes
}

func New(store Store, objects core.Objects, boxes core.Boxes) *Plugin {
	p := &Plugin{store, objects, boxes}
	objects.Observe(core.Observer{Check: p.check, Remove: p.remove})
	boxes.AddFiles(p.files)
	return p
}

func (p *Plugin) Routes(api, _ *http.ServeMux) {
	api.HandleFunc("GET /v1/credentials", httpapi.JSON(p.list))
	api.HandleFunc("PUT /v1/credentials/{name}", p.set)
	api.HandleFunc("DELETE /v1/credentials/{name}", httpapi.JSON(p.delete))
	api.HandleFunc("GET /v1/boxes/{name}/credentials", httpapi.JSON(p.slots))
}

func (p *Plugin) Run(context.Context) error { return nil }

// check refuses to remove a tenant with credentials, which would otherwise be
// those of a later tenant of that name.
func (p *Plugin) check(e *core.Event) error {
	for _, tenant := range e.RemoveTenants {
		creds, err := p.store.List(tenant)
		if err != nil {
			return err
		}
		if len(creds) > 0 {
			return fmt.Errorf("tenant %s still has credential %s", tenant, creds[0].Name)
		}
	}
	return nil
}

// remove deletes the credentials of boxes that are purged.
func (p *Plugin) remove(e *core.Event) error {
	if !e.Purge {
		return nil
	}
	for _, k := range e.Remove {
		if k.Kind != conf.KindBox {
			continue
		}
		creds, err := p.own(k.Name)
		if err != nil {
			return err
		}
		for _, c := range creds {
			if err := p.store.Remove(c.Scope, c.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// own are the credentials of box itself, without its tenant's.
func (p *Plugin) own(box string) ([]Info, error) {
	all, err := p.store.List(conf.TenantOf(box))
	return slices.DeleteFunc(all, func(i Info) bool { return i.Box != box }), err
}

// The plugin is an export.Part: an export can have the box's own credentials.

func (p *Plugin) ExportName() string { return "credentials" }

func (p *Plugin) ExportFiles(box string) (map[string][]byte, error) {
	creds, err := p.own(box)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for _, c := range creds {
		if out[c.Name], err = p.store.Get(c.Scope, c.Name); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (p *Plugin) ImportFiles(box string, files map[string][]byte) error {
	return p.change("", box, func(sc Scope) (failed error) {
		for _, name := range slices.Sorted(maps.Keys(files)) {
			if err := p.store.Set(sc, name, files[name]); err != nil {
				failed = errors.Join(failed, fmt.Errorf("%s: %w", name, err))
			}
		}
		return failed
	})
}

func (p *Plugin) files(box string) ([]core.File, error) {
	img := p.boxes.Image(box)
	if img == nil {
		return nil, nil
	}
	var out []core.File
	for _, c := range img.Credentials {
		data, ok, err := p.store.For(conf.TenantOf(box), box, c)
		if err != nil {
			slog.Error("credential", "box", box, "name", c, "error", err)
		}
		if ok {
			out = append(out, core.File{Path: dir + "/" + c, Mode: 0o600, DirMode: 0o700, Data: data})
		}
	}
	return out, nil
}

func (p *Plugin) list(r *http.Request) (any, error) {
	tenant := cmp.Or(r.URL.Query().Get("tenant"), conf.DefaultTenant)
	st, err := p.objects.Load()
	if err != nil {
		return nil, err
	}
	if err := st.HasTenant(tenant); err != nil {
		return nil, err
	}
	infos, err := p.store.List(tenant)
	out := []api.Credential{}
	for _, i := range infos {
		out = append(out, api.Credential{Tenant: i.Tenant, Box: i.Box, Name: i.Name, Size: i.Size, Modified: i.Modified})
	}
	return out, err
}

// slots lists the credentials box {name}'s image asks for, as its disk was
// last seeded, and whose each one gets.
func (p *Plugin) slots(r *http.Request) (any, error) {
	name := r.PathValue("name")
	st, err := p.objects.Load()
	if err != nil {
		return nil, err
	}
	if _, err := st.Box(name); err != nil {
		return nil, err
	}
	img := p.boxes.Image(name)
	if img == nil {
		return nil, fmt.Errorf("box %s isn't seeded yet: its image's credentials are read on its first start", name)
	}
	out := []api.CredentialSlot{}
	for _, c := range img.Credentials {
		sc, ok, err := p.store.Which(conf.TenantOf(name), name, c)
		if err != nil {
			return nil, err
		}
		slot := api.CredentialSlot{Name: c, About: img.CredentialAbout[c]}
		switch {
		case ok && sc.Box != "":
			slot.From = "box"
		case ok:
			slot.From = "tenant"
		}
		out = append(out, slot)
	}
	return out, nil
}

func (p *Plugin) set(w http.ResponseWriter, r *http.Request) {
	req, err := httpapi.Decode[api.SetCredential](http.MaxBytesReader(w, r.Body, 2*MaxSize))
	if err == nil {
		err = p.change(req.Tenant, req.Box, func(sc Scope) error {
			return p.store.Set(sc, r.PathValue("name"), req.Data)
		})
	}
	if err == nil {
		slog.Info("set credential", "name", r.PathValue("name"), "tenant", req.Tenant, "box", req.Box, "size", len(req.Data))
	}
	httpapi.Reply(w, nil, err)
}

func (p *Plugin) delete(r *http.Request) (any, error) {
	name, q := r.PathValue("name"), r.URL.Query()
	if err := p.change(q.Get("tenant"), q.Get("box"), func(sc Scope) error { return p.store.Remove(sc, name) }); err != nil {
		return nil, err
	}
	slog.Info("removed credential", "name", name, "tenant", q.Get("tenant"), "box", q.Get("box"))
	return nil, nil
}

// change calls fn with the scope that a request is for, while its box or
// tenant can't be removed.
func (p *Plugin) change(tenant, box string, fn func(Scope) error) error {
	if err := p.objects.View(func(st *core.State) error {
		t, err := st.Scope(tenant, box)
		if err != nil {
			return err
		}
		return fn(Scope{Tenant: t, Box: box})
	}); err != nil {
		return err
	}
	go p.boxes.SyncFiles()
	return nil
}
