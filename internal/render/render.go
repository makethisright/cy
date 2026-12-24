// Package render turns one object from the conf into the plan its unit
// carries out: the commands that create its kernel objects, and the ones
// that remove them. It is pure, like conf and units, so every plan can be
// read and tested as text; package run is what executes them.
//
// Each plan owns its objects outright. Nothing is shared between units:
// a network owns its bridge and its leg into its gateway, a service owns
// its netns and every leg it has, a box owns its port, and each owns its
// own nft tables. That is what lets Down be "delete what I own".
package render

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/makethisright/cy/internal/conf"
)

// Step is one command: argv, and what to feed its stdin (nft scripts).
// A step with IfExists runs only if that path exists, and its failure
// doesn't fail the plan but skips the rest of the steps with that path: that is how a network or gateway that comes back
// puts the legs of workloads that kept running back in place (see
// rejoin), as far as they still fit.
type Step struct {
	Args     []string
	Stdin    string
	IfExists string `json:",omitempty"`
}

// Plan is what a unit does. Up runs in order and stops at the first
// error. Down runs every step and ignores errors, so it is safe after a
// half-finished Up or none at all.
type Plan struct {
	Up, Down []Step
	ifExists string // set by rejoin while it adds steps
}

func (p *Plan) up(args ...string)   { p.Up = append(p.Up, Step{Args: args, IfExists: p.ifExists}) }
func (p *Plan) down(args ...string) { p.Down = append(p.Down, Step{Args: args}) }

func (p *Plan) ip(ns string, args ...string) {
	if ns != "" {
		args = append([]string{"-n", ns}, args...)
	}
	p.up(append([]string{"ip"}, args...)...)
}

func (p *Plan) addrUp(ns, dev string, pfx netip.Prefix) {
	p.ip(ns, "addr", "add", pfx.String(), "dev", dev)
	p.ip(ns, "link", "set", dev, "up")
}

func (p *Plan) attach(port, br string) {
	p.ip("", "link", "set", port, "master", br)
	p.ip("", "link", "set", port, "up")
}

func (p *Plan) vethLink(nsA, ifA string, pfxA netip.Prefix, nsB, ifB string, pfxB netip.Prefix, defaultNs string, via netip.Addr) {
	p.veth(nsA, ifA, pfxA, nsB, ifB, pfxB)
	p.ip(defaultNs, "route", "add", "default", "via", via.String())
}

func (p *Plan) veth(nsA, ifA string, pfxA netip.Prefix, nsB, ifB string, pfxB netip.Prefix) {
	p.ip(nsA, "link", "add", ifA, "type", "veth", "peer", "name", ifB, "netns", nsB)
	p.addrUp(nsA, ifA, pfxA)
	p.addrUp(nsB, ifB, pfxB)
}

func (p *Plan) nftIn(ns, script string) {
	p.Up = append(p.Up, Step{Args: in(ns, "nft", "-f", "-"), Stdin: script})
}

// rejoin adds the steps add makes, each to run only if path exists.
func (p *Plan) rejoin(path string, add func()) {
	p.ifExists = path
	add()
	p.ifExists = ""
}

func linkPath(ifname string) string { return "/sys/class/net/" + ifname }

// nft loads table atomically, replacing an older version of it.
func (p *Plan) nft(family, name, body string) {
	script := fmt.Sprintf("table %[1]s %[2]s\ndelete table %[1]s %[2]s\ntable %[1]s %[2]s {\n%[3]s}\n", family, name, body)
	p.Up = append(p.Up, Step{Args: []string{"nft", "-f", "-"}, Stdin: script})
	p.down("nft", "delete", "table", family, name)
}

// in runs args inside netns ns.
func in(ns string, args ...string) []string {
	return append([]string{"ip", "netns", "exec", ns}, args...)
}

// Names of kernel objects. Interface names are capped at 15 bytes, so
// they are built from indexes and addresses, never from object names;
// netns and nft table names have no such limit.
func GatewayNetns(g string) string { return "cygw-" + g }
func ServiceNetns(s string) string { return "cysvc-" + s }
func BoxNetns(b string) string     { return "cybox-" + b }

