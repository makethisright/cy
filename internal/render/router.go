package render

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/makethisright/cradle/internal/conf"
)

// RouterNetns is tenant's router.
func RouterNetns(tenant string) string { return "cradle-rt-" + tenant }

const (
	routerIf = "router" // a service's end of its link to the router

	// exitTable is the routing table in an exit's netns for traffic from
	// the router.
	exitTable = "100"

	// lastMetric makes a route the last resort of its table.
	lastMetric = "4294967295"
)

// MappingTable and MappingMap are the nftables table and map in a router
// that hold the real address of each virtual IP that leads to an exit.
const (
	MappingTable = "router"
	MappingMap   = "mapping"
)

// DefaultDNS is the resolvers of an exit without DNS=, in the
// order they are tried.
var DefaultDNS = []string{"1.1.1.1", "1.0.0.1"}

// link is one service's link to its tenant's router.
type link struct {
	ifname string       // in the router
	router netip.Prefix // the router's end
	far    netip.Prefix // the other end: the service, or the host for a direct one
	table  string       // routing table and mark of an exit, in the router
}

func linkOf(s *conf.Service) link {
	if s.Direct {
		host, router := s.UplinkNet()
		return link{fmt.Sprintf("u%d", s.Index), router, host, strconv.Itoa(2000 + s.Index)}
	}
	router, svc := s.Link()
	return link{fmt.Sprintf("s%d", s.Index), router, svc, strconv.Itoa(1000 + s.Index)}
}

// ExitSource is the router's address that queries to exit s's resolvers
// must come from, which makes them leave through s.
func ExitSource(s *conf.Service) netip.Addr { return linkOf(s).router.Addr() }

// ExitDNS is the resolvers for lookups that leave through exit s.
func ExitDNS(s *conf.Service) []string {
	if s.DNS != "" {
		return []string{s.DNS}
	}
	return DefaultDNS
}

// MapStep makes the virtual IP vip lead to addr, whatever it led to
// before. It must run in the router's netns.
func MapStep(vip, addr netip.Addr) Step {
	return Step{Args: []string{"nft", "-f", "-"}, Stdin: fmt.Sprintf(
		"destroy element inet %[1]s %[2]s { %[3]s }\nadd element inet %[1]s %[2]s { %[3]s : %[4]s }\n",
		MappingTable, MappingMap, vip, addr)}
}

// routed lists tenant's networks that have a leg in its router, sorted.
func routed(c *conf.Config, tenant string) []*conf.Network {
	var out []*conf.Network
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		if n := c.Networks[name]; conf.TenantOf(name) == tenant && !n.Sealed() {
			out = append(out, n)
		}
	}
	return out
}

// linked lists tenant's services that have a link, sorted.
func linked(c *conf.Config, tenant string) []*conf.Service {
	var out []*conf.Service
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		if s := c.Services[name]; conf.TenantOf(name) == tenant && c.Linked(s) {
			out = append(out, s)
		}
	}
	return out
}

// Router is the plan for cradle-router@<tenant>: a netns that sends each new
// connection of tenant's networks and services where their routes say, and
// drops it if none does. Until Attach adds a service's routes, its traffic
// is unreachable. If the router comes back while networks and services
// kept running, it puts their links back.
func Router(c *conf.Config, tenant string) Plan {
	var p Plan
	ns := RouterNetns(tenant)
	services, networks := linked(c, tenant), routed(c, tenant)

	p.ip("", "netns", "add", ns)
	p.nftIn(ns, routerTable(c, networks, services))
	p.forwarding(ns)
	// Every rejected query gets its error, also in a burst.
	p.up(in(ns, "sysctl", "-q", "-w", "net.ipv4.icmp_ratelimit=0")...)
	p.ip(ns, "link", "set", "lo", "up")
	p.ip(ns, "rule", "add", "to", conf.VIPRange.String(), "lookup", "main", "priority", "100")
	p.ip(ns, "rule", "add", "to", "10.44.0.0/16", "lookup", "main", "priority", "101")
	p.ip(ns, "route", "add", "unreachable", "default", "metric", lastMetric)

	for _, s := range services {
		if !s.IsExit() {
			continue
		}
		l := linkOf(s)
		p.ip(ns, "rule", "add", "fwmark", l.table, "lookup", l.table, "priority", "1000")
		p.ip(ns, "rule", "add", "from", l.router.Addr().String(), "lookup", l.table, "priority", "1001")
		p.ip(ns, "route", "add", "unreachable", "default", "metric", lastMetric, "table", l.table)
		if s.Direct {
			hostIf := fmt.Sprintf("crgw%d", s.Index)
			p.veth("", hostIf, l.far, ns, l.ifname, l.router)
			hostUplink(&p, s.Name, hostIf, l.router.Addr(), s.DNS, s.Uplink)
			p.ip(ns, "route", "add", "default", "via", l.far.Addr().String(), "table", l.table)
		}
	}
	for _, n := range networks {
		p.rejoin(linkPath(bridge(n)), func() { networkLeg(&p, n) })
		p.down("ip", "link", "del", networkLegName(n))
	}
	for _, s := range services {
		if !s.Direct {
			p.rejoin(NetnsPath(ServiceNetns(s.Name)), func() { serviceLink(&p, c, s) })
			// The kernel removes a deleted netns' links some time later,
			// which would be in the way of the next router's.
			p.down("ip", "-n", ns, "link", "del", linkOf(s).ifname)
		}
	}
	p.down("ip", "netns", "del", ns)
	return p
}

