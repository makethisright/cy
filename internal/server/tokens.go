package server

import (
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
	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/token"
)

func (s *Server) listTokens(r *http.Request) (any, error) {
	box, port := r.URL.Query().Get("box"), r.URL.Query().Get("port")
	toks, err := s.Tokens.List()
	if err != nil {
		return nil, err
	}
	routes, err := s.State.Exposed()
	if err != nil {
		return nil, err
	}
	out := []api.Token{}
	for _, t := range toks {
		if box == "" || (!t.Approve && t.Tenant == conf.TenantOf(box) && (t.Box == "" || t.Box == box && (port == "" || t.Port == "" || t.Port == port))) {
			out = append(out, s.apiToken(t, routes))
		}
	}
	return out, nil
}

// apiToken is t with the hosts it opens, and its login link: on the
// root, and on to its host if it opens just one.
func (s *Server) apiToken(t token.Token, routes map[string]proxy.Route) api.Token {
	v := api.Token{
		ID: t.ID, Tenant: t.Tenant, Box: t.Box, Port: t.Port, Edges: t.Edges, Secret: t.Secret, Note: t.Note,
		Created: t.Created, Expires: t.Expires, Hosts: []string{}, Approve: t.Approve,
	}
	if t.Approve {
		v.Login = proxy.ApproverURL(proxy.AddPort(s.Domain, s.HTTPSPort), t.Secret)
		return v
	}
	var login endpoint // the first with a host that t opens, or else the first
	var host string    // the first host that t opens
	for _, ep := range s.activeEndpoints() {
		if !t.ForEdge(ep.Name) {
			continue
		}
		if login.Domain == "" {
			login = ep
		}
		for _, box := range slices.Sorted(maps.Keys(routes)) {
			forRouteHosts(ep, box, routes[box], func(n, h string) {
				if t.Covers(conf.TenantOf(box), box, n) {
					if host == "" {
						login, host = ep, h
					}
					v.Hosts = append(v.Hosts, ep.url(h))
				}
			})
		}
	}
	if login.Domain != "" {
		to := ""
		if len(v.Hosts) == 1 && strings.HasSuffix(host, "."+login.Domain) {
			to = host
		}
		v.Login = proxy.LoginURL(proxy.AddPort(login.Domain, login.port), t.Secret, to)
	}
	return v
}

func (s *Server) createToken(r *http.Request) (any, error) {
	req, err := httpapi.Decode[api.NewToken](r.Body)
	if err != nil {
		return nil, err
	}
	// In View, so that the box or tenant isn't removed meanwhile.
	var v api.Token
	err = s.Objects.View(func(st *core.State) (err error) {
		v, err = s.newToken(st, req)
		return err
	})
	return v, err
}

func (s *Server) newToken(st *core.State, req api.NewToken) (v api.Token, err error) {
	// Routes first: a token made but not shown would be lost.
	routes, err := s.State.Exposed()
	if err != nil {
		return v, err
	}
	tenant, err := st.Scope(req.Tenant, req.Box)
	if err != nil {
		return v, err
	}
	for _, e := range req.Edges {
		if !conf.ValidName(e) {
			return v, fmt.Errorf("unsupported edge name %q", e)
		}
	}
	sc := token.Scope{Tenant: tenant, Box: req.Box, Port: req.Port, Edges: token.NormalizeEdges(req.Edges), Approve: req.Approve}
	switch {
	case sc.Approve && (sc.Box != "" || sc.Port != "" || len(sc.Edges) > 0):
		return v, errors.New("a token for approving is for a tenant, and takes no box, port or edge")
	case sc.Port != "" && sc.Box == "":
		return v, errors.New("a port needs its box")
	case sc.Port != "" && !conf.ValidName(sc.Port):
		return v, fmt.Errorf("invalid port name %q", sc.Port)
	case !req.Expires.IsZero() && !req.Expires.After(time.Now()):
		return v, errors.New("that expiry has passed")
	}
	t, err := s.Tokens.Create(sc, req.Note, req.Expires)
	if err != nil {
		return v, err
	}
	slog.Info("created token", "id", t.ID, "scope", sc.String(), "expires", t.Expires)
	return s.apiToken(t, routes), nil
}

func (s *Server) expireToken(r *http.Request) (any, error) {
	req, err := httpapi.Decode[api.Expire](r.Body)
	if err != nil {
		return nil, err
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return nil, err
	}
	if err := s.Tokens.Expire(id, req.At); err != nil {
		return nil, err
	}
	slog.Info("expired token", "id", id, "at", req.At)
	return nil, nil
}

func (s *Server) deleteToken(r *http.Request) (any, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return nil, err
	}
	if err := s.Tokens.Delete(id); err != nil {
		return nil, err
	}
	slog.Info("deleted token", "id", id)
	return nil, nil
}
