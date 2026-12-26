package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
)

const (
	maxNames  = 20
	maxReason = 1000 // characters

	byHost = "the host" // who decided what comes through the API
)

// ask saves a request of box for its network to reach names. Without service,
// it is the one that the names or the network's routes lead to.
func (p *Plugin) ask(box string, names []string, service, reason string) (api.Request, error) {
	st, err := p.objects.Load()
	if err != nil {
		return api.Request{}, err
	}
	b, err := st.Box(box)
	if err != nil {
		return api.Request{}, err
	}
	c := st.Config
	r := api.Request{Box: box, Network: b.Network, Reason: strings.TrimSpace(reason)}
	switch n := utf8.RuneCountInString(r.Reason); {
	case n == 0:
		return r, errors.New("a request needs a reason")
	case n > maxReason:
		return r, fmt.Errorf("the reason has more than %d characters", maxReason)
	case !utf8.ValidString(r.Reason):
		return r, errors.New("the reason is not UTF-8")
	}
	for _, v := range names {
		name, ok := conf.DNSName(v)
		if !ok {
			return r, fmt.Errorf("%q is not a full DNS name", v)
		}
		r.Names = append(r.Names, name)
	}
	slices.Sort(r.Names)
	r.Names = slices.Compact(r.Names)
	if len(r.Names) == 0 || len(r.Names) > maxNames {
		return r, fmt.Errorf("a request needs 1 to %d names", maxNames)
	}
	if service, err = serviceFor(c, c.Networks[r.Network], r.Names, service); err != nil {
		return r, err
	}
	r.Service = conf.FullName(service, conf.TenantOf(box))
	rules, err := grant(st, r)
	if err != nil {
		return r, err
	}
	if err := p.objects.Check(core.Change{AddRules: rules}); err != nil {
		return r, err
	}
	if err := p.objects.View(func(st *core.State) error { // the box can't be removed meanwhile
		if _, err := st.Box(box); err != nil {
			return err
		}
		r, err = p.store.addRequest(r)
		return err
	}); err != nil {
		return r, err
	}
	slog.Info("access requested", "id", r.ID, "box", r.Box, "network", r.Network, "service", r.Service, "names", r.Names)
	return p.withURL(r), nil
}

// serviceFor is the service, by its name in the tenant, that names of network
// n go through: service, if it is given.
func serviceFor(c *conf.Config, n *conf.Network, names []string, service string) (string, error) {
	for _, name := range names {
		own, internal := strings.CutSuffix(name, "."+conf.Domain)
		if !internal {
			continue
		}
		if service == "" {
			service = own
		}
		if own != service {
			return "", fmt.Errorf("%s only leads to service %s; request it on its own", name, own)
		}
	}
	if service != "" {
		if !conf.ValidName(service) {
			return "", fmt.Errorf("invalid service name %q", service)
		}
		return service, nil
	}
	var exits []string
	for _, r := range n.Routes {
		if r.Name == "" {
			return "", errors.New("the network has a default route, so the names are reachable already; give a service to reach them through that instead")
		}
		if exit := conf.NameOf(r.Service); c.Services[r.Service].IsExit() && !slices.Contains(exits, exit) {
			exits = append(exits, exit)
		}
	}
	if len(exits) != 1 {
		return "", fmt.Errorf("give a service: the network uses %d exits", len(exits))
	}
	return exits[0], nil
}

// grant returns the rules that approving r adds. It fails if r's box has another
// network now, or if a name got a rule.
func grant(st *core.State, r api.Request) ([]core.Rule, error) {
	box, err := st.Object(conf.KindBox, r.Box)
	if err != nil {
		return nil, err
	}
	if n := box.Get("Network"); len(n) != 1 || conf.FullName(n[0], conf.TenantOf(r.Box)) != r.Network {
		return nil, fmt.Errorf("box %s is no longer in network %s", r.Box, r.Network)
	}
	network, err := st.Object(conf.KindNetwork, r.Network)
	if err != nil {
		return nil, err
	}
	have := core.RouteRules(network)
	if len(have) == 0 {
		return nil, fmt.Errorf("network %s is sealed", r.Network)
	}
	for _, rule := range have {
		if slices.Contains(r.Names, rule.Name) {
			return nil, fmt.Errorf("network %s already has a route for %s, to %s", r.Network, rule.Name, rule.To)
		}
	}
	return rulesOf(r), nil
}

// rulesOf are the rules that r asks for.
func rulesOf(r api.Request) []core.Rule {
	var out []core.Rule
	for _, name := range r.Names {
		out = append(out, routeRule(r.Network, name, r.Service))
	}
	return out
}

func routeRule(network, name, service string) core.Rule {
	return core.Rule{From: core.Ref{Kind: conf.KindNetwork, Name: network}, Name: name, To: core.Ref{Kind: conf.KindService, Name: service}}
}

