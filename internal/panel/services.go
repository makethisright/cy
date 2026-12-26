package panel

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

// Secrets manages tenant secrets. Names are full names, such as nanogpt.acme.
type Secrets interface {
	List(tenant string) ([]api.Secret, error) // without values
	Add(name string, value []byte) error      // fails if the secret already exists
	// Replace updates an existing secret and triggers async restarts of running
	// services that use it.
	Replace(name string, value []byte) error
	Remove(name string) error // fails if any service uses it
}

// Prefab is the request body for creating or editing a Type= service.
type Prefab struct {
	// Settings holds type settings by key. File settings must use secret:<name>
	// so users can't access host files.
	Settings map[string]string `json:"settings"`
	Secrets  map[string]string `json:"secrets"` // new secrets, keyed by short name
}

// NewPrefab is the request body for creating a new Type= service.
type NewPrefab struct {
	Prefab
	Tenant   string   `json:"tenant"`
	Name     string   `json:"name"` // short name within the tenant
	Type     string   `json:"type"`
	Via      string   `json:"via"` // service used to reach upstream hosts
	Networks []string `json:"networks"`
}

func (p *Plugin) addService(r *http.Request, by map[string]string) error {
	req, err := httpapi.Decode[NewPrefab](r.Body)
	if err != nil {
		return err
	}
	who := by[req.Tenant]
	if who == "" {
		return errNotFound
	}
	for _, name := range append([]string{req.Name, req.Via}, req.Networks...) {
		if !conf.ValidName(name) {
			return fmt.Errorf("invalid name %q", name)
		}
	}
	o := conf.Object{Kind: conf.KindService, Name: conf.FullName(req.Name, req.Tenant)}
	o.Set("Type", req.Type)
	if err := p.setPrefab(&o, req.Prefab); err != nil {
		return err
	}
	err = p.save(req.Tenant, req.Secrets, func(st *core.State) (core.Change, error) {
		if _, err := st.Object(o.Kind, o.Name); err == nil {
			return core.Change{}, fmt.Errorf("%s already exists", conf.Label(o.Kind, o.Name))
		}
		via := conf.FullName(req.Via, req.Tenant)
		exit, err := st.Object(conf.KindService, via)
		if err != nil && req.Via != conf.DirectService {
			return core.Change{}, err
		}
		exit.Name = via
		c := core.Change{Put: []conf.Object{o}, AddRules: []core.Rule{route(o.Kind, o.Name, exit)}}
		for _, n := range req.Networks {
			c.AddRules = append(c.AddRules, route(conf.KindNetwork, conf.FullName(n, req.Tenant), o))
		}
		return c, nil
	})
	done(err, "service added", "by", who, "service", o.Name, "type", req.Type, "via", req.Via, "networks", req.Networks, "secrets", slices.Sorted(maps.Keys(req.Secrets)))
	return err
}

// route builds the rule that cradle attach creates from kind/name to service.
func route(kind, name string, service conf.Object) core.Rule {
	return core.Rule{From: core.Ref{Kind: kind, Name: name}, Name: service.RouteName(), To: core.Ref{Kind: conf.KindService, Name: service.Name}}
}

func (p *Plugin) changeService(r *http.Request, by map[string]string) error {
	name := r.PathValue("name")
	who := by[conf.TenantOf(name)]
	if who == "" {
		return errNotFound
	}
	req, err := httpapi.Decode[Prefab](r.Body)
	if err != nil {
		return err
	}
	err = p.save(conf.TenantOf(name), req.Secrets, func(st *core.State) (core.Change, error) {
		o, err := p.prefab(st, name)
		if err != nil {
			return core.Change{}, err
		}
		if err := p.setPrefab(&o, req); err != nil {
			return core.Change{}, err
		}
		return core.Change{Put: []conf.Object{o}}, nil
	})
	done(err, "service changed", "by", who, "service", name, "secrets", slices.Sorted(maps.Keys(req.Secrets)))
	return err
}

func (p *Plugin) removeService(r *http.Request, by map[string]string) error {
	name := r.PathValue("name")
	who := by[conf.TenantOf(name)]
	if who == "" {
		return errNotFound
	}
	_, _, err := core.Update(p.objects, func(st *core.State) (core.Change, error) {
		o, err := p.prefab(st, name)
		return core.Change{Remove: []conf.Key{o.Key()}}, err
	})
	done(err, "service removed", "by", who, "service", name)
	return err
}

