package state

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
)

func none(string, string) bool { return false }

func load(t *testing.T, s *Store) *core.State {
	t.Helper()
	st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func change(t *testing.T, s *Store, c core.Change) *core.Event {
	t.Helper()
	ev, err := s.Change(none, c)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// with changes object kind/name to have values for key.
func with(t *testing.T, s *Store, kind, name, key string, values ...string) core.Change {
	t.Helper()
	o, err := load(t, s).Object(kind, name)
	if err != nil {
		t.Fatal(err)
	}
	o.Set(key, values...)
	return core.Change{Put: []conf.Object{o}}
}

func remove(kind, name string) core.Change {
	return core.Change{Remove: []conf.Key{{Kind: kind, Name: name}}}
}

var objs = []conf.Object{
	{Kind: conf.KindNetwork, Name: "dev", Settings: []conf.Setting{{Key: "Route", Value: "default service:direct"}}},
	{Kind: conf.KindBox, Name: "web", Settings: []conf.Setting{
		{Key: "Image", Value: "i"}, {Key: "Env", Value: "A=1"}, {Key: "Env", Value: "B=2"}, {Key: "Network", Value: "dev"},
	}},
	{Kind: conf.KindBox, Name: "bad", Settings: []conf.Setting{{Key: "Network", Value: "gone"}}},
	{Kind: conf.KindNetwork, Name: "dev.acme"},
}

// open makes a database with the tenant acme and objs in it, also the ones
// that can't be used, which Change would refuse.
func open(t *testing.T, objs []conf.Object) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.tx(func(tx *sql.Tx) error {
		if err := addTenant(tx, "acme"); err != nil {
			return err
		}
		for _, o := range objs {
			if err := saveObject(tx, o); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Assign(none); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("database: %v, %v", fi.Mode(), err)
	}
	change(t, s, core.Change{AddTenants: []string{"lab"}})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	if got := load(t, s).Tenants; !slices.Equal(got, []string{"default", "lab"}) {
		t.Errorf("tenants %v", got)
	}
	s.Close()
	for version, want := range map[int]string{schemaVersion - 1: "older cradle", schemaVersion + 1: "newer cradle"} {
		db, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, version)); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if _, err := Open(path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("opened version %d: %v", version, err)
		}
	}
}

func TestChange(t *testing.T) {
	s := open(t, objs)
	add := func(kind, name string, settings ...conf.Setting) core.Change {
		return core.Change{Put: []conf.Object{{Kind: kind, Name: name, Settings: settings}}}
	}
	dev := conf.Setting{Key: "Network", Value: "dev"}

	ev := change(t, s, add(conf.KindBox, "new", dev))
	if ev.Before.Config.Boxes["new"] != nil || ev.After.Config.Boxes["new"].Address.String() != "10.44.0.4" {
		t.Errorf("new box: %+v", ev.After.Config.Boxes["new"])
	}
	before := load(t, s)
	if !reflect.DeepEqual(before, ev.After) {
		t.Errorf("Change returned %+v, but saved %+v", ev.After, before)
	}
	stale := add(conf.KindBox, "late", dev)
	stale.Version = ev.Before.Version
	for name, tc := range map[string]struct {
		c    core.Change
		want string
	}{
		"no tenant":  {add(conf.KindNetwork, "dev.nope"), `no tenant "nope"`},
		"invalid":    {add(conf.KindBox, "x"), "box x: needs Network="},
		"unknown":    {add("router", "x"), "unknown kind"},
		"bad name":   {add(conf.KindBox, "../x", dev), "invalid name"},
		"no object":  {remove(conf.KindBox, "nope"), "no box nope"},
		"dependency": {remove(conf.KindNetwork, "dev"), "this would break box new: network dev: not usable"},
		"stale":      {stale, core.ErrChanged.Error()},
	} {
		if _, err := s.Change(none, tc.c); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	if ev, err := s.Check(none, add(conf.KindBox, "late", dev)); err != nil || ev.After.Config.Boxes["late"] == nil {
		t.Errorf("check: %+v, %v", ev, err)
	}
	if after := load(t, s); !reflect.DeepEqual(before, after) {
		t.Errorf("a refused or checked change was saved: %v", after)
	}

	// An object that was invalid before can be repaired and removed.
	change(t, s, with(t, s, conf.KindBox, "bad", "Network", "dev"))
	running := func(kind, name string) bool { return name == "web" }
	if _, err := s.Change(running, remove(conf.KindBox, "web")); err != nil {
		t.Fatal(err)
	}
	owns := func() bool {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM leases WHERE owner = 'box/web'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}
	if !owns() {
		t.Error("web lost its address while it still runs")
	}
	if _, err := s.Assign(none); err != nil || owns() {
		t.Errorf("web kept its address: %v", err)
	}
}

func TestTenants(t *testing.T) {
	s := open(t, objs)
	change(t, s, core.Change{AddTenants: []string{"lab"}})
	for _, name := range []string{"lab", "Not valid"} {
		if _, err := s.Change(none, core.Change{AddTenants: []string{name}}); err == nil {
			t.Errorf("added %q", name)
		}
	}
	change(t, s, core.Change{RemoveTenants: []string{"lab"}})
	for name, want := range map[string]string{"lab": "no tenant", "default": "always exists", "acme": "has network dev.acme"} {
		if _, err := s.Change(none, core.Change{RemoveTenants: []string{name}}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("remove %s: %v, want %q", name, err, want)
		}
	}
}

func TestRules(t *testing.T) {
	s := open(t, append(slices.Clone(objs), conf.Object{Kind: conf.KindService, Name: "vpn", Settings: []conf.Setting{{Key: "Driver", Value: "wireguard"}}}))
	route := func(name, service string) core.Rule {
		return core.Rule{From: core.Ref{Kind: conf.KindNetwork, Name: "dev"}, Name: name, To: core.Ref{Kind: conf.KindService, Name: service}}
	}
	web := func(port int) core.Rule { return core.Expose("local", "web", "web", port, false) }
	direct := route(conf.DefaultRoute, "direct")

	for _, tc := range []struct {
		name        string
		add, remove []core.Rule
		err         string
		want        []core.Rule
	}{
		{"add", []core.Rule{web(80), route("a.com", "direct")}, nil, "", []core.Rule{direct, route("a.com", "direct"), web(80)}},
		{"add again", []core.Rule{web(80), direct}, nil, "", []core.Rule{direct, route("a.com", "direct"), web(80)}},
		{"another port", []core.Rule{web(81)}, nil, "already has a rule for web", nil},
		{"another service", []core.Rule{route("a.com", "vpn")}, nil, "already has a rule for a.com, to service:direct", nil},
		{"another spelling", []core.Rule{route("A.com", "vpn")}, nil, "can't have a rule", nil},
		{"no box", []core.Rule{core.Expose("local", "nope", "web", 80, false)}, nil, `no box "nope"`, nil},
		{"no port", []core.Rule{web(0)}, []core.Rule{web(80)}, "need a port", nil},
		{"no service", []core.Rule{route("b.com", "nope")}, nil, "nope", nil},
		{"replace", []core.Rule{web(81)}, []core.Rule{web(80), route("a.com", "direct")}, "", []core.Rule{direct, web(81)}},
		{"remove what isn't there", nil, []core.Rule{web(80), route("a.com", "vpn")}, "", []core.Rule{direct, web(81)}},
	} {
		_, err := s.Change(none, core.Change{AddRules: tc.add, RemoveRules: tc.remove})
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: %v, want %q", tc.name, err, tc.err)
			}
			continue
		}
		if got := load(t, s).Rules; err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %+v, %v, want %+v", tc.name, got, err, tc.want)
		}
	}

	if ev := change(t, s, remove(conf.KindBox, "web")); !slices.Equal(ev.After.Rules, []core.Rule{direct}) || !reflect.DeepEqual(ev.After, load(t, s)) {
		t.Errorf("after removing the box: %+v", ev.After.Rules)
	}
}
