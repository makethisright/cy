// Package internalproxy serves exposed box ports over TLS inside each tenant's
// router netns, so boxes can reach exposition domains from /run/cyac/box.json
// without leaving their network or needing proxy tokens.
//
// Like cradle-dns, it runs unprivileged inside cradle-rt-<tenant> and reloads
// its per-tenant JSON table at most once a second. Each client sees only the
// exposed ports of boxes on its own network.
package internalproxy

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/localca"
)

// Dir is where per-tenant internal proxy tables live: on /run, world-readable.
// Tables contain only hostnames and box addresses/ports, never secrets.
const Dir = "/run/cradle-internal"

// Endpoint is an endpoint's domain and HTTPS port, as the daemon knows it.
type Endpoint struct {
	Name      string
	Domain    string
	HTTPSPort int // 0 means 443
}

// Port returns the endpoint's HTTPS port, defaulting to 443.
func (e Endpoint) Port() int {
	if e.HTTPSPort == 0 {
		return 443
	}
	return e.HTTPSPort
}

// Host returns the exposed hostname for box's port name at this endpoint.
func (e Endpoint) Host(box, name string) string {
	return strings.ToLower(name + "." + box + "." + e.Domain)
}

// HTTPSPorts returns the sorted unique HTTPS ports across endpoints.
func HTTPSPorts(endpoints []Endpoint) []int {
	seen := map[int]bool{}
	var out []int
	for _, e := range endpoints {
		p := e.Port()
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// FirewallPorts returns the sorted unique TCP ports the router should accept
// for the internal proxy: port 80 (HTTP redirect) plus each endpoint HTTPS port.
// Returns nil if endpoints is empty.
func FirewallPorts(endpoints []Endpoint) []int {
	if len(endpoints) == 0 {
		return nil
	}
	seen := map[int]bool{80: true}
	out := []int{80}
	for _, p := range HTTPSPorts(endpoints) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// Table is what one tenant's internal proxy serves.
type Table struct {
	Networks []Network `json:"networks,omitempty"`
}

// Network is the exposed hosts visible to clients in From.
type Network struct {
	From  netip.Prefix      `json:"from"`
	Hosts map[string]Target `json:"hosts"`
}

// Target is the box address and port behind an exposed hostname.
type Target struct {
	Addr      netip.Addr `json:"addr"`
	Port      int        `json:"port"`
	HTTPSPort int        `json:"https_port"`
}

// Path is the table file in dir for tenant.
func Path(dir, tenant string) string { return filepath.Join(dir, tenant+".json") }

// ExposedByNetwork maps each routed network's full name to the sorted list of
// exposed hostnames of boxes on that network.
func ExposedByNetwork(c *conf.Config, rules []core.Rule, endpoints []Endpoint) map[string][]string {
	if len(endpoints) == 0 || len(rules) == 0 {
		return nil
	}
	byName := endpointMap(endpoints)
	out := map[string][]string{}
	for _, r := range rules {
		if r.From.Kind != core.KindEndpoint {
			continue
		}
		e, ok := byName[r.From.Name]
		if !ok {
			continue
		}
		b := c.Boxes[r.To.Name]
		if b == nil || !b.Address.IsValid() {
			continue
		}
		n := c.Networks[b.Network]
		if n == nil || n.Sealed() {
			continue
		}
		out[b.Network] = append(out[b.Network], e.Host(r.To.Name, r.Name))
	}
	for netName, hosts := range out {
		slices.Sort(hosts)
		out[netName] = slices.Compact(hosts)
	}
	return out
}

// Build constructs tenant's internal proxy table from c, exposed rules, and
// endpoints. Only routed networks are included, and each network sees only its
// own boxes' exposed ports.
func Build(c *conf.Config, rules []core.Rule, endpoints []Endpoint, tenant string) Table {
	byName := endpointMap(endpoints)
	byNet := map[string]map[string]Target{}
	for _, r := range rules {
		if r.From.Kind != core.KindEndpoint || r.Tenant() != tenant {
			continue
		}
		e, ok := byName[r.From.Name]
		if !ok {
			continue
		}
		b := c.Boxes[r.To.Name]
		if b == nil || !b.Address.IsValid() {
			continue
		}
		n := c.Networks[b.Network]
		if n == nil || n.Sealed() {
			continue
		}
		if byNet[b.Network] == nil {
			byNet[b.Network] = map[string]Target{}
		}
		byNet[b.Network][e.Host(r.To.Name, r.Name)] = Target{
			Addr:      b.Address,
			Port:      r.To.Port,
			HTTPSPort: e.Port(),
		}
	}
	var t Table
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		n := c.Networks[name]
		if conf.TenantOf(name) != tenant || n.Sealed() {
			continue
		}
		hosts := byNet[name]
		if len(hosts) == 0 {
			continue
		}
		t.Networks = append(t.Networks, Network{From: n.Prefix(), Hosts: hosts})
	}
	return t
}

func endpointMap(endpoints []Endpoint) map[string]Endpoint {
	m := make(map[string]Endpoint, len(endpoints))
	for _, e := range endpoints {
		m[e.Name] = e
	}
	return m
}

// Write writes every router tenant's table file to dir.
func Write(c *conf.Config, rules []core.Rule, endpoints []Endpoint, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, tenant := range c.RouterTenants() {
		data, err := json.Marshal(Build(c, rules, endpoints, tenant))
		if err != nil {
			return err
		}
		if err := publish(Path(dir, tenant), data); err != nil {
			return err
		}
	}
	return nil
}

// ReadTable reads a tenant's table file.
func ReadTable(file string) (Table, error) {
	var t Table
	data, err := os.ReadFile(file)
	if err != nil {
		return t, err
	}
	return t, json.Unmarshal(data, &t)
}

func publish(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0o644)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Server serves internal HTTPS (and HTTP redirects) for one tenant's router.
type Server struct {
	File string
	CA   *localca.CA

	mu     sync.Mutex
	loaded time.Time
	table  Table

	proxyOnce sync.Once
	proxy     *httputil.ReverseProxy
}

func (s *Server) load() Table {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.loaded) < time.Second {
		return s.table
	}
	s.loaded, s.table = time.Now(), Table{}
	if t, err := ReadTable(s.File); err == nil {
		s.table = t
	}
	return s.table
}

func (s *Server) lookup(remoteAddr, host string) (Target, bool) {
	ip, ok := parseRemoteIP(remoteAddr)
	if !ok {
		return Target{}, false
	}
	h := strings.ToLower(strings.TrimSuffix(withoutPort(host), "."))
	if h == "" {
		return Target{}, false
	}
	t := s.load()
	for _, n := range t.Networks {
		if n.From.Contains(ip) {
			target, exists := n.Hosts[h]
			return target, exists
		}
	}
	return Target{}, false
}

// GetCertificate is a tls.Config.GetCertificate that issues a leaf certificate
// only if hello.ServerName is exposed on the client's network.
func (s *Server) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if hello.Conn == nil || hello.Conn.RemoteAddr() == nil {
		return nil, errors.New("internal proxy: missing client address")
	}
	if _, ok := s.lookup(hello.Conn.RemoteAddr().String(), hello.ServerName); !ok {
		return nil, fmt.Errorf("internal proxy: unknown host %q", hello.ServerName)
	}
	return s.CA.GetCertificate(hello)
}

