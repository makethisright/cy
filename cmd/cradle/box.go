package main

import (
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/client"
	"github.com/makethisright/cradle/internal/conf"
)

func apiClient() *client.Client { return client.New(env("CRADLE_SOCKET", api.DefaultSocket)) }

func boxPath(arg, suffix string) string {
	return "/v1/boxes/" + url.PathEscape(boxName(arg)) + suffix
}

func boxAction(use, short string, fn func(arg string) error) *cobra.Command {
	return &cobra.Command{
		Use:               use + " <box>",
		GroupID:           "box",
		Short:             short,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBox,
		RunE:              func(_ *cobra.Command, args []string) error { return fn(args[0]) },
	}
}

// boxCmds are the commands on boxes, and on their exposed ports.
func boxCmds() []*cobra.Command {
	var lsIn tenants
	ls := &cobra.Command{
		Use:     "ls [--tenant <tenant> | -A]",
		GroupID: "box",
		Short:   "List boxes (default: the context's): network, state, image, number of routes and their last metrics",
		Args:    cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			q, err := lsIn.query()
			if err != nil {
				return err
			}
			return listBoxes(q, lsIn.all)
		},
	}
	lsIn.flags(ls)

	start := boxAction("start", "Start a box (systemctl start cradle-box@<box>)", func(a string) error {
		return apiClient().Do("POST", boxPath(a, "/start"), nil, nil)
	})
	stop := boxAction("stop", "Stop a box", func(a string) error {
		return apiClient().Do("POST", boxPath(a, "/stop"), nil, nil)
	})
	kill := boxAction("kill", "End a box at once, without shutting it down", func(a string) error {
		return apiClient().Do("POST", boxPath(a, "/kill"), nil, nil)
	})
	kill.Long = `Ends the box's VM at once, as if its power were cut. What the box hasn't
written to its disks yet is lost. Use it when a box doesn't shut down: it
also ends a cradle stop that is still waiting. It fails while the VM doesn't
run, as when the box's disks are still being prepared.`
	restart := boxAction("restart", "Stop and start a box, which gives it its new settings", func(a string) error {
		return apiClient().Do("POST", boxPath(a, "/restart"), nil, nil)
	})
	console := boxAction("console", "Attach to a box's console; Ctrl-] or Enter ~ . detaches", func(a string) error {
		return apiClient().Console(boxName(a))
	})

	var execRoot bool
	execCmd := &cobra.Command{
		Use:               "exec <box> [<cmd>...]",
		Aliases:           []string{"shell"},
		GroupID:           "box",
		Short:             "Run a command in a box, with this terminal attached",
		Long:              "Runs <cmd> in the box (default: bash -l), as the image's login user or, with --root, as root.",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			command := args[1:]
			if len(command) == 0 {
				command = []string{"/bin/bash", "-l"}
			}
			return apiClient().Exec(boxName(args[0]), command, execRoot)
		},
	}
	// Flags go before the box; the command's own flags pass through as is.
	execCmd.Flags().SetInterspersed(false)
	execCmd.Flags().BoolVar(&execRoot, "root", false, "run as root instead of the image's login user")

	var req api.Reseed
	reseed := boxAction("reseed", "Seed a box's disk again from its Image=", func(a string) error {
		return apiClient().Do("POST", boxPath(a, "/reseed"), req, nil)
	})
	reseed.Long = `Seeds the box's disk again from its Image= if that now resolves to another
image (a tag that moved), or always with --force; restarts it if it runs.
Refuses while the last reseed's old disk holds data not yet copied to the
box's volumes, unless given --force --destructive, which discards it.`
	reseed.Flags().BoolVar(&req.Force, "force", false, "reseed even if the image is the same")
	reseed.Flags().BoolVar(&req.Destructive, "destructive", false, "with --force: discard data not yet copied to the volumes")

	var public bool
	var exposeAt []string
	expose := &cobra.Command{
		Use:     "expose <box> [<pname>=<port>...]",
		GroupID: "access",
		Short:   "Serve a box's ports at https://<pname>.<box>.<root domain>",
		Long: `Serves each <pname>=<port> at https://<pname>.<box>.<root domain>, along
with the image's cyac.nullvoid.space/expose.<pname>=<port> labels; ports
exposed before stay. A host is open to whoever has a grant for it (cradle
token, cradle grant). With --public, the ports given are open to anyone, and
without it they need a grant again.

--endpoint <name> serves the ports given there instead of at the daemon's
first endpoint. A port that is no longer at another endpoint loses its
grants there.`,
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			ports := map[string]int{}
			for _, a := range args[1:] {
				name, p, ok := strings.Cut(a, "=")
				port, err := strconv.Atoi(p)
				if !ok || err != nil {
					return fmt.Errorf("bad port %q, want <pname>=<port>", a)
				}
				if _, dup := ports[name]; dup {
					return fmt.Errorf("port %q named twice", name)
				}
				ports[name] = port
			}
			var e api.Exposed
			if err := apiClient().Do("PUT", boxPath(args[0], "/route"), api.Expose{Ports: ports, Public: public, Endpoints: exposeAt}, &e); err != nil {
				return err
			}
			printExposed(e)
			return nil
		},
	}
	expose.Flags().BoolVar(&public, "public", false, "the ports given need no grant: anyone may use them")
	expose.Flags().StringSliceVar(&exposeAt, "endpoint", nil, "serve the ports given at this endpoint (repeatable; default: the daemon's first)")

	var unexposeAt []string
	unexpose := &cobra.Command{
		Use:               "unexpose <box> [<pname>...]",
		GroupID:           "access",
		Short:             "Stop serving a box's ports (default: all)",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeBoxPorts,
		RunE: func(_ *cobra.Command, args []string) error {
			q := url.Values{"port": args[1:], "endpoint": unexposeAt}
			return apiClient().Do("DELETE", boxPath(args[0], "/route?")+q.Encode(), nil, nil)
		},
	}
	unexpose.Flags().StringSliceVar(&unexposeAt, "endpoint", nil, "stop serving only at this endpoint (repeatable; default: all)")

	var routesIn tenants
	routes := &cobra.Command{
		Use:               "routes [--tenant <tenant> | -A | <box>]",
		GroupID:           "access",
		Short:             "List the hosts a box's ports are served at (default: the context's boxes')",
		Args:              routesIn.orBox,
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return listRoutes("", boxName(args[0]))
			}
			q, err := routesIn.query()
			if err != nil {
				return err
			}
			return listRoutes(q, "")
		},
	}
	routesIn.flags(routes)

	prune := &cobra.Command{
		Use:     "prune [<unused for>]",
		GroupID: "box",
		Short:   "Destroy the unpacked images no disk needs (default: unused for 30d)",
		Long: `Destroys each unpacked image that no box was seeded from in
<unused for> (<n>d or <n>h, default 30d) and that no disk is cloned from.
A box keeps the image of its last reseed's previous disk until its next
reseed. A box whose Image= was pruned unpacks it again.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			s := "30d"
			if len(args) == 1 {
				s = args[0]
			}
			unused, err := days(s)
			if err != nil {
				return err
			}
			var out api.Pruned
			if err := apiClient().Do("POST", "/v1/images/prune", api.Prune{Before: time.Now().Add(-unused)}, &out); err != nil {
				return err
			}
			for _, id := range out.Images {
				fmt.Println(id)
			}
			return nil
		},
	}

	return []*cobra.Command{ls, start, stop, kill, restart, execCmd, console, reseed, prune, expose, unexpose, routes}
}

func percent(n, size uint64) string {
	if size == 0 {
		return "-"
	}
	return fmt.Sprintf("%d%%", n*100/size)
}

// extension decodes the named extension of b into dst, and warns if it can't.
func extension(b api.Box, name string, dst any) bool {
	ok, err := b.Extension(name, dst)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: can't read its %s: %v\n", shortName(b.Name), name, err)
	}
	return ok && err == nil
}

func listRoutes(q, box string) error {
	var boxes []api.Box
	if err := apiClient().Do("GET", "/v1/boxes?"+q, nil, &boxes); err != nil {
		return err
	}
	if box != "" && !slices.ContainsFunc(boxes, func(b api.Box) bool { return b.Name == box }) {
		return fmt.Errorf("no box %q", box)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "BOX\tPNAME\tHOST\tPORT\tACCESS\tENDPOINT")
	for _, b := range boxes {
		if box != "" && b.Name != box {
			continue
		}
		var rt api.Route
		if !extension(b, "route", &rt) {
			continue
		}
		for _, h := range slices.Sorted(maps.Keys(rt.Hosts)) {
			access := "grant"
			if slices.Contains(rt.Public, h) {
				access = "public"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n",
				shortName(b.Name), rt.PortNames[h], rt.URLs[h], rt.Hosts[h], access, rt.Endpoints[h])
		}
	}
	return w.Flush()
}

func listBoxes(q string, withTenant bool) error {
	var boxes []api.Box
	if err := apiClient().Do("GET", "/v1/boxes?"+q, nil, &boxes); err != nil {
		return err
	}
	var objs []api.Object // boxes lacks those that can't be used
	if err := apiClient().Do("GET", "/v1/objects/"+conf.KindBox+"?"+q, nil, &objs); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	if withTenant {
		fmt.Fprint(w, "TENANT\t")
	}
	fmt.Fprintln(w, "NAME\tNETWORK\tSTATE\tIMAGE\tROUTES\tLOAD\tMEM AVAIL\tROOT FREE\tDATA FREE")
	metrics := make([]api.BoxMetrics, len(boxes))
	for i, b := range boxes {
		routes := 0
		var rt api.Route
		if extension(b, "route", &rt) {
			routes = len(rt.Hosts)
		}
		var bm api.BoxMetrics
		if extension(b, "metrics", &bm) {
			metrics[i] = bm
		}
		state := describe(b.State)
		if bm.Unresponsive {
			state += ", unresponsive"
		}
		load, mem, root, data := "-", "-", "-", "-"
		if m := bm.Metrics; m != nil {
			load = fmt.Sprintf("%.2f", m.Load[0])
			mem = percent(m.MemAvailable, m.MemTotal)
			root = percent(m.Disks["root"].Free, m.Disks["root"].Size)
			data = percent(m.Disks["data"].Free, m.Disks["data"].Size)
		}
		if withTenant {
			fmt.Fprintf(w, "%s\t", conf.TenantOf(b.Name))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n", shortName(b.Name), b.Network, state, b.Image, routes, load, mem, root, data)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for i, b := range boxes {
		if b.State.Error != "" {
			fmt.Printf("\n%s: %s\n", shortName(b.Name), printable(b.State.Error))
		}
		if bm := metrics[i]; bm.Unresponsive {
			last := "not since it started"
			if bm.Metrics != nil {
				last = "last " + time.Since(bm.Metrics.At).Round(time.Second).String() + " ago"
			}
			fmt.Printf("\n%s: its agent doesn't answer (%s): hung, or too busy\n", shortName(b.Name), last)
		}
	}
	printUnusable(objs)
	return nil
}
