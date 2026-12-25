package units

import (
	"fmt"
	"strings"

	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/dns"
	"github.com/makethisright/cy/internal/render"
)

// addRoutes adds the units of each tenant's router and of its services,
// and the drop-ins for the services' own units (see docs/specs/routes.md).
func addRoutes(files map[string]string, c *conf.Config, cyac string) {
	for _, tenant := range c.RouterTenants() {
		files[Name(conf.KindRouter, tenant)] = router(c, tenant, cyac)
		files[Name("cymap", tenant)] = mapper(tenant, cyac)
		files[Name("cyegress", tenant)] = egress(tenant, cyac)
		files[Name("cydns", tenant)] = resolver(tenant, cyac)
	}
	for name, s := range c.Services {
		if s.Direct {
			continue // the router has its uplink
		}
		files[Name(conf.KindNetns, name)] = netns(s, cyac)
		files[Name(conf.KindAttach, name)] = attach(s, cyac)
		for _, u := range s.Units {
			files[u+".d/50-cyac.conf"] = dropin(c, s)
		}
	}
}

func names(kind string, names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = Name(kind, n)
	}
	return out
}

// router starts the services that routes lead to: the routes to them went
// with the old router if it was stopped, while the services kept running.
func router(c *conf.Config, tenant, cyac string) string {
	u := header("cyac router of tenant " + tenant)
	u.set("PartOf", Target)
	u.set("Wants", strings.Join([]string{Name("cymap", tenant), Name("cyegress", tenant), Name("cydns", tenant)}, " "))
	u.set("Wants", strings.Join(names(conf.KindAttach, c.Attached(c.RoutesIn(tenant))), " "))
	return oneshot(u, cyac, conf.KindRouter, tenant)
}

// inRouter ties u to tenant's router: it stops and restarts with it, and
// doesn't start if the router failed to.
func inRouter(u *unit, tenant string) {
	u.after("PartOf", Name(conf.KindRouter, tenant))
	u.set("Requisite", Name(conf.KindRouter, tenant))
}

// socketDir is the directory under /run of one of tenant's helpers. Only
// the helper's user and root can open it.
func socketDir(helper, tenant string) string { return "cyac-" + helper + "/" + tenant }

func socket(helper, tenant string) string { return "/run/" + socketDir(helper, tenant) + "/sock" }

// helper makes u the process `cyac <name>`, which changes the network for
// the resolver.
func helper(u *unit, name, tenant, cyac string) {
	daemon(u, tenant, fmt.Sprintf("%s %s %s %s", cyac, name, tenant, socket(name, tenant)), "CAP_NET_ADMIN", "AF_UNIX AF_NETLINK")
	u.set("RuntimeDirectory", socketDir(name, tenant))
	u.set("RuntimeDirectoryMode", "0700")
}

func mapper(tenant, cyac string) string {
	u := header("cyac virtual IPs of tenant " + tenant)
	helper(u, "map", tenant, cyac)
	u.set("NetworkNamespacePath", render.NetnsPath(render.RouterNetns(tenant)))
	return u.b.String()
}

// egress runs in the host's netns, where the boxes' ports are.
func egress(tenant, cyac string) string {
	u := header("cyac egress audit of tenant " + tenant)
	helper(u, "egress", tenant, cyac)
	u.set("LogsDirectory", "cyac-egress/"+tenant)
	u.set("LogsDirectoryMode", "0700")
	return u.b.String()
}

func resolver(tenant, cyac string) string {
	u := header("cyac DNS for tenant " + tenant)
	u.after("Wants", Name("cymap", tenant), Name("cyegress", tenant))
	daemon(u, tenant, cyac+" dns "+tenant, "CAP_NET_BIND_SERVICE", "AF_INET AF_INET6 AF_UNIX")
	u.set("NetworkNamespacePath", render.NetnsPath(render.RouterNetns(tenant)))
	// systemd connects to the helpers, which the resolver may not.
	u.set("OpenFile", socket("map", tenant)+":mapping")
	u.set("OpenFile", socket("egress", tenant)+":egress")
	return u.b.String()
}

// daemon makes u a confined process with one capability, which restarts
// with tenant's router.
func daemon(u *unit, tenant, exec, capability, families string) {
	inRouter(u, tenant)
	u.set("StartLimitIntervalSec", "0")
	u.section("Service")
	u.set("Type", "notify")
	u.set("ExecStart", exec)
	u.set("Restart", "on-failure")
	u.set("RestartSec", "1")
	u.set("DynamicUser", "yes")
	u.set("AmbientCapabilities", capability)
	u.set("CapabilityBoundingSet", capability)
	u.set("RestrictAddressFamilies", families)
	u.b.WriteString(sandbox)
}

func netns(s *conf.Service, cyac string) string {
	u := header("cyac netns of service " + s.Name)
	u.set("PartOf", Target)
	u.after("Wants", Name(conf.KindRouter, conf.TenantOf(s.Name)))
	return oneshot(u, cyac, conf.KindNetns, s.Name)
}

// attach is up only while the service's units are, so that a stopped
// service's traffic is dropped, and starts them.
func attach(s *conf.Service, cyac string) string {
	u := header("cyac routes to service " + s.Name)
	u.set("PartOf", Target)
	inRouter(u, conf.TenantOf(s.Name))
	u.after("BindsTo", s.Units...)
	return oneshot(u, cyac, conf.KindAttach, s.Name)
}

// dropin puts one of s's units in s's netns, with its resolver, and after
// the services that s routes to.
func dropin(c *conf.Config, s *conf.Service) string {
	u := header("") // keeps the unit's own
	u.after("BindsTo", Name(conf.KindNetns, s.Name))
	u.set("After", Name("cydns", conf.TenantOf(s.Name)))
	u.set("Wants", Name(conf.KindAttach, s.Name))
	u.after("Wants", names(conf.KindAttach, c.Attached(s.Routes))...)
	u.section("Service")
	u.set("NetworkNamespacePath", render.NetnsPath(render.ServiceNetns(s.Name)))
	u.set("BindReadOnlyPaths", dns.ResolvConf(dns.Dir, s.Name)+":/etc/resolv.conf")
	// glibc would ask these over their sockets, past the service's routes.
	u.set("InaccessiblePaths", "-/run/nscd -/run/systemd/resolve/io.systemd.Resolve")
	return u.b.String()
}
