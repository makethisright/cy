package server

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
	"time"
	"unicode/utf8"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/decision"
	"github.com/makethisright/cradle/internal/httpapi"
	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/token"
)

// Decider asks the decision model of a tenant about a request.
type Decider interface {
	Decide(ctx context.Context, model, rules string, question any) (decision.Answer, error)
}

const (
	maxNames     = 20
	maxReason    = 1000      // characters, of a box and of a decision model
	maxPrompt    = 256 << 10 // bytes
	judgeTimeout = 45 * time.Second

	byHost = "the host" // who decided what comes through the API
)

// ask saves a request of box for its network to reach names. Without service,
// it is the one that the names or the network's routes lead to.
func (s *Server) ask(box string, names []string, service, reason string) (api.Request, error) {
	st, err := s.Objects.Load()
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
	change, err := grant(st, r)
	if err != nil {
		return r, err
	}
	if _, err := s.State.Check(s.Run.InUse, change); err != nil {
		return r, err
	}

	policy, err := s.State.Policy(conf.TenantOf(box))
	if err != nil {
		return r, err
	}
	if r, err = s.State.AddRequest(r); err != nil {
		return r, err
	}
	slog.Info("access requested", "id", r.ID, "box", r.Box, "network", r.Network, "service", r.Service, "names", r.Names)
	if policy != nil && s.Decider != nil {
		s.setJudging(r.ID, true)
		go s.judge(r, *policy)
	}
	return r, nil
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

// grant is the change that approving r makes. It fails if r's box has another
// network now, or if a name got a rule.
func grant(st *core.State, r api.Request) (c core.Change, err error) {
	box, err := st.Object(conf.KindBox, r.Box)
	if err != nil {
		return c, err
	}
	if n := box.Get("Network"); len(n) != 1 || conf.FullName(n[0], conf.TenantOf(r.Box)) != r.Network {
		return c, fmt.Errorf("box %s is no longer in network %s", r.Box, r.Network)
	}
	network, err := st.Object(conf.KindNetwork, r.Network)
	if err != nil {
		return c, err
	}
	rules := core.RouteRules(network)
	if len(rules) == 0 {
		return c, fmt.Errorf("network %s is sealed", r.Network)
	}
	for _, rule := range rules {
		if slices.Contains(r.Names, rule.Name) {
			return c, fmt.Errorf("network %s already has a route for %s, to %s", r.Network, rule.Name, rule.To)
		}
	}
	for _, name := range r.Names {
		c.AddRules = append(c.AddRules, routeRule(r.Network, name, r.Service))
	}
	return c, nil
}

func routeRule(network, name, service string) core.Rule {
	return core.Rule{From: core.Ref{Kind: conf.KindNetwork, Name: network}, Name: name, To: core.Ref{Kind: conf.KindService, Name: service}}
}

// question is what the decision model gets.
type question struct {
	Box     string    `json:"box"`
	Network string    `json:"network"`
	Boxes   []string  `json:"boxes"`
	Names   []string  `json:"names"`
	Service string    `json:"service"`
	Reason  string    `json:"reason"`
	Routes  []routeTo `json:"routes"`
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

// judge lets p decide r. If it doesn't, r stays pending.
func (s *Server) judge(r api.Request, p api.Policy) {
	defer s.setJudging(r.ID, false)
	ctx, cancel := context.WithTimeout(context.Background(), judgeTimeout)
	defer cancel()
	ans, err := s.askModel(ctx, r, p)
	if err != nil {
		slog.Error("the decision model didn't decide", "id", r.ID, "model", p.Model, "error", err)
		ans = decision.Answer{Decision: decision.Ask, Reason: "The decision model didn't answer."}
	}
	if note := []rune(ans.Reason); len(note) > maxReason {
		ans.Reason = string(note[:maxReason]) + "…"
	}
	if ans.Decision != decision.Ask {
		if _, err = s.decide(r.ID, ans.Decision == decision.Approve, "model "+p.Model, ans.Reason); err == nil {
			return
		}
		slog.Error("the decision model's answer failed", "id", r.ID, "decision", ans.Decision, "error", err)
		ans.Reason = fmt.Sprintf("The decision model's answer was %q, but: %v", ans.Decision, err)
	}
	if err := s.State.Annotate(r.ID, ans.Reason); err != nil {
		slog.Error("saving the decision model's answer", "id", r.ID, "error", err)
	}
}

func (s *Server) askModel(ctx context.Context, r api.Request, p api.Policy) (decision.Answer, error) {
	st, err := s.Objects.Load()
	if err != nil {
		return decision.Answer{}, err
	}
	c := st.Config
	n := c.Networks[r.Network]
	if n == nil {
		return decision.Answer{}, fmt.Errorf("network %s can't be used", r.Network)
	}
	return s.Decider.Decide(ctx, p.Model, p.Prompt, question{
		Box: r.Box, Network: r.Network, Boxes: boxesOf(c, r.Network),
		Names: r.Names, Service: conf.NameOf(r.Service), Reason: r.Reason, Routes: routesOf(n),
	})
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
// request and an error, the routes are saved, but not all is applied.
func (s *Server) decide(id int64, approve bool, by, note string) (api.Request, error) {
	s.decideMu.Lock()
	defer s.decideMu.Unlock()
	r, err := s.State.Request(id)
	if err != nil {
		return r, err
	}
	if r.Status != api.Pending {
		return r, fmt.Errorf("request %d is already %s by %s", id, r.Status, r.By)
	}
	if approve {
		var after *core.State
		after, err = s.Objects.Save(func() (*core.Event, error) {
			st, err := s.State.Load()
			if err != nil {
				return nil, err
			}
			change, err := grant(st, r)
			if err != nil {
				return nil, err
			}
			return s.State.Approve(s.Run.InUse, id, by, note, change)
		})
		if after == nil {
			return r, err
		}
	} else if err := s.State.Deny(id, by, note); err != nil {
		return r, err
	}
	unapplied := err
	if r, err = s.State.Request(id); err != nil {
		return r, err
	}
	slog.Info("access decided", "id", id, "status", r.Status, "by", by, "box", r.Box, "network", r.Network, "service", r.Service, "names", r.Names)
	s.announce()
	return r, unapplied
}

// setJudging notes whether a decision model works on request id.
func (s *Server) setJudging(id int64, on bool) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	if s.judging == nil {
		s.judging = map[int64]bool{}
	}
	if on {
		s.judging[id] = true
		return
	}
	delete(s.judging, id)
	s.wake()
}

// announce wakes every await after a request changed.
func (s *Server) announce() {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	s.wake()
}

func (s *Server) wake() {
	if s.decided != nil {
		close(s.decided)
		s.decided = nil
	}
}

// await returns request id once it is decided or ctx ends, or, with
// modelOnly, once no decision model works on it.
func (s *Server) await(ctx context.Context, id int64, modelOnly bool) (api.Request, error) {
	for {
		s.waitMu.Lock()
		if s.decided == nil {
			s.decided = make(chan struct{})
		}
		changed, judging := s.decided, s.judging[id]
		s.waitMu.Unlock()
		r, err := s.State.Request(id)
		if err != nil || r.Status != api.Pending || modelOnly && !judging {
			return s.withURL(r), err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return s.withURL(r), nil
		}
	}
}

func (s *Server) withURL(r api.Request) api.Request {
	if r.ID != 0 {
		r.URL = proxy.RequestURL(proxy.AddPort(s.Domain, s.HTTPSPort), r.ID)
	}
	return r
}

// approvers are the tenants that tokens approve for, each with the token's
// name.
func (s *Server) approvers(tokens []string) (map[string]string, error) {
	all, err := s.Tokens.List()
	if err != nil {
		return nil, err
	}
	given := map[string]bool{}
	for _, t := range tokens {
		given[token.Hash(t)] = true
	}
	by := map[string]string{}
	for _, t := range all {
		if t.Approve && t.Live(time.Now()) && given[token.Hash(t.Secret)] {
			by[t.Tenant] = fmt.Sprintf("token #%d", t.ID)
		}
	}
	return by, nil
}

// Page, Decide and Revoke make Server a proxy.Access.
func (s *Server) Page(_ context.Context, tokens []string, id int64) (api.AccessPage, error) {
	var p api.AccessPage
	by, err := s.approvers(tokens)
	if err != nil {
		return p, err
	}
	st, err := s.Objects.Load()
	if err != nil {
		return p, err
	}
	c := st.Config
	requests, err := s.State.Requests()
	if err != nil {
		return p, err
	}
	for _, r := range requests {
		if by[conf.TenantOf(r.Box)] == "" {
			continue
		}
		if r = s.withURL(r); r.ID == id {
			p.Request, p.Boxes = &r, boxesOf(c, r.Network)
		} else if r.Status == api.Pending {
			p.Pending = append(p.Pending, r)
		}
	}
	if id != 0 && p.Request == nil {
		return p, proxy.ErrNoRequest
	}

	approvals, err := s.State.Approvals()
	if err != nil {
		return p, err
	}
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		if by[conf.TenantOf(name)] == "" {
			continue
		}
		for _, r := range c.Networks[name].Routes {
			a := api.Access{Network: name, Service: r.Service, Name: cmp.Or(r.Name, conf.DefaultRoute)}
			if i := slices.IndexFunc(approvals, func(v api.Access) bool { return sameRoute(v, a) }); i >= 0 {
				a = approvals[i]
			}
			p.Access = append(p.Access, a)
		}
	}
	rank := func(a api.Access) int {
		switch {
		case a.Approved.IsZero():
			return 2
		case p.Request != nil && slices.Contains(p.Request.Names, a.Name):
			return 0
		}
		return 1
	}
	slices.SortStableFunc(p.Access, func(a, b api.Access) int { return rank(a) - rank(b) })
	return p, nil
}

func sameRoute(a, b api.Access) bool {
	return a.Network == b.Network && a.Service == b.Service && a.Name == b.Name
}

func (s *Server) Decide(_ context.Context, tokens []string, id int64, approve bool) error {
	by, err := s.approvers(tokens)
	if err != nil {
		return err
	}
	r, err := s.State.Request(id)
	if errors.Is(err, state.ErrNoRequest) || err == nil && by[conf.TenantOf(r.Box)] == "" {
		return proxy.ErrNoRequest
	}
	if err != nil {
		return err
	}
	_, err = s.decide(id, approve, by[conf.TenantOf(r.Box)], "")
	return err
}

func (s *Server) Revoke(_ context.Context, tokens []string, route api.Access) error {
	by, err := s.approvers(tokens)
	if err != nil {
		return err
	}
	who := by[conf.TenantOf(route.Network)]
	err = core.UpdateRules(s.Firewall, conf.TenantOf(route.Network), func([]core.Rule) (add, remove []core.Rule, err error) {
		approvals, err := s.State.Approvals()
		if err != nil {
			return nil, nil, err
		}
		if who == "" || !slices.ContainsFunc(approvals, func(a api.Access) bool { return sameRoute(a, route) }) {
			return nil, nil, fmt.Errorf("network %s has no approved route for %s", route.Network, route.Name)
		}
		return nil, []core.Rule{routeRule(route.Network, route.Name, route.Service)}, nil
	})
	if err == nil || errors.Is(err, core.ErrNotApplied) {
		slog.Info("access revoked", "network", route.Network, "service", route.Service, "name", route.Name, "by", who)
	}
	return err
}

func (s *Server) listRequests(r *http.Request) (any, error) {
	tenant := r.URL.Query().Get("tenant") // "": every tenant's
	all, err := s.State.Requests()
	if err != nil {
		return nil, err
	}
	out := []api.Request{}
	for _, v := range all {
		if tenant == "" || conf.TenantOf(v.Box) == tenant {
			out = append(out, s.withURL(v))
		}
	}
	return out, nil
}

func (s *Server) decideRequest(approve bool) func(*http.Request) (any, error) {
	return func(r *http.Request) (any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return nil, err
		}
		v, err := s.decide(id, approve, byHost, "")
		return s.withURL(v), err
	}
}

