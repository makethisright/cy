package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/api"
)

// requestCmd is `cradle request`.
func requestCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "request",
		GroupID: "access",
		Short:   "Decide on the access that boxes request",
		Long: `Decides on the DNS names that boxes request for their networks. Approving
adds the routes as cradle attach does, for every box of the network.

People can also approve in a browser, with a token from
cradle token create --allow approve.`,
	}
	cmd.AddCommand(requestLsCmd(),
		decideCmd("approve", "Give a network the names that one of its boxes requested"),
		decideCmd("deny", "Deny a request"))
	return cmd
}

func requestLsCmd() *cobra.Command {
	var in tenants
	cmd := &cobra.Command{
		Use:   "ls [--tenant <tenant> | -A]",
		Short: "List the requests, newest first (default: the context's)",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			q, err := in.query()
			if err != nil {
				return err
			}
			var reqs []api.Request
			if err := apiClient().Do("GET", "/v1/requests?"+q, nil, &reqs); err != nil {
				return err
			}
			for i, r := range reqs {
				if i > 0 {
					fmt.Println()
				}
				printRequest(r)
			}
			return nil
		},
	}
	in.flags(cmd)
	return cmd
}

// printRequest shows r. The box wrote its reason.
func printRequest(r api.Request) {
	line := func(s string) string { return strings.Join(strings.Fields(printable(s)), " ") }
	fmt.Printf("#%d  %s  box %s  %s\n", r.ID, r.Status, shortName(r.Box), r.Created.Local().Format("2006-01-02 15:04"))
	fmt.Printf("  names: %s\n", strings.Join(r.Names, " "))
	fmt.Printf("  route: network %s, service %s\n", shortName(r.Network), shortName(r.Service))
	fmt.Printf("  reason: %q\n", line(r.Reason))
	if r.By != "" {
		fmt.Printf("  %s by: %s, %s\n", r.Status, line(r.By), r.Decided.Local().Format("2006-01-02 15:04"))
	}
	if r.Note != "" {
		fmt.Printf("  note: %q\n", line(r.Note))
	}
	if r.Status == api.Pending && r.URL != "" {
		fmt.Printf("  page: %s\n", r.URL)
	}
}

func decideCmd(verb, short string) *cobra.Command {
	return &cobra.Command{
		Use:               verb + " <id>",
		Short:             short,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeRequest,
		RunE: func(_ *cobra.Command, args []string) error {
			id := strings.TrimPrefix(args[0], "#")
			if _, err := strconv.ParseInt(id, 10, 64); err != nil {
				return fmt.Errorf("bad request id %q", args[0])
			}
			var r api.Request
			if err := apiClient().Do("POST", "/v1/requests/"+id+"/"+verb, nil, &r); err != nil {
				return err
			}
			printRequest(r)
			return nil
		},
	}
}