// CanReload reports whether tenant's running router can go from before to
// after with ReloadRouter: it has the same exits. Those have routing tables,
// and the direct one a link to the host, that only Router makes.
func CanReload(before, after *conf.Config, tenant string) bool {
	exits := func(c *conf.Config) []string {
		var out []string
		for _, s := range linked(c, tenant) {
			switch {
			case s.Direct:
				out = append(out, fmt.Sprintf("%s %+v dns=%s uplink=%s", s.Name, linkOf(s), s.DNS, s.Uplink))
			case s.IsExit():
				out = append(out, fmt.Sprintf("%s %+v", s.Name, linkOf(s)))
			}
		}
		return out
	}
	return slices.Equal(exits(before), exits(after))
}

// ReloadRouter is the plan that gives tenant's running router the routes in
// c, and a leg in each running network that has its first route or lost its
// last. Open connections stay open, also those of routes that are gone, but not
// those of a network that lost its last. The mapping map keeps its elements,
// which the resolver won't add again.
func ReloadRouter(c *conf.Config, tenant string) Plan {
	var p Plan
	ns, services := RouterNetns(tenant), linked(c, tenant)
	p.nftIn(ns, fmt.Sprintf("flush table inet %s\n%s", MappingTable, routerTable(c, routed(c, tenant), services)))
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		n := c.Networks[name]
		if conf.TenantOf(name) != tenant {
			continue
		}
		first, leg := len(p.Up), linkPath(networkLegName(n))
		if n.Sealed() {
			p.rejoin(leg, func() { p.ip("", "link", "del", networkLegName(n)) })
			continue
		}
		p.rejoin(linkPath(bridge(n)), func() { networkLeg(&p, n) })
		p.Up[first].Unless = leg
	}
	for _, s := range services {
		if s.IsExit() {
			continue
		}
		// In one batch, so that open connections miss a packet at most.
		batch := fmt.Sprintf("addr flush dev lo to %s\n", conf.VIPRange)
		for _, vip := range c.VIPsOf(s.Name) {
			batch += fmt.Sprintf("addr add %s/32 dev lo\n", vip)
		}
		svc := ServiceNetns(s.Name)
		p.Up = append(p.Up, Step{Args: []string{"ip", "-n", svc, "-batch", "-"}, Stdin: batch, IfExists: NetnsPath(svc)})
	}
	return p
}

// forwarding makes ns forward IPv4 without the kernel's own source check,
// which doesn't follow policy rules. It must run before ns has links, as
// they copy the default.
func (p *Plan) forwarding(ns string) {
	p.up(in(ns, "sysctl", "-q", "-w", "net.ipv4.ip_forward=1",
		"net.ipv4.conf.all.rp_filter=0", "net.ipv4.conf.default.rp_filter=0")...)
}

