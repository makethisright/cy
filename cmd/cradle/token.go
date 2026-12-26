package main

import (
	"fmt"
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
			var toks []api.Token
			if err := apiClient().Do("GET", "/v1/tokens?"+opening(args), nil, &toks); err != nil {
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

	var a allow
	var note string
	create := &cobra.Command{
		Use:   "create (--tenant <tenant> | <box> [<pname>] | --allow approve|admin [--tenant <tenant>])",
		Short: "Make a token for every box of a tenant, a box, or one named port of it, or for approving requests or the admin panel",
		Long: `Makes a token for every box of the tenant, a box, or one named port of it.
It expires in ` + defaultExpiry + ` unless --expires says otherwise. cradle grant add
gives it more grants.

With --allow approve, the token opens no hosts. Whoever has it can approve and
revoke the access that boxes of the tenant (default: the context's)
request. With --allow admin, they can use the tenant's admin panel instead,
which is still to come. Don't store either in a box.`,
		Args:              cobra.MaximumNArgs(2),
		ValidArgsFunction: completeBoxPorts,
		RunE: func(_ *cobra.Command, args []string) error {
			on, err := a.on(args)
			if err != nil {
				return err
			}
			var t api.Token
			if err := apiClient().Do("POST", "/v1/tokens", api.NewToken{Note: note, Allow: on}, &t); err != nil {
				return err
			}
			printToken(t)
			return nil
		},
	}
	a.flags(create, defaultExpiry)
	create.Flags().StringVar(&note, "note", "", "what it's for, shown by ls")

	expire := &cobra.Command{
		Use:               "expire <id> [<in>]",
		Short:             "Stop a token working now, or in <in> (<n>d or <n>h); it stays listed until removed",
		Args:              cobra.RangeArgs(1, 2),
		ValidArgsFunction: completeToken,
		RunE: func(_ *cobra.Command, args []string) error {
			id, err := number("token", args[0])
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
		Short:             "Remove a token and its grants",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeToken,
		RunE: func(_ *cobra.Command, args []string) error {
			id, err := number("token", args[0])
			if err != nil {
				return err
			}
			return apiClient().Do("DELETE", "/v1/tokens/"+id, nil, nil)
		},
	}

	cmd.AddCommand(ls, create, expire, rm)
	return cmd
}

// number is the id of a kind, as "3", or as ls prints it: "#3" or "<kind>:3".
func number(kind, s string) (string, error) {
	id := strings.TrimPrefix(strings.TrimPrefix(s, "#"), kind+":")
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return "", fmt.Errorf("bad %s id %q", kind, s)
	}
	return id, nil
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

func printToken(t api.Token) {
	fmt.Printf("#%d  %s", t.ID, expires(t.Expires))
	if t.Note != "" {
		fmt.Printf("  %q", t.Note)
	}
	fmt.Println()
	for _, g := range t.Grants {
		fmt.Printf("  grant #%d: %s  [%s]", g.ID, grantScope(g), g.Endpoint)
		if !g.Expires.Equal(t.Expires) {
			fmt.Printf("  %s", expires(g.Expires))
		}
		fmt.Println()
	}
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
