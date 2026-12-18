package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/proxy"
)

func validEdge(name string) bool {
	return conf.ValidName(name)
}

// Endpoint is a proxy serving exposed ports under a root domain: either
// the local proxy or an attached remote edge.
type Endpoint interface {
	Name() string
	Domain() string
	Active() bool
	HostFor(box, port string) (string, bool)
}

// LocalEndpoint is the host's own cyac proxy.
type LocalEndpoint struct {
	domain string
}

func (e *LocalEndpoint) Name() string   { return proxy.LocalEdge }
func (e *LocalEndpoint) Domain() string { return e.domain }
func (e *LocalEndpoint) Active() bool   { return e.domain != "" }
func (e *LocalEndpoint) HostFor(box, port string) (string, bool) {
	if e.domain == "" {
		return "", false
	}
	return proxy.Host(port, box, e.domain), true
}

// RemoteEndpoint is a dynamically attached remote edge proxy.
type RemoteEndpoint struct {
	mu       sync.RWMutex
	name     string
	domain   string
	active   bool
	hosts    map[string]string // "<box>/<port>" -> assigned hostname
	sessions int
	rtt      time.Duration
}

func (e *RemoteEndpoint) Name() string { return e.name }

func (e *RemoteEndpoint) Domain() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.domain
}

func (e *RemoteEndpoint) Active() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.active
}

func (e *RemoteEndpoint) HostFor(box, port string) (string, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if !e.active {
		return "", false
	}
	if h, ok := e.hosts[box+"/"+port]; ok && h != "" {
		return strings.ToLower(h), true
	}
	if e.domain != "" {
		return proxy.Host(port, box, e.domain), true
	}
	return "", false
}

func (e *RemoteEndpoint) status() api.EndpointStatus {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var hosts map[string]string
	if len(e.hosts) > 0 {
		hosts = maps.Clone(e.hosts)
	}
	return api.EndpointStatus{
		Name:     e.name,
		Domain:   e.domain,
		Active:   e.active,
		Hosts:    hosts,
		Sessions: e.sessions,
		RTT:      e.rtt,
	}
}

// EndpointRegistry tracks the local endpoint and any dynamically attached
// remote edges.
type EndpointRegistry struct {
	mu      sync.RWMutex
	local   *LocalEndpoint
	remotes map[string]*RemoteEndpoint
}

// NewEndpointRegistry creates a registry with the local proxy endpoint.
func NewEndpointRegistry(localDomain string) *EndpointRegistry {
	return &EndpointRegistry{
		local:   &LocalEndpoint{domain: strings.TrimSuffix(strings.ToLower(localDomain), ".")},
		remotes: map[string]*RemoteEndpoint{},
	}
}

// Attach marks remote endpoint name active with req's domain and assigned
// hostnames.
func (r *EndpointRegistry) Attach(name string, req api.EdgeAttach) error {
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
	r.mu.Lock()
	ep, ok := r.remotes[name]
	if !ok {
		ep = &RemoteEndpoint{name: name}
		r.remotes[name] = ep
	}
	r.mu.Unlock()

	ep.mu.Lock()
	ep.domain = domain
	ep.active = true
	ep.hosts = hosts
	ep.sessions = req.Sessions
	ep.rtt = req.RTT
	ep.mu.Unlock()
	return nil
}

// Detach marks remote endpoint name inactive and clears its live hosts.
func (r *EndpointRegistry) Detach(name string) bool {
	if name == proxy.LocalEdge {
		return false
	}
	r.mu.RLock()
	ep, ok := r.remotes[name]
	r.mu.RUnlock()
	if !ok {
		return false
	}
	ep.mu.Lock()
	was := ep.active
	ep.active = false
	ep.hosts = nil
	ep.sessions = 0
	ep.rtt = 0
	ep.mu.Unlock()
	return was
}

// Get returns the named endpoint if registered.
func (r *EndpointRegistry) Get(name string) (Endpoint, bool) {
	if name == "" || name == proxy.LocalEdge {
		return r.local, true
	}
	r.mu.RLock()
	ep, ok := r.remotes[name]
	r.mu.RUnlock()
	return ep, ok
}

// Active returns all currently active endpoints, local first and remotes
// sorted by name.
func (r *EndpointRegistry) Active() []Endpoint {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []Endpoint
	if r.local.Active() {
		out = append(out, r.local)
	}
	for _, name := range slices.Sorted(maps.Keys(r.remotes)) {
		if ep := r.remotes[name]; ep.Active() {
			out = append(out, ep)
		}
	}
	return out
}

// Statuses returns the status of every registered endpoint.
func (r *EndpointRegistry) Statuses() []api.EndpointStatus {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := []api.EndpointStatus{{
		Name:   r.local.Name(),
		Domain: r.local.Domain(),
		Active: r.local.Active(),
	}}
	for _, name := range slices.Sorted(maps.Keys(r.remotes)) {
		out = append(out, r.remotes[name].status())
	}
	return out
}

// Endpoints returns the server's endpoint registry, creating one from
// s.Domain if none was configured.
func (s *Server) Endpoints() *EndpointRegistry {
	s.endpointMu.Lock()
	defer s.endpointMu.Unlock()
	if s.endpoints == nil {
		s.endpoints = NewEndpointRegistry(s.Domain)
	}
	return s.endpoints
}

// EndpointHost resolves the live hostname for (box, port) on edge, for use
// as a proxy.Table.HostFunc.
func (s *Server) EndpointHost(edge, box, port string) (string, bool) {
	ep, ok := s.Endpoints().Get(edge)
	if !ok || !ep.Active() {
		return "", false
	}
	return ep.HostFor(box, port)
}

func (s *Server) listEndpoints(w http.ResponseWriter, _ *http.Request) {
	reply(w, s.Endpoints().Statuses(), nil)
}

func (s *Server) attachEndpoint(w http.ResponseWriter, r *http.Request) {
	var req api.EdgeAttach
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		reply(w, nil, err)
		return
	}
	name := r.PathValue("name")
	if err := s.Endpoints().Attach(name, req); err != nil {
		reply(w, nil, err)
		return
	}
	slog.Info("endpoint attached", "name", name, "domain", req.Domain, "hosts", len(req.Hosts))
	var err error
	if s.RoutesChanged != nil {
		err = s.RoutesChanged()
	}
	go s.SyncBoxFiles()
	reply(w, struct{}{}, err)
}

func (s *Server) detachEndpoint(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == proxy.LocalEdge {
		reply(w, nil, errors.New("cannot detach local endpoint"))
		return
	}
	s.Endpoints().Detach(name)
	slog.Info("endpoint detached", "name", name)
	var err error
	if s.RoutesChanged != nil {
		err = s.RoutesChanged()
	}
	go s.SyncBoxFiles()
	reply(w, struct{}{}, err)
}
