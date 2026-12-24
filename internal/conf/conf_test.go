package conf

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// write puts files (name to content) into a fresh conf dir. A name
// without a directory goes in default/.
func write(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if !strings.Contains(name, "/") {
			name = filepath.Join(DefaultTenant, name)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func load(t *testing.T, files map[string]string) (*Config, map[string]string) {
	t.Helper()
	c, probs, err := Load(write(t, files))
	if err != nil {
		t.Fatal(err)
	}
	errs := map[string]string{}
	for _, p := range probs {
		errs[p.Name+"."+p.Kind] = p.Err.Error()
	}
	return c, errs
}

const (
	dev = "[Network]\nRoute=NanoGPT.cyac.internal. service:nanogpt\nRoute=github.com service:mullvad\nRoute=default service:direct\n"
	bx  = "[Box]\nImage=example/box\nExec=/bin/app --listen ':8080' \"a b\"\nEnv=A=1\nEnv=B=2\nRuntime=runc\n" +
		"CPU=2\nMemory=4G\nMemoryMin=1G\nNetwork=dev\nDiskSize=10G\nAutostart=yes\n"
	injector = "[Service]\nUnit=nanogpt.service\nRoute=default service:mullvad\n"
	tunnel   = "[Service]\nUnit=mullvad@a.service\nExit=wg0\nDNS=10.64.0.1\nRoute=default service:direct\n"
)

func TestLoad(t *testing.T) {
	c, errs := load(t, map[string]string{
		"dev.cynetwork":     dev,
		"nanogpt.cyservice": injector,
		"mullvad.cyservice": tunnel,
		"a.cybox":           bx,
		"README":            "not an object",
		"notes.txt":         "neither",
	})
	if len(errs) != 0 {
		t.Fatalf("problems: %v", errs)
	}
	want := &Config{
		Networks: map[string]*Network{"dev": {Name: "dev", Routes: []Route{
			{"nanogpt.cyac.internal", "nanogpt"}, {"github.com", "mullvad"}, {"", "direct"},
		}, Egress: Audit}},
		Services: map[string]*Service{
			"direct":  {Name: "direct", Direct: true},
			"nanogpt": {Name: "nanogpt", Units: []string{"nanogpt.service"}, Routes: []Route{{"", "mullvad"}}},
			"mullvad": {Name: "mullvad", Units: []string{"mullvad@a.service"}, Exit: "wg0", DNS: "10.64.0.1", Routes: []Route{{"", "direct"}}},
		},
		Boxes: map[string]*Box{"a": {
			Name: "a",
			Workload: Workload{
				Image: "example/box",
				Exec:  []string{"/bin/app", "--listen", ":8080", "a b"},
				Env:   []string{"A=1", "B=2"},
				CPUs:  2, MemoryMB: 4096, DiskMB: 10240, Runtime: "runc",
			},
			MemoryMinMB: 1024,
			Network:     "dev",
			Autostart:   true,
		}},
	}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("got  %+v\nwant %+v", c, want)
	}
	if got, want := c.NameRoutes(), []Route{{"github.com", "mullvad"}, {"nanogpt.cyac.internal", "nanogpt"}}; !slices.Equal(got, want) {
		t.Errorf("NameRoutes = %v, want %v", got, want)
	}
}

func TestTenants(t *testing.T) {
	c, errs := load(t, map[string]string{
		"dev.cynetwork":         "[Network]\n",
		"a.cybox":               bx,
		"acme/dev.cynetwork":    "[Network]\n",
		"acme/a.cybox":          bx,
		"acme/b.cybox":          "[Box]\nNetwork=other\n",
		"other/b.cybox":         "[Box]\nNetwork=dev\n", // other has no dev
		"other/other.cynetwork": "[Network]\n",
		"default/x.cybox":       "[Box]\nNetwork=dev\n",
		"Bad/x.cybox":           "[Box]\nNetwork=dev\n", // skipped
	})
	want := map[string]string{
		"b.acme.cybox":  "network other.acme: not usable",
		"b.other.cybox": "network dev.other: not usable",
	}
	if !reflect.DeepEqual(errs, want) {
		t.Errorf("problems = %v, want %v", errs, want)
	}
	if got := slices.Sorted(maps.Keys(c.Boxes)); !slices.Equal(got, []string{"a", "a.acme", "x"}) {
		t.Errorf("boxes = %v", got)
	}
	if b := c.Boxes["a.acme"]; TenantOf(b.Name) != "acme" || b.Network != "dev.acme" {
		t.Errorf("a.acme = %+v", b)
	}
}

// Files at the top of the conf dir belong to no tenant.
func TestTopLevelIgnored(t *testing.T) {
	dir := write(t, map[string]string{"dev.cynetwork": "[Network]\n"})
	if err := os.WriteFile(filepath.Join(dir, "a.cybox"), []byte(bx), 0o644); err != nil {
		t.Fatal(err)
	}
	c, probs, err := Load(dir)
	if err != nil || len(probs) != 0 || len(c.Boxes) != 0 || c.Networks["dev"] == nil {
		t.Fatalf("got %+v, %v, %v", c, probs, err)
	}
}

func TestFullName(t *testing.T) {
	for _, c := range []struct {
		full, name, tenant, file string
		ok                       bool
	}{
		{"web", "web", "default", "default/web.cybox", true},
		{"web.acme", "web", "acme", "acme/web.cybox", true},
		{"web.default", "web", "default", "", false}, // the default tenant has no suffix
		{"web.acme.x", "web", "acme.x", "", false},
		{"Web", "Web", "default", "", false},
		{".acme", "", "acme", "", false},
	} {
		name, tenant, ok := SplitName(c.full)
		if name != c.name || tenant != c.tenant || ok != c.ok {
			t.Errorf("SplitName(%q) = %q, %q, %v", c.full, name, tenant, ok)
		}
		if !c.ok {
			continue
		}
		if got := FullName(name, tenant); got != c.full {
			t.Errorf("FullName(%q, %q) = %q", name, tenant, got)
		}
		if got := file(KindBox, c.full); got != c.file {
			t.Errorf("File(%q) = %q, want %q", c.full, got, c.file)
		}
	}
}

func TestLoadMissingDir(t *testing.T) {
	c, probs, err := Load(filepath.Join(t.TempDir(), "nope"))
	if err != nil || len(probs) != 0 || len(c.Boxes) != 0 {
		t.Fatalf("got %v, %v, %v", c, probs, err)
	}
}

// Each case is one bad file next to good ones; it must be the only
// problem, and its error must say what is wrong.
func TestFileErrors(t *testing.T) {
	for _, tc := range []struct {
		file, content, want string
	}{
		{"x.cynetwork", "[Network]\nIsolated=yes\n", "unknown key Isolated="},
		{"x.cynetwork", "[Netwrok]\n", "unknown section [Netwrok]"},
		{"x.cynetwork", "Route=default service:direct\n", "outside a section"},
		{"x.cynetwork", "[Network]\nIndex=3\n", "unknown key Index="},
		{"x.cybox", "[Box]\nImage=i\nNetwork=dev\nAddress=10.42.1.10\n", "unknown key Address="},
		{"x.cybox", "[Box]\nImage=i\nExec=sh -c 'oops\nNetwork=dev\n", "unterminated"},
		{"x.cybox", "[Box]\nImage=i\nMemory=lots\nNetwork=dev\n", "Memory=lots"},
		{"x.cybox", "[Box]\nImage=i\nMemoryMin=lots\nNetwork=dev\n", "MemoryMin=lots"},
		{"x.cybox", "[Box]\nImage=i\nMemory=512M\nMemoryMin=1G\nNetwork=dev\n", "exceeds Memory (512M)"},
		{"x.cybox", "[Box]\nImage=i\nMemoryMin=2G\nNetwork=dev\n", "exceeds Memory (1024M)"},
		{"x.cybox", "[Box]\nImage=i\nNetwork=dev\nAutostart=maybe\n", "want yes or no"},
		{"x.cybox", "[Box]\nImage=i\nNetwork=dev\n[Extra]\n", "unknown section [Extra]"},
		{"x.cybox", "[Workload]\nImage=i\n[Box]\nNetwork=dev\n", "unknown section [Workload]"},
		{"x.cybox", "[Box]\nImage=i\nNetwork=dev\nRoot=maybe\n", "want keep or replace"},
		{"x.cybox", "[Box]\nImage=i\nNetwork=dev\nVolume=home\n", "clean absolute path"},
		{"x.cybox", "[Box]\nImage=i\nNetwork=dev\nVolume=/\n", "clean absolute path"},
		{"x.cybox", "[Box]\nCPUs=2\nNetwork=dev\n", "unknown key CPUs="},
		{"Bad.cybox", "", "invalid name"},
	} {
		t.Run(tc.file+"/"+tc.want, func(t *testing.T) {
			c, errs := load(t, map[string]string{
				"dev.cynetwork": dev, "nanogpt.cyservice": injector, "mullvad.cyservice": tunnel, "a.cybox": bx,
				tc.file: tc.content,
			})
			if len(errs) != 1 || !strings.Contains(errs[tc.file], tc.want) {
				t.Errorf("problems %v, want only %s containing %q", errs, tc.file, tc.want)
			}
			if len(c.Boxes) != 1 || len(c.Networks) != 1 {
				t.Errorf("rejected file leaked into Config: boxes=%d networks=%d", len(c.Boxes), len(c.Networks))
			}
		})
	}
}

// A missing service takes down the service that routes to it, the network
// that routes to that one, and the box on the network. Unrelated objects
// stay.
func TestCascade(t *testing.T) {
	c, errs := load(t, map[string]string{
		"dev.cynetwork":     "[Network]\nRoute=api.com service:nanogpt\n",
		"nanogpt.cyservice": injector, // no mullvad
		"a.cybox":           bx,
		"web.cynetwork":     "[Network]\nRoute=default service:direct\n",
		"b.cybox":           strings.Replace(bx, "dev", "web", 1),
	})
	for _, key := range []string{"nanogpt.cyservice", "dev.cynetwork", "a.cybox"} {
		if errs[key] == "" {
			t.Errorf("%s: no problem reported", key)
		}
	}
	if len(errs) != 3 {
		t.Errorf("problems: %v", errs)
	}
	if c.Networks["web"] == nil || c.Boxes["b"] == nil || c.Services["direct"] == nil {
		t.Errorf("unrelated objects dropped: %+v", c)
	}
}

func TestSplitWords(t *testing.T) {
	for in, want := range map[string][]string{
		"":                     nil,
		"  a  b ":              {"a", "b"},
		`sh -c 'echo "hi"; x'`: {"sh", "-c", `echo "hi"; x`},
		`a "b \" c" ''`:        {"a", `b " c`, ""},
		`--flag="x y"`:         {"--flag=x y"},
	} {
		got, err := splitWords(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("splitWords(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestINIContinuation(t *testing.T) {
	f, err := parseSection(strings.NewReader("; comment\n[A]\nExec=one \\\n  two\n# c\n"), "A")
	if err != nil {
		t.Fatal(err)
	}
	if got := f.one("Exec"); got != "one two" || f.done() != nil {
		t.Fatalf("got %q, err %v", got, f.done())
	}
}
