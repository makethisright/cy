// Package proxy is the HTTP front door. It is closed by default: a request
// reaches a box only if its Host is one of the hosts of a box exposed with
// `cyac expose` (see Hosts), and it carries a token that covers that
// host: one for that named port, its box, or its tenant (see package
// token). A host exposed as public takes no token at all, and everything
// but the proxy's own credentials is the box's. The root domain itself
// gets a splash page.
//
// Browsers log in on the root domain (see rootLogin), which keeps the
// tokens they gave it in its own cookie and hands each host a one-time
// ticket for one that covers it; the host trades the ticket for a cookie
// of its own (see hostLogin). So one box or tenant token signs a browser
// into many hosts, while no cookie is ever shared between hosts.
//
// Every host sits under one root domain, so to a browser they are all the
// same site: cookies can be scoped to the root, and SameSite does nothing
// between boxes. The proxy can't make the root a public suffix, so it
// stands in for one where it can: it refuses cookie-authenticated requests
// that another host started (see fromElsewhere), keeps its own cookie on
// one host (__Host-), and keeps boxes' cookies on their own host too.
package proxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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
	"sync/atomic"
	"time"

	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/lease"
	"github.com/makethisright/cy/internal/token"
)

const (
	// cookieName's __Host- prefix makes browsers refuse it with a Domain,
	// so no other host can set or shadow it.
	cookieName = "__Host-cyac_token"
	// ownPrefix is the proxy's on every host: nothing under it reaches a
	// box, public or not.
	ownPrefix = "/__cyac/"
	loginPath = ownPrefix + "login"
)

// splash is what the bare root domain shows.
//
//go:embed splash.html
var splash []byte

// Endpoint names used in Route.Edges and token.Scope.Edges.
const (
	LocalEdge  = token.DefaultEdge
	RemoteEdge = "edge"
)

// Route exposes a box's named ports. Nothing is reachable without one.
type Route struct {
	// Ports maps names to ports in the box; see Hosts.
	Ports map[string]int `json:"ports,omitempty"`
	// Public names take no token: anyone may use them.
	Public map[string]bool `json:"public_ports,omitempty"`
	// Edges maps port names to endpoints ("local", "edge"); absent means ["local"].
	Edges map[string][]string `json:"edges,omitempty"`
}

// PortEdges returns the endpoints serving port name, defaulting to ["local"].
func (r Route) PortEdges(name string) []string {
	if edges := r.Edges[name]; len(edges) > 0 {
		return edges
	}
	return []string{LocalEdge}
}

// OnEdge reports whether port name is exposed on edge.
func (r Route) OnEdge(name, edge string) bool {
	if edge == "" {
		edge = LocalEdge
	}
	return slices.Contains(r.PortEdges(name), edge)
}

// Hosts returns the hosts box answers at under domain, with their ports:
// <name>.<box>.<domain> for each named port.
func Hosts(box, domain string, r Route) map[string]int {
	hosts := map[string]int{}
	for name, port := range r.Ports {
		hosts[Host(name, box, domain)] = port
	}
	return hosts
}

// Host is where port name of box answers: <name>.<box>.<domain>.
func Host(name, box, domain string) string {
	return strings.ToLower(name + "." + box + "." + domain)
}

// Target is where an exposed host goes: a named port on a box's own
// address.
type Target struct {
	Box    string
	Name   string // the port's name
	Addr   netip.AddrPort
	Public bool // takes no token
}

// Table is the daemon's list of exposed hosts, from the routes, the conf
// and the leases. The proxy only ever sees the hosts and the hashes of
// the tokens, and reaches a box by asking the daemon for a host (see
// ServeBroker), so it can't reach anything that isn't exposed.
type Table struct {
	Conf   string       // conf dir: where boxes come from
	Leases string       // lease dir: where their addresses come from (see package lease)
	Routes string       // route dir (see SaveRoute)
	Tokens *token.Store // what opens the hosts
	// Domain is the root domain; port p of box b answers at <p>.<b>.<Domain>.
	Domain string
	// Edge selects which endpoint this table serves; empty means LocalEdge.
	Edge string
	// HostFunc optionally resolves the hostname for (box, port). When nil or
	// returning ok=false, Host(port, box, Domain) is used (or <port>.<box>
	// if Domain is empty).
	HostFunc func(box, port string) (string, bool)

	reloadMu sync.Mutex // one Reload at a time, so an older read can't publish last
	mu       sync.RWMutex
	hosts    map[string]Target // by lowercased host
}

