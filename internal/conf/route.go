package conf

import (
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

// Domain is the DNS zone for names that only exist inside cyac.
const Domain = "cyac.internal"

// DirectService is the exit through the host that every tenant has, with
// or without a file.
const DirectService = "direct"

// What Egress= does with connections to addresses that a box didn't look
// up (see docs/specs/egress-audit.md): both record them, and Enforce also
// drops them.
const (
	Audit   = "audit"
	Enforce = "enforce"
)

// Route sends a DNS name, or everything else if Name is empty, to a
// service.
type Route struct {
	Name    string // lower case, no trailing dot; "" for default
	Service string // full name (see FullName)
}

// VIPRange is where virtual IPs are leased from.
var VIPRange = netip.MustParsePrefix("198.18.0.0/15")

// MaxVIPIndex is the last usable index in VIPRange. Index 0 is not used.
const MaxVIPIndex = 1<<17 - 2

// VIPAddr is the virtual IP with the given index in VIPRange.
func VIPAddr(index int) netip.Addr {
	a := VIPRange.Addr().As4()
	return netip.AddrFrom4([4]byte{a[0], a[1] + byte(index>>16), byte(index >> 8), byte(index)})
}

var (
	ifname   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)
	hostname = regexp.MustCompile(`^([a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	unitName = regexp.MustCompile(`^[A-Za-z0-9:_.\\-]+(@[A-Za-z0-9:_.\\-]+)?\.service$`)
)

func parseRoutes(f *fields, ref func(string) string) []Route {
	var routes []Route
	for _, v := range f.all("Route") {
		words := strings.Fields(v)
		if len(words) != 2 {
			f.fail(bad("Route", v, "want <name>|default service:<name>"))
			continue
		}
		service, ok := strings.CutPrefix(words[1], "service:")
		if !ok || !ValidName(service) {
			f.fail(bad("Route", v, "want <name>|default service:<name>"))
			continue
		}
		name := strings.TrimSuffix(strings.ToLower(words[0]), ".")
		if name == "default" {
			name = ""
		} else if len(name) > 253 || !hostname.MatchString(name) {
			f.fail(bad("Route", v, "want a full DNS name or default"))
			continue
		}
		if slices.ContainsFunc(routes, func(r Route) bool { return r.Name == name }) {
			f.fail(bad("Route", v, words[0]+" given twice"))
			continue
		}
		routes = append(routes, Route{name, ref(service)})
	}
	return routes
}

func (c *Config) parseNetwork(name string, ref func(string) string, f *fields) error {
	n := &Network{Name: name, Routes: parseRoutes(f, ref), Egress: f.one("Egress")}
	if err := f.done(); err != nil {
		return err
	}
	switch {
	case n.Egress != "" && n.Egress != Audit && n.Egress != Enforce:
		return bad("Egress", n.Egress, "want audit or enforce")
	case n.Egress != "" && n.Sealed():
		return fmt.Errorf("[Network] Egress= needs a Route=")
	case n.Egress == "" && !n.Sealed():
		n.Egress = Audit
	}
	c.Networks[name] = n
	return nil
}

func (c *Config) parseService(name string, ref func(string) string, f *fields) error {
	kind := f.one("Kind")
	s := &Service{
		Name:   name,
		Units:  f.all("Unit"),
		Exit:   f.one("Exit"),
		DNS:    f.one("DNS"),
		Uplink: f.one("Uplink"),
		Routes: parseRoutes(f, ref),
		Direct: kind == "direct" || NameOf(name) == DirectService,
	}
	if err := f.done(); err != nil {
		return err
	}
	if kind != "" && kind != "direct" {
		return bad("Kind", kind, "want direct, or no Kind=")
	}
	for i, u := range s.Units {
		if !unitName.MatchString(u) {
			return bad("Unit", u, "want a .service unit; a template needs an instance")
		}
		if slices.Contains(s.Units[:i], u) {
			return bad("Unit", u, "given twice")
		}
	}
	switch {
	case s.Direct && (len(s.Units) > 0 || s.Exit != "" || len(s.Routes) > 0):
		return fmt.Errorf("[Service] a direct service has no Unit=, Exit= or Route=")
	case !s.Direct && len(s.Units) == 0:
		return fmt.Errorf("[Service] needs Unit=")
	case !s.Direct && s.Uplink != "":
		return fmt.Errorf("[Service] Uplink= only applies to Kind=direct")
	case !s.IsExit() && s.DNS != "":
		return fmt.Errorf("[Service] DNS= only applies to an exit")
	case s.Uplink != "" && !ifname.MatchString(s.Uplink):
		return bad("Uplink", s.Uplink, "want a host interface name")
	case s.Exit != "" && (!ifname.MatchString(s.Exit) || s.Exit == "lo" || s.Exit == "router"):
		return bad("Exit", s.Exit, "want the interface a unit creates, other than lo and router")
	}
	if s.DNS != "" {
		if a, err := netip.ParseAddr(s.DNS); err != nil || !a.Is4() {
			return bad("DNS", s.DNS, "want an IPv4 address")
		}
	}
	c.Services[name] = s
	return nil
}

// check drops every object whose routes can't work, and every box on
// a dropped network. broken is what didn't parse.
func (c *Config) check(broken []Problem) []Problem {
	c.addDirect(broken)

	units := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		for _, u := range c.Services[name].Units {
			units[u] = append(units[u], name)
		}
	}
	errs := map[string]error{} // by service; nil once checked
	for _, u := range slices.Sorted(maps.Keys(units)) {
		if names := units[u]; len(names) > 1 {
			for _, name := range names {
				errs[name] = fmt.Errorf("unit %s is used by more than one service: %s", u, strings.Join(names, ", "))
			}
		}
	}
	var path []string
	var visit func(name string) error
	visit = func(name string) error {
		if err, ok := errs[name]; ok {
			return err
		}
		if i := slices.Index(path, name); i >= 0 {
			return fmt.Errorf("routes form a cycle: %s", strings.Join(append(slices.Clone(path[i:]), name), " -> "))
		}
		path = append(path, name)
		err := c.checkTargets(c.Services[name].Routes, visit)
		path = path[:len(path)-1]
		errs[name] = err
		return err
	}
	var probs []Problem
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		if err := visit(name); err != nil {
			probs = append(probs, Problem{KindService, name, err})
		}
	}
	for _, p := range probs {
		delete(c.Services, p.Name)
	}
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		if err := c.checkTargets(c.Networks[name].Routes, func(string) error { return nil }); err != nil {
			probs = append(probs, Problem{KindNetwork, name, err})
			delete(c.Networks, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Boxes)) {
		net := c.Boxes[name].Network
		n := c.Networks[net]
		host := NameOf(name) + "." + Domain
		var err error
		if n == nil {
			err = fmt.Errorf("network %s: not usable", net)
		} else if slices.ContainsFunc(n.Routes, func(r Route) bool { return r.Name == host }) {
			err = fmt.Errorf("network %s already routes %s", net, host)
		}
		if err != nil {
			probs = append(probs, Problem{KindBox, name, err})
			delete(c.Boxes, name)
		}
	}
	return probs
}

func (c *Config) checkTargets(routes []Route, visit func(string) error) error {
	for _, r := range routes {
		s := c.Services[r.Service]
		if s == nil {
			return fmt.Errorf("service %s: not usable", r.Service)
		}
		if err := visit(r.Service); err != nil {
			return fmt.Errorf("service %s: not usable: %w", r.Service, err)
		}
		if r.Name == "" && !s.IsExit() {
			return fmt.Errorf("service %s is not an exit, so it can't be the default route", r.Service)
		}
	}
	return nil
}

// addDirect adds the direct service of each tenant that routes to it and
// has no file for it. A broken file is not replaced: that would ignore its
// Uplink=.
func (c *Config) addDirect(broken []Problem) {
	for _, r := range c.routes() {
		if NameOf(r.Service) != DirectService || c.Services[r.Service] != nil {
			continue
		}
		if slices.ContainsFunc(broken, func(p Problem) bool { return p.Kind == KindService && p.Name == r.Service }) {
			continue
		}
		c.Services[r.Service] = &Service{Name: r.Service, Direct: true}
	}
}

// RoutesIn is every distinct route of tenant, sorted.
func (c *Config) RoutesIn(tenant string) []Route {
	return slices.DeleteFunc(c.routes(), func(r Route) bool { return TenantOf(r.Service) != tenant })
}

// routes is every distinct route, sorted.
func (c *Config) routes() []Route {
	seen := map[Route]bool{}
	for _, n := range c.Networks {
		for _, r := range n.Routes {
			seen[r] = true
		}
	}
	for _, s := range c.Services {
		for _, r := range s.Routes {
			seen[r] = true
		}
	}
	return slices.SortedFunc(maps.Keys(seen), func(a, b Route) int {
		return strings.Compare(a.Service+" "+a.Name, b.Service+" "+b.Name)
	})
}

// NameRoutes is every distinct route for a name, sorted. Each has a
// virtual IP.
func (c *Config) NameRoutes() []Route {
	return slices.DeleteFunc(c.routes(), func(r Route) bool { return r.Name == "" })
}

// VIPsOf lists the virtual IPs that lead to service s, sorted by name.
func (c *Config) VIPsOf(s string) []netip.Addr {
	var out []netip.Addr
	for _, r := range c.NameRoutes() {
		if r.Service == s {
			out = append(out, c.VIPs[r])
		}
	}
	return out
}

// Linked reports whether service s needs a link: every service but a
// direct one that no route uses.
func (c *Config) Linked(s *Service) bool {
	return !s.Direct || slices.ContainsFunc(c.routes(), func(r Route) bool { return r.Service == s.Name })
}

// Attached lists the services with units that routes lead to, sorted. A
// direct service has no units: its tenant's router has its uplink.
func (c *Config) Attached(routes []Route) []string {
	seen := map[string]bool{}
	for _, r := range routes {
		if !c.Services[r.Service].Direct {
			seen[r.Service] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// RouterTenants lists the tenants that need a router, sorted.
func (c *Config) RouterTenants() []string {
	seen := map[string]bool{}
	for name, n := range c.Networks {
		if len(n.Routes) > 0 {
			seen[TenantOf(name)] = true
		}
	}
	for name, s := range c.Services {
		if c.Linked(s) {
			seen[TenantOf(name)] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}
