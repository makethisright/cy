// Package dns is a gateway's resolver. It runs inside the gateway's
// netns as an unprivileged user and listens on port 53 of every leg, so
// a box asks its router (.1) and a service asks the gateway end of its
// link; nothing on the host is involved. It answers for <name>.cyac.internal
// from the names each client may see (a box its own network's boxes and
// services, a service those of every network that attaches it), and
// forwards every other question to the gateway's resolver. Forwarded queries leave by
// the gateway's own route (its uplink or its tunnel), like any other
// traffic from the netns.
//
// The resolver can't read the conf (it is root's, and holds more than
// names), so `cyac run start` writes each gateway's zone to a file the
// resolver rereads: a name follows the conf as of the last start of any
// object.
package dns

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"log"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/render"
)

// Dir is where zone files live: on /run, world-readable, one per gateway.
const Dir = "/run/cyac-dns"

// DefaultUpstreams are the resolvers for a gateway without DNS=, in the
// order they are tried.
var DefaultUpstreams = render.DefaultDNS

// inFlight caps concurrent UDP queries and concurrent TCP connections
// separately, so idle TCP connections cannot starve UDP resolution.
// udpPerClient and tcpPerClient are how many of them one source address
// can have.
const (
	inFlight     = 256
	udpPerClient = 32
	tcpPerClient = 16
)

// Zone is what one gateway's resolver knows.
type Zone struct {
	Upstreams []string        `json:"upstreams"` // a gateway's; a router has Exits
	Clients   []Client        `json:"clients"`
	Exits     map[string]Exit `json:"exits,omitempty"`
}

// Exit is a way out for queries: the resolvers to ask, in order, and the
// address to ask them from, which picks the route. An invalid Source
// leaves that to the kernel.
type Exit struct {
	Upstreams []string   `json:"upstreams"`
	Source    netip.Addr `json:"source"`
}

// Client is who may ask, by source address (which the bridge pins), and
// what they see. Anyone else is refused. Names are fully qualified and
// lower case.
type Client struct {
	From   netip.Prefix          `json:"from"`
	Names  map[string]netip.Addr `json:"names"`
	Mapped map[string]Mapped     `json:"mapped,omitempty"`
	// Default is the exit for every other name. Without one, a router
	// refuses them.
	Default string `json:"default,omitempty"`
}

// Mapped is a name routed to an exit. Its answer is always VIP, which the
// router translates to the name's real address, as seen through Exit.
type Mapped struct {
	VIP  netip.Addr `json:"vip"`
	Exit string     `json:"exit"`
}

