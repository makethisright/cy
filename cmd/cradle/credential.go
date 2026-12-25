package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/credential"
)

// credentialCmd is `cradle credential`.
func credentialCmd() *cobra.Command {
	var tenant string
	cmd := &cobra.Command{
		Use:     "credential",
		GroupID: "access",
		Short:   "Manage the credentials boxes ask for",
		Long: `Manages the credentials boxes ask for. A box whose image has the label
cyac.nullvoid.space/credential.<cname> gets credential <cname> at
/run/cyac/credentials/<cname> while it runs: its own, or else its tenant's.`,
	}
	cmd.PersistentFlags().StringVar(&tenant, "tenant", "", "for every box of this tenant")
	cmd.RegisterFlagCompletionFunc("tenant", completeTenant)

	completeCred := func(forSet bool) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if tenant == "" && len(args) == 0 {
				return completeBox(cmd, args, toComplete)
			}
			box, rest := credentialArgs(tenant, args)
			if len(rest) == 0 {
				if box != "" {
					return credentialNames(box, forSet), cobra.ShellCompDirectiveNoFileComp
				}
				if !forSet {
					return tenantCredentials(tenant), cobra.ShellCompDirectiveNoFileComp
				}
			}
			if forSet && len(rest) == 1 {
				return nil, cobra.ShellCompDirectiveDefault // <file>
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
	}

	ls := &cobra.Command{
		Use:   "ls [--tenant <tenant> | <box>]",
		Short: "List the credentials boxes can ask for, or those one box's image asks for",
		Long: `Without a box, lists the credentials of the tenant (default: the context's) and
its boxes, without their contents. With one, lists the credentials the
box's image asks for, whose it gets (box, tenant, or unset) and what the
image says about each.`,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 1 || (len(args) == 1 && tenant != "") {
				return errors.New("give --tenant or a box, not both")
			}
			return nil
		},
		ValidArgsFunction: completeBox,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) == 1 {
				return credentialSlots(args[0])
			}
			t := tenant
			if t == "" {
				t, _, _ = currentTenant()
			}
			var creds []api.Credential
			if err := apiClient().Do("GET", "/v1/credentials?"+url.Values{"tenant": {t}}.Encode(), nil, &creds); err != nil {
				return err
			}
			for _, cr := range creds {
				scope := "tenant " + cr.Tenant
				if cr.Box != "" {
					scope = "box " + cr.Box
				}
				fmt.Printf("%-24s %-20s %6d bytes  set %s\n", cr.Name, scope, cr.Size, cr.Modified.Local().Format("2006-01-02 15:04"))
			}
			return nil
		},
	}

	set := &cobra.Command{
		Use:   "set (--tenant <tenant> | <box>) <cname> [<file>]",
		Short: "Store a credential for every box of a tenant, or one box",
		Long: `Stores <file> (default: stdin) as credential <cname> for every box of the
tenant, or for one box, over the tenant's.`,
		Args: func(_ *cobra.Command, args []string) error {
			if _, rest := credentialArgs(tenant, args); len(rest) < 1 || len(rest) > 2 {
				return errors.New("give --tenant or a box, then <cname> and maybe <file>")
			}
			return nil
		},
		ValidArgsFunction: completeCred(true),
		RunE: func(_ *cobra.Command, args []string) error {
			box, rest := credentialArgs(tenant, args)
			in := io.Reader(os.Stdin)
			if len(rest) == 2 && rest[1] != "-" {
				f, err := os.Open(rest[1])
				if err != nil {
					return err
				}
				defer f.Close()
				in = f
			}
			data, err := io.ReadAll(io.LimitReader(in, credential.MaxSize+1))
			if err != nil {
				return err
			}
			return apiClient().Do("PUT", "/v1/credentials/"+url.PathEscape(rest[0]), api.SetCredential{Tenant: tenant, Box: box, Data: data}, nil)
		},
	}

	rm := &cobra.Command{
		Use:   "rm (--tenant <tenant> | <box>) <cname>",
		Short: "Remove a credential, from the boxes too",
		Args: func(_ *cobra.Command, args []string) error {
			if _, rest := credentialArgs(tenant, args); len(rest) != 1 {
				return errors.New("give --tenant or a box, then <cname>")
			}
			return nil
		},
		ValidArgsFunction: completeCred(false),
		RunE: func(_ *cobra.Command, args []string) error {
			box, rest := credentialArgs(tenant, args)
			q := url.Values{"tenant": {tenant}}
			if box != "" {
				q = url.Values{"box": {box}}
			}
			return apiClient().Do("DELETE", "/v1/credentials/"+url.PathEscape(rest[0])+"?"+q.Encode(), nil, nil)
		},
	}

	cmd.AddCommand(ls, set, rm)
	return cmd
}

func credentialSlots(arg string) error {
	var slots []api.CredentialSlot
	if err := apiClient().Do("GET", boxPath(arg, "/credentials"), nil, &slots); err != nil {
		return err
	}
	for _, s := range slots {
		fmt.Printf("%-24s %-8s %s\n", s.Name, cmp.Or(s.From, "unset"), printable(s.About))
	}
	return nil
}

func credentialArgs(tenant string, args []string) (box string, rest []string) {
	if tenant != "" || len(args) == 0 {
		return "", args
	}
	return boxName(args[0]), args[1:]
}
