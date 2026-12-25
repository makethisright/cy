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

// load builds the objects in files, from [<tenant>/]<name>.<kind> to
// content. It returns the problems by <full name>.<kind>.
func load(t *testing.T, files map[string]string) (*Config, map[string]string) {
	t.Helper()
	errs := map[string]string{}
	var objs []Object
	for _, path := range slices.Sorted(maps.Keys(files)) {
		tenant, file, ok := strings.Cut(path, "/")
		if !ok {
			tenant, file = DefaultTenant, path
		}
		name, kind, _ := strings.Cut(file, ".")
		full := FullName(name, tenant)
		settings, err := Parse(kind, strings.NewReader(files[path]))
		if err != nil {
			errs[full+"."+kind] = err.Error()
			continue
		}
		objs = append(objs, Object{kind, full, settings})
	}
	c, probs := Build(objs)
	for _, p := range probs {
		errs[p.Name+"."+p.Kind] = p.Err.Error()
	}
	return c, errs
}

const (
	dev = "[Network]\nRoute=NanoGPT.cyac.internal. service:nanogpt\nRoute=github.com service:mullvad\nRoute=default service:direct\n"
	bx  = "[Box]\nImage=example/box\nExec=/bin/app --listen ':8080' \"a b\"\nEnv=A=1\nEnv=B=2\n" +
		"CPU=2\nMemory=4G\nMemoryMin=1G\nNetwork=dev\nDiskSize=10G\nAutostart=yes\n"
	injector = "[Service]\nUnit=nanogpt.service\nRoute=default service:mullvad\n"
	tunnel   = "[Service]\nUnit=mullvad@a.service\nExit=wg0\nDNS=10.64.0.1\nRoute=default service:direct\n"
)

func TestBuild(t *testing.T) {
	c, errs := load(t, map[string]string{
		"dev.cynetwork":     dev,
		"nanogpt.cyservice": injector,
		"mullvad.cyservice": tunnel,
		"a.cybox":           bx,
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
				CPUs:  2, MemoryMB: 4096, DiskMB: 10240,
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

func writeDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// Files at the top of the conf dir, in directories that can't be tenants, or
// that aren't objects are not read.
func TestReadDir(t *testing.T) {
	dir := writeDir(t, map[string]string{
		"default/dev.cynetwork": "[Network]\nRoute=default service:gone\n",
		"default/notes.txt":     "not an object",
		"acme/README":           "neither",
		"a.cybox":               bx,
		"Bad/a.cybox":           bx,
	})
	tenants, objs, err := ReadDir(dir)
	if err != nil || !slices.Equal(tenants, []string{"acme", "default"}) {
		t.Fatalf("tenants %v, %v", tenants, err)
	}
	want := []Object{{KindNetwork, "dev", []Setting{{"Route", "default service:gone"}}}}
	if !reflect.DeepEqual(objs, want) {
		t.Errorf("objects %+v, want %+v", objs, want)
	}
	if tenants, objs, err := ReadDir(filepath.Join(dir, "nope")); err != nil || tenants != nil || objs != nil {
		t.Errorf("missing dir: %v, %v, %v", tenants, objs, err)
	}
}

func TestReadDirErrors(t *testing.T) {
	_, _, err := ReadDir(writeDir(t, map[string]string{
		"default/dev.cynetwork":    "[Network]\n",
		"default/direct.cyservice": "Uplink=eth0\n",
		"default/out.cygateway":    "[Gateway]\nKind=direct\n",
		"default/Web.cybox":        bx,
	}))
	for _, want := range []string{"direct.cyservice: line 1: Uplink= outside a section", "replaced by Route=", "Web.cybox: invalid name"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}

// What String writes, Parse reads back.
func TestObjectString(t *testing.T) {
	settings, err := Parse(KindBox, strings.NewReader(bx))
	if err != nil {
		t.Fatal(err)
	}
	o := Object{KindBox, "a", settings}
	if o.String() != bx {
		t.Errorf("got %q, want %q", o, bx)
	}
	for _, value := range []string{"a\nNetwork=other", `a\`, " a"} {
		if _, probs := Build([]Object{{KindBox, "a", []Setting{{"Env", "X=" + value}, {"WorkingDirectory", value}}}}); len(probs) != 1 || !strings.Contains(probs[0].Err.Error(), "want one line") {
			t.Errorf("%q: %v", value, probs)
		}
	}
}

func TestObjectSet(t *testing.T) {
	o := Object{Settings: []Setting{{"Image", "i"}, {"Env", "A=1"}, {"CPU", "2"}, {"Env", "B=2"}}}
	before := slices.Clone(o.Settings)
	settings := o.Settings
	o.Set("Env", "C=3", "D=4")
	o.Set("CPU")
	o.Set("User", "app")
	if want := []Setting{{"Image", "i"}, {"Env", "C=3"}, {"Env", "D=4"}, {"User", "app"}}; !slices.Equal(o.Settings, want) {
		t.Errorf("got %v, want %v", o.Settings, want)
	}
	if !slices.Equal(settings, before) {
		t.Errorf("Set changed the old settings: %v", settings)
	}
}

func TestFullName(t *testing.T) {
	for _, c := range []struct {
		full, name, tenant string
		ok                 bool
	}{
		{"web", "web", "default", true},
		{"web.acme", "web", "acme", true},
		{"web.default", "web", "default", false}, // the default tenant has no suffix
		{"web.acme.x", "web", "acme.x", false},
		{"Web", "Web", "default", false},
		{".acme", "", "acme", false},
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
	got, err := parseSection(strings.NewReader("; comment\n[A]\nExec=one \\\n  two\n# c\n"), "A")
	if err != nil || !slices.Equal(got, []Setting{{"Exec", "one two"}}) {
		t.Fatalf("got %v, %v", got, err)
	}
}