// routerTable is the router's firewall. classify picks the exit of a new
// connection from its client's routes and keeps it in the connection's
// mark, for packets in the original direction only: on replies, the mark
// would send them back out of the exit. unmapped resets connections to
// virtual IPs that translate had no address for: after a router restart, a
// client that keeps one open would otherwise wait for it to time out.
func routerTable(c *conf.Config, networks []*conf.Network, services []*conf.Service) string {
	const port53 = "meta l4proto { tcp, udp } th dport 53 accept"
	var clients, chains, unmapped, forward, output, uplinks strings.Builder
	var clientIfs, netIfs []string

	var exposePorts string
	if len(c.ExposePorts) > 0 {
		exposePorts = portSet(c.ExposePorts)
	}

	// Boxes may use no other resolver. It fails at once, not by timeout.
	const otherDNS = "\t\ttcp dport { 53, 853 } reject with tcp reset\n\t\tudp dport { 53, 853 } reject\n"

	client := func(ifname string, from netip.Prefix, resolver netip.Addr, routes []conf.Route, beforeFallback string, isNet bool) {
		clientIfs = append(clientIfs, strconv.Quote(ifname))
		if isNet {
			netIfs = append(netIfs, strconv.Quote(ifname))
		}
		fmt.Fprintf(&clients, "\t\tiifname %q ip saddr %s goto from-%s\n", ifname, from, ifname)
		fmt.Fprintf(&chains, "\tchain from-%s {\n\t\tip daddr %s %s\n", ifname, resolver, port53)
		if isNet && exposePorts != "" {
			fmt.Fprintf(&chains, "\t\tip daddr %s tcp dport %s accept\n", resolver, exposePorts)
		}
		fallback := "drop"
		for _, r := range routes {
			verdict := "accept"
			if s := c.Services[r.Service]; s.IsExit() {
				verdict = fmt.Sprintf("ct mark set %[1]s meta mark set %[1]s accept", linkOf(s).table)
			}
			if r.Name == "" {
				fallback = verdict
			} else {
				fmt.Fprintf(&chains, "\t\tip daddr %s %s comment %q\n", c.VIPs[r], verdict, shorten(r.Name))
			}
		}
		fmt.Fprintf(&chains, "\t\tip daddr { 10.44.0.0/16, %s } drop\n%s\t\t%s\n\t}\n", conf.VIPRange, beforeFallback, fallback)
	}
	for _, n := range networks {
		client(fmt.Sprintf("n%d", n.Index), n.Prefix(), n.Router(), n.Routes, otherDNS, true)
	}
	for _, s := range services {
		if l := linkOf(s); !s.Direct {
			client(l.ifname, netip.PrefixFrom(l.far.Addr(), 32), l.router.Addr(), s.Routes, "", false)
		}
	}

	for _, s := range services {
		vips := c.VIPsOf(s.Name)
		if len(vips) == 0 {
			continue
		}
		if s.IsExit() {
			fmt.Fprintf(&unmapped, "\t\tip daddr %s meta l4proto tcp reject with tcp reset\n", addrSet(vips))
		} else {
			fmt.Fprintf(&forward, "\t\toifname %q ip daddr %s accept\n", linkOf(s).ifname, addrSet(vips))
		}
	}
	fmt.Fprintf(&forward, "\t\tip daddr %s drop\n", private)
	if exposePorts != "" {
		for _, n := range networks {
			fmt.Fprintf(&output, "\t\toifname %q ip daddr %s meta l4proto tcp accept\n", fmt.Sprintf("n%d", n.Index), n.Prefix())
		}
	}
	for _, s := range services {
		if !s.IsExit() {
			continue
		}
		l := linkOf(s)
		fmt.Fprintf(&forward, "\t\toifname %q meta mark %s accept\n", l.ifname, l.table)
		fmt.Fprintf(&output, "\t\toifname %q ip saddr %s ip daddr { %s } %s\n",
			l.ifname, ExitSource(s), strings.Join(ExitDNS(s), ", "), port53)
		if s.Direct {
			fmt.Fprintf(&uplinks, "\t\toifname %q masquerade\n", l.ifname)
		}
	}

	var input strings.Builder
	if len(clientIfs) > 0 {
		fmt.Fprintf(&input, "\t\tiifname { %s } %s\n", strings.Join(clientIfs, ", "), port53)
	}
	if exposePorts != "" && len(netIfs) > 0 {
		fmt.Fprintf(&input, "\t\tiifname { %s } tcp dport %s accept\n", strings.Join(netIfs, ", "), exposePorts)
	}
	return fmt.Sprintf(`table inet %s {
	map %s {
		type ipv4_addr : ipv4_addr
	}
%s	chain classify {
		type filter hook prerouting priority mangle; policy accept;
		iifname "lo" accept
		ct state invalid drop
		ct direction reply accept
		ct state != new meta mark set ct mark accept
%s		drop
	}
	chain translate {
		type nat hook prerouting priority dstnat;
		dnat ip to ip daddr map @%s
	}
	chain unmapped {
		type filter hook prerouting priority 0; policy accept;
%s	}
	chain input {
		type filter hook input priority 0; policy drop;
		iifname "lo" accept
		ct state established,related accept
%s	}
	chain forward {
		type filter hook forward priority 0; policy drop;
		ct state established,related accept
%s	}
	chain output {
		type filter hook output priority 0; policy drop;
		oifname "lo" accept
		ct state established,related accept
%s	}
	chain postrouting {
		type nat hook postrouting priority srcnat;
%s	}
}
`, MappingTable, MappingMap, chains.String(), clients.String(), MappingMap,
		unmapped.String(), input.String(), forward.String(), output.String(), uplinks.String())
}