func bridge(n *conf.Network) string { return fmt.Sprintf("cyn%d", n.Index) }

// Port is the host end of a box's link: a tap for a VM, or the host end
// of a veth for runc.
func Port(b *conf.Box) string {
	a := b.Address.As4()
	return fmt.Sprintf("cyb%d-%d", a[2], a[3])
}

// MAC is the address of the machine at addr. It is fixed by the address,
// so the anti-spoofing rules can name it before the machine exists.
func MAC(addr netip.Addr) string {
	a := addr.As4()
	return fmt.Sprintf("02:c7:ac:00:%02x:%02x", a[2], a[3])
}

// private is what no gateway forwards to: other hosts' LANs, CGNAT,
// link-local (cloud metadata), cyac's own range, Azure's WireServer
// (168.63.129.16, which hands out the VM's goal state and certificates),
// and the special-use ranges that are never the internet: "this network",
// loopback, IETF protocol assignments, benchmarking, multicast and
// reserved (with broadcast).
const private = "{ 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 168.63.129.16, 169.254.0.0/16, " +
	"172.16.0.0/12, 192.0.0.0/24, 192.168.0.0/16, 198.18.0.0/15, 224.0.0.0/4, 240.0.0.0/4 }"

var privateRanges = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range strings.Split(strings.Trim(private, "{ }"), ", ") {
		if !strings.Contains(s, "/") {
			s += "/32"
		}
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// Public reports whether addr is an IPv4 address that gateways and
// routers forward to.
func Public(addr netip.Addr) bool {
	return addr.Is4() && !slices.ContainsFunc(privateRanges, func(p netip.Prefix) bool { return p.Contains(addr) })
}

// Gateway is the plan for cygateway@<g>: its netns, its uplink, and the
// firewall that lets legs out through the uplink and nowhere else. If it
// comes back while networks and services on it kept running, it puts
// their legs back: they died with its old netns. t is a wireguard
// gateway's tunnel, read from its Config= at start; nil for direct.
func Gateway(c *conf.Config, g *conf.Gateway, t *Tunnel) Plan {
	var p Plan
	ns := GatewayNetns(g.Name)
	p.ip("", "netns", "add", ns)
	p.ip(ns, "link", "set", "lo", "up")
	p.up(in(ns, "sysctl", "-q", "-w", "net.ipv4.ip_forward=1")...)

	var uplink string
	switch g.Kind {
	case "direct":
		uplink = "uplink"
		host, gw := g.UplinkNet()
		hostIf := fmt.Sprintf("cygw%d", g.Index)
		p.vethLink("", hostIf, host, ns, uplink, gw, ns, host.Addr())
		hostUplink(&p, g.Name, hostIf, gw.Addr(), g.DNS, g.Uplink)
	case "wireguard":
		uplink = "wg0"
		tmp := fmt.Sprintf("cywg%d", g.Index)
		p.ip("", "link", "add", tmp, "type", "wireguard")
		p.Up = append(p.Up, Step{Args: []string{"wg", "setconf", tmp, "/dev/stdin"}, Stdin: t.SetConf})
		if t.MTU != 0 {
			p.ip("", "link", "set", tmp, "mtu", strconv.Itoa(t.MTU))
		}
		p.ip("", "link", "set", tmp, "netns", ns)
		p.ip(ns, "link", "set", tmp, "name", uplink)
		for _, a := range t.Address {
			p.ip(ns, "addr", "add", a.String(), "dev", uplink)
		}
		p.ip(ns, "link", "set", uplink, "up")
		p.ip(ns, "route", "add", "default", "dev", uplink)
		p.down("ip", "link", "del", tmp) // only if a failed Up left it in the host netns
	}

	p.nftIn(ns, fmt.Sprintf(`table inet gw {
	chain input {
		type filter hook input priority 0; policy drop;
		iifname "lo" accept
		ct state established,related accept
		iifname != %[1]q meta l4proto { tcp, udp } th dport 53 accept
	}
	chain forward {
		type filter hook forward priority 0; policy drop;
		ct state established,related accept
		oifname %[1]q ip daddr %[2]s drop
		oifname %[1]q accept
	}
	chain postrouting {
		type nat hook postrouting priority 100;
		oifname %[1]q masquerade
	}
}
`, uplink, private))
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		if n := c.Networks[name]; n.Gateway == g.Name {
			p.rejoin(linkPath(bridge(n)), func() { networkLeg(&p, n) })
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		if s := c.Services[name]; s.Gateway == g.Name {
			p.rejoin(NetnsPath(ServiceNetns(s.Name)), func() { serviceLeg(&p, s) })
		}
	}
	p.down("ip", "netns", "del", ns)
	return p
}

// hostUplink is the host's side of the way out for name, a direct gateway
// or service whose traffic arrives on hostIf from addr.
func hostUplink(p *Plan, name, hostIf string, addr netip.Addr, dns, uplink string) {
	p.up("sysctl", "-q", "-w", "net.ipv4.ip_forward=1")
	p.nft("inet", "cygw-"+name, fmt.Sprintf(`	chain input {
		type filter hook input priority 0; policy accept;
		iifname %[1]q ct state established,related accept
		iifname %[1]q drop
	}
	chain forward {
		type filter hook forward priority 0; policy accept;
%[3]s		iifname %[1]q accept
		oifname %[1]q ct state established,related accept
	}
	chain postrouting {
		type nat hook postrouting priority 100;
		ip saddr %[2]s oifname != %[1]q masquerade
	}
`, hostIf, addr, hostForward(hostIf, dns, uplink)))
	p.down("ip", "link", "del", hostIf)
}

// hostForward is what the host drops of a direct gateway's traffic before
// forwarding the rest: the same private ranges the gateway already drops,
// in case its netns rules are gone, and, with Uplink=, every interface
// but that one. Its resolver (DNS=, which may well be on the LAN) stays
// reachable: only cyac dns asks it from inside the gateway, as the
// gateway's own rules drop the private range for boxes.
func hostForward(hostIf, dns, uplink string) string {
	var b strings.Builder
	if dns != "" {
		fmt.Fprintf(&b, "\t\tiifname %q ip daddr %s meta l4proto { tcp, udp } th dport 53 accept\n", hostIf, dns)
	}
	fmt.Fprintf(&b, "\t\tiifname %q ip daddr %s drop\n", hostIf, private)
	if uplink != "" {
		fmt.Fprintf(&b, "\t\tiifname %q oifname != %q drop\n", hostIf, uplink)
	}
	return b.String()
}

// Network is the plan for cynetwork@<n>: the bridge, which the host has
// no address on (the proxy reaches boxes from inside them, see
// driver.Runtime.Dial), a host firewall in case it gets one anyway, and
// the leg into the gateway (.1), if there is one. If it comes
// back while boxes and services on it kept running, it puts their ports,
// which outlive the bridge, back on it.
func Network(c *conf.Config, n *conf.Network) Plan {
	var p Plan
	br := bridge(n)
	p.ip("", "link", "add", br, "type", "bridge")
	p.ip("", "link", "set", br, "addrgenmode", "none")
	p.ip("", "link", "set", br, "up")
	p.down("ip", "link", "del", br)
	p.nft("inet", "cyn-"+n.Name, fmt.Sprintf(`	chain input {
		type filter hook input priority 0; policy accept;
		iifname %[1]q drop
	}
	chain forward {
		type filter hook forward priority 0; policy accept;
		iifname %[1]q drop
		oifname %[1]q drop
	}
`, br))
	if upstreamNetns(n) != "" {
		networkLeg(&p, n)
		p.down("ip", "link", "del", networkLegName(n))
	}
	var ports []string
	for _, name := range slices.Sorted(maps.Keys(c.Boxes)) {
		if b := c.Boxes[name]; b.Network == n.Name {
			ports = append(ports, Port(b))
		}
	}
	for _, s := range n.Services {
		ports = append(ports, serviceLegName(c.Services[s], n))
	}
	for _, port := range ports {
		p.rejoin(linkPath(port), func() { p.attach(port, br) })
	}
	return p
}

// upstreamNetns is where network n's .1 is: its gateway, or its tenant's
// router. A sealed network has neither, and gets "".
func upstreamNetns(n *conf.Network) string {
	switch {
	case len(n.Routes) > 0:
		return RouterNetns(conf.TenantOf(n.Name))
	case n.Gateway != "":
		return GatewayNetns(n.Gateway)
	}
	return ""
}

// networkLeg is network n's leg into its gateway or router, the .1 on it.
func networkLeg(p *Plan, n *conf.Network) {
	ns := upstreamNetns(n)
	hostIf, leg := networkLegName(n), fmt.Sprintf("n%d", n.Index)
	p.ip("", "link", "add", hostIf, "type", "veth", "peer", "name", leg, "netns", ns)
	p.attach(hostIf, bridge(n))
	if len(n.Routes) > 0 {
		// Members keep their ARP entry for .1 when the router restarts.
		p.ip(ns, "link", "set", leg, "address", MAC(n.Router()))
	}
	p.addrUp(ns, leg, netip.PrefixFrom(n.Router(), 24))
}

func networkLegName(n *conf.Network) string { return fmt.Sprintf("cynl%d", n.Index) }

// pin is the bridge-family rules that hold the port ifname to one MAC and
// one IPv4 address, so a machine's source address is its identity.
func pin(ifname string, addr netip.Addr) string {
	return fmt.Sprintf(`		iifname %[1]q ether saddr != %[2]s drop
		iifname %[1]q ether type != { ip, arp } drop
		iifname %[1]q ether type ip ip saddr != %[3]s drop
		iifname %[1]q ether type arp arp saddr ip != %[3]s drop
`, ifname, MAC(addr), addr)
}

// detached is the host rules for ports while they are on no bridge: a
// network that stops leaves its machines' ports up, and the host must not
// take or route anything from them until the network puts them back. On
// a bridge, traffic comes in on the bridge's name, so this never matches.
func detached(ports ...string) string {
	set := `"` + strings.Join(ports, `", "`) + `"`
	return fmt.Sprintf(`	chain input {
		type filter hook input priority 0; policy accept;
		iifname { %[1]s } drop
	}
	chain forward {
		type filter hook forward priority 0; policy accept;
		iifname { %[1]s } drop
	}
`, set)
}

// pinTable puts rules on both bridge hooks: forward for frames to other
// ports, input for frames to the host itself.
func pinTable(rules string) string {
	return "\tchain forward {\n\t\ttype filter hook forward priority 0; policy accept;\n" + rules +
		"\t}\n\tchain input {\n\t\ttype filter hook input priority 0; policy accept;\n" + rules + "\t}\n"
}

// Service is the plan for cyservice@<s>'s plumbing: a netns with a leg on
// every network that attaches it, a /31 into its gateway as the default
// route, and no forwarding between any of them. The container is started
// in this netns afterwards.
func Service(c *conf.Config, s *conf.Service) Plan {
	var p Plan
	ns := ServiceNetns(s.Name)
	p.ip("", "netns", "add", ns)
	p.ip(ns, "link", "set", "lo", "up")

	var rules strings.Builder
	var legs []string
	for _, name := range c.AttachedBy(s.Name) {
		n := c.Networks[name]
		addr := s.AddressIn(n)
		hostIf, leg := serviceLegName(s, n), fmt.Sprintf("n%d", n.Index)
		p.ip("", "link", "add", hostIf, "type", "veth", "peer", "name", leg, "netns", ns)
		p.ip(ns, "link", "set", leg, "address", MAC(addr))
		p.addrUp(ns, leg, netip.PrefixFrom(addr, 24))
		p.attach(hostIf, bridge(n))
		rules.WriteString(pin(hostIf, addr))
		legs = append(legs, hostIf)
	}
	if rules.Len() > 0 {
		p.nft("bridge", "cys-"+s.Name, pinTable(rules.String()))
		p.nft("inet", "cys-"+s.Name, detached(legs...))
	}

	serviceLeg(&p, s)
	p.nftIn(ns, "table inet svc {\n\tchain forward {\n\t\ttype filter hook forward priority 0; policy drop;\n\t}\n}\n")
	p.down("ip", "netns", "del", ns)
	return p
}

// serviceLeg is service s's /31 into its gateway, and its default route.
func serviceLeg(p *Plan, s *conf.Service) {
	ns, gwNs := ServiceNetns(s.Name), GatewayNetns(s.Gateway)
	gwEnd, svcEnd := s.Link()
	p.vethLink(ns, "gw", svcEnd, gwNs, fmt.Sprintf("s%d", s.Index), gwEnd, ns, gwEnd.Addr())
}

// serviceLegName is the host end of service s's leg on network n, named
// after its address there like a box's port.
func serviceLegName(s *conf.Service, n *conf.Network) string {
	a := s.AddressIn(n).As4()
	return fmt.Sprintf("cys%d-%d", a[2], a[3])
}

// NetnsPath is where `ip netns` keeps netns ns, which holds it open.
func NetnsPath(ns string) string { return "/run/netns/" + ns }

// Box is the plan for cybox@<b>'s link. A VM gets a tap on the bridge
// (its MAC goes into the VMM config); a runc box gets a netns with eth0
// configured. tap says which.
func Box(c *conf.Config, b *conf.Box, tap bool) Plan {
	var p Plan
	n := c.Networks[b.Network]
	port := Port(b)
	if tap {
		p.ip("", "tuntap", "add", "dev", port, "mode", "tap")
	} else {
		ns := BoxNetns(b.Name)
		p.ip("", "netns", "add", ns)
		p.ip("", "link", "add", port, "type", "veth", "peer", "name", "eth0", "netns", ns)
		p.ip(ns, "link", "set", "lo", "up")
		p.ip(ns, "link", "set", "eth0", "address", MAC(b.Address))
		p.ip(ns, "addr", "add", netip.PrefixFrom(b.Address, 24).String(), "dev", "eth0")
		p.ip(ns, "link", "set", "eth0", "addrgenmode", "none")
		p.ip(ns, "link", "set", "eth0", "up")
		if upstreamNetns(n) != "" {
			p.ip(ns, "route", "add", "default", "via", n.Router().String())
		}
		p.down("ip", "netns", "del", ns)
	}
	p.attach(port, bridge(n))
	p.nft("bridge", "cyb-"+b.Name, pinTable(pin(port, b.Address)))
	p.nft("inet", "cyb-"+b.Name, detached(port))
	p.down("ip", "link", "del", port)
	return p
}

// Networkd is the systemd-networkd config cyac writes into the box for
// eth0 on every start. DNS is the gateway's resolver on the router (.1);
// a sealed network has neither. Networks are IPv4-only, so eth0 gets
// no IPv6 address at all: with even a link-local one, glibc's
// AI_ADDRCONFIG counts IPv6 as usable, and apt, curl and the like try
// every AAAA record (and fail with "Network is unreachable") first.
func Networkd(c *conf.Config, b *conf.Box) string {
	n := c.Networks[b.Network]
	var s strings.Builder
	s.WriteString("# written by cyac on every start\n[Match]\nName=eth0\n\n[Network]\n")
	fmt.Fprintf(&s, "Address=%s\n", netip.PrefixFrom(b.Address, 24))
	if upstreamNetns(n) != "" {
		// The gateway's resolver listens on the router's address. A
		// sealed network has neither.
		fmt.Fprintf(&s, "Gateway=%[1]s\nDNS=%[1]s\nDomains=%[2]s\n", n.Router(), Domain)
	}
	s.WriteString("LinkLocalAddressing=no\nIPv6AcceptRA=no\n")
	return s.String()
}

// Domain is the DNS zone the gateways' resolvers answer for, each client
// with its own network's names only, and which boxes also search.
const Domain = conf.Domain