// prefab returns service name if the panel is allowed to edit or remove it.
func (p *Plugin) prefab(st *core.State, name string) (conf.Object, error) {
	o, err := st.Object(conf.KindService, name)
	if err == nil && !p.isPrefab(o) {
		err = fmt.Errorf("only cradle can change %s: it isn't a prefab using only secrets", conf.Label(o.Kind, name))
	}
	return o, err
}

// isPrefab reports whether o is a prefab service with no host paths, units, or
// exits.
func (p *Plugin) isPrefab(o conf.Object) bool {
	t := p.typeOf(o)
	return t != nil && len(o.Get("Unit"))+len(o.Get("Exit")) == 0 && !slices.ContainsFunc(t.Settings, func(s conf.TypeSetting) bool {
		return s.File && slices.ContainsFunc(o.Get(s.Key), isPath)
	})
}

func (p *Plugin) typeOf(o conf.Object) *conf.ServiceType {
	names := o.Get("Type")
	i := slices.IndexFunc(p.types, func(t conf.ServiceType) bool { return len(names) == 1 && t.Name == names[0] })
	if i < 0 {
		return nil
	}
	return &p.types[i]
}

func isPath(file string) bool { return !strings.HasPrefix(file, conf.SecretPrefix) }

// setPrefab applies the type settings from req to o.
func (p *Plugin) setPrefab(o *conf.Object, req Prefab) error {
	t := p.typeOf(*o)
	if t == nil {
		return fmt.Errorf("no type %q", strings.Join(o.Get("Type"), " "))
	}
	settings := maps.Clone(req.Settings)
	for _, s := range t.Settings {
		v := settings[s.Key]
		delete(settings, s.Key)
		switch {
		case v == "":
			o.Set(s.Key)
		case s.File && isPath(v):
			return fmt.Errorf("%s: want %s<name>", s.Key, conf.SecretPrefix)
		default:
			o.Set(s.Key, v)
		}
	}
	for key := range settings {
		return fmt.Errorf("a service with Type=%s has no %s=", t.Name, key)
	}
	return nil
}

// save adds secrets to tenant and applies the change from fn. If the change is
// rejected, the newly added secrets are removed.
func (p *Plugin) save(tenant string, secrets map[string]string, fn func(*core.State) (core.Change, error)) error {
	var added []string
	err := func() error {
		for _, own := range slices.Sorted(maps.Keys(secrets)) {
			if !conf.ValidName(own) {
				return fmt.Errorf("invalid name %q", own)
			}
			name := conf.FullName(own, tenant)
			if err := p.secrets.Add(name, []byte(secrets[own])); err != nil {
				return err
			}
			added = append(added, name)
		}
		_, _, err := core.Update(p.objects, fn)
		return err
	}()
	if err == nil || errors.Is(err, core.ErrNotApplied) {
		return err
	}
	for _, name := range added {
		if err := p.secrets.Remove(name); err != nil {
			slog.Error("admin panel: a secret stays without its service", "name", name, "error", err)
		}
	}
	return err
}

// NewSecret is the request body for adding a new secret.
type NewSecret struct {
	Tenant string `json:"tenant"`
	Name   string `json:"name"` // in the tenant
	Value  string `json:"value"`
}

func (p *Plugin) addSecret(r *http.Request, by map[string]string) error {
	req, err := httpapi.Decode[NewSecret](r.Body)
	if err != nil {
		return err
	}
	who := by[req.Tenant]
	if who == "" {
		return errNotFound
	}
	if !conf.ValidName(req.Name) {
		return fmt.Errorf("invalid name %q", req.Name)
	}
	name := conf.FullName(req.Name, req.Tenant)
	err = p.secrets.Add(name, []byte(req.Value))
	done(err, "secret added", "by", who, "secret", name)
	return err
}

func (p *Plugin) replaceSecret(r *http.Request, by map[string]string) error {
	name := r.PathValue("name")
	who := by[conf.TenantOf(name)]
	if who == "" {
		return errNotFound
	}
	req, err := httpapi.Decode[struct{ Value string }](r.Body)
	if err != nil {
		return err
	}
	err = p.secrets.Replace(name, []byte(req.Value))
	done(err, "secret replaced", "by", who, "secret", name)
	return err
}

func (p *Plugin) removeSecret(r *http.Request, by map[string]string) error {
	name := r.PathValue("name")
	who := by[conf.TenantOf(name)]
	if who == "" {
		return errNotFound
	}
	err := p.secrets.Remove(name)
	done(err, "secret removed", "by", who, "secret", name)
	return err
}
