package main

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
)

// setting is a flag for one key of an object.
type setting struct {
	flag, key, usage string
	many             bool     // it can be given more than once
	yes              string   // the value of a flag that takes none
	oneOf            []string // for completion
	file             bool     // secret:<secret>, or a path, which the daemon gets as an absolute one
}

// settings are the flags for each kind of object.
var settings = map[string][]setting{
	conf.KindBox: {
		{flag: "image", key: "Image", usage: "the OCI image its disk is made from (a new box's default is " + conf.DefaultImage + ")"},
		{flag: "network", key: "Network", usage: "its network"},
		{flag: "cpu", key: "CPU", usage: "the number of CPUs (default 1)"},
		{flag: "memory", key: "Memory", usage: "its memory, such as 4G (default 1G)"},
		{flag: "memory-min", key: "MemoryMin", usage: "how much of its memory the host never takes back (default a quarter)"},
		{flag: "disk", key: "DiskSize", usage: "the size of its disk, which only grows (default 50G)"},
		{flag: "data-disk", key: "DataSize", usage: "the size of the disk for its volumes (default --disk)"},
		{flag: "volume", key: "Volume", usage: "a path to keep when the image changes, besides the image's volumes", many: true},
		{flag: "env", key: "Env", usage: "an environment variable, as <key>=<value>", many: true},
		{flag: "workdir", key: "WorkingDirectory", usage: "the directory its command runs in"},
		{flag: "user", key: "User", usage: "the user its command runs as"},
		{flag: "exec", key: "Exec", usage: "the command to run instead of the image's"},
		{flag: "root", key: "Root", usage: "keep or replace the disk when the image changes", oneOf: []string{"keep", "replace"}},
		{flag: "autostart", key: "Autostart", usage: "start it with the host", yes: "yes"},
	},
	conf.KindNetwork: {
		{flag: "egress", key: "Egress", usage: "only record connections to addresses that a box didn't look up (audit, the default), or also drop them (enforce)", oneOf: []string{conf.Audit, conf.Enforce}},
	},
	conf.KindService: append(typeSettings(serviceTypes),
		setting{flag: "unit", key: "Unit", usage: "a systemd service of your own to run in its network namespace", many: true},
		setting{flag: "exit", key: "Exit", usage: "the interface that a unit creates and that traffic leaves by, such as wg0"},
		setting{flag: "dns", key: "DNS", usage: "the resolver to use through this exit (default 1.1.1.1 and 1.0.0.1)"},
		setting{flag: "direct", key: "Kind", usage: "leave through the host, without units", yes: "direct"},
		setting{flag: "uplink", key: "Uplink", usage: "the only host interface that a direct service leaves by"},
	),
}

// addFlags adds the flags for kind to cmd.
func addFlags(cmd *cobra.Command, kind string) {
	for _, s := range settings[kind] {
		switch {
		case s.yes != "":
			cmd.Flags().Bool(s.flag, false, s.usage)
		case s.many:
			cmd.Flags().StringArray(s.flag, nil, s.usage+" (repeatable)")
		default:
			cmd.Flags().String(s.flag, "", s.usage)
		}
		switch {
		case s.file: // the shell completes paths
		case s.oneOf != nil:
			cmd.RegisterFlagCompletionFunc(s.flag, cobra.FixedCompletions(s.oneOf, cobra.ShellCompDirectiveNoFileComp))
		case s.flag == "network":
			cmd.RegisterFlagCompletionFunc(s.flag, func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
				return objectNames(conf.KindNetwork), cobra.ShellCompDirectiveNoFileComp
			})
		default:
			cmd.RegisterFlagCompletionFunc(s.flag, cobra.NoFileCompletions)
		}
	}
}