// ZoneFor builds g's zone from the conf: every network behind g sees its
// own boxes and services, and every service behind g sees the names of
// all the networks that attach it. A service that shares several of
// those networks with another resolves to its address in the first of
// them (in name order).
func ZoneFor(c *conf.Config, g *conf.Gateway) Zone {
	z := Zone{Upstreams: DefaultUpstreams}
	if g.DNS != "" {
		z.Upstreams = []string{g.DNS}
	}
	names := func(n *conf.Network, into map[string]netip.Addr) {
		// A network's members are all of its tenant, so they go by their
		// names within it: a tenant never sees another's names.
		add := func(full string, addr netip.Addr) {
			name := conf.NameOf(full) + "." + zone
			if _, ok := into[name]; !ok {
				into[name] = addr
			}
		}
		for _, name := range slices.Sorted(maps.Keys(c.Boxes)) {
			if b := c.Boxes[name]; b.Network == n.Name {
				add(name, b.Address)
			}
		}
		for _, name := range n.Services {
			add(name, c.Services[name].AddressIn(n))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		if n := c.Networks[name]; n.Gateway == g.Name {
			cl := Client{From: n.Prefix(), Names: map[string]netip.Addr{}}
			names(n, cl.Names)
			z.Clients = append(z.Clients, cl)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		if s := c.Services[name]; s.Gateway == g.Name {
			_, end := s.Link()
			cl := Client{From: netip.PrefixFrom(end.Addr(), 32), Names: map[string]netip.Addr{}}
			for _, n := range c.AttachedBy(name) {
				names(c.Networks[n], cl.Names)
			}
			z.Clients = append(z.Clients, cl)
		}
	}
	return z
}

// Path is the zone file in dir of a gateway, or of a tenant's router.
func Path(dir, name string) string { return filepath.Join(dir, name+".json") }

// Write puts every gateway's or router's zone file in dir.
func Write(c *conf.Config, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	zones := map[string]Zone{}
	for name, g := range c.Gateways {
		zones[name] = ZoneFor(c, g)
	}
	if c.Routed() {
		for _, tenant := range c.RouterTenants() {
			zones[tenant] = RouterZone(c, tenant)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(zones)) {
		data, err := json.Marshal(zones[name])
		if err != nil {
			return err
		}
		if err := publish(Path(dir, name), data); err != nil {
			return err
		}
	}
	return nil
}

// publish replaces path with data through a temporary file of its own,
// so starts that overlap (every box at boot) never rename each other's.
func publish(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // fails harmlessly once renamed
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

// Forward sends a raw query to the first of exit's upstreams that answers
// and returns the raw reply.
type Forward func(ctx context.Context, exit Exit, query []byte) ([]byte, error)

// Server answers for one gateway or router. It rereads the zone file at
// most once a second.
type Server struct {
	File    string
	Forward Forward
	// Map makes a virtual IP lead to a real address (see package
	// mapping). Only a router's zone needs it.
	Map func(vip, addr netip.Addr) error

	mapping sync.Mutex // held during Map, so the last answer wins
	mapped  map[netip.Addr]netip.Addr

	mu     sync.Mutex
	loaded time.Time
	zone   Zone

	logged time.Time         // last failure logged
	caches map[string]*cache // by exit, so clients can't evict answers of exits they don't use
}

// cacheOf is the cache for exit, or for a gateway's upstreams if "".
func (s *Server) cacheOf(exit string) *cache {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.caches == nil {
		s.caches = map[string]*cache{}
	}
	if s.caches[exit] == nil {
		s.caches[exit] = &cache{}
	}
	return s.caches[exit]
}

// logf logs a failure to the journal, at most once a second, so a box
// asking in a loop can't flood it.
func (s *Server) logf(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.logged) < time.Second {
		return
	}
	s.logged = time.Now()
	log.Printf(format, args...)
}

// load returns the zone, refreshed if it is more than a second old. A
// missing or broken file is an empty zone: everyone is refused.
func (s *Server) load() Zone {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.loaded) < time.Second {
		return s.zone
	}
	s.loaded, s.zone = time.Now(), Zone{}
	if data, err := os.ReadFile(s.File); err == nil {
		if json.Unmarshal(data, &s.zone) != nil {
			s.zone = Zone{}
		}
	}
	return s.zone
}

// zone is render.Domain as a fully qualified name.
const zone = render.Domain + "."

// Answer returns the reply to one query from from, or nil to drop it.
func (s *Server) Answer(ctx context.Context, from netip.Addr, query []byte) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(query)
	if err != nil || h.Response {
		return nil
	}
	if h.OpCode != 0 {
		return reply(h, nil, dnsmessage.RCodeNotImplemented, nil)
	}
	if binary.BigEndian.Uint16(query[4:6]) != 1 {
		return reply(h, nil, dnsmessage.RCodeFormatError, nil)
	}
	q, err := p.Question()
	if err != nil {
		return reply(h, nil, dnsmessage.RCodeFormatError, nil)
	}
	z := s.load()
	i := slices.IndexFunc(z.Clients, func(cl Client) bool { return cl.From.Contains(from.Unmap()) })
	if i < 0 {
		return reply(h, &q, dnsmessage.RCodeRefused, nil)
	}
	client := &z.Clients[i]

	name := strings.ToLower(q.Name.String())
	if addr, ok := client.Names[name]; ok {
		if q.Type == dnsmessage.TypeA && q.Class == dnsmessage.ClassINET {
			return reply(h, &q, dnsmessage.RCodeSuccess, &addr)
		}
		return reply(h, &q, dnsmessage.RCodeSuccess, nil) // the name exists, with no records of that type
	}
	exit := client.Default
	if m, ok := client.Mapped[name]; ok {
		if q.Class != dnsmessage.ClassINET {
			return reply(h, &q, dnsmessage.RCodeRefused, nil)
		}
		switch q.Type {
		case dnsmessage.TypeA:
			return s.answerMapped(ctx, z, m, h, &q)
		case dnsmessage.TypeAAAA, typeSVCB, typeHTTPS, dnsmessage.TypeALL:
			// These could contain real addresses.
			return reply(h, &q, dnsmessage.RCodeSuccess, nil)
		}
		exit = m.Exit
	} else if name == zone || strings.HasSuffix(name, "."+zone) {
		return reply(h, &q, dnsmessage.RCodeNameError, nil)
	}
	return s.forward(ctx, z, exit, h, &q, query)
}

// forward returns the answer to query, which has header h and question q,
// from exit's upstreams, or without an exit the zone's, or from the cache.
func (s *Server) forward(ctx context.Context, z Zone, exit string, h dnsmessage.Header, q *dnsmessage.Question, query []byte) []byte {
	e := z.Exits[exit]
	if exit == "" {
		e = Exit{Upstreams: z.Upstreams}
	}
	if s.Forward == nil || len(e.Upstreams) == 0 {
		return reply(h, q, dnsmessage.RCodeRefused, nil)
	}
	// Bypass the shared cache for RD=0 and CD=1 queries so referrals or
	// unvalidated answers cannot poison normal RD=1, CD=0 clients.
	cacheable := h.RecursionDesired && !h.CheckingDisabled
	if !cacheable {
		ans, err := s.Forward(ctx, e, query)
		if err != nil {
			s.logf("%s %s via %s %v: %v", q.Name, q.Type, exit, e.Upstreams, err)
			return reply(h, q, dnsmessage.RCodeServerFailure, nil)
		}
		return ans
	}
	cache := s.cacheOf(exit)
	key := strings.ToLower(q.Name.String()) + " " + q.Type.String() + " " + q.Class.String()
	cached, fresh := cache.get(key, h.ID)
	if fresh {
		return cached
	}
	ans, err := s.Forward(ctx, e, query)
	if err != nil {
		s.logf("%s %s via %s %v: %v (stale answer: %v)", q.Name, q.Type, exit, e.Upstreams, err, cached != nil)
		if cached != nil {
			return cached
		}
		return reply(h, q, dnsmessage.RCodeServerFailure, nil)
	}
	cache.put(key, ans)
	return ans
}

// reply builds a response to h with q echoed and, if addr is set, one A
// record for it.
func reply(h dnsmessage.Header, q *dnsmessage.Question, rcode dnsmessage.RCode, addr *netip.Addr) []byte {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID: h.ID, Response: true, OpCode: h.OpCode, RecursionDesired: h.RecursionDesired,
		RecursionAvailable: true, Authoritative: addr != nil || rcode == dnsmessage.RCodeNameError, RCode: rcode,
	})
	b.EnableCompression()
	if q != nil {
		b.StartQuestions()
		b.Question(*q)
	}
	if addr != nil {
		b.StartAnswers()
		b.AResource(dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: 5},
			dnsmessage.AResource{A: addr.As4()})
	}
	msg, err := b.Finish()
	if err != nil {
		return nil
	}
	return msg
}

