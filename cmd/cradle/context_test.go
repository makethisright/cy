package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
)

func TestBoxName(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, tc := range []struct{ tenant, arg, full, short string }{
		{"", "web", "web", "web"},
		{"", "web.acme", "web.acme", "web.acme"},
		{"", "web.default", "web", "web"},
		{"acme", "web", "web.acme", "web"},
		{"acme", "web.acme", "web.acme", "web"},
		{"acme", "web.default", "web", "web.default"},
		{"acme", "web.other", "web.other", "web.other"},
		{"acme", ".default", ".default", ".default"},
	} {
		t.Setenv("CRADLE_TENANT", tc.tenant)
		if got := boxName(tc.arg); got != tc.full {
			t.Errorf("in %q: boxName(%q) = %q, want %q", tc.tenant, tc.arg, got, tc.full)
		}
		if tc.full == tc.arg && tc.arg[0] == '.' {
			continue // no box name, passed on for the daemon to refuse
		}
		if got := shortName(tc.full); got != tc.short {
			t.Errorf("in %q: shortName(%q) = %q, want %q", tc.tenant, tc.full, got, tc.short)
		}
	}
}

func TestContext(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("CRADLE_TENANT", "")
	if got, from, err := currentTenant(); err != nil || got != "default" || from != "" {
		t.Fatalf("unset: got %q from %q, %v", got, from, err)
	}
	cmd := contextCmd()
	cmd.SetArgs([]string{"acme"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "cradle", "tenant")
	if got, from, err := currentTenant(); err != nil || got != "acme" || from != f {
		t.Fatalf("saved: got %q from %q, %v", got, from, err)
	}
	t.Setenv("CRADLE_TENANT", "other")
	if got, _, err := currentTenant(); err != nil || got != "other" {
		t.Fatalf("$CRADLE_TENANT: got %q, %v", got, err)
	}
	t.Setenv("CRADLE_TENANT", "web/route?x")
	if _, _, err := currentTenant(); err == nil {
		t.Fatal("took a bad $CRADLE_TENANT")
	}
	if got := boxName("web"); got != "web" {
		t.Fatalf("bad context: boxName(web) = %q, want it as given", got)
	}
	t.Setenv("CRADLE_TENANT", "")
	if err := os.WriteFile(f, []byte("Bad Tenant\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := currentTenant(); err == nil {
		t.Fatal("took a bad saved tenant")
	}
	cmd.SetArgs([]string{"acme"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	cmd.SetArgs([]string{"Not.A.Tenant"})
	if cmd.Execute() == nil {
		t.Fatal("saved a bad tenant")
	}
	if b, _ := os.ReadFile(f); string(b) != "acme\n" {
		t.Fatalf("file holds %q", b)
	}
}

// The host's units run without $HOME, and some with a broken context in
// the environment; neither may stop them.
func TestContextHostCommands(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("CRADLE_TENANT", "")
	if got, _, err := currentTenant(); err != nil || got != "default" {
		t.Fatalf("no home: got %q, %v", got, err)
	}
	root := rootCmd()
	t.Setenv("CRADLE_TENANT", "Bad Tenant")
	for _, args := range [][]string{{"daemon"}, {"proxy"}, {"run", "start", "box", "web"}, {"dns", "gw"}, {"agent-exec", "s", "c"}} {
		cmd, _, err := root.Find(args)
		if err != nil {
			t.Fatal(err)
		}
		if err := checkContext(cmd); err != nil {
			t.Errorf("cradle %v: %v", args, err)
		}
	}
	for _, args := range [][]string{{"ls"}, {"token", "ls"}, {"shell", "web"}} {
		cmd, _, _ := root.Find(args)
		if checkContext(cmd) == nil {
			t.Errorf("cradle %v ran with a bad context", args)
		}
	}
}

// A listing picks the context's boxes, --tenant's, or with -A every one's;
// a --tenant that names no tenant, even an empty one, is an error.
func TestTenantsQuery(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CRADLE_TENANT", "acme")
	for _, tc := range []struct {
		args []string
		want string // "!": an error
	}{
		{nil, "tenant=acme"},
		{[]string{"--tenant", "default"}, "tenant=default"},
		{[]string{"-A"}, ""},
		{[]string{"--tenant="}, "!"},
		{[]string{"--tenant", "a.b"}, "!"},
	} {
		var in tenants
		cmd := &cobra.Command{}
		in.flags(cmd)
		if err := cmd.ParseFlags(tc.args); err != nil {
			t.Fatal(err)
		}
		got, err := in.query()
		if err != nil {
			got = "!"
		}
		if got != tc.want {
			t.Errorf("%q: %q, %v; want %q", tc.args, got, err, tc.want)
		}
	}
}
