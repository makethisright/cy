package main

import (
	"os"
	"path/filepath"
	"testing"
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
	} {
		t.Setenv("CYAC_TENANT", tc.tenant)
		if got := boxName(tc.arg); got != tc.full {
			t.Errorf("in %q: boxName(%q) = %q, want %q", tc.tenant, tc.arg, got, tc.full)
		}
		if got := shortName(tc.full); got != tc.short {
			t.Errorf("in %q: shortName(%q) = %q, want %q", tc.tenant, tc.full, got, tc.short)
		}
	}
}

func TestContext(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("CYAC_TENANT", "")
	if got, from := currentTenant(); got != "default" || from != "" {
		t.Fatalf("unset: got %q from %q", got, from)
	}
	cmd := contextCmd()
	cmd.SetArgs([]string{"acme"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "cyac", "tenant")
	if got, from := currentTenant(); got != "acme" || from != f {
		t.Fatalf("saved: got %q from %q", got, from)
	}
	t.Setenv("CYAC_TENANT", "other")
	if got, _ := currentTenant(); got != "other" {
		t.Fatalf("$CYAC_TENANT: got %q", got)
	}
	cmd.SetArgs([]string{"Not.A.Tenant"})
	if cmd.Execute() == nil {
		t.Fatal("saved a bad tenant")
	}
	if b, _ := os.ReadFile(f); string(b) != "acme\n" {
		t.Fatalf("file holds %q", b)
	}
}
