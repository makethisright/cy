package plugin

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/token"
)

func (p *Plugin) listTokens(r *http.Request) (any, error) {
	box, port := r.URL.Query().Get("box"), r.URL.Query().Get("port")
	toks, err := p.tokens.List()
	if err != nil {
		return nil, err
	}
	rules, _, err := p.firewall.Rules("")
	if err != nil {
		return nil, err
	}
	out := []api.Token{}
	for _, t := range toks {
		if box == "" || (!t.Approve && t.Tenant == conf.TenantOf(box) && (t.Box == "" || t.Box == box && (port == "" || t.Port == "" || t.Port == port))) {
			out = append(out, p.apiToken(t, rules))
		}
	}
	return out, nil
}

// apiToken is t with the hosts it opens, and its login link: on the
// root, and on to its host if it opens just one.
func (p *Plugin) apiToken(t token.Token, rules []core.Rule) api.Token {
	v := api.Token{
		ID: t.ID, Tenant: t.Tenant, Box: t.Box, Port: t.Port, Endpoints: t.Endpoints, Secret: t.Secret, Note: t.Note,
		Created: t.Created, Expires: t.Expires, Hosts: []string{}, Approve: t.Approve,
	}
	if t.Approve {
		if p.pages != nil {
			v.Login = p.pages.LoginURL(t.Secret, "", p.home)
		}
		return v
	}
	var login *Endpoint // the first with a host that t opens, or else the first
	var host string     // the first host that t opens
	for i, e := range p.endpoints {
		if login == nil && slices.Contains(t.Endpoints, e.Name) {
			login = &p.endpoints[i]
		}
	}
	p.each(rules, func(e Endpoint, r core.Rule, h string) {
		if !slices.Contains(t.Endpoints, e.Name) || !t.Covers(r.Tenant(), r.To.Name, r.Name) {
			return
		}
		if host == "" {
			login, host = &e, h
		}
		v.Hosts = append(v.Hosts, e.URL(h, ""))
	})
	if len(v.Hosts) != 1 {
		host = ""
	}
	if login != nil {
		v.Login = login.LoginURL(t.Secret, host, "")
	}
	return v
}

func (p *Plugin) createToken(r *http.Request) (any, error) {
	req, err := httpapi.Decode[api.NewToken](r.Body)
	if err != nil {
		return nil, err
	}
	// In View, so that the box or tenant isn't removed meanwhile.
	var v api.Token
	err = p.objects.View(func(st *core.State) (err error) {
		v, err = p.newToken(st, req)
		return err
	})
	return v, err
}

func (p *Plugin) newToken(st *core.State, req api.NewToken) (v api.Token, err error) {
	tenant, err := st.Scope(req.Tenant, req.Box)
	if err != nil {
		return v, err
	}
	t := token.Token{Scope: auth.Scope{Tenant: tenant, Box: req.Box, Port: req.Port, Approve: req.Approve}, Note: req.Note, Expires: req.Expires}
	switch {
	case t.Approve && (t.Box != "" || t.Port != "" || len(req.Endpoints) > 0):
		return v, errors.New("a token for approving is for a tenant, and takes no box, port or endpoint")
	case t.Approve && p.pages == nil:
		return v, errors.New("the daemon has no page for approving requests (cradle daemon --pages)")
	case t.Port != "" && t.Box == "":
		return v, errors.New("a port needs its box")
	case t.Port != "" && !conf.ValidName(t.Port):
		return v, fmt.Errorf("invalid port name %q", t.Port)
	case !t.Expires.IsZero() && !t.Expires.After(time.Now()):
		return v, errors.New("that expiry has passed")
	}
	endpoints, err := p.endpointsOr(req.Endpoints)
	if err != nil {
		return v, err
	}
	if !t.Approve {
		t.Endpoints = endpoints
	}
	if t, err = p.tokens.Create(t); err != nil {
		return v, err
	}
	slog.Info("created token", "id", t.ID, "scope", t.Scope.String(), "endpoints", t.Endpoints, "expires", t.Expires)
	return p.apiToken(t, st.Rules), nil
}

func (p *Plugin) expireToken(r *http.Request) (any, error) {
	req, err := httpapi.Decode[api.Expire](r.Body)
	if err != nil {
		return nil, err
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return nil, err
	}
	if err := p.tokens.Expire(id, req.At); err != nil {
		return nil, err
	}
	slog.Info("expired token", "id", id, "at", req.At)
	return nil, nil
}

func (p *Plugin) deleteToken(r *http.Request) (any, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return nil, err
	}
	if err := p.tokens.Delete(id); err != nil {
		return nil, err
	}
	slog.Info("deleted token", "id", id)
	return nil, nil
}
