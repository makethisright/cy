// Package plugin is the proxy's part in the daemon. It serves the ports that
// `cradle expose` makes rules for at the daemon's endpoints, and keeps the
// grants and tokens that open them. Each endpoint has a link.Source for its
// proxy.
package plugin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"golang.org/x/net/idna"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
	"github.com/makethisright/cradle/internal/proxy/grants"
	"github.com/makethisright/cradle/internal/proxy/link"
)

// Endpoint is a site as the daemon knows it. Rules and grants have its name.
type Endpoint struct {
	Name string
	link.Site
}

// ParseEndpoint reads <name>=https://<domain>[:<port>].
func ParseEndpoint(s string) (Endpoint, error) {
	name, u, ok := strings.Cut(s, "=")
	if !ok || !conf.ValidName(name) {
		return Endpoint{}, fmt.Errorf("bad endpoint %q, want <name>=https://<domain>[:<port>]", s)
	}
	site, err := link.ParseSite(u)
	return Endpoint{name, site}, err
}

type Options struct {
	Endpoints []Endpoint // the first is the default
	// Pages is the endpoint that has the plugins' pages on its root domain, or
	// empty for none.
	Pages string
	// Homes maps page-grant actions to their post-login redirect path.
	Homes map[string]string
}

// Plugin is a core.Plugin. Rules and grants for endpoints that it doesn't have
// are kept, but not served.
type Plugin struct {
	endpoints []Endpoint
	pages     *Endpoint // nil: there are none
	homes     map[string]string

	objects  core.Objects
	firewall core.Firewall
	boxes    core.Boxes
	grants   *grants.Store
}

func New(o Options, objects core.Objects, firewall core.Firewall, boxes core.Boxes, grants *grants.Store) (*Plugin, error) {
	p := &Plugin{endpoints: o.Endpoints, homes: o.Homes, objects: objects, firewall: firewall, boxes: boxes, grants: grants}
	var sites []link.Site
	for i, e := range p.endpoints {
		if p.endpoint(e.Name) != &p.endpoints[i] {
			return nil, fmt.Errorf("two endpoints are called %s", e.Name)
		}
		sites = append(sites, e.Site)
	}
	if err := link.Separate(sites); err != nil {
		return nil, err
	}
	if o.Pages != "" {
		if p.pages = p.endpoint(o.Pages); p.pages == nil {
			return nil, p.unknown(o.Pages)
		}
	}
	objects.Observe(core.Observer{Check: p.check, Remove: p.remove, Changed: p.changed})
	boxes.AddFiles(p.files)
	boxes.Describe(p.describe)
	return p, nil
}

func (p *Plugin) Routes(api, _ *http.ServeMux) {
	api.HandleFunc("PUT /v1/boxes/{name}/route", httpapi.JSON(p.expose))
	api.HandleFunc("DELETE /v1/boxes/{name}/route", httpapi.JSON(p.unexpose))
	api.HandleFunc("GET /v1/tokens", httpapi.JSON(p.listTokens))
	api.HandleFunc("POST /v1/tokens", httpapi.JSON(p.createToken))
	api.HandleFunc("POST /v1/tokens/{id}/expire", httpapi.JSON(p.expireToken))
	api.HandleFunc("DELETE /v1/tokens/{id}", httpapi.JSON(p.deleteToken))
	api.HandleFunc("GET /v1/grants", httpapi.JSON(p.listGrants))
	api.HandleFunc("POST /v1/grants", httpapi.JSON(p.createGrant))
	api.HandleFunc("DELETE /v1/grants/{id}", httpapi.JSON(p.deleteGrant))
}

func (p *Plugin) Run(context.Context) error { return nil }

// RegisterPage registers a page-grant action and its post-login home path on
// the --pages endpoint. It must be called before the daemon serves requests.
func (p *Plugin) RegisterPage(action, home string) {
	if p.homes == nil {
		p.homes = map[string]string{}
	}
	p.homes[action] = home
}

func (p *Plugin) endpoint(name string) *Endpoint {
	i := slices.IndexFunc(p.endpoints, func(e Endpoint) bool { return e.Name == name })
	if i < 0 {
		return nil
	}
	return &p.endpoints[i]
}

func (p *Plugin) unknown(name string) error {
	var have []string
	for _, e := range p.endpoints {
		have = append(have, e.Name)
	}
	return fmt.Errorf("the daemon has no endpoint %q, only %q", name, have)
}

