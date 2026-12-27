package plugin

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/auth/token"
	"github.com/makethisright/cradle/internal/proxy/grants"
)

// tokenPrefix is that of a token in the API: token:<id>. The proxy knows it by
// its token.Identity.
const tokenPrefix = "token:"

func (p *Plugin) listGrants(r *http.Request) (any, error) {
	toks, gs, err := p.grants.List()
	if err != nil {
		return nil, err
	}
	out := []api.Grant{}
	for _, g := range gs {
		if asked(r, g) {
			out = append(out, apiGrant(g, toks))
		}
	}
	return out, nil
}

// asked reports whether g opens ?box= or its ?port=, if r has them.
func asked(r *http.Request, g grants.Grant) bool {
	box, port := r.URL.Query().Get("box"), r.URL.Query().Get("port")
	return box == "" || g.Action == auth.Open && g.Tenant == conf.TenantOf(box) &&
		(g.Box == "" || g.Box == box && (port == "" || g.Port == "" || g.Port == port))
}

func apiGrant(g grants.Grant, toks []grants.Token) api.Grant {
	return api.Grant{
		ID: g.ID, To: holder(g.To, toks), Action: g.Action, Endpoint: g.Endpoint,
		Tenant: g.Tenant, Box: g.Box, Port: g.Port, Created: g.Created, Expires: g.Expires,
	}
}

// holder is an identity as people know it.
func holder(id string, toks []grants.Token) string {
	for _, t := range toks {
		if t.Identity == id {
			return tokenPrefix + strconv.FormatInt(t.ID, 10)
		}
	}
	return id
}

func (p *Plugin) createGrant(r *http.Request) (any, error) {
	req, err := httpapi.Decode[api.NewGrant](r.Body)
	if err != nil {
		return nil, err
	}
	method, who, ok := strings.Cut(req.To, ":")
	if !ok || !conf.ValidName(method) || who == "" {
		return nil, fmt.Errorf("bad identity %q, want <method>:<who>, or token:<id>", req.To)
	}
	add := p.grants.Add
	if n, ok := strings.CutPrefix(req.To, tokenPrefix); ok {
		id, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("bad token %q, want token:<id>", req.To)
		}
		add = func(gs []auth.Grant) ([]grants.Grant, error) { return p.grants.AddToToken(id, gs) }
	}
	// In View, so that the box, port or tenant isn't removed meanwhile.
	var out []api.Grant
	err = p.objects.View(func(st *core.State) error {
		gs, err := p.allow(st, req.Allow)
		if err != nil {
			return err
		}
		for i := range gs {
			gs[i].To = req.To
		}
		added, err := add(gs)
		for _, g := range added {
			v := apiGrant(g, nil)
			v.To = req.To
			slog.Info("added grant", "id", v.ID, "to", v.To, "action", v.Action, "endpoint", v.Endpoint, "tenant", v.Tenant, "box", v.Box, "port", v.Port, "expires", v.Expires)
			out = append(out, v)
		}
		return err
	})
	return out, err
}

// allow is a grant for each endpoint of a, without whom it is for.
func (p *Plugin) allow(st *core.State, a api.Allow) ([]auth.Grant, error) {
	tenant, err := st.Scope(a.Tenant, a.Box)
	if err != nil {
		return nil, err
	}
	if !a.Expires.IsZero() && !a.Expires.After(time.Now()) {
		return nil, errors.New("that expiry has passed")
	}
	g := auth.Grant{Action: cmp.Or(a.Action, auth.Open), Tenant: tenant, Box: a.Box, Port: a.Port, Expires: a.Expires}
	var endpoints []string
	switch {
	case g.Action == auth.Open:
		if g.Port != "" && g.Box == "" {
			return nil, errors.New("a port needs its box")
		}
		if endpoints, err = p.endpointsOr(a.Endpoints); err != nil {
			return nil, err
		}
	case p.homes[g.Action] != "":
		if g.Box != "" || g.Port != "" {
			return nil, fmt.Errorf("%q is for a tenant, not for a box or port", g.Action)
		}
		if p.pages == nil {
			return nil, fmt.Errorf("%q requires daemon pages (pass --pages to cradle daemon)", g.Action)
		}
		endpoints = []string{p.pages.Name}
		if slices.ContainsFunc(a.Endpoints, func(e string) bool { return e != p.pages.Name }) {
			return nil, fmt.Errorf("%q is only for endpoint %q, which has the pages", g.Action, p.pages.Name)
		}
	default:
		actions := append([]string{auth.Open}, slices.Sorted(maps.Keys(p.homes))...)
		return nil, fmt.Errorf("unknown action %q, want one of: %s", g.Action, strings.Join(actions, ", "))
	}
	var out []auth.Grant
	for _, e := range slices.Compact(slices.Sorted(slices.Values(endpoints))) {
		// A grant for a port is deleted with it, so there is none before it.
		if g.Port != "" && !slices.ContainsFunc(st.Exposed(g.Box), func(r core.Rule) bool { return r.From.Name == e && r.Name == g.Port }) {
			return nil, fmt.Errorf("%s has no port %q exposed at endpoint %q", g.Box, g.Port, e)
		}
		g.Endpoint = e
		out = append(out, g)
	}
	return out, nil
}

