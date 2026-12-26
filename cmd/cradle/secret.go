package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/secret"
)

// secretCmd is `cradle secret`.
func secretCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "secret", GroupID: "access", Short: "Manage the secrets that services use",
		Long: `Manages secrets used by services. Where a service takes a file, such as
--value-file, secret:<secret> refers to the secret in the service's tenant.
Boxes don't receive secrets; they use credentials instead.`,
		Example: `  cradle secret set nanogpt
  cradle service new nanogpt --type inject --upstream https://nano-gpt.com/api/v1 \
    --scheme Bearer --value-file secret:nanogpt`,
	}
	path := func(arg string) string { return "/v1/secrets/" + url.PathEscape(boxName(arg)) }

	var in tenants
	ls := &cobra.Command{
		Use:   "ls [--tenant <tenant> | -A]",
		Short: "List secrets (default: the context's), without their values",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			q, err := in.query()
			if err != nil {
				return err
			}
			var secrets []api.Secret
			if err := apiClient().Do("GET", "/v1/secrets?"+q, nil, &secrets); err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tSET\tUSED BY")
			for _, s := range secrets {
				var services []string
				for _, name := range s.Services {
					services = append(services, shortName(name))
				}
				fmt.Fprintf(w, "%s\t%s\t%s\n", shortName(s.Name), s.Modified.Local().Format("2006-01-02 15:04"), strings.Join(services, ", "))
			}
			return w.Flush()
		},
	}
	in.flags(ls)

	set := &cobra.Command{
		Use:   "set <secret> [<file>]",
		Short: "Store a secret, and restart the services that use it",
		Long: `Stores <file> as <secret>, or reads stdin if no file is given. On a terminal,
prompts for a single-line value without echoing it. A trailing line break is
stripped.`,
		Args: cobra.RangeArgs(1, 2),
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 1 {
				return nil, cobra.ShellCompDirectiveDefault // <file>
			}
			return completeSecret(cmd, args, toComplete)
		},
		RunE: func(_ *cobra.Command, args []string) error {
			value, err := readSecret(args[1:])
			if err != nil {
				return err
			}
			return apiClient().Do("PUT", path(args[0]), api.SetSecret{Value: value}, nil)
		},
	}

	rm := &cobra.Command{
		Use:               "rm <secret>",
		Short:             "Remove a secret that no service uses",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeSecret,
		RunE: func(_ *cobra.Command, args []string) error {
			return apiClient().Do("DELETE", path(args[0]), nil, nil)
		},
	}

	cmd.AddCommand(ls, set, rm)
	return cmd
}

// maxLine is the maximum line length a canonical terminal passes before truncating.
const maxLine = 4095

// readSecret reads the file in args, if there is one, or stdin.
func readSecret(args []string) ([]byte, error) {
	in := os.Stdin
	switch {
	case len(args) > 0 && args[0] != "-":
		f, err := os.Open(args[0])
		if err != nil {
			return nil, err
		}
		defer f.Close()
		in = f
	case term.IsTerminal(int(os.Stdin.Fd())):
		fmt.Fprint(os.Stderr, "Value: ")
		defer fmt.Fprintln(os.Stderr)
		value, err := term.ReadPassword(int(os.Stdin.Fd()))
		if len(value) >= maxLine {
			return nil, errors.New("value is too long for terminal input; pass a file or pipe stdin")
		}
		return value, err
	}
	return io.ReadAll(io.LimitReader(in, secret.MaxSize+3)) // with a line break, and one byte too many
}

func completeSecret(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	var out []string
	if len(args) == 0 {
		var secrets []api.Secret
		ask("/v1/secrets", &secrets)
		for _, s := range secrets {
			out = append(out, shortName(s.Name))
		}
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}