func (t *Table) edge() string {
	if t.Edge == "" {
		return LocalEdge
	}
	return t.Edge
}

func (t *Table) hostFor(box, port string) (string, bool) {
	if t.HostFunc != nil {
		if h, ok := t.HostFunc(box, port); ok && h != "" {
			return hostname(h), true
		}
		if t.edge() != LocalEdge {
			return "", false
		}
	}
	if t.Domain != "" {
		return Host(port, box, t.Domain), true
	}
	return strings.ToLower(port + "." + box), true
}

// Reload rebuilds the table from the routes and the conf. A route whose
// box is gone from the conf is kept on disk but not served.
func (t *Table) Reload() error {
	t.reloadMu.Lock()
	defer t.reloadMu.Unlock()
	c, _, err := conf.Load(t.Conf)
	if err != nil {
		return err
	}
	if err := lease.Read(t.Leases, c); err != nil {
		return err
	}
	saved, err := LoadRoutes(t.Routes)
	if err != nil {
		return err
	}
	edge := t.edge()
	hosts := map[string]Target{}
	for name, r := range saved {
		b := c.Boxes[name]
		if b == nil || !b.Address.IsValid() { // gone, or never started
			continue
		}
		for pname, port := range r.Ports {
			if !r.OnEdge(pname, edge) {
				continue
			}
			h, ok := t.hostFor(name, pname)
			if !ok {
				continue
			}
			hosts[h] = Target{Box: name, Name: pname, Addr: netip.AddrPortFrom(b.Address, uint16(port)), Public: r.Public[pname]}
		}
	}
	t.mu.Lock()
	t.hosts = hosts
	t.mu.Unlock()
	return nil
}

// Lookup returns where host goes, if it is exposed.
func (t *Table) Lookup(host string) (Target, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	tg, ok := t.hosts[hostname(host)]
	return tg, ok
}

// HostRecord is what the proxy knows of an exposed host: what it is, for
// matching tokens against, whether it takes none, and the port behind
// it, which keeps connections to an old port out of the pool when it
// changes.
type HostRecord struct {
	Tenant string `json:"tenant"`
	Box    string `json:"box"`
	Name   string `json:"name"`
	Public bool   `json:"public,omitempty"`
	Port   uint16 `json:"port"`
	Edge   string `json:"edge,omitempty"` // endpoint name; empty means LocalEdge
	Peer   string `json:"peer,omitempty"` // authenticated remote peer; empty for local
}

// Grant is what the proxy knows of a token: the hash of its secret, and
// what it opens until when.
type Grant struct {
	Hash string `json:"hash"`
	token.Scope
	Expires time.Time `json:"expires,omitzero"`
	Peer    string    `json:"peer,omitempty"` // authenticated remote peer; empty for local
}

// State is everything the proxy gets from the daemon.
type State struct {
	Edge   string                `json:"edge,omitempty"`
	Hosts  map[string]HostRecord `json:"hosts"`
	Grants []Grant               `json:"grants"`
}

// state returns every exposed host and every live token.
func (t *Table) state() (State, error) {
	st := State{Hosts: map[string]HostRecord{}}
	edge := t.edge()
	if edge != LocalEdge {
		st.Edge = edge
	}
	t.mu.RLock()
	for h, tg := range t.hosts {
		rec := HostRecord{Tenant: conf.TenantOf(tg.Box), Box: tg.Box, Name: tg.Name, Public: tg.Public, Port: tg.Addr.Port()}
		if edge != LocalEdge {
			rec.Edge = edge
		}
		st.Hosts[h] = rec
	}
	t.mu.RUnlock()
	if t.Tokens == nil {
		return st, nil
	}
	toks, err := t.Tokens.List()
	for _, tok := range toks {
		if tok.Live(time.Now()) && tok.ForEdge(edge) {
			st.Grants = append(st.Grants, Grant{Hash: token.Hash(tok.Secret), Scope: tok.Scope, Expires: tok.Expires})
		}
	}
	return st, err
}