// slots limits what runs at once: inFlight in all, and perClient for one
// source address.
type slots struct {
	perClient int

	mu   sync.Mutex
	used int
	by   map[netip.Addr]int
}

func newSlots(perClient int) *slots {
	return &slots{perClient: perClient, by: map[netip.Addr]int{}}
}

func (l *slots) take(ip netip.Addr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.used >= inFlight || l.by[ip] >= l.perClient {
		return false
	}
	l.used++
	l.by[ip]++
	return true
}

func (l *slots) release(ip netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.used--
	if l.by[ip]--; l.by[ip] == 0 {
		delete(l.by, ip)
	}
}

// Serve answers UDP queries on pc and TCP queries on l until ctx ends.
// Either may be nil.
func (s *Server) Serve(ctx context.Context, pc net.PacketConn, l net.Listener) {
	udpSlots, tcpSlots := newSlots(udpPerClient), newSlots(tcpPerClient)
	if pc != nil {
		defer pc.Close()
		go func() {
			buf := make([]byte, 65535)
			for {
				n, from, err := pc.ReadFrom(buf)
				if err != nil {
					return
				}
				src, ok := from.(*net.UDPAddr)
				if !ok {
					continue
				}
				ip := src.AddrPort().Addr().Unmap()
				if !udpSlots.take(ip) {
					continue
				}
				query := append([]byte(nil), buf[:n]...)
				go func() {
					defer udpSlots.release(ip)
					ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
					if ans := s.Answer(ctx, ip, query); ans != nil {
						pc.WriteTo(ans, from)
					}
				}()
			}
		}()
	}
	if l != nil {
		defer l.Close()
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				src, ok := c.RemoteAddr().(*net.TCPAddr)
				if !ok {
					c.Close()
					continue
				}
				ip := src.AddrPort().Addr().Unmap()
				if !tcpSlots.take(ip) {
					c.Close()
					continue
				}
				go func() {
					defer tcpSlots.release(ip)
					s.serveTCP(ctx, c)
				}()
			}
		}()
	}
	<-ctx.Done()
}

// serveTCP answers length-prefixed queries on c until it goes quiet.
func (s *Server) serveTCP(ctx context.Context, c net.Conn) {
	defer c.Close()
	src, ok := c.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return
	}
	for {
		c.SetDeadline(time.Now().Add(10 * time.Second))
		query, err := readTCP(c)
		if err != nil {
			return
		}
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		ans := s.Answer(qctx, src.AddrPort().Addr(), query)
		cancel()
		if ans == nil || writeTCP(c, ans) != nil {
			return
		}
	}
}