func (p *Plugin) deleteGrant(r *http.Request) (any, error) {
	return byID(r, "deleted grant", p.grants.Delete)
}

// byID calls fn with the {id} of r, and logs that it did, with attrs.
func byID(r *http.Request, did string, fn func(id int64) error, attrs ...any) (any, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return nil, err
	}
	if err := fn(id); err != nil {
		return nil, err
	}
	slog.Info(did, append([]any{"id", id}, attrs...)...)
	return nil, nil
}

func (p *Plugin) listTokens(r *http.Request) (any, error) {
	toks, gs, err := p.grants.List()
	if err != nil {
		return nil, err
	}
	rules, _, err := p.firewall.Rules("")
	if err != nil {
		return nil, err
	}
	out := []api.Token{}
	for _, t := range toks {
		its := slices.DeleteFunc(slices.Clone(gs), func(g grants.Grant) bool { return g.To != t.Identity })
		if slices.ContainsFunc(its, func(g grants.Grant) bool { return asked(r, g) }) {
			out = append(out, p.apiToken(t, its, rules))
		}
	}
	return out, nil
}

// apiToken is t, which has the grants its, with the hosts that it opens now.
func (p *Plugin) apiToken(t grants.Token, its []grants.Grant, rules []core.Rule) api.Token {
	v := api.Token{ID: t.ID, Secret: t.Secret, Note: t.Note, Created: t.Created, Expires: t.Expires, Hosts: []string{}}
	for _, g := range its {
		v.Grants = append(v.Grants, apiGrant(g, []grants.Token{t}))
	}
	var login *Endpoint // the first with a host that t opens, or else with a grant
	to, next := "", "/" // where the login link leads
	p.each(rules, func(e Endpoint, r core.Rule, h string) {
		if e.opens(its, r) == 0 {
			return
		}
		if login == nil {
			login, to = &e, h
		}
		v.Hosts = append(v.Hosts, e.URL(h, ""))
	})
	if len(v.Hosts) > 1 {
		to = ""
	}
	if i := slices.IndexFunc(its, p.forPages); i >= 0 && len(v.Hosts) == 0 {
		login, next = p.pages, cmp.Or(p.homes[its[i].Action], next)
	}
	for i, e := range p.endpoints {
		if login == nil && slices.ContainsFunc(its, func(g grants.Grant) bool { return g.Action == auth.Open && g.Endpoint == e.Name }) {
			login = &p.endpoints[i]
		}
	}
	if login != nil {
		v.Login = token.LoginURL(login.Site, t.Secret, to, next)
	}
	return v
}

// forPages reports whether g is for the pages, and at the endpoint that has them.
func (p *Plugin) forPages(g grants.Grant) bool {
	return g.Action != auth.Open && p.pages != nil && g.Endpoint == p.pages.Name
}

// opens counts the grants of gs that open the port of r at e now.
func (e Endpoint) opens(gs []grants.Grant, r core.Rule) (n int) {
	for _, g := range gs {
		if g.Endpoint == e.Name && auth.Live(g.Expires) && g.Opens(r.Tenant(), r.To.Name, r.Name) {
			n++
		}
	}
	return n
}

func (p *Plugin) createToken(r *http.Request) (any, error) {
	req, err := httpapi.Decode[api.NewToken](r.Body)
	if err != nil {
		return nil, err
	}
	// In View, as in createGrant.
	var v api.Token
	err = p.objects.View(func(st *core.State) error {
		gs, err := p.allow(st, req.Allow)
		if err != nil {
			return err
		}
		t, its, err := p.grants.CreateToken(req.Note, req.Expires, gs)
		if err != nil {
			return err
		}
		var endpoints []string
		for _, g := range gs {
			endpoints = append(endpoints, g.Endpoint)
		}
		slog.Info("created token", "id", t.ID, "action", gs[0].Action, "endpoints", endpoints, "tenant", gs[0].Tenant, "box", req.Box, "port", req.Port, "expires", t.Expires)
		v = p.apiToken(t, its, st.Rules)
		return nil
	})
	return v, err
}

func (p *Plugin) expireToken(r *http.Request) (any, error) {
	req, err := httpapi.Decode[api.Expire](r.Body)
	if err != nil {
		return nil, err
	}
	if req.At.IsZero() {
		req.At = time.Now()
	}
	return byID(r, "expired token", func(id int64) error { return p.grants.ExpireToken(id, req.At) }, "at", req.At)
}

func (p *Plugin) deleteToken(r *http.Request) (any, error) {
	return byID(r, "deleted token", p.grants.DeleteToken)
}
