package core

import (
	"errors"
	"fmt"
	"slices"

	"github.com/makethisright/cradle/internal/conf"
)

// State is all that the core has saved.
type State struct {
	Version  int64 // counts the changes since the daemon started
	Tenants  []string
	Objects  []conf.Object  // by kind and name
	Config   *conf.Config   // the objects that can be used, with their leases
	Problems []conf.Problem // why the others can't be
	Rules    []Rule         // of the objects' routes, and then from endpoints by box and name
}

// Exposed are the rules from endpoints, to box, or to every box if it is empty.
func (s *State) Exposed(box string) []Rule { return Exposed(s.Rules, box) }

// Exposed are those of rules that are from an endpoint, to box, or to every box
// if it is empty.
func Exposed(rules []Rule, box string) []Rule {
	var out []Rule
	for _, r := range rules {
		if r.From.Kind == KindEndpoint && (box == "" || r.To.Name == box) {
			out = append(out, r)
		}
	}
	return out
}

// Object returns object kind/name as it was declared.
func (s *State) Object(kind, name string) (conf.Object, error) {
	i := slices.IndexFunc(s.Objects, func(o conf.Object) bool { return o.Kind == kind && o.Name == name })
	if i < 0 {
		return conf.Object{}, fmt.Errorf("no %s", conf.Label(kind, name))
	}
	return s.Objects[i], nil
}

// Problem is why object kind/name can't be used, or nil.
func (s *State) Problem(kind, name string) error {
	for _, p := range s.Problems {
		if p.Kind == kind && p.Name == name {
			return p
		}
	}
	return nil
}

// Box returns box name, or why it can't be used.
func (s *State) Box(name string) (*conf.Box, error) {
	if err := s.Problem(conf.KindBox, name); err != nil {
		return nil, err
	}
	if b := s.Config.Boxes[name]; b != nil {
		return b, nil
	}
	return nil, fmt.Errorf("no box %q", name)
}

// HasTenant fails if there is no tenant name.
func (s *State) HasTenant(name string) error {
	if !slices.Contains(s.Tenants, name) {
		return fmt.Errorf("no tenant %q", name)
	}
	return nil
}

// Scope checks what a request is for, a box or a whole tenant, and returns the
// tenant. A tenant given with a box must be the box's.
func (s *State) Scope(tenant, box string) (string, error) {
	switch {
	case box != "":
		if _, err := s.Box(box); err != nil {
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
	return tenant, s.HasTenant(tenant)
}
