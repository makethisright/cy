package core

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
)

// Firewall has the rules that say who reaches what. It doesn't record who asked
// for a rule, or why.
type Firewall interface {
	// Rules returns tenant's rules, or every tenant's if it is empty, and the
	// version of the State they are from.
	Rules(tenant string) (rules []Rule, version int64, err error)
	// Set adds and removes rules at once, as Objects.Apply does with a Change
	// based on version.
	Set(version int64, add, remove []Rule) error
}

// Rule lets From reach To by Name. A network or a service has one rule for a
// name, to a service of its tenant. An endpoint has one for each name of each
// box.
type Rule struct {
	From   Ref
	Name   string // a DNS name or conf.DefaultRoute; from an endpoint, the port's name
	To     Ref
	Public bool // from an endpoint: needs no authorization
}

// KindEndpoint is where people come from. The core knows an endpoint only by
// its name.
const KindEndpoint = "endpoint"

// Ref is an end of a Rule: an endpoint, a network, a service, or a port of a
// box.
type Ref struct {
	Kind string // KindEndpoint, or of an object
	Name string // of an object, the full name
	Port int    // of a box
}

func (r Ref) String() string {
	if r.Port != 0 {
		return fmt.Sprintf("%s:%s:%d", r.Kind, r.Name, r.Port)
	}
	return r.Kind + ":" + r.Name
}

// Expose is the rule that serves port of box as name at endpoint.
func Expose(endpoint, box, name string, port int, public bool) Rule {
	return Rule{Ref{Kind: KindEndpoint, Name: endpoint}, name, Ref{conf.KindBox, box, port}, public}
}

// ImagePorts are the ports of img's expose.<name> labels, by name. The error
// says which labels aren't ports; the others are still returned. img can be nil.
func ImagePorts(img *box.Record) (map[string]int, error) {
	if img == nil {
		return nil, nil
	}
	labels := img.LabelGroup("expose")
	ports := map[string]int{}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(labels)) {
		port, err := strconv.Atoi(labels[name])
		if err != nil || port < 1 || port > 65535 {
			errs = append(errs, fmt.Errorf("the image's label expose.%s=%q is not a port", name, labels[name]))
			continue
		}
		ports[name] = port
	}
	return ports, errors.Join(errs...)
}

// Tenant is the one that r belongs to.
func (r Rule) Tenant() string {
	if r.From.Kind == KindEndpoint {
		return conf.TenantOf(r.To.Name)
	}
	return conf.TenantOf(r.From.Name)
}

// Replaces reports whether r and old can't both exist.
func (r Rule) Replaces(old Rule) bool {
	return r.From == old.From && r.Name == old.Name && (r.From.Kind != KindEndpoint || r.To.Name == old.To.Name)
}

// RouteRules are the rules that object o has as its settings.
func RouteRules(o conf.Object) []Rule {
	var out []Rule
	for _, r := range o.Routes() {
		out = append(out, Rule{
			From: Ref{Kind: o.Kind, Name: o.Name}, Name: cmp.Or(r.Name, conf.DefaultRoute),
			To: Ref{Kind: conf.KindService, Name: r.Service},
		})
	}
	return out
}

// UpdateRules makes the change that fn returns for tenant's rules. If the state
// changes meanwhile, it asks fn again.
func UpdateRules(f Firewall, tenant string, fn func([]Rule) (add, remove []Rule, err error)) error {
	for {
		rules, version, err := f.Rules(tenant)
		if err != nil {
			return err
		}
		add, remove, err := fn(rules)
		if err != nil {
			return err
		}
		if err := f.Set(version, add, remove); !errors.Is(err, ErrChanged) {
			return err
		}
	}
}