// given is the settings whose flags cmd was given. One without values is to
// be removed.
func given(cmd *cobra.Command, kind string) (patch api.Patch, err error) {
	patch = api.Patch{}
	for _, s := range settings[kind] {
		if !cmd.Flags().Changed(s.flag) {
			continue
		}
		var values []string
		switch {
		case s.yes != "":
			var on bool
			if on, err = cmd.Flags().GetBool(s.flag); on {
				values = []string{s.yes}
			}
		case s.many:
			values, err = cmd.Flags().GetStringArray(s.flag)
		default:
			var v string
			v, err = cmd.Flags().GetString(s.flag)
			if s.file && v != "" && !strings.HasPrefix(v, "secret:") && err == nil {
				v, err = filepath.Abs(v)
			}
			values = []string{v}
		}
		if err != nil {
			return nil, err
		}
		patch[s.key] = slices.DeleteFunc(values, func(v string) bool { return v == "" })
	}
	return patch, nil
}

func objectPath(kind, arg, suffix string) string {
	return "/v1/objects/" + kind + "/" + url.PathEscape(boxName(arg)) + suffix
}

// change asks the daemon for a change, and prints which running boxes must
// restart for it, and which routes are missing.
func change(method, path string, in any) error {
	var out api.Changed
	if err := apiClient().Do(method, path, in, &out); err != nil {
		return err
	}
	for _, b := range out.Restart {
		fmt.Printf("%s runs without this change until it restarts: cradle restart %s\n", shortName(b), shortName(b))
	}
	for _, s := range slices.Sorted(maps.Keys(out.Unreachable)) {
		printUnreachable(s, out.Unreachable[s])
	}
	return nil
}

// printUnreachable prints the missing routes service needs to reach hosts.
func printUnreachable(service string, hosts []string) {
	for _, host := range hosts {
		to := conf.DirectService
		if own, ok := strings.CutSuffix("."+host, "."+conf.Domain); ok {
			to = strings.TrimPrefix(own, ".")
			if !conf.ValidName(to) {
				fmt.Printf("%s can't reach %s: under %s there is only <service>.%s\n", shortName(service), host, conf.Domain, conf.Domain)
				continue
			}
		}
		fmt.Printf("%s has no route to %s yet. To add one: cradle attach service:%s %s\n", shortName(service), host, shortName(service), to)
	}
}

// newCmd is `cradle new` for a box, and `cradle network new` and so on for the
// others. prepare completes the settings, and finish runs once the object
// exists; either can be nil.
func newCmd(kind, what string, prepare func(patch api.Patch, name string) error, finish func(name string) error) *cobra.Command {
	cmd := &cobra.Command{
		Use:               "new <" + what + ">",
		Short:             "Create a " + what,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(cmd *cobra.Command, args []string) error {
			patch, err := given(cmd, kind)
			if err != nil {
				return err
			}
			if prepare != nil {
				if err := prepare(patch, args[0]); err != nil {
					return err
				}
			}
			in := []api.Setting{}
			for _, s := range settings[kind] {
				for _, v := range patch[s.key] {
					in = append(in, api.Setting{Key: s.key, Value: v})
				}
			}
			if err := change("POST", objectPath(kind, args[0], ""), in); err != nil || finish == nil {
				return err
			}
			return finish(args[0])
		},
	}
	addFlags(cmd, kind)
	return cmd
}

