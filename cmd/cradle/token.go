package main

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/api"
)

// defaultExpiry is how long a new token works unless --expires says.
const defaultExpiry = "90d"

// tokenCmd is `cradle token`.
func tokenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "token",
		GroupID: "access",
		Short:   "Manage the tokens that open exposed hosts",
	}

	ls := &cobra.Command{
		Use:               "ls [<box> [<pname>]]",
		Short:             "List the tokens that open a box's hosts, or one of them (default: all), with their login links",
		Args:              cobra.MaximumNArgs(2),
		ValidArgsFunction: completeBoxPorts,
		RunE: func(_ *cobra.Command, args []string) error {
			q := url.Values{}
			if len(args) > 0 {
				q.Set("box", boxName(args[0]))
			}
			if len(args) > 1 {
				q.Set("port", args[1])
			}
			var toks []api.Token
			if err := apiClient().Do("GET", "/v1/tokens?"+q.Encode(), nil, &toks); err != nil {
				return err
			}
			for i, t := range toks {
				if i > 0 {
					fmt.Println()
				}
				printToken(t)
			}
			return nil
		},
	}

	var expires, note, tenant string
	var tokenEdges []string
	var approve bool
	create := &cobra.Command{
		Use:   "create (--tenant <tenant> | <box> [<pname>] | --approve [--tenant <tenant>])",
		Short: "Make a token for every box of a tenant, a box, or one named port of it, or for approving requests",
		Long: `Makes a token for every box of the tenant, a box, or one named port of it.
It expires in ` + defaultExpiry + ` unless --expires says otherwise.

With --approve, the token opens no hosts. Whoever has it can approve and
revoke the access that boxes of the tenant (default: the context's)
request. Don't store it in a box.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if approve && len(args) > 0 {
				return errors.New("--approve is for a tenant, not a box")
			} else if approve {
				return nil
			}
			if (tenant != "") == (len(args) > 0) || len(args) > 2 {
				return errors.New("give --tenant, or a box and maybe a port")
			}
			return nil
		},
		ValidArgsFunction: completeBoxPorts,
		RunE: func(_ *cobra.Command, args []string) error {
			req := api.NewToken{Tenant: tenant, Note: note, Edges: tokenEdges, Approve: approve}
			if len(args) > 0 {
				req.Box = boxName(args[0])
			}
			if len(args) > 1 {
				req.Port = args[1]
			}
			var err error
			if approve && tenant == "" {
				if req.Tenant, _, err = currentTenant(); err != nil {
					return err
				}
			}
			if req.Expires, err = expiry(expires); err != nil {
				return err
			}
			var t api.Token
			if err := apiClient().Do("POST", "/v1/tokens", req, &t); err != nil {
				return err
			}
			printToken(t)
			return nil
		},
	}
	create.Flags().StringVar(&expires, "expires", defaultExpiry, "how long it works: <n>d, <n>h (any Go duration), or never")
	create.Flags().StringVar(&note, "note", "", "what it's for, shown by ls")
	create.Flags().StringVar(&tenant, "tenant", "", "open every box of this tenant")
	create.Flags().StringSliceVar(&tokenEdges, "edge", nil, "scope this token to the named edge (repeatable; default local)")
	create.Flags().BoolVar(&approve, "approve", false, "approve access requests of the tenant's boxes, and open no hosts")
	create.MarkFlagsMutuallyExclusive("approve", "edge")
	create.RegisterFlagCompletionFunc("tenant", completeTenant)
	create.RegisterFlagCompletionFunc("edge", completeEdge)
	create.RegisterFlagCompletionFunc("expires", cobra.FixedCompletions([]string{"1d", "7d", "30d", defaultExpiry, "never"}, cobra.ShellCompDirectiveNoFileComp))

	expire := &cobra.Command{
		Use:               "expire <id> [<in>]",
		Short:             "Stop a token working now, or in <in> (<n>d or <n>h); it stays listed until removed",
		Args:              cobra.RangeArgs(1, 2),
		ValidArgsFunction: completeToken,
		RunE: func(_ *cobra.Command, args []string) error {
			id, err := tokenID(args[0])
			if err != nil {
				return err
			}
			var at time.Time
			if len(args) == 2 {
				d, err := days(args[1])
				if err != nil {
					return fmt.Errorf("bad time %q, want <n>d or <n>h", args[1])
				}
				at = time.Now().Add(d)
			}
			return apiClient().Do("POST", "/v1/tokens/"+id+"/expire", api.Expire{At: at}, nil)
		},
	}

	rm := &cobra.Command{
		Use:               "rm <id>",
		Short:             "Remove a token",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeToken,
		RunE: func(_ *cobra.Command, args []string) error {
			id, err := tokenID(args[0])
			if err != nil {
				return err
			}
			return apiClient().Do("DELETE", "/v1/tokens/"+id, nil, nil)
		},
	}

	cmd.AddCommand(ls, create, expire, rm)
	return cmd
}

// tokenID takes "3" or "#3", as ls prints it.
func tokenID(s string) (string, error) {
	s = strings.TrimPrefix(s, "#")
	if _, err := strconv.ParseInt(s, 10, 64); err != nil {
		return "", fmt.Errorf("bad token id %q", s)
	}
	return s, nil
}

// expiry turns "90d", "12h" or "never" into a time from now (zero for
// never).
func expiry(s string) (time.Time, error) {
	if s == "never" {
		return time.Time{}, nil
	}
	d, err := days(s)
	if err != nil {
		return time.Time{}, fmt.Errorf("bad expiry %q, want <n>d, <n>h or never", s)
	}
	return time.Now().Add(d), nil
}

// days is time.ParseDuration that also takes <n>d, and only more than 0.
func days(s string) (time.Duration, error) {
	var d time.Duration
	var err error
	if n, ok := strings.CutSuffix(s, "d"); ok {
		var days int
		days, err = strconv.Atoi(n)
		if err == nil && (days < 1 || days > math.MaxInt64/int(24*time.Hour)) {
			err = fmt.Errorf("%q is out of range", s)
		}
		d = time.Duration(days) * 24 * time.Hour
	} else {
		d, err = time.ParseDuration(s)
	}
	if err == nil && d <= 0 {
		err = fmt.Errorf("%q is not more than 0", s)
	}
	return d, err
}

// tokenScope is what t opens: "tenant default", "box web", "port app.web".
func tokenScope(t api.Token) string {
	switch {
	case t.Approve:
		return "approver of tenant " + t.Tenant
	case t.Port != "":
		return "port " + t.Port + "." + t.Box
	case t.Box != "":
		return "box " + t.Box
	}
	return "tenant " + t.Tenant
}

func printToken(t api.Token) {
	scope := tokenScope(t)
	exp := "never expires"
	switch {
	case t.Expires.IsZero():
	case time.Now().After(t.Expires):
		exp = "EXPIRED " + t.Expires.Local().Format("2006-01-02 15:04")
	default:
		exp = "expires " + t.Expires.Local().Format("2006-01-02 15:04") + " (" + until(t.Expires) + ")"
	}
	fmt.Printf("#%d  %s  %s", t.ID, scope, exp)
	if len(t.Edges) > 0 {
		fmt.Printf("  [%s]", strings.Join(t.Edges, ","))
	}
	if t.Note != "" {
		fmt.Printf("  %q", t.Note)
	}
	fmt.Println()
	fmt.Printf("  token: %s\n", t.Secret)
	if t.Login != "" {
		fmt.Printf("  login: %s\n", t.Login)
	}
	for _, h := range t.Hosts {
		fmt.Printf("  opens: %s\n", h)
	}
}

func until(t time.Time) string {
	d := time.Until(t)
	if d >= 48*time.Hour {
		return fmt.Sprintf("in %dd", int(d.Hours()/24))
	}
	return "in " + d.Round(time.Minute).String()
}
