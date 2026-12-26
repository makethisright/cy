package server

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
	"github.com/makethisright/cradle/internal/proxy"
)

type endpoint struct {
	api.EndpointStatus
	port int // of its URLs (see proxy.AddPort)
}

func (e endpoint) url(host string) string { return "https://" + proxy.AddPort(host, e.port) }

func (e endpoint) hostFor(box, port string) (string, bool) {
	if !e.Active || e.Domain == "" {
		return "", false
	}
	return proxy.Host(port, box, e.Domain), true
}

func (s *Server) localEndpoint() endpoint {
	d := strings.TrimSuffix(strings.ToLower(s.Domain), ".")
	return endpoint{api.EndpointStatus{Name: proxy.LocalEdge, Domain: d, Active: d != ""}, s.HTTPSPort}
}

func (s *Server) activeEndpoints() []endpoint {
	var out []endpoint
	if loc := s.localEndpoint(); loc.Active {
		out = append(out, loc)
	}
	s.endpointMu.RLock()
	defer s.endpointMu.RUnlock()
	for _, name := range slices.Sorted(maps.Keys(s.remotes)) {
		if ep := s.remotes[name]; ep.Active {
			out = append(out, ep)
		}
	}
	return out
}

func (s *Server) endpointStatuses() []api.EndpointStatus {
	out := []api.EndpointStatus{s.localEndpoint().EndpointStatus}
	s.endpointMu.RLock()
	defer s.endpointMu.RUnlock()
	for _, name := range slices.Sorted(maps.Keys(s.remotes)) {
		out = append(out, s.remotes[name].EndpointStatus)
	}
	return out
}

// EndpointHost resolves the live hostname for (box, port) on edge, for use
// as a proxy.Table.HostFunc.
func (s *Server) EndpointHost(edge, box, port string) (string, bool) {
	if edge == "" || edge == proxy.LocalEdge {
		return s.localEndpoint().hostFor(box, port)
	}
	s.endpointMu.RLock()
	ep, ok := s.remotes[edge]
	s.endpointMu.RUnlock()
	if !ok {
		return "", false
	}
	return ep.hostFor(box, port)
}

func (s *Server) attachEndpoint(r *http.Request) (any, error) {
	req, err := httpapi.Decode[api.EdgeAttach](r.Body)
	if err != nil {
		return nil, err
	}
	name := r.PathValue("name")
	if !conf.ValidName(name) || name == proxy.LocalEdge {
		return nil, fmt.Errorf("invalid endpoint name %q", name)
	}
	domain := strings.TrimSuffix(strings.ToLower(req.Domain), ".")
	if domain == "" {
		return nil, errors.New("endpoint domain is required")
	}
	s.endpointMu.Lock()
	if s.remotes == nil {
		s.remotes = map[string]endpoint{}
	}
	old := s.remotes[name]
	s.remotes[name] = endpoint{EndpointStatus: api.EndpointStatus{
		Name: name, Domain: domain, Active: true, Sessions: req.Sessions, RTT: req.RTT,
	}}
	s.endpointMu.Unlock()
	if old.Active && old.Domain == domain {
		return nil, nil // the connector repeats its attach every few seconds
	}
	slog.Info("endpoint attached", "name", name, "domain", domain)
	return nil, s.notifyRoutes()
}

func (s *Server) detachEndpoint(r *http.Request) (any, error) {
	name := r.PathValue("name")
	if name == proxy.LocalEdge {
		return nil, errors.New("cannot detach local endpoint")
	}
	s.endpointMu.Lock()
	if ep, ok := s.remotes[name]; ok {
		ep.Active, ep.Sessions, ep.RTT = false, 0, 0
		s.remotes[name] = ep
	}
	s.endpointMu.Unlock()
	slog.Info("endpoint detached", "name", name)
	return nil, s.notifyRoutes()
}

// each calls fn for those of rules that are from e, with the host that each is
// served at.
func (e endpoint) each(rules []core.Rule, fn func(r core.Rule, host string)) {
	for _, r := range rules {
		if r.From != (core.Ref{Kind: core.KindEndpoint, Name: e.Name}) {
			continue
		}
		if h, ok := e.hostFor(r.To.Name, r.Name); ok {
			fn(r, h)
		}
	}
}
