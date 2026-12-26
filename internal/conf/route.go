package conf

import (
	"cmp"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

// Domain is the DNS zone for names that only exist inside cradle.
const Domain = "cyac.internal"

// DirectService is the exit through the host that every tenant has,
// declared or not.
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

// MarshalText is <service>/<name>, so that a Route can be a key in JSON.
func (r Route) MarshalText() ([]byte, error) { return []byte(r.Service + "/" + r.Name), nil }

func (r *Route) UnmarshalText(b []byte) error {
	var ok bool
	if r.Service, r.Name, ok = strings.Cut(string(b), "/"); !ok {
		return fmt.Errorf("route %q: want <service>/<name>", b)
	}
	return nil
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
	unitName = regexp.MustCompile(`^[A-Za-z0-9:_.\\][A-Za-z0-9:_.\\-]*(@[A-Za-z0-9:_.\\-]+)?\.service$`)
)

// maxUnitName leaves room for the .d of the unit's drop-in directory in a file
// name of 255 bytes.
const maxUnitName = 253

// DefaultRoute is what a Route= for everything else has as its name.
const DefaultRoute = "default"

// parseRoute reads a Route=. Its Service is a name in the client's tenant.
func parseRoute(v string) (Route, error) {
	words := strings.Fields(v)
	if len(words) != 2 {
		return Route{}, bad("Route", v, "want <name>|default service:<name>")
	}
	service, ok := strings.CutPrefix(words[1], "service:")
	if !ok || !ValidName(service) {
		return Route{}, bad("Route", v, "want <name>|default service:<name>")
	}
	if strings.EqualFold(strings.TrimSuffix(words[0], "."), DefaultRoute) {
		return Route{"", service}, nil
	}
	name, ok := DNSName(words[0])
	if !ok {
		return Route{}, bad("Route", v, "want a full DNS name or default")
	}
	return Route{name, service}, nil
}

// DNSName is s the way a Route has it, if it is a full DNS name.
func DNSName(s string) (name string, ok bool) {
	name = strings.TrimSuffix(strings.ToLower(s), ".")
	return name, len(name) <= 253 && hostname.MatchString(name)
}

func parseRoutes(f *fields, ref func(string) string) []Route {
	var routes []Route
	for _, v := range f.all("Route") {
		r, err := parseRoute(v)
		if err == nil && slices.ContainsFunc(routes, func(old Route) bool { return old.Name == r.Name }) {
			err = bad("Route", v, "that name is given twice")
		}
		if err != nil {
			f.fail(err)
			continue
		}
		routes = append(routes, Route{r.Name, ref(r.Service)})
	}
	return routes
}

// setting is r as a Route=, if r.Service is a name in the client's tenant.
func (r Route) setting() string { return cmp.Or(r.Name, DefaultRoute) + " service:" + r.Service }

// IsDirect reports whether service o is a direct host-egress service (which has
// no outbound routes).
func (o Object) IsDirect() bool {
	return NameOf(o.Name) == DirectService || slices.Contains(o.Get("Kind"), "direct")
}

// RouteName is what a route to service o is for unless it says: "default" for
// an exit, and <name>.cyac.internal for any other service.
func (o Object) RouteName() string {
	if o.IsDirect() || len(o.Get("Exit")) > 0 {
		return DefaultRoute
	}
	return NameOf(o.Name) + "." + Domain
}

// Routes are the routes of o, without those that can't be read.
func (o Object) Routes() []Route {
	var out []Route
	for _, v := range o.Get("Route") {
		if r, err := parseRoute(v); err == nil {
			out = append(out, Route{r.Name, FullName(r.Service, TenantOf(o.Name))})
		}
	}
	return out
}

// Attach adds a route to service, which is in o's tenant, for each of names,
// or changes the one that o has. It changes a route for "default", which
// moves all other traffic, only if replace is set.
func (o *Object) Attach(service string, names []string, replace bool) error {
	values := o.Get("Route")
	for _, name := range names {
		r, err := parseRoute(name + " service:" + service)
		if err != nil {
			return err
		}
		at := slices.IndexFunc(values, func(v string) bool {
			old, err := parseRoute(v)
			return err == nil && old.Name == r.Name
		})
		if at < 0 {
			values = append(values, r.setting())
			continue
		}
		if r.Name == "" && values[at] != r.setting() && !replace {
			return fmt.Errorf("%s already has the route %s", Label(o.Kind, o.Name), values[at])
		}
		values[at] = r.setting()
	}
	o.Set("Route", values...)
	return nil
}

// Detach removes o's routes to service for names, all of which must exist,
// or all of its routes to service if names is empty.
func (o *Object) Detach(service string, names []string) error {
	remove := map[string]bool{}
	for _, name := range names {
		r, err := parseRoute(name + " service:" + service)
		if err != nil {
			return err
		}
		remove[r.Name] = true
	}
	var kept []string
	removed := map[string]bool{}
	for _, v := range o.Get("Route") {
		r, err := parseRoute(v)
		if err == nil && r.Service == service && (len(names) == 0 || remove[r.Name]) {
			removed[r.Name] = true
		} else {
			kept = append(kept, v)
		}
	}
	for name := range remove {
		if !removed[name] {
			return fmt.Errorf("%s has no route %s", Label(o.Kind, o.Name), Route{name, service}.setting())
		}
	}
	if len(removed) == 0 {
		return fmt.Errorf("%s has no route to service %s", Label(o.Kind, o.Name), service)
	}
	o.Set("Route", kept...)
	return nil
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
		return bad("Egress", n.Egress, "needs a Route=")
	case n.Egress == "" && !n.Sealed():
		n.Egress = Audit
	}
	c.Networks[name] = n
	return nil
}

