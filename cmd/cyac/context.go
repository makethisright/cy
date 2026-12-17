package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/makethisright/cy/internal/conf"
)

// The context is the tenant the CLI works in when a box name has none:
// $CYAC_TENANT, else the one `cyac context <tenant>` saved, else default.
// In it, a bare name is <name>.<context>; <name>.<tenant> is that
// tenant's, and <name>.default the default tenant's <name>.

// contextFile is where `cyac context <tenant>` saves the tenant.
func contextFile() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "cyac", "tenant"), nil
}

// currentTenant is the context's tenant and where it comes from. A
// context that can't be read, or doesn't name a tenant, is an error
// rather than default: bare names would then reach the default tenant's
// boxes. checkContext reports it before a command runs. Without a home
// (as under systemd) there is no saved context: default.
func currentTenant() (tenant, from string, err error) {
	tenant, from = os.Getenv("CYAC_TENANT"), "$CYAC_TENANT"
	if tenant == "" {
		if from, err = contextFile(); err != nil {
			return conf.DefaultTenant, "", nil
		}
		b, err := os.ReadFile(from)
		if errors.Is(err, os.ErrNotExist) {
			return conf.DefaultTenant, "", nil
		}
		if err != nil {
			return "", "", err
		}
		tenant = strings.TrimSpace(string(b))
	}
	if !conf.ValidName(tenant) {
		return "", "", fmt.Errorf("%s: %q can't name a tenant; set one with cyac context <tenant>", from, tenant)
	}
	return tenant, from, nil
}

// checkContext fails a command whose context is broken. The commands
// the host's units run take full names and never look at a context, and
// completion has to work to mend it.
func checkContext(cmd *cobra.Command) error {
	top := cmd
	for top.HasParent() && top.Parent().HasParent() {
		top = top.Parent()
	}
	if top.GroupID == "host" || top.Name() == "edge" || top.Name() == cobra.ShellCompRequestCmd || top.Name() == cobra.ShellCompNoDescRequestCmd || cmd.Name() == "context" {
		return nil // context mends it
	}
	_, _, err := currentTenant()
	return err
}

// boxName is the full name of the box arg names in the context. An arg
// that is no box name goes to the daemon as it is, which refuses it.
func boxName(arg string) string {
	name, tenant, dot := strings.Cut(arg, ".")
	if !conf.ValidName(name) {
		return arg
	}
	switch {
	case !dot:
		if t, _, err := currentTenant(); err == nil {
			return conf.FullName(arg, t)
		}
	case tenant == conf.DefaultTenant:
		return name
	}
	return arg
}

// shortName is how the box with full name full is named in the context:
// boxName backwards.
func shortName(full string) string {
	name, tenant, _ := conf.SplitName(full)
	switch t, _, _ := currentTenant(); {
	case tenant == t:
		return name
	case tenant == conf.DefaultTenant:
		return name + "." + conf.DefaultTenant
	}
	return full
}

// tenants is which tenants' boxes a listing shows: --tenant's, every
// one's with -A, else the context's, as kubectl -n and -A pick namespaces.
type tenants struct {
	tenant string
	all    bool
	cmd    *cobra.Command
}

func (t *tenants) flags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&t.tenant, "tenant", "", "list this tenant's boxes instead of the context's")
	cmd.Flags().BoolVarP(&t.all, "all-tenants", "A", false, "list every tenant's boxes")
	cmd.MarkFlagsMutuallyExclusive("tenant", "all-tenants")
	cmd.RegisterFlagCompletionFunc("tenant", completeTenant)
	t.cmd = cmd
}

// query is the query to /v1/boxes that picks the boxes.
func (t *tenants) query() (string, error) {
	switch {
	case t.all:
		return "", nil
	case t.cmd.Flags().Changed("tenant"): // even if empty
		if !conf.ValidName(t.tenant) {
			return "", fmt.Errorf("%q can't name a tenant", t.tenant)
		}
		return url.Values{"tenant": {t.tenant}}.Encode(), nil
	}
	tenant, _, err := currentTenant()
	return url.Values{"tenant": {tenant}}.Encode(), err
}

// orBox takes one box or none, and with a box no tenant to list.
func (t *tenants) orBox(_ *cobra.Command, args []string) error {
	if len(args) > 1 || len(args) == 1 && (t.cmd.Flags().Changed("tenant") || t.all) {
		return errors.New("give --tenant, -A or a box, not more")
	}
	return nil
}

// contextCmd is `cyac context`.
func contextCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "context [<tenant>]",
		GroupID: "box",
		Short:   "Show or set the tenant a box name without one is in",
		Long: `Shows the tenant a box name without one is in, or saves <tenant> as it
in $XDG_CONFIG_HOME/cyac/tenant (default ~/.config/cyac/tenant).
$CYAC_TENANT goes over the saved one; with neither, it is default.

In tenant acme, box web is web.acme, and the default tenant's web is
web.default. A name with a tenant always means that tenant's box.`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeTenant,
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) == 0 {
				t, from, err := currentTenant()
				if err != nil {
					return err
				}
				if from != "" {
					t += " (from " + from + ")"
				}
				fmt.Println(t)
				return nil
			}
			if !conf.ValidName(args[0]) {
				return fmt.Errorf("%q can't name a tenant", args[0])
			}
			f, err := contextFile()
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
				return err
			}
			// Write and rename, so no other cyac reads it half written.
			tmp, err := os.CreateTemp(filepath.Dir(f), "tenant.*")
			if err != nil {
				return err
			}
			defer os.Remove(tmp.Name())
			_, err = tmp.WriteString(args[0] + "\n")
			if cerr := tmp.Close(); err == nil {
				err = cerr
			}
			if err == nil {
				err = os.Rename(tmp.Name(), f)
			}
			if err != nil {
				return err
			}
			if t := os.Getenv("CYAC_TENANT"); t != "" && t != args[0] {
				return errors.New("saved, but $CYAC_TENANT=" + t + " goes over it in this shell")
			}
			return nil
		},
	}
}
