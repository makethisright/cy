// Package conf defines the objects that cradle's state declares: networks,
// services and boxes. An Object is a list of settings, such as
// Image=ghcr.io/me/web, that package state keeps; everything else (units, VM
// configs, kernel objects) is derived from them. Build checks the objects
// and gives them types.
//
// Each object belongs to a tenant: names are unique within a tenant, and an
// object only refers to objects of its own tenant. On the host, an
// object goes by its full name, <name>.<tenant>, or just <name> in the
// default tenant (see FullName).
package conf

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"

	"github.com/makethisright/cradle/internal/agent"
)

// The primitives. Their units are cradle-<kind>@<name>.service.
const (
	KindNetwork = "network"
	KindService = "service"
	KindBox     = "box"
)

// What carries a tenant's routes. These have units but aren't declared: cradle
// derives them from the tenant's networks and services.
const (
	KindRouter = "router" // by tenant: its router
	KindNetns  = "netns"  // by service: the netns its units run in
	KindAttach = "attach" // by service: the routes that lead to it while its units run
)

// Address plan, all inside 10.44.0.0/16:
//
//	10.44.<network Index>.0/24   one per network, Index 0 to 253
//	10.44.254.<2*Index>/31       a direct service's uplink to the host
//	10.44.255.<2*Index>/31       any other service's link to its router
//
// and in each network, .1 is the tenant's router, .2 is unused (the host
// is on no network), and .3 to .254 are its boxes. Nobody picks these
// numbers: package lease hands them out by kind and name, before anything
// renders, since boxes find each other by name in DNS and only need the
// numbers to be unique and to stay put.
const (
	MaxNetworkIndex = 253
	MaxLinkIndex    = 127
	FirstMember     = 3   // a network's boxes: .3
	LastMember      = 254 // to .254
)

// DefaultTenant is the tenant whose objects go by their bare names.
const DefaultTenant = "default"

// DefaultImage is the Image= of a box created without one.
const DefaultImage = "ghcr.io/makethisright/cybuntu:latest"

// Network is a Linux bridge: one broadcast domain on 10.44.<Index>.0/24.
// What its members reach beyond each other is exactly what it routes.
type Network struct {
	Name   string  // full name (see FullName)
	Index  int     // 0 to MaxNetworkIndex, leased; picks the /24
	Routes []Route // Route=, any number
	Egress string  // Egress=: Audit or Enforce, or "" on a sealed network
}

// Prefix is the network's subnet.
func (n *Network) Prefix() netip.Prefix {
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 44, byte(n.Index), 0}), 24)
}

// Sealed reports whether the network's members only reach each other.
func (n *Network) Sealed() bool { return len(n.Routes) == 0 }

// Router is the router's leg (.1), where its resolver answers.
func (n *Network) Router() netip.Addr { return n.Addr(1) }

// Addr is the address in the network that ends in last.
func (n *Network) Addr(last byte) netip.Addr {
	return netip.AddrFrom4([4]byte{10, 44, byte(n.Index), last})
}

// Workload is what a box runs: an OCI image, a disk seeded from it, and
// how to run it. Image may be empty once the disk exists: the disk then
// stays as it is.
type Workload struct {
	// Image is the image the disk is seeded from. When it changes, the
	// disk is seeded again from the new one, unless Root says keep.
	Image string
	// Root is "keep" to never reseed the disk when Image changes,
	// "replace" to reseed it, or "" to follow the image the disk came
	// from: its cyac.nullvoid.space/root=keep label keeps it, and without
	// one it is replaced.
	Root     string
	Exec     []string // overrides the image's ENTRYPOINT+CMD
	Env      []string // KEY=VALUE, added to the image's
	WorkDir  string
	User     string
	CPUs     int
	MemoryMB int
	DiskMB   int
}

// Service is where routes lead: a netns that systemd units run in, with a
// link to the tenant's router, or the direct way out through the host.
type Service struct {
	Name    string   // full name (see FullName)
	Index   int      // 0 to MaxLinkIndex, leased; picks the link's /31
	Units   []string // Unit=: the systemd units that run in its netns
	Type    string   // Type=: the ServiceType that Process comes from, instead of Units
	Process *Process
	Exit    string // Exit=: the interface it forwards out of, if any
	DNS     string // an exit's resolver; "" for the default ones
	Direct  bool   // leaves through the host, with no units or netns
	Uplink  string // direct: the only host interface to leave by, if set
	Routes  []Route
}

// IsExit reports whether s forwards packets, rather than accepting
// connections.
func (s *Service) IsExit() bool { return s.Direct || s.Exit != "" }