// staleAfter is how long the proxy trusts the hosts it last got from the
// daemon: a few missed refreshes, so a token the daemon revoked can't
// outlive a daemon that stopped answering.
const staleAfter = 15 * time.Second

// Backend supplies the proxy with exposed hosts, live token grants, and
// connections to exposed ports.
type Backend interface {
	State(ctx context.Context) (State, error)
	Dial(ctx context.Context, host string, port uint16) (net.Conn, error)
}

// Server is the proxy. It runs as its own unprivileged user, on no box's
// network: Backend tells it the exposed hosts and hands it connections to
// them.
type Server struct {
	Domain  string  // the root domain
	Backend Backend // supplies routes, grants, and box connections

	refreshMu sync.Mutex
	tried     time.Time // last refresh
	mu        sync.RWMutex
	fresh     time.Time             // last successful refresh
	hosts     map[string]HostRecord // by lowercased host
	grants    map[string][]Grant    // by hash

	ticketMu sync.Mutex
	tickets  map[string]ticket // see hop

	once      sync.Once
	transport atomic.Pointer[http.Transport]
	// dial connects to an exposed host's port; the broker unless a test
	// says.
	dial func(ctx context.Context, host string, port uint16) (net.Conn, error)
}

// Refresh fetches the exposed hosts from the backend.
func (s *Server) Refresh() error {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	return s.refresh()
}

func (s *Server) refresh() error {
	if s.Backend == nil {
		return nil
	}
	s.tried = time.Now()
	st, err := s.Backend.State(context.Background())
	if err != nil {
		return err
	}
	s.setState(st, s.tried)
	return nil
}

func (s *Server) setState(st State, fresh time.Time) {
	grants := make(map[string][]Grant, len(st.Grants))
	for _, g := range st.Grants {
		grants[g.Hash] = append(grants[g.Hash], g)
	}
	s.mu.Lock()
	changed := targetsChanged(s.hosts, st.Hosts)
	s.hosts, s.grants, s.fresh = st.Hosts, grants, fresh
	s.mu.Unlock()
	if changed {
		if tr := s.transport.Load(); tr != nil {
			tr.CloseIdleConnections()
		}
	}
}

func targetsChanged(old, cur map[string]HostRecord) bool {
	for h, o := range old {
		n, ok := cur[h]
		if !ok || o.Box != n.Box || o.Name != n.Name || o.Port != n.Port || o.Edge != n.Edge || o.Peer != n.Peer {
			return true
		}
	}
	return false
}

// LoadRoutes reads the routes in dir, one <box>.json each.
func LoadRoutes(dir string) (map[string]Route, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	routes := map[string]Route{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var r Route
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		routes[strings.TrimSuffix(filepath.Base(f), ".json")] = r
	}
	return routes, nil
}

