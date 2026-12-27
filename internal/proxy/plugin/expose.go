package plugin

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

func (p *Plugin) expose(r *http.Request) (any, error) {
	req, err := httpapi.Decode[api.Expose](r.Body)
	if err != nil {
		return nil, err
	}
	name := r.PathValue("name")
	if req.Public && len(req.Ports) == 0 {
		return nil, errors.New("--public needs the ports to make public, as <name>=<port>")
	}
	st, err := p.objects.Load()
	if err != nil {
		return nil, err
	}
	if _, err := st.Box(name); err != nil {
		return nil, err
	}
	var rules []core.Rule
	err = core.UpdateRules(p.firewall, conf.TenantOf(name), func(all []core.Rule) (add, remove []core.Rule, err error) {
		old := core.Exposed(all, name)
		rules, err = p.exposeRules(name, old, req)
		return rules, old, err
	})
	if err == nil || errors.Is(err, core.ErrNotApplied) {
		slog.Info("exposed ports", "box", name, "rules", rules)
	}
	if err != nil {
		return nil, err
	}
	return p.exposed(rules)
}

// exposeRules are the rules to box name once req's ports are added to old, or
// changed. The other ports stay as they were.
func (p *Plugin) exposeRules(name string, old []core.Rule, req api.Expose) ([]core.Rule, error) {
	ports := map[string]int{}
	if img := p.boxes.Image(name); img != nil {
		for k, v := range img.LabelGroup("expose") {
			if port, err := strconv.Atoi(v); err == nil && port >= 1 && port <= 65535 {
				ports[k] = port
			}
		}
	}
	for _, r := range old {
		ports[r.Name] = r.To.Port
	}
	maps.Copy(ports, req.Ports)
	if len(ports) == 0 {
		return nil, errors.New("no ports given, and the image exposes none")
	}
	wanted, err := p.endpointsOr(req.Endpoints)
	if err != nil {
		return nil, err
	}
	def := p.endpoints[0].Name
	var out []core.Rule
	for _, n := range slices.Sorted(maps.Keys(ports)) {
		_, given := req.Ports[n]
		public, endpoints := given && req.Public, []string{}
		for _, r := range old {
			if r.Name == n {
				public = public || r.Public && !given
				endpoints = append(endpoints, r.From.Name)
			}
		}
		switch {
		case given || len(req.Ports) == 0 && len(req.Endpoints) > 0:
			endpoints = slices.Clone(wanted)
		case len(endpoints) == 0 || len(req.Ports) == 0:
			endpoints = append(endpoints, def)
		}
		slices.Sort(endpoints)
		for _, e := range slices.Compact(endpoints) {
			out = append(out, core.Expose(e, name, n, ports[n], public))
		}
	}
	return out, nil
}

// exposed is what expose answers: every host that is served, with how many live
// grants open it, and whether it takes none.
func (p *Plugin) exposed(rules []core.Rule) (*api.Exposed, error) {
	_, gs, err := p.grants.List()
	if err != nil {
		return nil, err
	}
	out := &api.Exposed{Hosts: map[string]api.Host{}}
	p.each(rules, func(e Endpoint, r core.Rule, host string) {
		out.Hosts[host] = api.Host{URL: e.URL(host, ""), Port: r.To.Port, Grants: e.opens(gs, r), Public: r.Public, Endpoint: e.Name}
	})
	return out, nil
}

// unexpose removes the ports in ?port= of the box, or all of them without it.
// With ?endpoint=, it removes them only from those.
func (p *Plugin) unexpose(r *http.Request) (any, error) {
	name, q := r.PathValue("name"), r.URL.Query()
	names, endpoints := q["port"], q["endpoint"]
	err := core.UpdateRules(p.firewall, conf.TenantOf(name), func(all []core.Rule) (add, remove []core.Rule, err error) {
		old := core.Exposed(all, name)
		if len(old) == 0 {
			return nil, nil, fmt.Errorf("%s is not exposed", name)
		}
		for _, n := range names {
			if !slices.ContainsFunc(old, func(r core.Rule) bool { return r.Name == n }) {
				return nil, nil, fmt.Errorf("%s has no port named %q", name, n)
			}
		}
		for _, e := range endpoints {
			if !slices.ContainsFunc(old, func(r core.Rule) bool { return r.From.Name == e }) {
				return nil, nil, fmt.Errorf("%s is not exposed at endpoint %q", name, e)
			}
		}
		for _, r := range old {
			if (len(names) == 0 || slices.Contains(names, r.Name)) && (len(endpoints) == 0 || slices.Contains(endpoints, r.From.Name)) {
				remove = append(remove, r)
			}
		}
		if len(remove) == 0 {
			return nil, nil, fmt.Errorf("%s has none of these ports at endpoint %s", name, strings.Join(endpoints, ", "))
		}
		return nil, remove, nil
	})
	if err == nil || errors.Is(err, core.ErrNotApplied) {
		slog.Info("unexposed", "box", name, "ports", names, "endpoints", endpoints)
	}
	return nil, err
}
