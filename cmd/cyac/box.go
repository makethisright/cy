package main

import (
	"errors"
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

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/client"
	"github.com/makethisright/cy/internal/conf"
)

// apiClient talks to the daemon on $CYAC_SOCKET.
func apiClient() *client.Client {
	return client.New(env("CYAC_SOCKET", api.DefaultSocket))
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
			return listBoxes(apiClient(), q, lsIn.all)
		},
	}
	lsIn.flags(ls)

	start := &cobra.Command{
		Use:               "start <box>",
		GroupID:           "box",
		Short:             "Start a box (systemctl start cybox@<box>)",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			return apiClient().Do("POST", "/v1/boxes/"+url.PathEscape(boxName(args[0]))+"/start", nil, nil)
		},
	}

	stop := &cobra.Command{
		Use:               "stop <box>",
		GroupID:           "box",
		Short:             "Stop a box",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			return apiClient().Do("POST", "/v1/boxes/"+url.PathEscape(boxName(args[0]))+"/stop", nil, nil)
		},
	}

	var root bool
	shell := &cobra.Command{
		Use:               "shell <box> [<cmd>...]",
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
			return apiClient().Exec(boxName(args[0]), command, root)
		},
	}
	// Flags go before the box; the command's own are passed through as is.
	shell.Flags().SetInterspersed(false)
	shell.Flags().BoolVar(&root, "root", false, "run as root instead of the image's login user")

	console := &cobra.Command{
		Use:               "console <box>",
		GroupID:           "box",
		Short:             "Attach to a box's console; Ctrl-] or Enter ~ . detaches",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBox,
		RunE:              func(_ *cobra.Command, args []string) error { return apiClient().Console(boxName(args[0])) },
	}

	var force bool
	reseed := &cobra.Command{
		Use:     "reseed <box>",
		GroupID: "box",
		Short:   "Seed a box's disk again from its Image=",
		Long: `Seeds the box's disk again from its Image= if that now resolves to another
image (a tag that moved), or always with --force; restarts it if it runs.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			return apiClient().Do("POST", "/v1/boxes/"+url.PathEscape(boxName(args[0]))+"/reseed", api.Reseed{Force: force}, nil)
		},
	}
	reseed.Flags().BoolVar(&force, "force", false, "reseed even if the image is the same")

	var public bool
	expose := &cobra.Command{
		Use:     "expose <box> [<pname>=<port>...]",
		GroupID: "access",
		Short:   "Serve a box's ports at https://<pname>.<box>.<root domain>",
		Long: `Serves each <pname>=<port> at https://<pname>.<box>.<root domain>, along
with the image's cyac.nullvoid.space/expose.<pname>=<port> labels; ports
exposed before stay. A host takes any token that covers it; with --public,
the ports given take none, without it they take one.`,
		Args: cobra.MinimumNArgs(1),
		ValidArgsFunction: func(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 0 {
				return completeBox(cmd, args, "")
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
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
			if err := apiClient().Do("PUT", "/v1/boxes/"+url.PathEscape(boxName(args[0]))+"/route", api.Expose{Ports: ports, Public: public}, &e); err != nil {
				return err
			}
			printExposed(e)
			return nil
		},
	}
	expose.Flags().BoolVar(&public, "public", false, "the ports given take no token: anyone may use them")

	unexpose := &cobra.Command{
		Use:               "unexpose <box> [<pname>...]",
		GroupID:           "access",
		Short:             "Stop serving a box's ports (default: all)",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeBoxPorts,
		RunE: func(_ *cobra.Command, args []string) error {
			q := url.Values{"port": args[1:]}
			return apiClient().Do("DELETE", "/v1/boxes/"+url.PathEscape(boxName(args[0]))+"/route?"+q.Encode(), nil, nil)
		},
	}

	var routesIn tenants
	routes := &cobra.Command{
		Use:               "routes [--tenant <tenant> | -A | <box>]",
		GroupID:           "access",
		Short:             "List the hosts a box's ports are served at (default: the context's boxes')",
		Args:              routesIn.orBox,
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return listRoutes(apiClient(), "", boxName(args[0]))
			}
			q, err := routesIn.query()
			if err != nil {
				return err
			}
			return listRoutes(apiClient(), q, "")
		},
	}
	routesIn.flags(routes)

	var metricsIn tenants
	metrics := &cobra.Command{
		Use:               "metrics [--tenant <tenant> | -A | <box>]",
		GroupID:           "box",
		Short:             "Show what a running box measures in itself: load, memory, disks (default: the context's running boxes)",
		Long:              "Asks each box's agent now; only VMs have one. The numbers are the box's own.",
		Args:              metricsIn.orBox,
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return showMetrics(apiClient(), "", boxName(args[0]))
			}
			q, err := metricsIn.query()
			if err != nil {
				return err
			}
			return showMetrics(apiClient(), q, "")
		},
	}
	metricsIn.flags(metrics)

	return []*cobra.Command{ls, start, stop, shell, console, reseed, metrics, expose, unexpose, routes}
}

// showMetrics prints a line of metrics for box, or if box is "", for
// every running box the query q to /v1/boxes picks.
func showMetrics(c *client.Client, q, box string) error {
	names := []string{box}
	if box == "" {
		var boxes []api.Box
		if err := c.Do("GET", "/v1/boxes?"+q, nil, &boxes); err != nil {
			return err
		}
		names = nil
		for _, b := range boxes {
			if b.State.Phase == api.Running {
				names = append(names, b.Name)
			}
		}
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tLOAD\tMEM AVAIL\tROOT FREE\tDATA FREE")
	errs := map[string]error{}
	for _, name := range names {
		var m api.Metrics
		if err := c.Do("GET", "/v1/boxes/"+url.PathEscape(name)+"/metrics", nil, &m); err != nil {
			if box != "" {
				return errors.New(printable(err.Error())) // the box may have written it
			}
			errs[name] = err
			fmt.Fprintf(w, "%s\t-\t-\t-\t-\n", shortName(name))
			continue
		}
		data := "-"
		if d, ok := m.Disks["data"]; ok {
			data = free(d.Free, d.Size)
		}
		fmt.Fprintf(w, "%s\t%.2f %.2f %.2f\t%s\t%s\t%s\n", shortName(name), m.Load[0], m.Load[1], m.Load[2],
			free(m.MemAvailable, m.MemTotal), free(m.Disks["root"].Free, m.Disks["root"].Size), data)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, name := range names {
		if err := errs[name]; err != nil {
			fmt.Printf("\n%s: %s\n", shortName(name), printable(err.Error()))
		}
	}
	return nil
}

// free says how much of size is free: "38% of 20.0 GiB".
func free(n, size uint64) string {
	if size == 0 {
		return "-"
	}
	return fmt.Sprintf("%s of %.1f GiB", percent(n, size), float64(size)/(1<<30))
}

// percent is n of size in percent, or "-" for nothing of nothing.
func percent(n, size uint64) string {
	if size == 0 {
		return "-"
	}
	return fmt.Sprintf("%d%%", n*100/size)
}

// listRoutes prints one line per exposed host of box, or if box is "",
// of every box the query q to /v1/boxes picks.
func listRoutes(c *client.Client, q, box string) error {
	var boxes []api.Box
	if err := c.Do("GET", "/v1/boxes?"+q, nil, &boxes); err != nil {
		return err
	}
	if box != "" && !slices.ContainsFunc(boxes, func(b api.Box) bool { return b.Name == box }) {
		return fmt.Errorf("no box %q", box)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "BOX\tPNAME\tHOST\tPORT\tACCESS")
	for _, b := range boxes {
		if (box != "" && b.Name != box) || b.Route == nil {
			continue
		}
		for _, h := range slices.Sorted(maps.Keys(b.Route.Hosts)) {
			// A host is <pname>.<box>.<root domain>.
			pname, _, _ := strings.Cut(h, ".")
			access := "token"
			if slices.Contains(b.Route.Public, h) {
				access = "public"
			}
			fmt.Fprintf(w, "%s\t%s\thttps://%s\t%d\t%s\n", shortName(b.Name), pname, h, b.Route.Hosts[h], access)
		}
	}
	return w.Flush()
}

// listBoxes prints the boxes the query q to /v1/boxes picks, with their
// tenants if they can be of more than one.
func listBoxes(c *client.Client, q string, withTenant bool) error {
	var boxes []api.Box
	if err := c.Do("GET", "/v1/boxes?"+q, nil, &boxes); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	if withTenant {
		fmt.Fprint(w, "TENANT\t")
	}
	fmt.Fprintln(w, "NAME\tNETWORK\tSTATE\tIMAGE\tROUTES\tLOAD\tMEM AVAIL\tROOT FREE\tDATA FREE")
	for _, b := range boxes {
		routes := 0
		if b.Route != nil {
			routes = len(b.Route.Hosts)
		}
		state := describe(b.State)
		if b.Unresponsive {
			state += ", unresponsive"
		}
		load, mem, root, data := "-", "-", "-", "-"
		if m := b.Metrics; m != nil {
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
	for _, b := range boxes {
		if b.State.Error != "" {
			fmt.Printf("\n%s: %s\n", shortName(b.Name), printable(b.State.Error))
		}
		if b.Unresponsive {
			last := "not since it started"
			if b.Metrics != nil {
				last = "last " + time.Since(b.Metrics.At).Round(time.Second).String() + " ago"
			}
			fmt.Printf("\n%s: its agent doesn't answer (%s): hung, or too busy\n", shortName(b.Name), last)
		}
	}
	return nil
}
