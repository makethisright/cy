package state

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/proxy"
)

func none(string, string) bool { return false }

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// open imports files from a directory with conf, leases and routes in it.
func open(t *testing.T, files map[string]string) *Store {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, files)
	s, err := Open(filepath.Join(dir, "state.db"), oldIn(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func oldIn(dir string) Old {
	return Old{Conf: filepath.Join(dir, "conf"), Leases: filepath.Join(dir, "leases"), Routes: filepath.Join(dir, "routes")}
}

var files = map[string]string{
	"conf/default/dev.cynetwork": "[Network]\nRoute=default service:direct\n",
	"conf/default/web.cybox":     "[Box]\n# a comment\nImage=i\nEnv=A=1\nEnv=B=2\nNetwork=dev\n",
	"conf/default/bad.cybox":     "[Box]\nNetwork=gone\n",
	"conf/acme/dev.cynetwork":    "[Network]\n",
	"conf/empty/README":          "a tenant without objects",
	"leases/network/4":           "cynetwork/dev",
	"leases/on-dev/9":            "cybox/web",
	"leases/on-dev/3":            "",
	"routes/web.json":            `{"ports":{"api":3000,"ui":80},"public_ports":{"ui":true},"edges":{"api":["edge","local"]}}`,
}

// The import keeps every address and exposed port, also of objects that
// can't be used, and happens once.
func TestImport(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, files)
	path := filepath.Join(dir, "state.db")
	s, err := Open(path, oldIn(dir))
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("database: %v, %v", fi.Mode(), err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "conf")); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path, oldIn(dir)); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	c, probs, err := s.Assign(none)
	if err != nil {
		t.Fatal(err)
	}
	if len(probs) != 1 || probs[0].Name != "bad" {
		t.Errorf("problems %v", probs)
	}
	if got := c.Boxes["web"].Address.String(); got != "10.42.4.9" {
		t.Errorf("web is at %s", got)
	}
	if got := c.Networks["dev.acme"].Index; got != 0 {
		t.Errorf("dev.acme has index %d", got)
	}
	if got, err := s.Tenants(); err != nil || !slices.Equal(got, []string{"acme", "default", "empty"}) {
		t.Errorf("tenants %v, %v", got, err)
	}
	want := map[string]proxy.Route{"web": {
		Ports:  map[string]int{"api": 3000, "ui": 80},
		Public: map[string]bool{"ui": true},
		Edges:  map[string][]string{"api": {"edge", "local"}},
	}}
	if got, err := s.Exposed(); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("exposed %v, %v; want %v", got, err, want)
	}
}

// A file that can't be read fails the import, and the next start tries
// again.
func TestImportFails(t *testing.T) {
	for _, bad := range []map[string]string{
		{"conf/default/direct.cyservice": "Uplink=eth0\n"},
		{"conf/default/out.cygateway": "[Gateway]\nKind=direct\n"},
		{"leases/network/1": "cynetwork/dev", "leases/network/2": "cynetwork/dev"},
		{"routes/web.json": "{"},
		{"routes/we b.json": "{}"},
	} {
		dir := t.TempDir()
		writeFiles(t, dir, bad)
		path := filepath.Join(dir, "state.db")
		if _, err := Open(path, oldIn(dir)); err == nil {
			t.Errorf("%v: imported", bad)
		}
		s, err := Open(path, Old{})
		if err != nil {
			t.Errorf("%v: next start: %v", bad, err)
			continue
		}
		if objs, _ := s.Objects(); len(objs) != 0 {
			t.Errorf("%v: kept %v", bad, objs)
		}
		s.Close()
	}
}

func TestChange(t *testing.T) {
	s := open(t, files)
	add := func(kind, name string, settings ...conf.Setting) func(Objects) error {
		return func(objs Objects) error { return objs.Add(conf.Object{Kind: kind, Name: name, Settings: settings}) }
	}
	dev := conf.Setting{Key: "Network", Value: "dev"}

	ch, err := s.Change(none, add(conf.KindBox, "new", dev))
	if err != nil {
		t.Fatal(err)
	}
	if ch.Before.Boxes["new"] != nil || ch.After.Boxes["new"].Address.String() != "10.42.4.4" {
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
		"unknown":    {add("cyrouter", "x"), "unknown kind"},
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
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM leases WHERE owner = 'cybox/web'`).Scan(&n); err != nil {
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
	s := open(t, files)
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
