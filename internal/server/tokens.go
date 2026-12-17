package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/proxy"
	"github.com/makethisright/cy/internal/token"
)

func (s *Server) listTokens(w http.ResponseWriter, r *http.Request) {
	box, port := r.URL.Query().Get("box"), r.URL.Query().Get("port")
	toks, err := s.Tokens.List()
	if err != nil {
		reply(w, nil, err)
		return
	}
	routes, err := proxy.LoadRoutes(s.Routes)
	if err != nil {
		reply(w, nil, err)
		return
	}
	out := []api.Token{}
	for _, t := range toks {
		if box == "" || t.Box == "" || t.Box == box && (port == "" || t.Port == "" || t.Port == port) {
			out = append(out, s.apiToken(t, routes))
		}
	}
	reply(w, out, nil)
}

// apiToken is t with the hosts it opens, and its login link: on the
// root, and on to its host if it opens just one.
func (s *Server) apiToken(t token.Token, routes map[string]proxy.Route) api.Token {
	v := api.Token{
		ID: t.ID, Tenant: t.Tenant, Box: t.Box, Port: t.Port, Edges: t.Edges, Secret: t.Secret, Note: t.Note,
		Created: t.Created, Expires: t.Expires, Hosts: []string{},
	}
	var fallbackDomain, hostDomain string
	for _, ep := range s.Endpoints().Active() {
		if !t.ForEdge(ep.Name()) {
			continue
		}
		if fallbackDomain == "" {
			fallbackDomain = ep.Domain()
		}
		for _, box := range slices.Sorted(maps.Keys(routes)) {
			r := routes[box]
			for _, n := range slices.Sorted(maps.Keys(r.Ports)) {
				if r.OnEdge(n, ep.Name()) && t.Covers(conf.TenantOf(box), box, n) {
					if h, ok := ep.HostFor(box, n); ok {
						if hostDomain == "" {
							hostDomain = ep.Domain()
						}
						v.Hosts = append(v.Hosts, "https://"+h)
					}
				}
			}
		}
	}
	loginDomain := hostDomain
	if loginDomain == "" {
		loginDomain = fallbackDomain
	}
	if loginDomain != "" {
		to := ""
		if len(v.Hosts) == 1 {
			h := strings.TrimPrefix(v.Hosts[0], "https://")
			if strings.HasSuffix(h, "."+loginDomain) {
				to = h
			}
		}
		v.Login = proxy.LoginURL(loginDomain, t.Secret, to)
	}
	return v
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request) {
	var req api.NewToken
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		reply(w, nil, err)
		return
	}
	v, err := s.makeToken(req)
	reply(w, v, err)
}

// makeToken makes the token req asks for, under the route lock: not while
// a route changes, which may drop port tokens. The reply is written after.
func (s *Server) makeToken(req api.NewToken) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Routes first: a token made but not shown would be lost.
	routes, err := proxy.LoadRoutes(s.Routes)
	if err != nil {
		return nil, err
	}
	t, err := s.newToken(req)
	if err != nil {
		return nil, err
	}
	return s.apiToken(t, routes), nil
}

func (s *Server) newToken(req api.NewToken) (token.Token, error) {
	tenant, err := s.scopeTenant(req.Tenant, req.Box)
	if err != nil {
		return token.Token{}, err
	}
	for _, e := range req.Edges {
		if !validEdge(e) {
			return token.Token{}, fmt.Errorf("unsupported edge name %q", e)
		}
	}
	sc := token.Scope{Tenant: tenant, Box: req.Box, Port: req.Port, Edges: token.NormalizeEdges(req.Edges)}
	switch {
	case sc.Port != "" && sc.Box == "":
		return token.Token{}, errors.New("a port needs its box")
	case sc.Port != "" && !conf.ValidName(sc.Port):
		return token.Token{}, fmt.Errorf("invalid port name %q", sc.Port)
	case !req.Expires.IsZero() && !req.Expires.After(time.Now()):
		return token.Token{}, errors.New("that expiry has passed")
	}
	t, err := s.Tokens.Create(sc, req.Note, req.Expires)
	if err == nil {
		slog.Info("created token", "id", t.ID, "scope", sc.String(), "expires", t.Expires)
	}
	return t, err
}

func (s *Server) expireToken(w http.ResponseWriter, r *http.Request) {
	var req api.Expire
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		reply(w, nil, err)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err == nil {
		err = s.Tokens.Expire(id, req.At)
	}
	if err == nil {
		slog.Info("expired token", "id", id, "at", req.At)
	}
	reply(w, struct{}{}, err)
}

func (s *Server) deleteToken(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err == nil {
		err = s.Tokens.Delete(id)
	}
	if err == nil {
		slog.Info("deleted token", "id", id)
	}
	reply(w, struct{}{}, err)
}

// dropPortTokens deletes box's tokens for ports other than keep. Port
// tokens go with their port, as they always have: exposing it again
// doesn't bring old links back. The box's box and tenant tokens stay.
func (s *Server) dropPortTokens(box string, keep []string) error {
	n, err := s.Tokens.DropPorts(box, keep)
	if n > 0 {
		slog.Info("deleted port tokens", "box", box, "count", n, "kept_ports", keep)
	}
	return err
}
