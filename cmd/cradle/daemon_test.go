package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"go.uber.org/fx"
)

// The daemon has what each of its parts needs, also without its plugins.
func TestDaemonParts(t *testing.T) {
	validate := func(plugins ...fx.Option) {
		t.Helper()
		if err := fx.ValidateApp(fx.NopLogger, fx.Supply(daemonOptions{}), daemonCore(), fx.Options(plugins...)); err != nil {
			t.Error(err)
		}
	}
	validate()
	validate(daemonPlugins()...)
	for i := range daemonPlugins() {
		validate(slices.Delete(daemonPlugins(), i, i+1)...)
	}
}

// Plugins import the core, but the core no plugin, and no plugin another one.
// The same is true for service types.
func TestImports(t *testing.T) {
	const internal = "github.com/makethisright/cradle/internal/"
	plugins := []string{"credential", "export", "mcp", "metrics", "panel", "proxy/plugin", "secret", "servicetype/inject"}
	for _, pkg := range append([]string{"core/...", "server"}, plugins...) {
		out, err := exec.Command("go", "list", "-deps", internal+pkg).Output()
		if err != nil {
			t.Fatal(err)
		}
		deps := strings.Fields(string(out))
		for _, p := range plugins {
			if p != pkg && slices.Contains(deps, internal+p) {
				t.Errorf("%s imports %s", pkg, p)
			}
		}
	}
}