func portSet(ports []int) string {
	s := make([]string, len(ports))
	for i, p := range ports {
		s[i] = strconv.Itoa(p)
	}
	return "{ " + strings.Join(s, ", ") + " }"
}

// shorten cuts a name to what fits in an nftables comment.
func shorten(name string) string { return name[:min(len(name), 120)] }

func addrSet(addrs []netip.Addr) string {
	s := make([]string, len(addrs))
	for i, a := range addrs {
		s[i] = a.String()
	}
	return "{ " + strings.Join(s, ", ") + " }"
}

// ServiceNetwork is the plan for cradle-netns@<s>: the netns that s's units run
// in, with one link to the tenant's router. An exit's netns forwards from
// the router to the exit interface, which a unit creates later.
func ServiceNetwork(c *conf.Config, s *conf.Service) Plan {
	var p Plan
	ns := ServiceNetns(s.Name)
	p.ip("", "netns", "add", ns)
	if s.IsExit() {
		p.nftIn(ns, fmt.Sprintf(`table inet svc {
	chain input {
		type filter hook input priority 0; policy accept;
		ct state established,related accept
		iifname %[1]q drop
	}
	chain forward {
		type filter hook forward priority 0; policy drop;
		ct state established,related accept
		iifname %[2]q oifname %[1]q accept
	}
	chain postrouting {
		type nat hook postrouting priority srcnat;
		oifname %[1]q masquerade
	}
}
`, s.Exit, routerIf))
		p.forwarding(ns)
		p.ip(ns, "rule", "add", "iif", routerIf, "lookup", exitTable, "priority", "1000")
		p.ip(ns, "route", "add", "unreachable", "default", "metric", lastMetric, "table", exitTable)
	} else {
		p.nftIn(ns, "table inet svc {\n\tchain forward {\n\t\ttype filter hook forward priority 0; policy drop;\n\t}\n}\n")
	}
	p.ip(ns, "link", "set", "lo", "up")
	serviceLink(&p, c, s)
	p.down("ip", "-n", ns, "link", "del", routerIf) // see Router
	p.down("ip", "netns", "del", ns)
	return p
}

// serviceLink is service s's link to its router, its default route, and
// the virtual IPs it accepts connections on.
func serviceLink(p *Plan, c *conf.Config, s *conf.Service) {
	ns, l := ServiceNetns(s.Name), linkOf(s)
	p.veth(ns, routerIf, l.far, RouterNetns(conf.TenantOf(s.Name)), l.ifname, l.router)
	p.ip(ns, "route", "add", "default", "via", l.router.Addr().String())
	if s.IsExit() {
		return
	}
	// A netns that outlived its router may have those of removed routes.
	p.ip(ns, "addr", "flush", "dev", "lo", "to", conf.VIPRange.String())
	for _, vip := range c.VIPsOf(s.Name) {
		p.ip(ns, "addr", "add", vip.String()+"/32", "dev", "lo")
	}
}

// Attach is the plan for cradle-attach@<s>: the routes that lead to s, for as
// long as its units run. A direct service has none, as its router has
// them.
func Attach(c *conf.Config, s *conf.Service) Plan {
	var p Plan
	l := linkOf(s)
	router := RouterNetns(conf.TenantOf(s.Name))
	route := func(ns string, args ...string) {
		p.ip(ns, append([]string{"route", "replace"}, args...)...)
		p.down(append([]string{"ip", "-n", ns, "route", "del"}, args...)...)
	}
	if s.IsExit() {
		route(ServiceNetns(s.Name), "default", "dev", s.Exit, "table", exitTable)
		route(router, "default", "via", l.far.Addr().String(), "table", l.table)
		return p
	}
	for _, vip := range c.VIPsOf(s.Name) {
		route(router, vip.String()+"/32", "via", l.far.Addr().String())
	}
	return p
}
