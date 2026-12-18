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
	out = "[Gateway]\nKind=direct\n"
	dev = "[Network]\nAttach=service:proxy\nAttach=gateway:out\n"
	prx = "[Service]\nImage=example/proxy\nExec=/bin/proxy --listen ':8080' \"a b\"\nEnv=A=1\nEnv=B=2\n" +
		"DiskSize=1G\nRuntime=runc\nGateway=out\nSecret=KEY:/run/keys/key\n"
	bx = "[Box]\nImage=example/box\nCPU=2\nMemory=4G\nMemoryMin=1G\nNetwork=dev\nDiskSize=10G\nAutostart=yes\n"
)

func TestLoad(t *testing.T) {
	c, errs := load(t, map[string]string{
		"out.cygateway":   out,
		"dev.cynetwork":   dev,
		"proxy.cyservice": prx,
		"a.cybox":         bx,
		"README":          "not an object",
		"notes.txt":       "neither",
	})
	if len(errs) != 0 {
		t.Fatalf("problems: %v", errs)
	}
	want := &Config{
		Gateways: map[string]*Gateway{"out": {Name: "out", Tenant: "default", Kind: "direct"}},
		Networks: map[string]*Network{"dev": {Name: "dev", Tenant: "default", Services: []string{"proxy"}, Gateway: "out"}},
		Services: map[string]*Service{"proxy": {
			Name: "proxy", Tenant: "default",
			Workload: Workload{
				Image:  "example/proxy",
				Exec:   []string{"/bin/proxy", "--listen", ":8080", "a b"},
				Env:    []string{"A=1", "B=2"},
				DiskMB: 1024, Runtime: "runc",
			},
			Gateway: "out",
			Secrets: []Secret{{"KEY", "/run/keys/key"}},
		}},
		Boxes: map[string]*Box{"a": {
			Name:        "a",
			Tenant:      "default",
			Workload:    Workload{Image: "example/box", CPUs: 2, MemoryMB: 4096, DiskMB: 10240},
			MemoryMinMB: 1024,
			Network:     "dev",
			Autostart:   true,
		}},
	}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("got  %+v\nwant %+v", c, want)
	}
	if got := c.AttachedBy("proxy"); !slices.Equal(got, []string{"dev"}) {
		t.Errorf("AttachedBy = %v", got)
	}
}

