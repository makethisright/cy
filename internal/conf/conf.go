// Package conf reads cyac's declared state: one ini file per object in a
// tenant's directory under the conf directory, named <name>.<primitive>.
// The four primitives are cynetwork, cygateway, cyservice and cybox. These
// files are the only state cyac has; everything else (units, VM configs,
// kernel objects) is derived from them.
//
// Each subdirectory of the conf directory is a tenant, named after it,
// with files of its own: names are unique within a tenant, and an object
// only refers to objects of its own tenant. Files at the top of the conf
// directory belong to no tenant and are not loaded. On the host, an
// object goes by its full name, <name>.<tenant>, or just <name> in the
// default tenant (see FullName).
//
// conf is pure: it reads files and checks them, and touches nothing else.
package conf

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/makethisright/cy/internal/agent"
)

// Dir is where the files live: $CYAC_CONF, or else /var/lib/cyac/conf,
// under /var so the CLI can write it on hosts where /etc is read-only
// (NixOS). cyac-generator gets $CYAC_CONF from systemd's
// ManagerEnvironment= and hands it to the units it writes.
func Dir() string { return cmp.Or(os.Getenv("CYAC_CONF"), "/var/lib/cyac/conf") }

// The primitives, which are also the file extensions and unit prefixes.
const (
	KindNetwork = "cynetwork"
	KindGateway = "cygateway"
	KindService = "cyservice"
	KindBox     = "cybox"
)

// What carries a tenant's routes. These have units but no files: cyac
// derives them from the tenant's networks and services.
const (
	KindRouter = "cyrouter" // by tenant: its router
	KindNetns  = "cyns"     // by service: the netns its units run in
	KindAttach = "cyattach" // by service: the routes that lead to it while its units run
)

// Address plan, all inside 10.42.0.0/16:
//
//	10.42.<network Index>.0/24   one per network, Index 0 to 253
//	10.42.254.<2*Index>/31       a direct gateway's uplink to the host
//
//	10.42.255.<2*Index>/31       a service's link to its gateway
//
// and in each network, .1 is the gateway, .2 is unused (the host is on no
// network), and .3 to .254 are its services and boxes, from one pool. Nobody picks these numbers: package
// lease hands them out by kind and name,
// before anything renders, since boxes and services find each other by
// name in DNS and only need the numbers to be unique and to stay put.
const (
	MaxNetworkIndex = 253
	MaxLinkIndex    = 127
	FirstMember     = 3   // a network's services and boxes: .3
	LastMember      = 254 // to .254
)

// DefaultTenant is the tenant whose objects go by their bare names.
const DefaultTenant = "default"

// Network is a Linux bridge: one broadcast domain on 10.42.<Index>.0/24.
// What its members reach beyond each other is exactly what it attaches.
type Network struct {
	Name     string   // full name (see FullName)
	Index    int      // 0 to MaxNetworkIndex, leased; picks the /24
	Services []string // Attach=service:<name>, any number
	Gateway  string   // Attach=gateway:<name>, at most one; "" = sealed
	Routes   []Route  // Route=, any number; set by LoadRoutes only
}

// Prefix is the network's subnet.
func (n *Network) Prefix() netip.Prefix {
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 42, byte(n.Index), 0}), 24)
}

// Sealed reports whether the network's members only reach each other.
func (n *Network) Sealed() bool { return n.Gateway == "" && len(n.Routes) == 0 }

// Router is the gateway's leg (.1), where its resolver answers.
func (n *Network) Router() netip.Addr { return n.Addr(1) }

// Addr is the address in the network that ends in last.
func (n *Network) Addr(last byte) netip.Addr {
	return netip.AddrFrom4([4]byte{10, 42, byte(n.Index), last})
}

// Gateway is a netns with one uplink. Networks and services plug their
// own legs into it.
type Gateway struct {
	Name   string // full name (see FullName)
	Index  int    // 0 to MaxLinkIndex, leased; picks the uplink /31
	Kind   string // "direct" or "wireguard"
	Config string // wireguard: path to its wg-quick file, read at start
	DNS    string // upstream resolver for its networks; may be empty
	// Uplink is a direct gateway's Uplink=: the host interface its
	// traffic may leave by. Empty means any interface the host routes to.
	Uplink string
}

