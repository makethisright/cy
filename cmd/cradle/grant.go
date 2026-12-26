package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/api"
)

// allow has the flags for what a new grant or token allows.
type allow struct {
	action, tenant, expires string
	endpoints               []string
}

func (a *allow) flags(cmd *cobra.Command, expires string) {
	f := cmd.Flags()
	f.StringVar(&a.action, "allow", api.Open, "open: open exposed hosts; approve: approve access requests of the tenant's boxes; admin: use the tenant's admin panel, which is still to come")
	f.StringVar(&a.tenant, "tenant", "", "for every box of this tenant")
	f.StringSliceVar(&a.endpoints, "endpoint", nil, "at this endpoint (repeatable; default: the daemon's first, or for approve and admin that of its --pages)")
	f.StringVar(&a.expires, "expires", expires, "how long it works: <n>d, <n>h (any Go duration), or never")
	cmd.RegisterFlagCompletionFunc("allow", cobra.FixedCompletions([]string{api.Open, api.Approve, api.Admin}, cobra.ShellCompDirectiveNoFileComp))
	cmd.RegisterFlagCompletionFunc("tenant", completeTenant)
	cmd.RegisterFlagCompletionFunc("expires", cobra.FixedCompletions([]string{"1d", "7d", "30d", defaultExpiry, "never"}, cobra.ShellCompDirectiveNoFileComp))
}

// on is what a allows for target: [<box> [<pname>]].
func (a *allow) on(target []string) (out api.Allow, err error) {
	out = api.Allow{Tenant: a.tenant, Endpoints: a.endpoints}
	if a.action != api.Open {
		out.Action = a.action
	}
	forPages := a.action == api.Approve || a.action == api.Admin
	switch {
	case forPages && len(target) > 0:
		return out, fmt.Errorf("--allow %s is for a tenant, not a box", a.action)
	case forPages && a.tenant == "":
		if out.Tenant, _, err = currentTenant(); err != nil {
			return out, err
		}
	case !forPages && ((a.tenant != "") == (len(target) > 0) || len(target) > 2):
		return out, errors.New("give --tenant, or a box and maybe a port")
	}
	if len(target) > 0 {
		out.Box = boxName(target[0])
	}
	if len(target) > 1 {
		out.Port = target[1]
	}
	out.Expires, err = expiry(a.expires)
	return out, err
}

// opening is the query for what opens target: [<box> [<pname>]].
func opening(target []string) string {
	q := url.Values{}
	if len(target) > 0 {
		q.Set("box", boxName(target[0]))
	}
	if len(target) > 1 {
		q.Set("port", target[1])
	}
	return q.Encode()
}

// grantCmd is `cradle grant`.
func grantCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "grant",
		GroupID: "access",
		Short:   "Manage who may open exposed hosts, approve requests, or use the admin panel",
		Long: `A grant lets an identity open the exposed hosts of a tenant, a box or one
named port of it, approve the access that boxes of a tenant request, or use
its admin panel, which is still to come. cradle token create makes a token
together with its grants.`,
	}

	ls := &cobra.Command{
		Use:               "ls [<box> [<pname>]]",
		Short:             "List the grants that open a box's hosts, or one of them (default: all)",
		Args:              cobra.MaximumNArgs(2),
		ValidArgsFunction: completeBoxPorts,
		RunE: func(_ *cobra.Command, args []string) error {
			var grants []api.Grant
			if err := apiClient().Do("GET", "/v1/grants?"+opening(args), nil, &grants); err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tTO\tALLOWS\tENDPOINT\tEXPIRES")
			for _, g := range grants {
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", g.ID, printable(g.To), grantScope(g), g.Endpoint, expires(g.Expires))
			}
			return w.Flush()
		},
	}

	var a allow
	add := &cobra.Command{
		Use:   "add <identity> (--tenant <tenant> | <box> [<pname>] | --allow approve|admin [--tenant <tenant>])",
		Short: "Let someone open every box of a tenant, a box, or one named port of it, approve requests, or use the admin panel",
		Long: `Lets <identity> open the exposed hosts of every box of the tenant, a box, or
one named port of it. <identity> is token:<id>, or <method>:<who> as a login
method of cradle-proxy has it. If the grant is there already, it gets the new
expiry. Grants to a token end with the token at the latest.

With --allow approve, <identity> can approve and revoke the access that
boxes of the tenant (default: the context's) request. With --allow admin, they
can use the tenant's admin panel, which is still to come.`,
		Args:              cobra.RangeArgs(1, 3),
		ValidArgsFunction: completeGrantee,
		RunE: func(_ *cobra.Command, args []string) error {
			on, err := a.on(args[1:])
			if err != nil {
				return err
			}
			var grants []api.Grant
			if err := apiClient().Do("POST", "/v1/grants", api.NewGrant{To: args[0], Allow: on}, &grants); err != nil {
				return err
			}
			for _, g := range grants {
				fmt.Printf("#%d  %s  %s  [%s]  %s\n", g.ID, printable(g.To), grantScope(g), g.Endpoint, expires(g.Expires))
			}
			return nil
		},
	}
	a.flags(add, "never")

	rm := &cobra.Command{
		Use:               "rm <id>",
		Short:             "Remove a grant, and its token if that has no other",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeGrant,
		RunE: func(_ *cobra.Command, args []string) error {
			id, err := number("grant", args[0])
			if err != nil {
				return err
			}
			return apiClient().Do("DELETE", "/v1/grants/"+id, nil, nil)
		},
	}

	cmd.AddCommand(ls, add, rm)
	return cmd
}

// grantScope is what g allows: "open tenant default", "open box web", "open
// port app.web", "approve tenant default".
func grantScope(g api.Grant) string {
	switch {
	case g.Port != "":
		return g.Action + " port " + g.Port + "." + g.Box
	case g.Box != "":
		return g.Action + " box " + g.Box
	}
	return g.Action + " tenant " + g.Tenant
}

func expires(at time.Time) string {
	switch {
	case at.IsZero():
		return "never expires"
	case time.Now().After(at):
		return "EXPIRED " + at.Local().Format("2006-01-02 15:04")
	}
	return "expires " + at.Local().Format("2006-01-02 15:04") + " (" + until(at) + ")"
}
