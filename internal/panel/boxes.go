package panel

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

// boxSettings are the keys that the panel can set, besides Env. They only affect
// the inside of a box, except for an Image that is a file on the host.
var boxSettings = []string{
	"Image", "Network", "CPU", "Memory", "MemoryMin", "DiskSize", "DataSize", "Volume",
	"Exec", "User", "WorkingDirectory", "Root", "Autostart",
}

// BoxChange is the request body for changing a box.
type BoxChange struct {
	Settings map[string][]string `json:"settings"` // new values by key; none removes it
	Env      *[]Variable         `json:"env"`      // all that the box will have; nil: no change
}

// Variable is one of a box's Env=.
type Variable struct {
	Name  string  `json:"name"`
	Value *string `json:"value"` // nil: the one that it has
}

// NewBox is the request body for creating a box.
type NewBox struct {
	BoxChange
	Tenant string `json:"tenant"`
	Name   string `json:"name"` // short name within the tenant
	Start  bool   `json:"start"`
}

func (p *Plugin) addBox(r *http.Request, by map[string]string) error {
	req, err := httpapi.Decode[NewBox](r.Body)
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
	o := conf.Object{Kind: conf.KindBox, Name: conf.FullName(req.Name, req.Tenant)}
	if err := setBox(&o, req.BoxChange); err != nil {
		return err
	}
	_, _, err = core.Update(p.objects, func(st *core.State) (core.Change, error) {
		return addNew(st, o)
	})
	if err == nil && req.Start {
		if err = p.boxes.Start(o.Name, false); err != nil {
			err = fmt.Errorf("%w: the box didn't start: %w", core.ErrNotApplied, err)
		}
	}
	done(err, "box added", "by", who, "box", o.Name, "start", req.Start)
	return err
}

// addNew is the change that adds o. It fails if there is one of that name.
func addNew(st *core.State, o conf.Object) (core.Change, error) {
	if _, err := st.Object(o.Kind, o.Name); err == nil {
		return core.Change{}, fmt.Errorf("%s already exists", conf.Label(o.Kind, o.Name))
	}
	return core.Change{Put: []conf.Object{o}}, nil
}

func (p *Plugin) changeBox(r *http.Request, by map[string]string) error {
	name := r.PathValue("name")
	who := by[conf.TenantOf(name)]
	if who == "" {
		return errNotFound
	}
	req, err := httpapi.Decode[BoxChange](r.Body)
	if err != nil {
		return err
	}
	_, _, err = core.Update(p.objects, func(st *core.State) (core.Change, error) {
		o, err := st.Object(conf.KindBox, name)
		if err != nil {
			return core.Change{}, err
		}
		if err := setBox(&o, req); err != nil {
			return core.Change{}, err
		}
		return core.Change{Put: []conf.Object{o}}, nil
	})
	done(err, "box changed", "by", who, "box", name, "settings", slices.Sorted(maps.Keys(req.Settings)), "env", req.Env != nil)
	return err
}

// setBox applies the settings from req to o.
func setBox(o *conf.Object, req BoxChange) error {
	for _, key := range slices.Sorted(maps.Keys(req.Settings)) {
		values := req.Settings[key]
		if !slices.Contains(boxSettings, key) {
			return fmt.Errorf("the panel can't set %s=", key)
		}
		if key == "Image" && slices.ContainsFunc(values, filepath.IsAbs) && !slices.Equal(values, o.Get(key)) {
			return errors.New("want an Image= from a registry; only cradle can use a file on the host")
		}
		o.Set(key, values...)
	}
	if req.Env == nil {
		return nil
	}
	old := map[string]string{}
	for _, kv := range o.Get("Env") {
		name, _, _ := strings.Cut(kv, "=")
		old[name] = kv
	}
	var env []string
	seen := map[string]bool{}
	for _, v := range *req.Env {
		if v.Name == "" || strings.ContainsAny(v.Name, "= \t") {
			return fmt.Errorf("invalid name %q of a variable", v.Name)
		}
		if seen[v.Name] {
			return fmt.Errorf("variable %s is given twice", v.Name)
		}
		seen[v.Name] = true
		kv, ok := old[v.Name]
		if v.Value != nil {
			kv, ok = v.Name+"="+*v.Value, true
		}
		if !ok {
			return fmt.Errorf("variable %s needs a value", v.Name)
		}
		env = append(env, kv)
	}
	o.Set("Env", env...)
	return nil
}

func (p *Plugin) removeBox(r *http.Request, by map[string]string) error {
	name := r.PathValue("name")
	who := by[conf.TenantOf(name)]
	if who == "" {
		return errNotFound
	}
	req, err := httpapi.Decode[struct{ Purge bool }](r.Body)
	if err != nil {
		return err
	}
	// The proxy doesn't wait until a box has stopped.
	if p.boxes.State(name).Phase != api.Stopped {
		return fmt.Errorf("stop box %s first", name)
	}
	_, err = p.objects.Apply(core.Change{Remove: []conf.Key{{Kind: conf.KindBox, Name: name}}, Purge: req.Purge})
	done(err, "box removed", "by", who, "box", name, "purge", req.Purge)
	return err
}