func setCmd(kind, what string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set <" + what + ">",
		Short: "Change the settings of a " + what,
		Long: `Changes the settings whose flags are given, and leaves the others. An empty
value removes a setting, and a repeatable flag replaces the whole list.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeObject(kind),
		RunE: func(cmd *cobra.Command, args []string) error {
			patch, err := given(cmd, kind)
			if err != nil {
				return err
			}
			if len(patch) == 0 {
				return errors.New("nothing to change: give a flag")
			}
			return change("PATCH", objectPath(kind, args[0], ""), patch)
		},
	}
	addFlags(cmd, kind)
	return cmd
}

func showCmd(kind, what string) *cobra.Command {
	return &cobra.Command{
		Use:               "show <" + what + ">",
		Short:             "Print the settings of a " + what,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeObject(kind),
		RunE: func(_ *cobra.Command, args []string) error {
			var o api.Object
			if err := apiClient().Do("GET", objectPath(kind, args[0], ""), nil, &o); err != nil {
				return err
			}
			for _, s := range o.Settings {
				fmt.Printf("%s=%s\n", s.Key, s.Value)
			}
			if o.Error != "" {
				fmt.Fprintf(os.Stderr, "\nit can't be used: %s\n", o.Error)
			}
			return nil
		},
	}
}

func rmCmd(kind, what string) *cobra.Command {
	return &cobra.Command{
		Use:               "rm <" + what + ">",
		Short:             "Stop and remove a " + what,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeObject(kind),
		RunE: func(_ *cobra.Command, args []string) error {
			return change("DELETE", objectPath(kind, args[0], ""), nil)
		},
	}
}

// lsCmd lists networks or services: their names, and then the values of
// each of keys, under headers.
func lsCmd(kind, what, headers string, keys ...string) *cobra.Command {
	var in tenants
	cmd := &cobra.Command{
		Use:   "ls [--tenant <tenant> | -A]",
		Short: "List " + what + "s (default: the context's)",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			q, err := in.query()
			if err != nil {
				return err
			}
			var objs []api.Object
			if err := apiClient().Do("GET", "/v1/objects/"+kind+"?"+q, nil, &objs); err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\t"+headers)
			for _, o := range objs {
				fmt.Fprint(w, shortName(o.Name))
				for _, key := range keys {
					fmt.Fprintf(w, "\t%s", strings.Join(values(o, key), ", "))
				}
				fmt.Fprintln(w)
			}
			if err := w.Flush(); err != nil {
				return err
			}
			printUnusable(objs)
			return nil
		},
	}
	in.flags(cmd)
	return cmd
}

func printUnusable(objs []api.Object) {
	for _, o := range objs {
		if o.Error != "" {
			fmt.Printf("\n%s can't be used: %s\n", shortName(o.Name), o.Error)
		}
		if len(o.Unreachable) > 0 {
			fmt.Println()
			printUnreachable(o.Name, o.Unreachable)
		}
	}
}

// values lists the values of key in o.
func values(o api.Object, key string) []string {
	var out []string
	for _, s := range o.Settings {
		if s.Key == key {
			out = append(out, s.Value)
		}
	}
	return out
}

// onlyNetwork sets a new box's network, if it wasn't given, to the only one
// that its tenant has.
func onlyNetwork(patch api.Patch, box string) error {
	if len(patch["Network"]) > 0 {
		return nil
	}
	tenant := conf.TenantOf(boxName(box))
	var nets []api.Object
	if err := apiClient().Do("GET", "/v1/objects/"+conf.KindNetwork+"?"+url.Values{"tenant": {tenant}}.Encode(), nil, &nets); err != nil {
		return err
	}
	switch len(nets) {
	case 0:
		return fmt.Errorf("tenant %s has no network: make one with cradle network new <network>", tenant)
	case 1:
		patch["Network"] = []string{conf.NameOf(nets[0].Name)}
		return nil
	}
	var names []string
	for _, n := range nets {
		names = append(names, conf.NameOf(n.Name))
	}
	return fmt.Errorf("give --network: %s", strings.Join(names, ", "))
}

// objectCmds are the commands that change boxes, networks and services.
func objectCmds() []*cobra.Command {
	start := false
	newBox := newCmd(conf.KindBox, "box", onlyNetwork, func(name string) error {
		if !start {
			return nil
		}
		return apiClient().Do("POST", boxPath(name, "/start"), nil, nil)
	})
	newBox.Long = `Creates a box. Without --network, it goes into its tenant's only network.
Its disk is made from the image on its first start. If a removed box of
the same name left its disk, the new box gets that, and --image has no default.`
	newBox.Flags().BoolVar(&start, "start", false, "also start it")

	purge := false
	rmBox := rmCmd(conf.KindBox, "box")
	rmBox.Long = `Stops a box, stops serving its ports, and removes its settings. Its disks,
credentials and the grants for all of it stay, unless --purge is given.`
	rmBox.RunE = func(_ *cobra.Command, args []string) error {
		query := ""
		if purge {
			query = "?purge=yes"
		}
		return change("DELETE", objectPath(conf.KindBox, args[0], query), nil)
	}
	rmBox.Flags().BoolVar(&purge, "purge", false, "also destroy its disks, credentials and grants")

	set := setCmd(conf.KindBox, "box")
	set.Long += "\n\nA running box gets its new settings when it restarts."
	cmds := []*cobra.Command{newBox, set, showCmd(conf.KindBox, "box"), rmBox}
	for _, c := range cmds {
		c.GroupID = "box"
	}

	network := &cobra.Command{Use: "network", GroupID: "network", Short: "Manage networks"}
	network.AddCommand(
		lsCmd(conf.KindNetwork, "network", "EGRESS\tROUTES", "Egress", "Route"),
		newCmd(conf.KindNetwork, "network", nil, nil),
		setCmd(conf.KindNetwork, "network"),
		showCmd(conf.KindNetwork, "network"),
		rmCmd(conf.KindNetwork, "network"),
	)
	return append(cmds, network, serviceCmd(), attachCmd(), detachCmd(), tenantCmd())
}

// routeClient is the kind and name of the object whose routes attach and
// detach change.
func routeClient(arg string) (kind, name string) {
	if s, ok := strings.CutPrefix(arg, "service:"); ok {
		return conf.KindService, s
	}
	return conf.KindNetwork, arg
}

func attachCmd() *cobra.Command {
	replace := false
	cmd := &cobra.Command{
		Use:     "attach (<network> | service:<service>) <service> [<dns name>...]",
		GroupID: "network",
		Short:   "Let a network's boxes reach a service",
		Long: `Adds a route to <service> for each <dns name>, or for "default": every name and
address without a route of its own. Without names, an exit gets the default
route, and any other service gets <service>.cyac.internal.

A network can only reach what it has routes for. A name has one route, so
attaching it to another service moves it there.`,
		Example: `  cradle attach dev direct                  # the internet, through the host
  cradle attach dev mullvad github.com      # github.com through a VPN
  cradle attach dev nanogpt                 # nanogpt.cyac.internal
  cradle attach service:mullvad direct      # what the VPN itself leaves by`,
		Args:              cobra.MinimumNArgs(2),
		ValidArgsFunction: completeRoute(false),
		RunE: func(_ *cobra.Command, args []string) error {
			kind, name := routeClient(args[0])
			return change("PUT", objectPath(kind, name, "/routes"), api.Attach{Service: args[1], Names: args[2:], Replace: replace})
		},
	}
	cmd.Flags().BoolVar(&replace, "replace", false, "move the default route here if another service has it")
	return cmd
}

func detachCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "detach (<network> | service:<service>) <service> [<dns name>...]",
		GroupID: "network",
		Short:   "Remove a network's routes to a service (default: all)",
		Long: `Removes the routes to <service> for each <dns name>, or all of them. Connections
that are already open stay open, unless a network has no route left.`,
		Args:              cobra.MinimumNArgs(2),
		ValidArgsFunction: completeRoute(true),
		RunE: func(_ *cobra.Command, args []string) error {
			kind, name := routeClient(args[0])
			q := url.Values{"service": args[1:2], "name": args[2:]}
			return change("DELETE", objectPath(kind, name, "/routes?")+q.Encode(), nil)
		},
	}
}

func tenantCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "tenant", GroupID: "network", Short: "Manage tenants",
		Long: `Manages tenants. Each has boxes, networks and services of its own, which can't
reach another tenant's. cradle context sets the one to work in.`,
	}
	each := func(use, short, method string) *cobra.Command {
		return &cobra.Command{
			Use:               use + " <tenant>",
			Short:             short,
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: completeTenant,
			RunE: func(_ *cobra.Command, args []string) error {
				return apiClient().Do(method, "/v1/tenants/"+url.PathEscape(args[0]), nil, nil)
			},
		}
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "ls",
		Short: "List the tenants",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			var names []string
			if err := apiClient().Do("GET", "/v1/tenants", nil, &names); err != nil {
				return err
			}
			for _, n := range names {
				fmt.Println(n)
			}
			return nil
		},
	}, each("new", "Create a tenant", "POST"), each("rm", "Remove a tenant with nothing in it", "DELETE"))
	return cmd
}
