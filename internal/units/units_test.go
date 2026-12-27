package units

import (
	"flag"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/conf/conftest"
)

var update = flag.Bool("update", false, "rewrite testdata/units.golden")

// TestGenerate renders testdata/conf and compares every file and symlink
// with testdata/units.golden, which is meant to be read in review.
func TestGenerate(t *testing.T) {
	objs := conftest.Objects(t, "testdata/conf")
	c, probs := conf.Build(objs, conf.ServiceType{
		Name:     "test",
		Settings: []conf.TypeSetting{{Key: "Text"}, {Key: "File", File: true}},
		Process: func(s map[string]string) (conf.Process, error) {
			return conf.Process{Program: "program", Args: []string{"-text", s["Text"]}, Files: map[string]string{"-file": s["File"]}}, nil
		},
	})
	o := Generate(c, probs, "/bin/cradle")
	for _, names := range []map[string]string{o.Files, o.Symlinks} {
		for name := range names {
			if !ours.MatchString(name) {
				t.Errorf("%s isn't recognized as cradle's", name)
			}
		}
	}

	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(o.Files)) {
		b.WriteString("==> " + name + " <==\n" + o.Files[name] + "\n")
	}
	for _, name := range slices.Sorted(maps.Keys(o.Symlinks)) {
		b.WriteString("==> " + name + " -> " + o.Symlinks[name] + "\n")
	}
	golden := filepath.Join("testdata", "units.golden")
	if *update {
		if err := os.WriteFile(golden, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if b.String() != string(want) {
		t.Errorf("output differs from %s; run go test ./internal/units -update and review the diff", golden)
	}
}

// Sync replaces what differs, removes what is gone, and leaves other
// software's units alone.
func TestSync(t *testing.T) {
	dir := t.TempDir()
	others := []string{"cradle.service", "cradle-relay-home.service", "vpn.service", "web.service.d/override.conf"}
	for _, name := range others {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sync := func(o Output, wantStale []string, wantChanged bool) {
		t.Helper()
		if stale, err := o.Stale(dir); err != nil || !slices.Equal(stale, wantStale) {
			t.Errorf("Stale = %v, %v; want %v", stale, err, wantStale)
		}
		if changed, err := o.Sync(dir); err != nil || changed != wantChanged {
			t.Errorf("Sync = %v, %v; want %v", changed, err, wantChanged)
		}
	}
	o := Output{
		Files: map[string]string{
			"cradle.target": "x", "cradle-box@a.service": "y", "cradle-netns@vpn.service": "z",
			"vpn.service.d/50-cradle.conf": "z", "web.service.d/50-cradle.conf": "z",
		},
		Symlinks: map[string]string{"cradle.target.wants/cradle-box@a.service": "../cradle-box@a.service"},
	}
	sync(o, nil, true)
	sync(o, nil, false)
	if got, err := os.ReadFile(filepath.Join(dir, "cradle.target.wants", "cradle-box@a.service")); err != nil || string(got) != "y" {
		t.Errorf("symlink resolves to %q, %v", got, err)
	}

	o = Output{Files: map[string]string{"cradle.target": "x", "cradle-box@a.service": "new"}}
	sync(o, []string{"cradle-netns@vpn.service", "vpn.service", "web.service"}, true)
	if got, _ := os.ReadFile(filepath.Join(dir, "cradle-box@a.service")); string(got) != "new" {
		t.Errorf("cradle-box@a.service contains %q", got)
	}
	var left []string
	filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
		if rel, _ := filepath.Rel(dir, path); rel != "." {
			left = append(left, rel)
		}
		return err
	})
	want := append(others, "cradle.target", "cradle-box@a.service", "web.service.d")
	slices.Sort(want)
	slices.Sort(left)
	if !slices.Equal(left, want) {
		t.Errorf("dir contains %v, want %v", left, want)
	}
}

func TestGenerateInternalProxyUnit(t *testing.T) {
	c := &conf.Config{
		Networks: map[string]*conf.Network{
			"dev": {Name: "dev", Index: 1, Routes: []conf.Route{{Service: "direct"}}},
		},
		Services: map[string]*conf.Service{
			"direct": {Name: "direct", Index: 0, Direct: true},
		},
		ExposePorts:   []int{80, 443, 8443},
		InternalCADir: "/var/lib/cradle/internal-ca",
	}
	out := Generate(c, nil, "/usr/bin/cradle")
	unit, ok := out.Files["cradle-internal@default.service"]
	if !ok {
		t.Fatal("missing cradle-internal@default.service")
	}
	for _, want := range []string{
		"ExecStart=/usr/bin/cradle internal-proxy default --ca-cert %d/ca.crt --ca-key %d/ca.key --port 443 --port 8443",
		"NetworkNamespacePath=/run/netns/cradle-rt-default",
		"LoadCredential=ca.crt:/var/lib/cradle/internal-ca/ca.crt",
		"LoadCredential=ca.key:/var/lib/cradle/internal-ca/ca.key",
		"PartOf=cradle-router@default.service",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("cradle-internal unit missing %q:\n%s", want, unit)
		}
	}
	if router := out.Files["cradle-router@default.service"]; !strings.Contains(router, "cradle-internal@default.service") {
		t.Errorf("router unit does not want cradle-internal@default.service:\n%s", router)
	}
}
