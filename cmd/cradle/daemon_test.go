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
// The same is true for service types, and cradle-proxy imports nothing of core.
func TestImports(t *testing.T) {
	const mod = "github.com/makethisright/cradle/"
	const internal = mod + "internal/"
	plugins := []string{"credential", "export", "mcp", "metrics", "panel", "proxy/plugin", "secret", "servicetype/inject"}
	depsOf := func(pkg string) []string {
		t.Helper()
		out, err := exec.Command("go", "list", "-deps", pkg).Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.Fields(string(out))
	}
	for _, pkg := range append([]string{"core/...", "server"}, plugins...) {
		deps := depsOf(internal + pkg)
		for _, p := range plugins {
			if p != pkg && slices.Contains(deps, internal+p) {
				t.Errorf("%s imports %s", pkg, p)
			}
		}
	}
	for _, dep := range depsOf(mod + "cmd/cradle-proxy") {
		if strings.HasPrefix(dep, internal+"core") || dep == internal+"server" || dep == internal+"state" || dep == internal+"mcp" || dep == internal+"panel" {
			t.Errorf("cmd/cradle-proxy imports %s", dep)
		}
	}
	for _, dep := range depsOf(internal + "servicetype/inject") {
		if strings.HasPrefix(dep, internal) && dep != internal+"servicetype/inject" && dep != internal+"conf" && dep != internal+"agent" && dep != internal+"api" {
			t.Errorf("servicetype/inject imports %s", dep)
		}
	}
}