// Workload is what cybox and cyservice share, under the same keys: an OCI
// image, a disk seeded from it, and how to run it. Image may be empty
// once the disk exists: the disk then stays as it is.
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
	Runtime  string // "" means the kind's default (see package run)
}

// Service is a confined container with a leg in every network that
// attaches it and a link to one gateway.
type Service struct {
	Name     string          // full name (see FullName)
	Index    int             // 0 to MaxLinkIndex, leased; picks the gateway link /31
	Octets   map[string]byte // network -> last octet there, leased (see FirstMember)
	Workload Workload
	Gateway  string
	Secrets  []Secret

	// The rest is set by LoadRoutes only, which leaves Octets, Workload,
	// Gateway and Secrets empty.
	Units  []string // Unit=: the systemd units that run in its netns
	Exit   string   // Exit=: the interface it forwards out of, if any
	DNS    string   // an exit's resolver; "" for the default ones
	Direct bool     // leaves through the host, with no units or netns
	Uplink string   // direct: the only host interface to leave by, if set
	Routes []Route
}

// IsExit reports whether s forwards packets, rather than accepting
// connections.
func (s *Service) IsExit() bool { return s.Direct || s.Exit != "" }

// Secret is handed to the service by systemd (LoadCredential=) and shows
// up as /run/secrets/<Name> in the container. cyac never reads it.
type Secret struct {
	Name string
	Path string // absolute path on the host
}

// AddressIn is the service's address on network n, which must attach it.
func (s *Service) AddressIn(n *Network) netip.Addr { return n.Addr(s.Octets[n.Name]) }

// UplinkNet is a direct gateway's /31 to the host: the host end, then the
// gateway's.
func (g *Gateway) UplinkNet() (host, gw netip.Prefix) { return link(254, g.Index) }

// Link is a service's /31 to its gateway: the gateway's end, then the
// service's.
func (s *Service) Link() (gw, svc netip.Prefix) { return link(255, s.Index) }

func link(third byte, index int) (netip.Prefix, netip.Prefix) {
	a := netip.AddrFrom4([4]byte{10, 42, third, byte(2 * index)})
	return netip.PrefixFrom(a, 31), netip.PrefixFrom(a.Next(), 31)
}

// DefaultMemoryMB is a workload's Memory= when omitted, in MiB.
const DefaultMemoryMB = 1024

// DefaultMemoryMinMB is a box's inferred lower memory bound for ballooning
// when MemoryMin= is omitted: a quarter of memMB, at least 256 MiB, capped
// at memMB.
func DefaultMemoryMinMB(memMB int) int {
	return min(memMB, max(256, memMB/4))
}

// Box is a VM (or runc container) with a disk, in one network.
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
	Autostart bool       // started with cyac.target
}

// Config is every object in the conf dir that parsed and checked out,
// each kind by full name. References between objects are full names too.
type Config struct {
	Networks map[string]*Network
	Gateways map[string]*Gateway
	Services map[string]*Service
	Boxes    map[string]*Box

	// VIPs is the virtual IP of each route for a name, leased.
	VIPs map[Route]netip.Addr

	routed bool // the format LoadRoutes reads
}

// Problem is a file that can't be used, and why. A file is also a problem
// when something it depends on is. Name is the object's full name.
type Problem struct {
	Kind, Name string
	Err        error
}

func (p Problem) Error() string { return fmt.Sprintf("%s: %v", file(p.Kind, p.Name), p.Err) }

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

// HasTenant reports whether conf dir dir has tenant, which the default
// tenant always is.
func HasTenant(dir, tenant string) bool {
	if tenant == DefaultTenant {
		return true
	}
	fi, err := os.Stat(filepath.Join(dir, tenant))
	return ValidName(tenant) && err == nil && fi.IsDir()
}

// Load reads the object files in each tenant subdirectory of dir.
// Files that fail to parse or check, or that depend on one that did, come
// back as problems and are left out of the Config, so one bad file never
// takes down unrelated objects.
func Load(dir string) (*Config, []Problem, error) { return loadInto(&Config{}, dir) }

