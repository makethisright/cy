package state

import (
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/proxy"
)

func none(string, string) bool { return false }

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
	if _, _, err := s.Assign(none); err != nil {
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
	if err := s.AddTenant("lab"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Tenants(); err != nil || !slices.Equal(got, []string{"default", "lab"}) {
		t.Errorf("tenants %v, %v", got, err)
	}
	if _, err := s.db.Exec(`PRAGMA user_version = 2`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "newer cradle") {
		t.Errorf("opened a newer version: %v", err)
	}
}

func TestChange(t *testing.T) {
	s := open(t, objs)
	add := func(kind, name string, settings ...conf.Setting) func(Objects) error {
		return func(objs Objects) error { return objs.Add(conf.Object{Kind: kind, Name: name, Settings: settings}) }
	}
	dev := conf.Setting{Key: "Network", Value: "dev"}

	ch, err := s.Change(none, add(conf.KindBox, "new", dev))
	if err != nil {
		t.Fatal(err)
	}
	if ch.Before.Boxes["new"] != nil || ch.After.Boxes["new"].Address.String() != "10.44.0.4" {
		t.Errorf("new box: %+v", ch.After.Boxes["new"])
	}
	before, _ := s.Objects()
	for name, tc := range map[string]struct {
		fn   func(Objects) error
		want string
	}{
		"exists":     {add(conf.KindBox, "web", dev), "box web already exists"},
		"no tenant":  {add(conf.KindNetwork, "dev.nope"), `no tenant "nope"`},
		"invalid":    {add(conf.KindBox, "x"), "box x: needs Network="},
		"unknown":    {add("router", "x"), "unknown kind"},
		"bad name":   {add(conf.KindBox, "../x", dev), "invalid name"},
		"no object":  {func(objs Objects) error { return objs.Remove(conf.KindBox, "nope") }, "no box nope"},
		"dependency": {func(objs Objects) error { return objs.Remove(conf.KindNetwork, "dev") }, "this would break box new: network dev: not usable"},
	} {
		if _, err := s.Change(none, tc.fn); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	if after, _ := s.Objects(); !reflect.DeepEqual(before, after) {
		t.Errorf("a refused change was saved: %v", after)
	}

	// An object that was invalid before can be repaired and removed.
	if _, err := s.Change(none, func(objs Objects) error {
		o, err := objs.Get(conf.KindBox, "bad")
		o.Set("Network", "dev")
		objs.Put(o)
		return err
	}); err != nil {
		t.Error(err)
	}
	running := func(kind, name string) bool { return name == "web" }
	if _, err := s.Change(running, func(objs Objects) error { return objs.Remove(conf.KindBox, "web") }); err != nil {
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
	if _, _, err := s.Assign(none); err != nil || owns() {
		t.Errorf("web kept its address: %v", err)
	}
}

func TestTenants(t *testing.T) {
	s := open(t, objs)
	if err := s.AddTenant("lab"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"lab", "Not valid"} {
		if s.AddTenant(name) == nil {
			t.Errorf("added %q", name)
		}
	}
	if err := s.RemoveTenant("lab"); err != nil {
		t.Error(err)
	}
	for name, want := range map[string]string{"lab": "no tenant", "default": "always exists", "acme": "has network dev.acme"} {
		if err := s.RemoveTenant(name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("remove %s: %v, want %q", name, err, want)
		}
	}
}

func TestSaveExposed(t *testing.T) {
	s := open(t, nil)
	r := proxy.Route{Ports: map[string]int{"web": 80}}
	if err := s.SaveExposed("a", &r); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Exposed(); !reflect.DeepEqual(got, map[string]proxy.Route{"a": r}) {
		t.Errorf("got %v", got)
	}
	if err := s.SaveExposed("a", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Exposed(); len(got) != 0 {
		t.Errorf("left %v", got)
	}
}
