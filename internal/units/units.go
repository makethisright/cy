// Package units turns cradle's objects into systemd units, and keeps the ones
// on disk in step with them. Generate is pure, so it can be tested by
// comparing output: no kernel, no socket, no network.
//
// Boxes and services use Wants= for what carries their traffic, and nothing
// has StopWhenUnneeded=, so restarting a router or network never stops them.
package units

import (
	"fmt"
	"strings"

	"github.com/makethisright/cradle/internal/conf"
)

// Output is the units: files by name, and symlinks by name to the unit they
// point at. Names are relative to the unit directory.
type Output struct {
	Files    map[string]string
	Symlinks map[string]string
}

// Target is the unit that starts the boxes with Autostart=yes, and stops
// everything.
const Target = "cradle.target"

// daemonUnit serves the API that `cradle run start` asks for its object.
const daemonUnit = "cradle.service"

// Generate produces the units for c, which run the binary cradle. Each
// problem becomes a unit that fails with its error when started, in place of
// the object's real unit.
func Generate(c *conf.Config, probs []conf.Problem, cradle string) Output {
	out := Output{Files: map[string]string{}, Symlinks: map[string]string{}}
	out.Files[Target] = "[Unit]\nDescription=cradle boxes and services\n"

	for name, n := range c.Networks {
		out.Files[Name(conf.KindNetwork, name)] = network(c, n, cradle)
	}
	addRoutes(out.Files, c, cradle)
	for name, b := range c.Boxes {
		u := Name(conf.KindBox, name)
		out.Files[u] = box(b, cradle)
		if b.Autostart {
			out.Symlinks[Target+".wants/"+u] = "../" + u
		}
	}
	for _, pr := range probs {
		u := Name(pr.Kind, pr.Name)
		out.Files[u] = broken(pr, cradle)
		out.Symlinks[Target+".wants/"+u] = "../" + u // to show it in systemctl --failed
	}
	return out
}

// Name is the unit name for an object.
func Name(kind, name string) string { return "cradle-" + kind + "@" + name + ".service" }

type unit struct{ b strings.Builder }

func (u *unit) section(name string) { fmt.Fprintf(&u.b, "\n[%s]\n", name) }
func (u *unit) set(key, value string) {
	if value != "" {
		fmt.Fprintf(&u.b, "%s=%s\n", key, value)
	}
}

func (u *unit) after(dep string, units ...string) {
	if len(units) > 0 {
		u.set(dep, strings.Join(units, " "))
		u.set("After", strings.Join(units, " "))
	}
}

func header(desc string) *unit {
	u := &unit{}
	u.b.WriteString("# Written by cradle.service, which replaces any changes.\n")
	u.section("Unit")
	u.set("Description", desc)
	return u
}

func run(cradle, verb, kind, name string) string {
	return fmt.Sprintf("%s run %s %s %s", cradle, verb, kind, name)
}

func oneshot(u *unit, cradle, kind, name string) string {
	u.after("Wants", daemonUnit)
	u.section("Service")
	u.set("Type", "oneshot")
	u.set("RemainAfterExit", "yes")
	u.set("ExecStart", run(cradle, "start", kind, name))
	if kind == conf.KindRouter {
		u.set("ExecReload", run(cradle, "reload", kind, name))
	}
	u.set("ExecStop", run(cradle, "stop", kind, name))
	return u.b.String()
}

func network(c *conf.Config, n *conf.Network, cradle string) string {
	u := header("cradle network " + n.Name)
	u.set("PartOf", Target)
	if !n.Sealed() {
		u.after("Wants", Name(conf.KindRouter, conf.TenantOf(n.Name)))
		// Boxes don't wait for these: until then, their traffic is dropped.
		u.set("Wants", strings.Join(names(conf.KindAttach, c.Attached(n.Routes)), " "))
	}
	return oneshot(u, cradle, conf.KindNetwork, n.Name)
}

// sandbox is for the processes that cradle writes the units of.
const sandbox = `NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictNamespaces=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
MemoryMax=256M
TasksMax=64
`

func box(b *conf.Box, cradle string) string {
	u := header("cradle box " + b.Name)
	u.set("PartOf", Target)
	u.after("Wants", daemonUnit, Name(conf.KindNetwork, b.Network))
	u.section("Service")
	u.set("Type", "simple")
	u.set("ExecStart", run(cradle, "start", conf.KindBox, b.Name))
	// Cloud Hypervisor exits on SIGTERM without shutting the guest down.
	u.set("KillMode", "mixed")
	u.set("ExecStopPost", run(cradle, "stop", conf.KindBox, b.Name))
	return u.b.String()
}

// broken is a unit that fails: the daemon refuses `cradle run start` with
// the object's problem.
func broken(pr conf.Problem, cradle string) string {
	u := header("cradle " + conf.Label(pr.Kind, pr.Name) + " (invalid, see its status)")
	u.set("PartOf", Target)
	u.after("Wants", daemonUnit)
	u.section("Service")
	u.set("Type", "oneshot")
	u.set("ExecStart", run(cradle, "start", pr.Kind, pr.Name))
	return u.b.String()
}