type routeTo struct {
	Name    string `json:"name" jsonschema:"a DNS name, or default for everything else"`
	Service string `json:"service"`
}

func routesOf(n *conf.Network) []routeTo {
	out := []routeTo{}
	for _, r := range n.Routes {
		out = append(out, routeTo{cmp.Or(r.Name, conf.DefaultRoute), conf.NameOf(r.Service)})
	}
	return out
}

func boxesOf(c *conf.Config, network string) []string {
	out := []string{}
	for _, name := range slices.Sorted(maps.Keys(c.Boxes)) {
		if c.Boxes[name].Network == network {
			out = append(out, name)
		}
	}
	return out
}

// decide approves or denies request id for by. If it returns both an approved
// request and core.ErrNotApplied, the routes are saved.
func (p *Plugin) decide(id int64, approve bool, by string) (api.Request, error) {
	p.decideMu.Lock()
	defer p.decideMu.Unlock()
	if err := p.resume(); err != nil {
		return api.Request{}, err
	}
	r, err := p.store.request(id)
	if err != nil {
		return r, err
	}
	if r.Status != api.Pending {
		return r, fmt.Errorf("request %d is already %s by %s", id, r.Status, r.By)
	}
	if approve {
		err = p.approve(r, by)
	} else {
		err = p.store.deny(id, by)
	}
	if err != nil && !errors.Is(err, core.ErrNotApplied) {
		return r, err
	}
	unapplied := err
	if r, err = p.store.request(id); err != nil {
		return r, err
	}
	slog.Info("access decided", "id", id, "status", r.Status, "by", by, "box", r.Box, "network", r.Network, "service", r.Service, "names", r.Names)
	p.announce()
	return r, unapplied
}

// approve adds the routes of r. If they can't be added, r stays pending.
func (p *Plugin) approve(r api.Request, by string) error {
	for {
		st, err := p.objects.Load()
		if err != nil {
			return err
		}
		rules, err := grant(st, r)
		if err == nil {
			err = p.store.startApproval(r, by)
		}
		if err == nil {
			err = p.firewall.Set(st.Version, rules, nil)
		}
		switch {
		case errors.Is(err, core.ErrChanged):
			continue
		case err == nil || errors.Is(err, core.ErrNotApplied):
			return cmp.Or(p.store.finishApproval(r.ID), err)
		}
		return errors.Join(err, p.store.undoApproval(r.ID, err))
	}
}

// resume finishes the approvals that were interrupted: the daemon was stopped,
// or their end couldn't be saved. The caller holds decideMu.
func (p *Plugin) resume() error {
	open, err := p.store.approving()
	if err != nil || len(open) == 0 {
		return err
	}
	st, err := p.objects.Load()
	if err != nil {
		return err
	}
	for _, r := range open {
		saved := !slices.ContainsFunc(rulesOf(r), func(rule core.Rule) bool { return !slices.Contains(st.Rules, rule) })
		if saved {
			err = p.store.finishApproval(r.ID)
		} else {
			err = p.approve(r, r.By)
		}
		if err != nil {
			slog.Error("resuming the approval of a request", "id", r.ID, "error", err)
			continue
		}
		slog.Info("resumed the approval of a request", "id", r.ID, "by", r.By)
	}
	p.announce()
	open, err = p.store.approving()
	if len(open) > 0 {
		return fmt.Errorf("the approval of request %d can't be finished", open[0].ID)
	}
	return err
}

// announce wakes every await after a request changed.
func (p *Plugin) announce() {
	p.waitMu.Lock()
	defer p.waitMu.Unlock()
	if p.decided != nil {
		close(p.decided)
		p.decided = nil
	}
}

// await returns request id once it is decided or ctx ends.
func (p *Plugin) await(ctx context.Context, id int64) (api.Request, error) {
	for {
		p.waitMu.Lock()
		if p.decided == nil {
			p.decided = make(chan struct{})
		}
		changed := p.decided
		p.waitMu.Unlock()
		r, err := p.store.request(id)
		if err != nil || r.Status != api.Pending {
			return p.withURL(r), err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return p.withURL(r), nil
		}
	}
}

func (p *Plugin) listRequests(r *http.Request) (any, error) {
	tenant := r.URL.Query().Get("tenant") // "": every tenant's
	all, err := p.store.requests()
	if err != nil {
		return nil, err
	}
	out := []api.Request{}
	for _, v := range all {
		if tenant == "" || conf.TenantOf(v.Box) == tenant {
			out = append(out, p.withURL(v))
		}
	}
	return out, nil
}

func (p *Plugin) decideRequest(approve bool) func(*http.Request) (any, error) {
	return func(r *http.Request) (any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return nil, err
		}
		v, err := p.decide(id, approve, byHost)
		return p.withURL(v), err
	}
}