func (c *Config) parseService(name string, ref func(string) string, f *fields, types []ServiceType) error {
	kind := f.one("Kind")
	s := &Service{
		Name:   name,
		Units:  f.all("Unit"),
		Type:   f.one("Type"),
		Exit:   f.one("Exit"),
		DNS:    f.one("DNS"),
		Uplink: f.one("Uplink"),
		Routes: parseRoutes(f, ref),
		Direct: kind == "direct" || NameOf(name) == DirectService,
	}
	if s.Type != "" {
		s.Process = parseType(s.Type, TenantOf(name), types, f)
	} else {
		needsType(types, f)
	}
	if err := f.done(); err != nil {
		return err
	}
	if kind != "" && kind != "direct" {
		return bad("Kind", kind, "want direct, or no Kind=")
	}
	for i, u := range s.Units {
		if !unitName.MatchString(u) || len(u) > maxUnitName {
			return bad("Unit", u, "want a .service unit; a template needs an instance")
		}
		if strings.HasPrefix(u, "cradle-service@") {
			return bad("Unit", u, "cradle writes that unit, for a service with Type=")
		}
		if slices.Contains(s.Units[:i], u) {
			return bad("Unit", u, "given twice")
		}
	}
	switch {
	case s.Direct && (len(s.Units) > 0 || s.Type != "" || s.Exit != "" || len(s.Routes) > 0):
		return fmt.Errorf("a direct service has no Unit=, Type=, Exit= or Route=")
	case s.Type != "" && (len(s.Units) > 0 || s.Exit != ""):
		return fmt.Errorf("a service with Type= has no Unit= or Exit=")
	case !s.Direct && s.Type == "" && len(s.Units) == 0:
		return fmt.Errorf("needs Type= or Unit=")
	case !s.Direct && s.Uplink != "":
		return bad("Uplink", s.Uplink, "only applies to Kind=direct")
	case !s.IsExit() && s.DNS != "":
		return fmt.Errorf("DNS= only applies to an exit")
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
// a dropped network. broken is what was dropped before.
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
		// An exit would send lookups of the name to a resolver outside.
		if own, ok := strings.CutSuffix(r.Name, "."+Domain); r.Name == Domain || ok && (!ValidName(own) || s.IsExit()) {
			return fmt.Errorf("%s can't lead to service %s: under %s there is only <name>.%s, for a service that isn't an exit", r.Name, r.Service, Domain, Domain)
		}
	}
	return nil
}

// addDirect adds the direct service of each tenant that routes to it and
// doesn't declare it. A broken one is not replaced: that would ignore its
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