// SaveRoute stores box name's route in dir, or removes it if r is nil.
func SaveRoute(dir, name string, r *Route) error {
	if !conf.ValidFullName(name) {
		return fmt.Errorf("invalid box name %q", name)
	}
	path := filepath.Join(dir, name+".json")
	if r == nil {
		return os.Remove(path)
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func hostname(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(host)
}

func (s *Server) isRoot(host string) bool {
	return hostname(host) == strings.ToLower(s.Domain)
}

// lookup returns host, if it is exposed.
func (s *Server) lookup(host string) (h HostRecord, ok bool) {
	host = hostname(host)
	s.cached(func() { h, ok = s.hosts[host] }, &ok)
	return h, ok
}

// grant returns the live token tok, if it covers h (or anything, if h
// is nil).
func (s *Server) grant(h *HostRecord, tok string) (g Grant, ok bool) {
	if tok == "" {
		return g, false
	}
	hash := token.Hash(tok)
	s.cached(func() {
		now := time.Now()
		for _, cand := range s.grants[hash] {
			if !cand.Expires.IsZero() && !now.Before(cand.Expires) {
				continue
			}
			if h == nil || (cand.Covers(h.Tenant, h.Box, h.Name) && cand.ForEdge(h.Edge) && cand.Peer == h.Peer) {
				g, ok = cand, true
				return
			}
		}
	}, &ok)
	return g, ok
}

// cached runs find on what the proxy last heard from the daemon, if that
// isn't stale. A host or token find misses (*ok false) may be new since,
// so it asks the daemon again, at most once a second, and finds again.
func (s *Server) cached(find func(), ok *bool) {
	try := func() {
		s.mu.RLock()
		defer s.mu.RUnlock()
		*ok = false
		if s.Backend == nil || time.Since(s.fresh) <= staleAfter {
			find()
		}
	}
	if try(); *ok || s.Backend == nil {
		return
	}
	s.refreshMu.Lock()
	if time.Since(s.tried) > time.Second {
		if err := s.refresh(); err != nil {
			log.Printf("proxy: %v", err)
		}
	}
	s.refreshMu.Unlock()
	try()
}

type dialHostKey struct{}

type dialTargetKey struct{}

type dialTarget struct {
	peer string
	edge string
}

// DialTarget returns the authenticated (peer, edge) that authorized the
// request being dialed, if present in ctx.
func DialTarget(ctx context.Context) (peer, edge string, ok bool) {
	t, ok := ctx.Value(dialTargetKey{}).(dialTarget)
	return t.peer, t.edge, ok
}

// poolHost returns a normalization-stable synthetic host key for
// http.Transport's connection pool that binds reuse to (Peer, Edge, Box, Name,
// host), preventing a reassigned or taken-over host from reusing a connection
// to a different box or backend.
func poolHost(host string, h HostRecord) string {
	if h.Box == "" && h.Name == "" && h.Edge == "" && h.Peer == "" {
		return host
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s|%d:%s|%d:%s|%d:%s", len(h.Peer), h.Peer, len(h.Edge), h.Edge, len(h.Box), h.Box, len(h.Name), h.Name)))
	return hex.EncodeToString(sum[:16]) + "." + host
}

// boxTransport reaches boxes through connections the daemon opens. Boxes
// are local, so connecting is quick or not happening. Nothing else has a
// limit: a box may hold a long poll open before it answers, and the
// request ends when the client goes away.
func (s *Server) boxTransport() *http.Transport {
	s.once.Do(func() {
		dial := s.dial
		if dial == nil {
			dial = s.Backend.Dial
		}
		s.transport.Store(&http.Transport{
			Proxy: nil, // never an outbound proxy from the environment
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				if realHost, ok := ctx.Value(dialHostKey{}).(string); ok && realHost != "" {
					host = realHost
				}
				p, err := strconv.ParseUint(port, 10, 16)
				if err != nil {
					return nil, err
				}
				return dial(ctx, host, uint16(p))
			},
			ExpectContinueTimeout: time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   16,
		})
	})
	return s.transport.Load()
}

// HostPolicy only lets ACME issue certificates for the root domain and
// exposed hosts.
func (s *Server) HostPolicy(_ context.Context, host string) error {
	if _, ok := s.lookup(host); !ok && !s.isRoot(host) {
		return errors.New("unknown host")
	}
	return nil
}

// KnownNamesOnly wraps getCert so that a handshake without a server name,
// or for one HostPolicy refuses, ends in an unrecognized_name alert
// (RFC 6066, section 3). crypto/tls sends that alert when GetCertificate
// returns no certificate and no error, and the config has no
// Certificates of its own; for any error it sends internal_error.
func (s *Server) KnownNamesOnly(getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if hello.ServerName == "" || s.HostPolicy(hello.Context(), hello.ServerName) != nil {
			return nil, nil
		}
		return getCert(hello)
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Opt every host out of document.domain and into its own agent cluster.
	w.Header().Set("Origin-Agent-Cluster", "?1")
	if s.isRoot(r.Host) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(splash)
		case loginPath:
			s.rootLogin(w, r)
		default:
			http.NotFound(w, r)
		}
		return
	}
	h, ok := s.lookup(r.Host)
	if !ok {
		http.NotFound(w, r)
		return
	}

	if strings.HasPrefix(r.URL.Path, ownPrefix) {
		if r.URL.Path == loginPath && !h.Public {
			s.hostLogin(w, r, h)
			return
		}
		http.NotFound(w, r)
		return
	}
	if h.Public {
		// A token of ours in Authorization still isn't the box's. The
		// server's timeouts stay: anyone may send these requests.
		s.forward(w, r, h, authToken(r, func(t string) bool { _, ok := s.grant(nil, t); return ok }))
		return
	}

	// A header that isn't a token for this host is the app's own.
	valid := func(tok string) bool { _, ok := s.grant(&h, tok); return ok }
	tok, src := tokenFrom(r, valid)
	// Any token of ours in Authorization is the proxy's, even one for
	// other hosts, which this box mustn't see.
	ours := src == fromBasic || src == fromBearer || authToken(r, func(t string) bool { _, ok := s.grant(nil, t); return ok })
	if !valid(tok) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="cyac"`)
		if wantsPage(r) {
			s.toRoot(w, r, url.Values{"to": {hostname(r.Host)}, "next": {r.URL.RequestURI()}})
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	// Browsers add the cookie, and remembered basic auth, to requests from
	// any host under the root, box or not; only this host's own pages may
	// use them. A bearer token is never added for you.
	if (src == fromCookie || src == fromBasic) && fromElsewhere(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	// The server's read and write timeouts are for clients without a
	// token.
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Time{})
	rc.SetWriteDeadline(time.Time{})
	s.forward(w, r, h, ours)
}

// forward passes r on to host h, without our credentials: the cookie,
// our headers, and Authorization if ours says it holds one of our tokens.
func (s *Server) forward(w http.ResponseWriter, r *http.Request, h HostRecord, ours bool) {
	rp := &httputil.ReverseProxy{
		Transport: s.boxTransport(),
		Rewrite: func(pr *httputil.ProxyRequest) {
			// The transport asks the daemon for this host and port (see
			// ServeBroker), and poolHost + port keys its connection pool.
			host := hostname(pr.In.Host)
			ctx := context.WithValue(pr.Out.Context(), dialHostKey{}, host)
			ctx = context.WithValue(ctx, dialTargetKey{}, dialTarget{peer: h.Peer, edge: h.Edge})
			pr.Out = pr.Out.WithContext(ctx)
			pr.SetURL(&url.URL{Scheme: "http", Host: net.JoinHostPort(poolHost(host, h), strconv.Itoa(int(h.Port)))})
			pr.Out.Host = pr.In.Host // apps see the public hostname
			pr.SetXForwarded()
			for k := range pr.Out.Header {
				if strings.HasPrefix(http.CanonicalHeaderKey(k), "X-Cyac-") {
					pr.Out.Header.Del(k)
				}
			}
			// Our credentials are for the proxy, not the box. An
			// Authorization header that isn't one of our tokens is the app's.
			pr.Out.Header.Del(exeHeader)
			if ours {
				pr.Out.Header.Del("Authorization")
			}
			stripCookies(pr.Out, cookieName)
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Origin-Agent-Cluster") // ours is already set
			// What we let through depends on fetch metadata, so a browser
			// mustn't hand a sibling what it cached for this host's pages.
			resp.Header.Add("Vary", "Sec-Fetch-Site, Sec-Fetch-Mode, Sec-Fetch-Dest")
			for i, c := range resp.Header["Set-Cookie"] {
				resp.Header["Set-Cookie"][i] = hostOnly(c)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("proxy %s: %v", r.Host, err)
			boxUnavailable(w, r)
		},
	}
	rp.ServeHTTP(w, r)
}

// rootLogin is the root domain's login: it takes a token from a link
// (GET ?token=, as `cyac token` prints) or the token page's form (POST),
// keeps it in the root's cookie, and sends the browser on to host to
// (with a ticket, see hop) if any token it has covers to. Without one, it
// shows the token page.
func (s *Server) rootLogin(w http.ResponseWriter, r *http.Request) {
	q, ok := loginForm(w, r)
	if !ok {
		return
	}
	tok, to, next := q.Get("token"), hostname(q.Get("to")), localPath(q.Get("next"))
	var h *HostRecord // nil: no host to go to, and any live token will do
	if to != "" {
		e, ok := s.lookup(to)
		if !ok {
			http.Error(w, "unknown host", http.StatusNotFound)
			return
		}
		if e.Public { // takes no token: no ticket for the box to see
			http.Redirect(w, r, "https://"+to+next, http.StatusSeeOther)
			return
		}
		h = &e
	}
	have := rootTokens(r)
	if tok != "" {
		if _, ok := s.grant(h, tok); !ok {
			askToken(w, r, to, next, true)
			return
		}
		have = slices.DeleteFunc(have, func(t string) bool { _, ok := s.grant(nil, t); return !ok || t == tok })
		have = append([]string{tok}, have...)[:min(len(have)+1, maxRootTokens)]
		setCookie(w, strings.Join(have, "."), cookieAge)
	}
	if to == "" {
		if tok == "" { // opened by hand: ask
			askToken(w, r, "", next, false)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	for _, t := range have {
		if _, ok := s.grant(h, t); ok {
			s.hop(w, r, to, t, next)
			return
		}
	}
	askToken(w, r, to, next, false)
}

// maxRootTokens is how many tokens the root's cookie keeps, newest first.
const maxRootTokens = 8

// cookieAge is how long a login lasts at most; a token that expires
// sooner takes its cookies with it.
const cookieAge = 30 * 24 * time.Hour

// rootTokens returns the tokens in the root's cookie. Tokens are base32,
// so dots can't be in them.
func rootTokens(r *http.Request) []string {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return nil
	}
	return strings.Split(c.Value, ".")
}

// A ticket lets host to set its own cookie for a token the root has: the
// token itself never goes in a URL. It works once, for a minute.
type ticket struct {
	host, tok string
	exp       time.Time
}

func (s *Server) hop(w http.ResponseWriter, r *http.Request, to, tok, next string) {
	id := rand.Text()
	now := time.Now()
	s.ticketMu.Lock()
	if s.tickets == nil {
		s.tickets = map[string]ticket{}
	}
	maps.DeleteFunc(s.tickets, func(_ string, t ticket) bool { return now.After(t.exp) })
	s.tickets[id] = ticket{host: to, tok: tok, exp: now.Add(time.Minute)}
	s.ticketMu.Unlock()
	u := url.URL{Scheme: "https", Host: to, Path: loginPath, RawQuery: url.Values{"ticket": {id}, "next": {next}}.Encode()}
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

// hostLogin is a host's end of the login: it trades a ticket from the
// root (see hop) for this host's own cookie. Anything else goes to the
// root's login, which is where tokens are given.
func (s *Server) hostLogin(w http.ResponseWriter, r *http.Request, h HostRecord) {
	q, ok := loginForm(w, r)
	if !ok {
		return
	}
	host := hostname(r.Host)
	id := q.Get("ticket")
	if id == "" {
		s.toRoot(w, r, url.Values{"to": {host}, "next": {q.Get("next")}})
		return
	}
	s.ticketMu.Lock()
	t, ok := s.tickets[id]
	delete(s.tickets, id)
	s.ticketMu.Unlock()
	// The token may have gone since the root handed the ticket out.
	g, live := s.grant(&h, t.tok)
	if !ok || t.host != host || time.Now().After(t.exp) || !live {
		s.toRoot(w, r, url.Values{"to": {host}, "next": {q.Get("next")}})
		return
	}
	age := cookieAge
	if !g.Expires.IsZero() {
		age = min(age, time.Until(g.Expires))
	}
	setCookie(w, t.tok, age)
	http.Redirect(w, r, localPath(q.Get("next")), http.StatusSeeOther)
}

// loginForm returns the login's parameters: the query of a GET, or the
// form of a POST. Only top-level navigations and this origin's own pages
// may log in; a page elsewhere could otherwise sign the browser in with a
// token of its choosing, or log it in inside a frame.
func loginForm(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	if fromElsewhere(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return nil, false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return r.URL.Query(), true
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return nil, false
		}
		return r.PostForm, true
	}
	w.Header().Set("Allow", "GET, HEAD, POST")
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return nil, false
}

// LoginURL is a link that logs a browser in with tok on the root domain,
// and goes on to host to, unless that's empty.
func LoginURL(domain, tok, to string) string {
	q := url.Values{"token": {tok}}
	if to != "" {
		q.Set("to", to)
	}
	return (&url.URL{Scheme: "https", Host: strings.ToLower(domain), Path: loginPath, RawQuery: q.Encode()}).String()
}

// toRoot sends the browser to the root's login with q, minus what's empty.
func (s *Server) toRoot(w http.ResponseWriter, r *http.Request, q url.Values) {
	for k, v := range q {
		if len(v) == 0 || v[0] == "" {
			delete(q, k)
		}
	}
	u := url.URL{Scheme: "https", Host: strings.ToLower(s.Domain), Path: loginPath, RawQuery: q.Encode()}
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

func setCookie(w http.ResponseWriter, value string, age time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: value, Path: "/", MaxAge: max(int(age.Seconds()), 1),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
}

// Where a token came from. Browsers add the cookie and remembered basic
// auth for you; bearer tokens and our own headers they never do.
const (
	fromCookie = iota
	fromBasic  // Authorization: Basic
	fromBearer // Authorization: Bearer
	fromHeader // X-Cyac-Authorization or X-Exedev-Authorization
)

// The headers that carry only our token, so Authorization can stay the
// app's: ours, and exe.dev's, so clients written for it work unchanged.
const (
	cyacHeader = "X-Cyac-Authorization"
	exeHeader  = "X-Exedev-Authorization"
)

// tokenFrom finds the token for a host: a bearer token in
// X-Cyac-Authorization or X-Exedev-Authorization, else a bearer token or
// basic-auth password in Authorization if valid says it opens the host
// (otherwise it belongs to the app), else the cookie.
func tokenFrom(r *http.Request, valid func(string) bool) (tok string, src int) {
	for _, k := range []string{cyacHeader, exeHeader} {
		if v := r.Header.Get(k); v != "" {
			if b, ok := bearer(v); ok {
				v = b
			}
			return v, fromHeader
		}
	}
	if v, ok := bearer(r.Header.Get("Authorization")); ok && valid(v) {
		return v, fromBearer
	}
	if _, pw, ok := r.BasicAuth(); ok && valid(pw) {
		return pw, fromBasic
	}
	if c, err := r.Cookie(cookieName); err == nil {
		return c.Value, fromCookie
	}
	return "", fromCookie
}

// bearer returns the token of a Bearer authorization; the scheme's name
// is case-insensitive.
func bearer(v string) (string, bool) {
	scheme, tok, ok := strings.Cut(v, " ")
	return strings.TrimSpace(tok), ok && strings.EqualFold(scheme, "Bearer")
}

// authToken reports whether any Authorization header holds a token valid
// says is one, as a bearer token or basic-auth password.
func authToken(r *http.Request, valid func(string) bool) bool {
	for _, v := range r.Header.Values("Authorization") {
		if b, ok := bearer(v); ok && valid(b) {
			return true
		}
		one := http.Request{Header: http.Header{"Authorization": {v}}}
		if _, pw, ok := one.BasicAuth(); ok && valid(pw) {
			return true
		}
	}
	return false
}

// fromElsewhere reports whether a page on another origin started r, such
// as another box's page fetching from or opening a websocket to this one.
// A link or redirect from elsewhere may still open a page here, but not
// inside a frame.
func fromElsewhere(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return false
	case "":
		// Not a browser, or one too old to say: go by Origin, which
		// browsers send with websockets and anything but GET and HEAD.
		o := r.Header.Get("Origin")
		if o == "" {
			return false
		}
		u, err := url.Parse(o)
		return err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, r.Host)
	default:
		safe := r.Method == http.MethodGet || r.Method == http.MethodHead
		return !safe || r.Header.Get("Sec-Fetch-Mode") != "navigate" ||
			r.Header.Get("Sec-Fetch-Dest") != "document"
	}
}

// hostOnly drops the Domain attribute from a Set-Cookie value, so a box
// can't set cookies for its siblings or the root.
func hostOnly(setCookie string) string {
	parts := strings.Split(setCookie, ";")
	kept := parts[:1]
	for _, p := range parts[1:] {
		name, _, _ := strings.Cut(p, "=")
		if !strings.EqualFold(strings.TrimSpace(name), "domain") {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, ";")
}

func stripCookies(r *http.Request, names ...string) {
	cookies := r.Cookies()
	r.Header.Del("Cookie")
	for _, c := range cookies {
		if !slices.Contains(names, c.Name) {
			r.AddCookie(c)
		}
	}
}