func (s *Server) showPolicy(r *http.Request) (any, error) {
	tenant := r.PathValue("tenant")
	if err := s.hasTenant(tenant); err != nil {
		return nil, err
	}
	p, err := s.State.Policy(tenant)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, fmt.Errorf("tenant %s has no decision model: people decide", tenant)
	}
	return p, nil
}

func (s *Server) setPolicy(r *http.Request) (any, error) {
	tenant := r.PathValue("tenant")
	if err := s.hasTenant(tenant); err != nil {
		return nil, err
	}
	var p *api.Policy
	if r.Method == http.MethodPut {
		v, err := httpapi.Decode[api.Policy](http.MaxBytesReader(nil, r.Body, 2*maxPrompt))
		switch {
		case err != nil:
			return nil, err
		case v.Model == "" || strings.TrimSpace(v.Prompt) == "":
			return nil, errors.New("a decision model needs a model and a prompt")
		case len(v.Prompt) > maxPrompt:
			return nil, fmt.Errorf("the prompt has more than %d bytes", maxPrompt)
		case s.Decider == nil:
			return nil, errors.New("the daemon has no API key for decision models (--model-key-file)")
		}
		p = &v
	}
	if err := s.State.SetPolicy(tenant, p); err != nil {
		return nil, err
	}
	slog.Info("changed decision model", "tenant", tenant, "set", p != nil)
	return nil, nil
}

var _ proxy.Access = (*Server)(nil)