func (s *Server) reverseProxy() *httputil.ReverseProxy {
	s.proxyOnce.Do(func() {
		s.proxy = &httputil.ReverseProxy{
			Transport: &http.Transport{
				Proxy:                 nil,
				DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				ExpectContinueTimeout: time.Second,
				IdleConnTimeout:       90 * time.Second,
				MaxIdleConnsPerHost:   16,
			},
			Rewrite: func(pr *httputil.ProxyRequest) {
				target := pr.In.Context().Value(targetKey{}).(Target)
				pr.SetURL(&url.URL{
					Scheme: "http",
					Host:   net.JoinHostPort(target.Addr.String(), strconv.Itoa(target.Port)),
				})
				pr.Out.Host = pr.In.Host
				pr.SetXForwarded()
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				slog.Warn("internal proxy upstream error", "host", r.Host, "error", err)
				http.Error(w, "box unavailable", http.StatusBadGateway)
			},
		}
	})
	return s.proxy
}

type targetKey struct{}

// HTTPSHandler returns the HTTP handler for a TLS listener on listenPort.
// If listenPort is 0, any target HTTPSPort is accepted.
func (s *Server) HTTPSHandler(listenPort int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target, ok := s.lookup(r.RemoteAddr, r.Host)
		if !ok || (listenPort > 0 && target.HTTPSPort != listenPort) {
			http.NotFound(w, r)
			return
		}
		// Lift read/write timeouts for WebSockets, SSE, and uploads.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Time{})
		s.reverseProxy().ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetKey{}, target)))
	})
}

// HTTPHandler redirects known exposed hosts on the client's network to HTTPS.
func (s *Server) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target, ok := s.lookup(r.RemoteAddr, r.Host)
		if !ok {
			http.NotFound(w, r)
			return
		}
		host := withoutPort(r.Host)
		if target.HTTPSPort != 0 && target.HTTPSPort != 443 {
			host = net.JoinHostPort(host, strconv.Itoa(target.HTTPSPort))
		}
		http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusFound)
	})
}

// Serve binds httpPort (if > 0) and each port in httpsPorts, calls onReady once
// all listeners are bound, and serves until ctx is canceled.
func (s *Server) Serve(ctx context.Context, httpsPorts []int, httpPort int, onReady func()) error {
	if s.CA == nil {
		return errors.New("internal proxy: missing CA")
	}
	s.CA.HostPolicy = func(context.Context, string) error { return nil }
	tlsCfg := &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: s.GetCertificate,
	}

	type running struct {
		srv *http.Server
		ln  net.Listener
		tls bool
	}
	var servers []running
	closeAll := func() {
		for _, r := range servers {
			_ = r.ln.Close()
		}
	}

	if httpPort > 0 {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", httpPort))
		if err != nil {
			closeAll()
			return err
		}
		servers = append(servers, running{
			srv: newHTTPServer(s.HTTPHandler()),
			ln:  ln,
		})
	}
	for _, p := range httpsPorts {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", p))
		if err != nil {
			closeAll()
			return err
		}
		srv := newHTTPServer(s.HTTPSHandler(p))
		srv.TLSConfig = tlsCfg
		servers = append(servers, running{srv: srv, ln: ln, tls: true})
	}

	if onReady != nil {
		onReady()
	}

	errCh := make(chan error, len(servers))
	for _, r := range servers {
		go func(r running) {
			var err error
			if r.tls {
				err = r.srv.ServeTLS(r.ln, "", "")
			} else {
				err = r.srv.Serve(r.ln)
			}
			if !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}(r)
	}

	var serveErr error
	select {
	case serveErr = <-errCh:
	case <-ctx.Done():
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, r := range servers {
		_ = r.srv.Shutdown(shutCtx)
	}
	return serveErr
}

func newHTTPServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}

func parseRemoteIP(remoteAddr string) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func withoutPort(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return hostport
	}
	return host
}
