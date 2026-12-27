package units

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/render"
)

// addRoutes adds the units of each tenant's router and of its services,
// and the drop-ins for the services' own units (see docs/specs/routes.md).
func addRoutes(files map[string]string, c *conf.Config, cradle string) {
	for _, tenant := range c.RouterTenants() {
		files[Name(conf.KindRouter, tenant)] = router(c, tenant, cradle)
		files[Name("map", tenant)] = mapper(tenant, cradle)
		files[Name("egress", tenant)] = egress(tenant, cradle)
		files[Name("dns", tenant)] = resolver(tenant, cradle)
		if hasInternalProxy(c) {
			files[Name("internal", tenant)] = internalProxy(c, tenant, cradle)
		}
	}
	for name, s := range c.Services {
		if s.Direct {
			continue // the router has its uplink
		}
		files[Name(conf.KindNetns, name)] = netns(s, cradle)
		files[Name(conf.KindAttach, name)] = attach(s, cradle)
		if s.Process != nil {
			files[Name(conf.KindService, name)] = process(s, cradle)
		}
		for _, u := range OfService(s) {
			files[u+".d/50-cradle.conf"] = dropin(c, s)
		}
	}
}

// OfService lists the units that run in s's netns: its Unit=, or the one that
// cradle writes for its type.
func OfService(s *conf.Service) []string {
	if s.Process != nil {
		return []string{Name(conf.KindService, s.Name)}
	}
	return s.Units
}

// process runs what s's type says. The drop-in ties it to s's netns.
func process(s *conf.Service, cradle string) string {
	u := header("cradle service " + s.Name)
	args := append([]string{filepath.Join(filepath.Dir(cradle), s.Process.Program)}, s.Process.Args...)
	for i, a := range args {
		args[i] = execWord(a)
	}
	flags := slices.Sorted(maps.Keys(s.Process.Files))
	for _, flag := range flags {
		args = append(args, execWord(flag), "%d/"+credential(flag))
	}
	confined(u, "exec", strings.Join(args, " "), "CAP_NET_BIND_SERVICE", "AF_INET AF_INET6 AF_UNIX")
	for _, flag := range flags {
		u.set("LoadCredential", credential(flag)+":"+strings.ReplaceAll(s.Process.Files[flag], "%", "%%"))
	}
	return u.b.String()
}

func credential(flag string) string { return strings.TrimLeft(flag, "-") }

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_@:./=+,-]+$`)

// execWord is s as one word of an ExecStart=.
func execWord(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`).Replace(s) + `"`
}

func names(kind string, names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = Name(kind, n)
	}
	return out
}

func hasInternalProxy(c *conf.Config) bool {
	return len(c.ExposePorts) > 0 && c.InternalCADir != ""
}

// router starts the services that routes lead to: the routes to them went
// with the old router if it was stopped, while the services kept running.
func router(c *conf.Config, tenant, cradle string) string {
	u := header("cradle router of tenant " + tenant)
	u.set("PartOf", Target)
	wants := []string{Name("map", tenant), Name("egress", tenant), Name("dns", tenant)}
	if hasInternalProxy(c) {
		wants = append(wants, Name("internal", tenant))
	}
	u.set("Wants", strings.Join(wants, " "))
	u.set("Wants", strings.Join(names(conf.KindAttach, c.Attached(c.RoutesIn(tenant))), " "))
	return oneshot(u, cradle, conf.KindRouter, tenant)
}

// inRouter ties u to tenant's router: it stops and restarts with it, and
// doesn't start if the router failed to.
func inRouter(u *unit, tenant string) {
	u.after("PartOf", Name(conf.KindRouter, tenant))
	u.set("Requisite", Name(conf.KindRouter, tenant))
}

// socketDir is the directory under /run of one of tenant's helpers. Only
// the helper's user and root can open it.
func socketDir(helper, tenant string) string { return "cradle-" + helper + "/" + tenant }

func socket(helper, tenant string) string { return "/run/" + socketDir(helper, tenant) + "/sock" }

// helper makes u the process `cradle <name>`, which changes the network for
// the resolver.
func helper(u *unit, name, tenant, cradle string) {
	daemon(u, tenant, fmt.Sprintf("%s %s %s %s", cradle, name, tenant, socket(name, tenant)), "CAP_NET_ADMIN", "AF_UNIX AF_NETLINK")
	u.set("RuntimeDirectory", socketDir(name, tenant))
	u.set("RuntimeDirectoryMode", "0700")
}

func mapper(tenant, cradle string) string {
	u := header("cradle virtual IPs of tenant " + tenant)
	helper(u, "map", tenant, cradle)
	u.set("NetworkNamespacePath", render.NetnsPath(render.RouterNetns(tenant)))
	return u.b.String()
}