// UplinkNet is a direct service's /31: the host's end, then the router's.
func (s *Service) UplinkNet() (host, router netip.Prefix) { return link(254, s.Index) }

// Link is any other service's /31: the router's end, then the service's.
func (s *Service) Link() (router, svc netip.Prefix) { return link(255, s.Index) }

func link(third byte, index int) (netip.Prefix, netip.Prefix) {
	a := netip.AddrFrom4([4]byte{10, 44, third, byte(2 * index)})
	return netip.PrefixFrom(a, 31), netip.PrefixFrom(a.Next(), 31)
}

// DefaultMemoryMB is a workload's Memory= when omitted, in MiB.
const DefaultMemoryMB = 1024

// minMemoryMB is the least Memory= accepted, in MiB. The guest kernel alone
// takes about 60 MiB to load.
const minMemoryMB = 128

// DefaultMemoryMinMB is a box's inferred lower memory bound for ballooning
// when MemoryMin= is omitted: a quarter of memMB, at least 256 MiB, capped
// at memMB.
func DefaultMemoryMinMB(memMB int) int {
	return min(memMB, max(256, memMB/4))
}

// Box is a VM with a disk, in one network.
type Box struct {
	Name     string // full name (see FullName)
	Workload Workload
	// MemoryMinMB is the lower memory bound for VM memory ballooning
	// (MemoryMin=). Zero means DefaultMemoryMinMB.
	MemoryMinMB int
	// Volumes are paths kept on the box's data disk, on top of its
	// image's VOLUMEs: they outlive a reseed (Volume=, repeatable).
	Volumes   []string
	DataMB    int // the data disk's size, shared by every volume (DataSize=; default DiskSize=)
	Network   string
	Address   netip.Addr // in its network, leased (see FirstMember)
	Autostart bool       // started with cradle.target
}

// Config is every object that checked out, each kind by full name.
// References between objects are full names too.
type Config struct {
	Networks map[string]*Network
	Services map[string]*Service
	Boxes    map[string]*Box

	// VIPs is the virtual IP of each route for a name, leased.
	VIPs map[Route]netip.Addr

	// ExposePorts is the sorted TCP ports that the internal TLS proxy listens on
	// in each tenant's router (80 for HTTP redirect, plus each endpoint's HTTPS
	// port), or empty when no endpoints are configured.
	ExposePorts []int `json:",omitempty"`
	// InternalCADir is the host directory holding ca.crt and ca.key for the
	// internal TLS proxy, or empty when no endpoints are configured.
	InternalCADir string `json:",omitempty"`
}

// Problem is an object that can't be used, and why. An object is also a
// problem when something it depends on is. Name is the object's full name.
type Problem struct {
	Kind, Name string
	Err        error
}

func (p Problem) Error() string { return fmt.Sprintf("%s: %v", Label(p.Kind, p.Name), p.Err) }

var validName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// ValidName reports whether name can name an object. Names end up in unit
// names, interface names and hostnames, so they stay short and plain.
func ValidName(name string) bool { return validName.MatchString(name) }

// FullName is how the object name of tenant goes on the host: in unit
// names, netns and nft tables, disks, leases, routes and hostnames. It is
// <name>.<tenant>, or name alone in the default tenant, so a host with
// only that tenant names everything as before. Names hold no dot, so a
// full name splits back unambiguously (see SplitName); it reads like a
// hostname, which <port>.<full name>.<root> is.
func FullName(name, tenant string) string {
	if tenant == DefaultTenant {
		return name
	}
	return name + "." + tenant
}

// SplitName is FullName backwards. ok is false if full isn't a valid full
// name.
func SplitName(full string) (name, tenant string, ok bool) {
	name, tenant, dot := strings.Cut(full, ".")
	if !dot {
		tenant = DefaultTenant
	}
	ok = ValidName(name) && ValidName(tenant) && (!dot || tenant != DefaultTenant)
	return name, tenant, ok
}

// ValidFullName reports whether full is a valid full name.
func ValidFullName(full string) bool {
	_, _, ok := SplitName(full)
	return ok
}

// NameOf is the name, within its tenant, of the object with full name
// full.
func NameOf(full string) string {
	name, _, _ := SplitName(full)
	return name
}

// TenantOf is the tenant of the object with full name full.
func TenantOf(full string) string {
	_, tenant, _ := SplitName(full)
	return tenant
}

