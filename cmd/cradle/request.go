package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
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
		decideCmd("deny", "Deny a request"),
		policyCmd())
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

// printRequest shows r. The box wrote its reason, and a model that read it
// the note.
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

func policyCmd() *cobra.Command {
	var tenant string
	path := func() (string, error) {
		context, _, err := currentTenant()
		return "/v1/policies/" + url.PathEscape(cmp.Or(tenant, context)), err
	}
	cmd := &cobra.Command{
		Use:   "policy",
		Short: "Show or change a tenant's decision model",
		Long: `Shows or changes the decision model of a tenant (default: the context's). It
decides each new request by the rules in its prompt, or leaves it to a
person. Without one, people decide.`,
	}
	cmd.PersistentFlags().StringVar(&tenant, "tenant", "", "the tenant (default: the context's)")
	cmd.RegisterFlagCompletionFunc("tenant", completeTenant)

	show := &cobra.Command{
		Use:   "show",
		Short: "Print the decision model and its prompt",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			p, err := path()
			if err != nil {
				return err
			}
			var v api.Policy
			if err := apiClient().Do("GET", p, nil, &v); err != nil {
				return err
			}
			fmt.Printf("model: %s\n\n%s\n", v.Model, strings.TrimRight(v.Prompt, "\n"))
			return nil
		},
	}

	var v api.Policy
	var file string
	set := &cobra.Command{
		Use:   "set --model <model> (--prompt <rules> | --prompt-file <file>)",
		Short: "Let a model decide by the rules in a prompt",
		Example: `  cradle request policy set --model claude-opus-5-5 \
    --prompt "Approve package registries and their CDNs. Deny file sharing."`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			p, err := path()
			if err != nil {
				return err
			}
			if file != "" {
				data, err := readFile(file)
				if err != nil {
					return err
				}
				v.Prompt = string(data)
			}
			if strings.TrimSpace(v.Prompt) == "" {
				return errors.New("the prompt is empty")
			}
			return apiClient().Do("PUT", p, v, nil)
		},
	}
	set.Flags().StringVar(&v.Model, "model", "", "ID of an Anthropic model")
	set.Flags().StringVar(&v.Prompt, "prompt", "", "the rules")
	set.Flags().StringVar(&file, "prompt-file", "", "file with the rules (- for stdin)")
	set.MarkFlagRequired("model")
	set.MarkFlagsOneRequired("prompt", "prompt-file")
	set.MarkFlagsMutuallyExclusive("prompt", "prompt-file")

	rm := &cobra.Command{
		Use:   "rm",
		Short: "Let people decide again",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			p, err := path()
			if err != nil {
				return err
			}
			return apiClient().Do("DELETE", p, nil, nil)
		},
	}
	cmd.AddCommand(show, set, rm)
	return cmd
}

// readFile reads path, or stdin for "-".
func readFile(path string) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(os.Stdin)
	}
	return os.ReadFile(path)
}
