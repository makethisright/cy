package server

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/proxy"
)

type endpoint struct {
	api.EndpointStatus
}

func (e endpoint) hostFor(box, port string) (string, bool) {
	if !e.Active {
		return "", false
	}
	if h := e.Hosts[box+"/"+port]; h != "" {
		return h, true
	}
	if e.Domain != "" {
		return proxy.Host(port, box, e.Domain), true
	}
	return "", false
}

func (s *Server) localEndpoint() endpoint {
	d := strings.TrimSuffix(strings.ToLower(s.Domain), ".")
	return endpoint{api.EndpointStatus{Name: proxy.LocalEdge, Domain: d, Active: d != ""}}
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
		st := s.remotes[name].EndpointStatus
		if len(st.Hosts) > 0 {
			st.Hosts = maps.Clone(st.Hosts)
		}
		out = append(out, st)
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
	req, err := decodeJSON[api.EdgeAttach](r.Body)
	if err != nil {
		return nil, err
	}
	return nil, s.AttachEndpoint(r.PathValue("name"), req)
}

// AttachEndpoint registers or updates remote endpoint name.
func (s *Server) AttachEndpoint(name string, req api.EdgeAttach) error {
	if !conf.ValidName(name) || name == proxy.LocalEdge {
		return fmt.Errorf("invalid endpoint name %q", name)
	}
	domain := strings.TrimSuffix(strings.ToLower(req.Domain), ".")
	if domain == "" {
		return errors.New("endpoint domain is required")
	}
	hosts := make(map[string]string, len(req.Hosts))
	seen := make(map[string]bool, len(req.Hosts))
	for k, v := range req.Hosts {
		v = strings.TrimSuffix(strings.ToLower(v), ".")
		if v == "" {
			return fmt.Errorf("empty host for %q", k)
		}
		if seen[v] {
			return fmt.Errorf("host %q is assigned to more than one port", v)
		}
		seen[v] = true
		hosts[k] = v
	}
	s.endpointMu.Lock()
	if s.remotes == nil {
		s.remotes = map[string]endpoint{}
	}
	s.remotes[name] = endpoint{api.EndpointStatus{
		Name: name, Domain: domain, Active: true, Hosts: hosts, Sessions: req.Sessions, RTT: req.RTT,
	}}
	s.endpointMu.Unlock()
	slog.Info("endpoint attached", "name", name, "domain", domain, "hosts", len(hosts))
	return s.notifyRoutes()
}

func (s *Server) detachEndpoint(r *http.Request) (any, error) {
	return nil, s.DetachEndpoint(r.PathValue("name"))
}

// DetachEndpoint marks remote endpoint name inactive.
func (s *Server) DetachEndpoint(name string) error {
	if name == proxy.LocalEdge {
		return errors.New("cannot detach local endpoint")
	}
	s.endpointMu.Lock()
	if ep, ok := s.remotes[name]; ok {
		ep.Active, ep.Hosts, ep.Sessions, ep.RTT = false, nil, 0, 0
		s.remotes[name] = ep
	}
	s.endpointMu.Unlock()
	slog.Info("endpoint detached", "name", name)
	return s.notifyRoutes()
}

func forRouteHosts(ep endpoint, box string, r proxy.Route, fn func(portName, host string)) {
	for _, n := range slices.Sorted(maps.Keys(r.Ports)) {
		if !r.OnEdge(n, ep.Name) {
			continue
		}
		if h, ok := ep.hostFor(box, n); ok && h != "" {
			fn(n, h)
		}
	}
}