// egress runs in the host's netns, where the boxes' ports are.
func egress(tenant, cradle string) string {
	u := header("cradle egress audit of tenant " + tenant)
	helper(u, "egress", tenant, cradle)
	u.set("LogsDirectory", "cradle-egress/"+tenant)
	u.set("LogsDirectoryMode", "0700")
	return u.b.String()
}

func resolver(tenant, cradle string) string {
	u := header("cradle DNS for tenant " + tenant)
	u.after("Wants", Name("map", tenant), Name("egress", tenant))
	daemon(u, tenant, cradle+" dns "+tenant, "CAP_NET_BIND_SERVICE", "AF_INET AF_INET6 AF_UNIX")
	u.set("NetworkNamespacePath", render.NetnsPath(render.RouterNetns(tenant)))
	// systemd connects to the helpers, which the resolver may not.
	u.set("OpenFile", socket("map", tenant)+":mapping")
	u.set("OpenFile", socket("egress", tenant)+":egress")
	return u.b.String()
}

func internalProxy(c *conf.Config, tenant, cradle string) string {
	u := header("cradle internal TLS proxy for tenant " + tenant)
	args := []string{cradle, "internal-proxy", tenant, "--ca-cert", "%d/ca.crt", "--ca-key", "%d/ca.key"}
	hasHTTP := false
	for _, p := range c.ExposePorts {
		if p == 80 {
			hasHTTP = true
			continue
		}
		args = append(args, "--port", strconv.Itoa(p))
	}
	if !hasHTTP {
		args = append(args, "--http-port", "0")
	}
	daemon(u, tenant, strings.Join(args, " "), "CAP_NET_BIND_SERVICE", "AF_INET AF_INET6 AF_UNIX")
	u.set("NetworkNamespacePath", render.NetnsPath(render.RouterNetns(tenant)))
	u.set("LoadCredential", "ca.crt:"+strings.ReplaceAll(filepath.Join(c.InternalCADir, "ca.crt"), "%", "%%"))
	u.set("LoadCredential", "ca.key:"+strings.ReplaceAll(filepath.Join(c.InternalCADir, "ca.key"), "%", "%%"))
	return u.b.String()
}

// daemon makes u a confined process that restarts with tenant's router.
func daemon(u *unit, tenant, exec, capability, families string) {
	inRouter(u, tenant)
	confined(u, "notify", exec, capability, families)
}

// confined makes u a process with one capability. typ is systemd's Type=.
func confined(u *unit, typ, exec, capability, families string) {
	u.set("StartLimitIntervalSec", "0")
	u.section("Service")
	u.set("Type", typ)
	u.set("ExecStart", exec)
	u.set("Restart", "on-failure")
	u.set("RestartSec", "1")
	u.set("DynamicUser", "yes")
	u.set("AmbientCapabilities", capability)
	u.set("CapabilityBoundingSet", capability)
	u.set("RestrictAddressFamilies", families)
	u.b.WriteString(sandbox)
}

func netns(s *conf.Service, cradle string) string {
	u := header("cradle netns of service " + s.Name)
	u.set("PartOf", Target)
	u.after("Wants", Name(conf.KindRouter, conf.TenantOf(s.Name)))
	return oneshot(u, cradle, conf.KindNetns, s.Name)
}

// attach is up only while the service's units are, so that a stopped
// service's traffic is dropped, and starts them.
func attach(s *conf.Service, cradle string) string {
	u := header("cradle routes to service " + s.Name)
	u.set("PartOf", Target)
	inRouter(u, conf.TenantOf(s.Name))
	u.after("BindsTo", OfService(s)...)
	return oneshot(u, cradle, conf.KindAttach, s.Name)
}

// dropin puts one of s's units in s's netns, with its resolver, and after
// the services that s routes to.
func dropin(c *conf.Config, s *conf.Service) string {
	u := header("") // keeps the unit's own
	u.after("BindsTo", Name(conf.KindNetns, s.Name))
	u.set("After", Name("dns", conf.TenantOf(s.Name)))
	u.set("Wants", Name(conf.KindAttach, s.Name))
	u.after("Wants", names(conf.KindAttach, c.Attached(s.Routes))...)
	u.section("Service")
	u.set("NetworkNamespacePath", render.NetnsPath(render.ServiceNetns(s.Name)))
	u.set("BindReadOnlyPaths", dns.ResolvConf(dns.Dir, s.Name)+":/etc/resolv.conf")
	// glibc would ask these over their sockets, past the service's routes.
	u.set("InaccessiblePaths", "-/run/nscd -/run/systemd/resolve/io.systemd.Resolve")
	return u.b.String()
}