// endpointsOr checks that names are of endpoints, and returns the default one
// if there are none.
func (p *Plugin) endpointsOr(names []string) ([]string, error) {
	for _, n := range names {
		if p.endpoint(n) == nil {
			return nil, p.unknown(n)
		}
	}
	if len(names) > 0 {
		return names, nil
	}
	if len(p.endpoints) == 0 {
		return nil, errors.New("the daemon has no endpoints (cradle daemon --endpoint)")
	}
	return []string{p.endpoints[0].Name}, nil
}

// each calls fn for those of rules that p has the endpoint of, in the order of
// the endpoints, with the host that each is served at.
func (p *Plugin) each(rules []core.Rule, fn func(e Endpoint, r core.Rule, host string)) {
	for _, e := range p.endpoints {
		for _, r := range rules {
			if e.has(r) {
				fn(e, r, e.Host(r.To.Name, r.Name))
			}
		}
	}
}

func (e Endpoint) has(r core.Rule) bool {
	return r.From == core.Ref{Kind: core.KindEndpoint, Name: e.Name}
}

// check refuses to remove a tenant with grants, which would otherwise be for a
// later tenant of that name. It also refuses hosts that can't have a
// certificate.
func (p *Plugin) check(ev *core.Event) (err error) {
	if len(ev.RemoveTenants) > 0 {
		toks, gs, err := p.grants.List()
		if err != nil {
			return err
		}
		for _, g := range gs {
			if slices.Contains(ev.RemoveTenants, g.Tenant) {
				return fmt.Errorf("tenant %s still has grant %d, to %s", g.Tenant, g.ID, holder(g.To, toks))
			}
		}
	}
	p.each(ev.AddRules, func(_ Endpoint, _ core.Rule, host string) {
		// autocert only serves hosts that pass the same check (no "--" in
		// positions 3 and 4, no trailing hyphen).
		if _, bad := idna.Lookup.ToASCII(host); bad != nil && err == nil {
			err = fmt.Errorf("%s can't get a certificate: %w", host, bad)
		}
	})
	return err
}

// remove deletes the grants for the ports that ev removes from an endpoint, and
// for the boxes that it purges.
func (p *Plugin) remove(ev *core.Event) error {
	type port struct{ endpoint, box, name string }
	of := func(r core.Rule) port { return port{r.From.Name, r.To.Name, r.Name} }
	kept := map[port]bool{}
	for _, r := range ev.After.Exposed("") {
		kept[of(r)] = true
	}
	for _, r := range ev.Before.Exposed("") {
		gone := of(r)
		if kept[gone] {
			continue
		}
		n, err := p.grants.DeletePort(gone.endpoint, gone.box, gone.name)
		if err != nil {
			return err
		}
		if n > 0 {
			slog.Info("deleted grants of a port", "endpoint", gone.endpoint, "box", gone.box, "port", gone.name, "count", n)
		}
	}
	if !ev.Purge {
		return nil
	}
	for _, k := range ev.Remove {
		if k.Kind != conf.KindBox {
			continue
		}
		n, err := p.grants.DeleteBox(k.Name)
		if err != nil {
			return err
		}
		if n > 0 {
			slog.Info("deleted grants of a box", "box", k.Name, "count", n)
		}
	}
	return nil
}

// changed updates the boxes' box.json. It doesn't wait for the boxes.
func (p *Plugin) changed(*core.Event) error {
	go p.boxes.SyncFiles()
	return nil
}

// describe adds the exposed ports to the list of boxes.
func (p *Plugin) describe(boxes []api.Box) error {
	all, _, err := p.firewall.Rules("")
	if err != nil {
		return err
	}
	for i := range boxes {
		b := &boxes[i]
		rules := core.Exposed(all, b.Name)
		if len(rules) == 0 {
			continue
		}
		v := &api.Route{Hosts: map[string]int{}, URLs: map[string]string{}, Endpoints: map[string]string{}, Ports: map[string]int{}, PortNames: map[string]string{}}
		for _, r := range rules {
			v.Ports[r.Name] = r.To.Port
		}
		p.each(rules, func(e Endpoint, r core.Rule, h string) {
			v.Hosts[h], v.URLs[h], v.Endpoints[h], v.PortNames[h] = r.To.Port, e.URL(h, ""), e.Name, r.Name
			if r.Public {
				v.Public = append(v.Public, h)
			}
		})
		b.Route = v
	}
	return nil
}
