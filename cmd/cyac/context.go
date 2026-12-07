package main

import (
	"errors"
	"fmt"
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

// currentTenant is the context's tenant and where it comes from.
func currentTenant() (tenant, from string) {
	if t := os.Getenv("CYAC_TENANT"); t != "" {
		return t, "$CYAC_TENANT"
	}
	if f, err := contextFile(); err == nil {
		if b, err := os.ReadFile(f); err == nil {
			if t := strings.TrimSpace(string(b)); t != "" {
				return t, f
			}
		}
	}
	return conf.DefaultTenant, ""
}

// boxName is the full name of the box arg names in the context.
func boxName(arg string) string {
	name, tenant, dot := strings.Cut(arg, ".")
	switch {
	case !dot:
		t, _ := currentTenant()
		return conf.FullName(arg, t)
	case tenant == conf.DefaultTenant:
		return name
	}
	return arg
}

// shortName is how the box with full name full is named in the context:
// boxName backwards.
func shortName(full string) string {
	name, tenant, _ := conf.SplitName(full)
	switch t, _ := currentTenant(); {
	case tenant == t:
		return name
	case tenant == conf.DefaultTenant:
		return name + "." + conf.DefaultTenant
	}
	return full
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
				t, from := currentTenant()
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
			if err := os.WriteFile(f, []byte(args[0]+"\n"), 0o644); err != nil {
				return err
			}
			if t := os.Getenv("CYAC_TENANT"); t != "" && t != args[0] {
				return errors.New("saved, but $CYAC_TENANT=" + t + " goes over it in this shell")
			}
			return nil
		},
	}
}