func loadInto(c *Config, dir string) (*Config, []Problem, error) {
	c.Networks = map[string]*Network{}
	c.Gateways = map[string]*Gateway{}
	c.Services = map[string]*Service{}
	c.Boxes = map[string]*Box{}
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var probs []Problem
	for _, e := range ents {
		if !e.IsDir() || !ValidName(e.Name()) {
			continue
		}
		sub := filepath.Join(dir, e.Name())
		tents, err := os.ReadDir(sub)
		if err != nil {
			return nil, nil, err
		}
		probs = append(probs, c.loadTenant(sub, e.Name(), tents)...)
	}
	if c.routed {
		return c, append(probs, c.checkRoutes(probs)...), nil
	}
	return c, append(probs, c.check()...), nil
}

// loadTenant reads the object files of tenant, which are ents in dir.
func (c *Config) loadTenant(dir, tenant string, ents []os.DirEntry) []Problem {
	var probs []Problem
	for _, e := range ents {
		name, kind, ok := strings.Cut(e.Name(), ".")
		if !ok || sections[kind] == "" || e.IsDir() {
			continue
		}
		if !ValidName(name) {
			probs = append(probs, Problem{kind, FullName(name, tenant), fmt.Errorf("invalid name")})
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err == nil {
			err = c.parse(bytes.NewReader(data), kind, name, tenant)
		}
		if err != nil {
			probs = append(probs, Problem{kind, FullName(name, tenant), err})
		}
	}
	return probs
}

// Path is where the file for the object with full name full lives in dir.
func Path(dir, kind, full string) string { return filepath.Join(dir, file(kind, full)) }

func file(kind, full string) string {
	name, tenant, _ := SplitName(full)
	return tenant + "/" + name + "." + kind
}

// sections is the one section each kind keeps its keys in.
var sections = map[string]string{
	KindNetwork: "Network",
	KindGateway: "Gateway",
	KindService: "Service",
	KindBox:     "Box",
}

// CheckNew reports whether data, as the file of kind/full, would load
// beside the objects in dir, which must not have one by that name yet.
func CheckNew(dir, kind, full string, data []byte) error {
	name, tenant, ok := SplitName(full)
	if !ok {
		return fmt.Errorf("invalid name %q", full)
	}
	c, _, err := Load(dir)
	if err != nil {
		return err
	}
	if err := c.parse(bytes.NewReader(data), kind, name, tenant); err != nil {
		return err
	}
	for _, p := range c.check() {
		if p.Kind == kind && p.Name == full {
			return p.Err
		}
	}
	return nil
}

func (c *Config) parse(r io.Reader, kind, name, tenant string) error {
	sec, err := parseSection(r, sections[kind])
	if err != nil {
		return err
	}
	full := FullName(name, tenant)
	ref := func(name string) string { return FullName(name, tenant) }
	if c.routed {
		switch kind {
		case KindNetwork:
			return c.parseRoutedNetwork(full, ref, sec)
		case KindGateway:
			return fmt.Errorf("%s is replaced by Route= and %s", KindGateway, KindService)
		case KindService:
			return c.parseRoutedService(full, ref, sec)
		}
	}
	switch kind {
	case KindNetwork:
		return c.parseNetwork(full, ref, sec)
	case KindGateway:
		return c.parseGateway(full, sec)
	case KindService:
		return c.parseService(full, ref, sec)
	case KindBox:
		return c.parseBox(full, ref, sec)
	}
	return nil
}

func (c *Config) parseNetwork(name string, ref func(string) string, f *fields) error {
	n := &Network{Name: name}
	for _, a := range f.all("Attach") {
		kind, target, _ := strings.Cut(a, ":")
		if !ValidName(target) || (kind != "service" && kind != "gateway") {
			return bad("Attach", a, "want service:<name> or gateway:<name>")
		}
		target = ref(target)
		if kind == "service" {
			if slices.Contains(n.Services, target) {
				return bad("Attach", a, "given twice")
			}
			n.Services = append(n.Services, target)
		} else {
			if n.Gateway != "" {
				return fmt.Errorf("a network attaches at most one gateway")
			}
			n.Gateway = target
		}
	}
	if err := f.done(); err != nil {
		return err
	}
	c.Networks[name] = n
	return nil
}

func (c *Config) parseGateway(name string, f *fields) error {
	g := &Gateway{Name: name, Kind: f.one("Kind"), Config: f.one("Config"), DNS: f.one("DNS"), Uplink: f.one("Uplink")}
	if err := f.done(); err != nil {
		return err
	}
	switch g.Kind {
	case "direct":
		if g.Config != "" {
			return fmt.Errorf("[Gateway] Config= only applies to Kind=wireguard")
		}
		if g.Uplink != "" && !ifname.MatchString(g.Uplink) {
			return bad("Uplink", g.Uplink, "want a host interface name")
		}
	case "wireguard":
		if g.Uplink != "" {
			return fmt.Errorf("[Gateway] Uplink= only applies to Kind=direct; a wireguard gateway leaves by its tunnel")
		}
		if !filepath.IsAbs(g.Config) {
			return bad("Config", g.Config, "Kind=wireguard needs the absolute path of a wg-quick file")
		}
	default:
		return bad("Kind", g.Kind, "want direct or wireguard")
	}
	if g.DNS != "" {
		if _, err := netip.ParseAddr(g.DNS); err != nil {
			return bad("DNS", g.DNS, err.Error())
		}
	}
	c.Gateways[name] = g
	return nil
}

var (
	ifname     = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)
	secretName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
)