// Build checks objs together. Objects that can't be used, or that depend on
// one that can't, come back as problems and are left out of the Config, so
// one bad object never takes down unrelated ones. types are those that a
// service can have.
func Build(objs []Object, types ...ServiceType) (*Config, []Problem) {
	c := &Config{Networks: map[string]*Network{}, Services: map[string]*Service{}, Boxes: map[string]*Box{}}
	var probs []Problem
	for _, o := range objs {
		if err := c.add(o, types); err != nil {
			probs = append(probs, Problem{o.Kind, o.Name, err})
		}
	}
	return c, append(probs, c.check(probs)...)
}

func (c *Config) add(o Object, types []ServiceType) error {
	_, tenant, ok := SplitName(o.Name)
	if !ok {
		return errors.New("invalid name")
	}
	ref := func(name string) string { return FullName(name, tenant) }
	f := newFields(o.Settings)
	switch o.Kind {
	case KindNetwork:
		return c.parseNetwork(o.Name, ref, f)
	case KindService:
		return c.parseService(o.Name, ref, f, types)
	case KindBox:
		return c.parseBox(o.Name, ref, f)
	}
	return fmt.Errorf("unknown kind %q", o.Kind)
}

func (c *Config) parseBox(name string, ref func(string) string, f *fields) error {
	b := &Box{
		Name:        name,
		Workload:    parseWorkload(f),
		MemoryMinMB: f.sizeMB("MemoryMin"),
		DataMB:      f.sizeMB("DataSize"),
		Network:     f.one("Network"),
		Autostart:   f.boolean("Autostart"),
	}
	if f.err == nil {
		if effMem := cmp.Or(b.Workload.MemoryMB, DefaultMemoryMB); b.MemoryMinMB > effMem {
			f.fail(bad("MemoryMin", fmt.Sprintf("%dM", b.MemoryMinMB), fmt.Sprintf("exceeds Memory (%dM)", effMem)))
		}
	}
	for _, v := range f.all("Volume") {
		if !agent.VolumeOK(v) {
			f.fail(bad("Volume", v, "want a clean absolute path other than /"))
		}
		b.Volumes = append(b.Volumes, v)
	}
	if f.err == nil && !ValidName(b.Network) {
		f.fail(fmt.Errorf("needs Network=<name>"))
	}
	if err := f.done(); err != nil {
		return err
	}
	b.Network = ref(b.Network)
	c.Boxes[name] = b
	return nil
}

func parseWorkload(f *fields) Workload {
	w := Workload{
		Image:    f.one("Image"),
		Env:      f.all("Env"),
		WorkDir:  f.one("WorkingDirectory"),
		User:     f.one("User"),
		CPUs:     f.intIn("CPU", 1, 256),
		MemoryMB: f.sizeMB("Memory"),
		DiskMB:   f.sizeMB("DiskSize"),
		Root:     f.one("Root"),
	}
	if w.MemoryMB > 0 && w.MemoryMB < minMemoryMB {
		f.fail(bad("Memory", fmt.Sprintf("%dM", w.MemoryMB), fmt.Sprintf("want at least %dM, such as 512M or 4G", minMemoryMB)))
	}
	if exec := f.one("Exec"); exec != "" {
		var err error
		if w.Exec, err = splitWords(exec); err != nil {
			f.fail(bad("Exec", exec, err.Error()))
		}
	}
	for _, kv := range w.Env {
		if k, _, ok := strings.Cut(kv, "="); !ok || k == "" {
			f.fail(bad("Env", kv, "want KEY=VALUE"))
		}
	}
	if w.Root != "" && w.Root != "keep" && w.Root != "replace" {
		f.fail(bad("Root", w.Root, "want keep or replace"))
	}
	return w
}

func bad(key, value, why string) error {
	return fmt.Errorf("%s=%s: %s", key, Setting{key, value}.WithoutSecret().Value, why)
}

// splitWords splits a command line on spaces, honouring single and double
// quotes and backslash escapes inside double quotes. No variables, no
// globbing.
func splitWords(s string) ([]string, error) {
	var (
		words []string
		cur   strings.Builder
		in    bool // inside a word
		quote rune
	)
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote == 0 && (r == ' ' || r == '\t'):
			if in {
				words = append(words, cur.String())
				cur.Reset()
				in = false
			}
		case quote == 0 && (r == '"' || r == '\''):
			quote, in = r, true
		case quote != 0 && r == quote:
			quote = 0
		case quote == '"' && r == '\\' && i+1 < len(rs):
			i++
			cur.WriteRune(rs[i])
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated %c quote", quote)
	}
	if in {
		words = append(words, cur.String())
	}
	return words, nil
}
