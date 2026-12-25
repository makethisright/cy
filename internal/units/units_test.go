package units

import (
	"flag"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cy/internal/conf"
)

var update = flag.Bool("update", false, "rewrite testdata/units.golden")

// TestGenerate renders testdata/conf and compares every file and symlink
// with testdata/units.golden, which is meant to be read in review.
func TestGenerate(t *testing.T) {
	_, objs, err := conf.ReadDir("testdata/conf")
	if err != nil {
		t.Fatal(err)
	}
	c, probs := conf.Build(objs)
	o := Generate(c, probs, "/bin/cyac")
	for _, names := range []map[string]string{o.Files, o.Symlinks} {
		for name := range names {
			if !ours.MatchString(name) {
				t.Errorf("%s isn't recognized as cyac's", name)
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
	others := []string{"cyac.service", "cyedge-home.service", "vpn.service", "web.service.d/override.conf"}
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
			"cyac.target": "x", "cybox@a.service": "y", "cyns@vpn.service": "z",
			"vpn.service.d/50-cyac.conf": "z", "web.service.d/50-cyac.conf": "z",
		},
		Symlinks: map[string]string{"cyac.target.wants/cybox@a.service": "../cybox@a.service"},
	}
	sync(o, nil, true)
	sync(o, nil, false)
	if got, err := os.ReadFile(filepath.Join(dir, "cyac.target.wants", "cybox@a.service")); err != nil || string(got) != "y" {
		t.Errorf("symlink resolves to %q, %v", got, err)
	}

	o = Output{Files: map[string]string{"cyac.target": "x", "cybox@a.service": "new"}}
	sync(o, []string{"cyns@vpn.service", "vpn.service", "web.service"}, true)
	if got, _ := os.ReadFile(filepath.Join(dir, "cybox@a.service")); string(got) != "new" {
		t.Errorf("cybox@a.service contains %q", got)
	}
	var left []string
	filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
		if rel, _ := filepath.Rel(dir, path); rel != "." {
			left = append(left, rel)
		}
		return err
	})
	want := append(others, "cyac.target", "cybox@a.service", "web.service.d")
	slices.Sort(want)
	slices.Sort(left)
	if !slices.Equal(left, want) {
		t.Errorf("dir contains %v, want %v", left, want)
	}
}
