// Package render turns one object from the conf into the plan its unit
// carries out: the commands that create its kernel objects, and the ones
// that remove them. It is pure, like conf and units, so every plan can be
// read and tested as text; package run is what executes them.
//
// Each plan owns its objects outright. Nothing is shared between units:
// a network owns its bridge and its leg into the router, a service owns its
// netns and its link to the router, a box owns its port, and each owns its
// own nft tables. That is what lets Down be "delete what I own".
package render

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/makethisright/cy/internal/conf"
)

// Step is one command: argv, and what to feed its stdin (nft scripts).
// A step with IfExists runs only if that path exists, and its failure
// doesn't fail the plan but skips the rest of the steps with that path:
// that is how a network or router that comes back puts the legs of what
// kept running back in place (see rejoin), as far as they still fit.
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
func ServiceNetns(s string) string { return "cysvc-" + s }
func BoxNetns(b string) string     { return "cybox-" + b }

// BoxTable is the bridge table with the rules for box b's port.
func BoxTable(b string) string { return "cyb-" + b }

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

// private is what no router forwards to an exit: other hosts' LANs, CGNAT,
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

// Public reports whether addr is an IPv4 address that routers
// forward to.
func Public(addr netip.Addr) bool {
	return addr.Is4() && !slices.ContainsFunc(privateRanges, func(p netip.Prefix) bool { return p.Contains(addr) })
}

// hostUplink is the host's side of the way out for direct service name,
// whose traffic arrives on hostIf from addr.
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

// hostForward is what the host drops of a direct service's traffic before
// forwarding the rest: the same private ranges the router already drops,
// in case its rules are gone, and, with Uplink=, every interface but that
// one. Its resolver (DNS=, which may well be on the LAN) stays reachable:
// only the tenant's resolver asks it from the router, whose own rules drop
// the private range for clients.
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
// the leg into the router (.1), if there is one. If it comes back while
// boxes on it kept running, it puts their ports, which outlive the bridge,
// back on it.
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
	if !n.Sealed() {
		networkLeg(&p, n)
	}
	// Even if sealed: the router adds the leg when the network gets a route.
	p.down("ip", "link", "del", networkLegName(n))
	var ports []string
	for _, name := range slices.Sorted(maps.Keys(c.Boxes)) {
		if b := c.Boxes[name]; b.Network == n.Name {
			ports = append(ports, Port(b))
		}
	}
	for _, port := range ports {
		p.rejoin(linkPath(port), func() { p.attach(port, br) })
	}
	return p
}

// networkLeg is network n's leg into its tenant's router, the .1 on it.
func networkLeg(p *Plan, n *conf.Network) {
	ns := RouterNetns(conf.TenantOf(n.Name))
	hostIf, leg := networkLegName(n), fmt.Sprintf("n%d", n.Index)
	p.ip("", "link", "add", hostIf, "type", "veth", "peer", "name", leg, "netns", ns)
	p.attach(hostIf, bridge(n))
	// Members keep their ARP entry for .1 when the router restarts.
	p.ip(ns, "link", "set", leg, "address", MAC(n.Router()))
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
// ports, which toOthers are also for, and input for frames to the host
// itself. Their priority must not be 0:
// if br_netfilter loads later, IP packets skip bridge chains of its own
// priority.
func pinTable(rules, toOthers string) string {
	return "\tchain forward {\n\t\ttype filter hook forward priority filter; policy accept;\n" + rules + toOthers +
		"\t}\n\tchain input {\n\t\ttype filter hook input priority filter; policy accept;\n" + rules + "\t}\n"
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
		if !n.Sealed() {
			p.ip(ns, "route", "add", "default", "via", n.Router().String())
		}
		p.down("ip", "netns", "del", ns)
	}
	p.attach(port, bridge(n))
	if n.Sealed() {
		p.nft("bridge", BoxTable(b.Name), pinTable(pin(port, b.Address), ""))
	} else {
		p.nft("bridge", BoxTable(b.Name), egress(n)+pinTable(pin(port, b.Address), fmt.Sprintf("\t\tiifname %q ether type ip jump egress\n", port)))
	}
	p.nft("inet", "cyb-"+b.Name, detached(port))
	p.down("ip", "link", "del", port)
	return p
}

// Networkd is the systemd-networkd config cyac writes into the box for
// eth0 on every start. DNS is the router's resolver (.1);
// a sealed network has neither. Networks are IPv4-only, so eth0 gets
// no IPv6 address at all: with even a link-local one, glibc's
// AI_ADDRCONFIG counts IPv6 as usable, and apt, curl and the like try
// every AAAA record (and fail with "Network is unreachable") first.
func Networkd(c *conf.Config, b *conf.Box) string {
	n := c.Networks[b.Network]
	var s strings.Builder
	s.WriteString("# written by cyac on every start\n[Match]\nName=eth0\n\n[Network]\n")
	fmt.Fprintf(&s, "Address=%s\n", netip.PrefixFrom(b.Address, 24))
	if !n.Sealed() {
		fmt.Fprintf(&s, "Gateway=%[1]s\nDNS=%[1]s\nDomains=%[2]s\n", n.Router(), Domain)
	}
	s.WriteString("LinkLocalAddressing=no\nIPv6AcceptRA=no\n")
	return s.String()
}

// Domain is the DNS zone the routers' resolvers answer for, each client
// with its own network's names only, and which boxes also search.
const Domain = conf.Domain