func (c *Config) parseService(name string, ref func(string) string, f *fields) error {
	s := &Service{Name: name, Workload: parseWorkload(f), Gateway: f.one("Gateway")}
	for _, v := range f.all("Secret") {
		n, p, _ := strings.Cut(v, ":")
		if !secretName.MatchString(n) || !filepath.IsAbs(p) {
			f.fail(bad("Secret", v, "want NAME:/absolute/path"))
		} else if slices.ContainsFunc(s.Secrets, func(x Secret) bool { return x.Name == n }) {
			f.fail(bad("Secret", v, "name given twice"))
		} else {
			s.Secrets = append(s.Secrets, Secret{n, p})
		}
	}
	if f.err == nil && !ValidName(s.Gateway) {
		f.fail(fmt.Errorf("[Service] needs Gateway=<name>"))
	}
	if err := f.done(); err != nil {
		return err
	}
	s.Gateway = ref(s.Gateway)
	c.Services[name] = s
	return nil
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
		f.fail(fmt.Errorf("[Box] needs Network=<name>"))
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
		Runtime:  f.one("Runtime"),
		Root:     f.one("Root"),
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

// check resolves references in dependency order (Gateway <- Service <- Network <- Box),
// dropping every object that refers to a missing or dropped one.
func (c *Config) check() []Problem {
	var probs []Problem
	for _, name := range slices.Sorted(maps.Keys(c.Boxes)) {
		if c.Services[name] != nil {
			probs = append(probs, Problem{KindBox, name, fmt.Errorf("name already used by %s %s", KindService, name)})
			delete(c.Boxes, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		if gw := c.Services[name].Gateway; c.Gateways[gw] == nil {
			probs = append(probs, Problem{KindService, name, fmt.Errorf("gateway %s: not usable", gw)})
			delete(c.Services, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		n := c.Networks[name]
		if n.Gateway != "" && c.Gateways[n.Gateway] == nil {
			probs = append(probs, Problem{KindNetwork, name, fmt.Errorf("gateway %s: not usable", n.Gateway)})
			delete(c.Networks, name)
			continue
		}
		for _, s := range n.Services {
			if c.Services[s] == nil {
				probs = append(probs, Problem{KindNetwork, name, fmt.Errorf("service %s: not usable", s)})
				delete(c.Networks, name)
				break
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Boxes)) {
		if net := c.Boxes[name].Network; c.Networks[net] == nil {
			probs = append(probs, Problem{KindBox, name, fmt.Errorf("network %s: not usable", net)})
			delete(c.Boxes, name)
		}
	}
	return probs
}

// AttachedBy lists the networks that attach service s, sorted.
func (c *Config) AttachedBy(s string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		if slices.Contains(c.Networks[name].Services, s) {
			out = append(out, name)
		}
	}
	return out
}

func bad(key, value, why string) error { return fmt.Errorf("%s=%s: %s", key, value, why) }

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