func TestTenants(t *testing.T) {
	c, errs := load(t, map[string]string{
		"out.cygateway":         out,
		"dev.cynetwork":         dev,
		"proxy.cyservice":       prx,
		"a.cybox":               bx,
		"acme/out.cygateway":    out,
		"acme/dev.cynetwork":    "[Network]\nAttach=gateway:out\n",
		"acme/a.cybox":          bx,
		"acme/b.cybox":          "[Box]\nNetwork=other\n",
		"acme/proxy.cyservice":  prx,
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
	if b := c.Boxes["a.acme"]; b.Tenant != "acme" || b.Network != "dev.acme" {
		t.Errorf("a.acme = %+v", b)
	}
	if n := c.Networks["dev.acme"]; n.Gateway != "out.acme" || len(n.Services) != 0 {
		t.Errorf("dev.acme = %+v", n)
	}
	if s := c.Services["proxy.acme"]; s.Gateway != "out.acme" {
		t.Errorf("proxy.acme = %+v", s)
	}
	if got := c.AttachedBy("proxy"); !slices.Equal(got, []string{"dev"}) {
		t.Errorf("AttachedBy(proxy) = %v", got)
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
		if got := File(KindBox, c.full); got != c.file {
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
		{"x.cynetwork", "[Network]\nAttach=gateway:out\nAttach=gateway:out\n", "at most one gateway"},
		{"x.cynetwork", "[Network]\nAttach=box:a\n", "want service:<name>"},
		{"x.cynetwork", "[Network]\nIsolated=yes\n", "unknown key Isolated="},
		{"x.cynetwork", "[Netwrok]\n", "unknown section [Netwrok]"},
		{"x.cynetwork", "Attach=gateway:out\n", "outside a section"},
		{"x.cynetwork", "[Network]\nIndex=3\n", "unknown key Index="},
		{"x.cybox", "[Box]\nImage=i\nNetwork=dev\nAddress=10.42.1.10\n", "unknown key Address="},
		{"x.cygateway", "[Gateway]\nKind=tor\n", "want direct or wireguard"},
		{"x.cygateway", "[Gateway]\nKind=wireguard\n", "needs the absolute path of a wg-quick file"},
		{"x.cygateway", "[Gateway]\nKind=wireguard\nConfig=/k\nAddress=10.64.0.2/32\n", "unknown key Address="},
		{"x.cygateway", "[Gateway]\nKind=direct\nConfig=/k\n", "only applies to Kind=wireguard"},
		{"x.cygateway", "[Gateway]\nKind=direct\nDNS=resolver\n", "DNS=resolver"},
		{"x.cygateway", "[Gateway]\nKind=direct\nUplink=eth0\"\n", "want a host interface name"},
		{"x.cygateway", "[Gateway]\nKind=direct\nUplink=averyverylongname\n", "want a host interface name"},
		{"x.cygateway", "[Gateway]\nKind=wireguard\nConfig=/k\nUplink=eth0\n", "only applies to Kind=direct"},
		{"x.cyservice", "[Service]\nImage=i\nGateway=out\nSecret=KEY:rel\n", "NAME:/absolute/path"},
		{"x.cyservice", "[Service]\nImage=i\nExec=sh -c 'oops\nGateway=out\n", "unterminated"},
		{"x.cyservice", "[Workload]\nImage=i\n[Service]\nGateway=out\n", "unknown section [Workload]"},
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
		{"proxy.cybox", bx, "name already used by cyservice proxy"},
	} {
		t.Run(tc.file+"/"+tc.want, func(t *testing.T) {
			_, errs := load(t, map[string]string{
				"out.cygateway": out, "dev.cynetwork": dev, "proxy.cyservice": prx, "a.cybox": bx,
				tc.file: tc.content,
			})
			key := strings.TrimSuffix(tc.file, filepath.Ext(tc.file)) + filepath.Ext(tc.file)
			if len(errs) != 1 || !strings.Contains(errs[key], tc.want) {
				t.Errorf("problems %v, want only %s containing %q", errs, key, tc.want)
			}
		})
	}
}

// A missing gateway takes down the service that uses it, the network that
// attaches the service, and the box on the network. Unrelated objects stay.
func TestCascade(t *testing.T) {
	c, errs := load(t, map[string]string{
		"dev.cynetwork":   dev,
		"proxy.cyservice": strings.Replace(prx, "Gateway=out", "Gateway=gone", 1),
		"a.cybox":         bx,
		"out.cygateway":   out,
		"web.cynetwork":   "[Network]\nAttach=gateway:out\n",
		"b.cybox":         strings.Replace(bx, "dev", "web", 1),
	})
	for _, key := range []string{"proxy.cyservice", "dev.cynetwork", "a.cybox"} {
		if errs[key] == "" {
			t.Errorf("%s: no problem reported", key)
		}
	}
	if len(errs) != 3 {
		t.Errorf("problems: %v", errs)
	}
	if c.Networks["web"] == nil || c.Boxes["b"] == nil || c.Gateways["out"] == nil {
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
	secs, err := parseINI(strings.NewReader("; comment\n[A]\nExec=one \\\n  two\n# c\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(secs) != 1 || len(secs[0].entries) != 1 || secs[0].entries[0].value != "one two" {
		t.Fatalf("got %+v", secs)
	}
}

// A file rejected for a stray section leaves nothing behind in the Config.
func TestRejectedFileLeftOut(t *testing.T) {
	c, errs := load(t, map[string]string{
		"out.cygateway":   out,
		"proxy.cyservice": "[Workload]\nImage=i\n[Service]\nGateway=out\n",
	})
	if errs["proxy.cyservice"] == "" || c.Services["proxy"] != nil {
		t.Errorf("problems %v, service %+v", errs, c.Services["proxy"])
	}
}
