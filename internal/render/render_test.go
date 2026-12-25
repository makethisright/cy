package render

import (
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/conf/conftest"
	"github.com/makethisright/cradle/internal/lease"
)

var update = flag.Bool("update", false, "rewrite testdata/plans.golden")

func dump(b *strings.Builder, title string, p Plan) {
	fmt.Fprintf(b, "==> %s <==\n", title)
	for _, part := range []struct {
		name  string
		steps []Step
	}{{"up", p.Up}, {"down", p.Down}} {
		b.WriteString(part.name + ":\n")
		for _, s := range part.steps {
			if s.IfExists != "" {
				b.WriteString("  [if " + s.IfExists + "]")
			}
			b.WriteString("  " + strings.Join(s.Args, " ") + "\n")
			if s.Stdin != "" {
				b.WriteString("    <<<\n")
				for _, l := range strings.Split(strings.TrimSuffix(s.Stdin, "\n"), "\n") {
					b.WriteString("    " + l + "\n")
				}
				b.WriteString("    >>>\n")
			}
		}
	}
	b.WriteString("\n")
}

// load reads testdata/conf and gives everything in it fresh leases.
func load(t *testing.T) *conf.Config {
	t.Helper()
	objs := conftest.Objects(t, "testdata/conf")
	return build(t, objs, lease.Pools{})
}

func build(t *testing.T, objs []conf.Object, leases lease.Pools) *conf.Config {
	t.Helper()
	c, probs := conf.Build(objs)
	if len(probs) != 0 {
		t.Fatal(probs)
	}
	if err := leases.Assign(c, func(string, string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	return c
}

func allPlans(c *conf.Config, each func(title string, p Plan)) {
	for _, tenant := range c.RouterTenants() {
		each("router "+tenant, Router(c, tenant))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		each("network "+name, Network(c, c.Networks[name]))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		if s := c.Services[name]; !s.Direct {
			each("netns "+name, ServiceNetwork(c, s))
			each("attach "+name, Attach(c, s))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Boxes)) {
		each("box "+name, Box(c, c.Boxes[name]))
	}
}

// TestPlans renders every object in testdata/conf and compares the
// result with testdata/plans.golden, which is meant to be read in review.
func TestPlans(t *testing.T) {
	c := load(t)
	var b strings.Builder
	allPlans(c, func(title string, p Plan) {
		dump(&b, title, p)
		if name, ok := strings.CutPrefix(title, "box "); ok {
			fmt.Fprintf(&b, "==> box %s networkd <==\n%s\n", name, Networkd(c, c.Boxes[name]))
		}
	})

	golden := filepath.Join("testdata", "plans.golden")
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
		t.Errorf("output differs from %s; run go test ./internal/render -update and review the diff", golden)
	}
}

func TestCanReload(t *testing.T) {
	const (
		dev = "dev Route=default service:direct"
		lab = "lab"
		api = "api Unit=api.service"
		vpn = "vpn Unit=vpn.service,Exit=wg0,Route=default service:direct"
	)
	// An object is its name, and then its settings.
	parse := func(kind string, objs ...string) (out []conf.Object) {
		for _, s := range objs {
			name, rest, _ := strings.Cut(s, " ")
			o := conf.Object{Kind: kind, Name: name}
			for kv := range strings.SplitSeq(rest, ",") {
				if k, v, ok := strings.Cut(kv, "="); ok {
					o.Settings = append(o.Settings, conf.Setting{Key: k, Value: v})
				}
			}
			out = append(out, o)
		}
		return out
	}
	for name, tc := range map[string]struct {
		networks, services []string
		want               bool
	}{
		"same":                 {[]string{dev, lab}, []string{api, vpn}, true},
		"name to an exit":      {[]string{dev + ",Route=github.com service:vpn", lab}, []string{api, vpn}, true},
		"name to a service":    {[]string{dev + ",Route=api.cyac.internal service:api", lab}, []string{api, vpn}, true},
		"other default":        {[]string{"dev Route=default service:vpn", lab}, []string{api, vpn}, true},
		"another tenant's":     {[]string{dev, lab, "dev.acme Route=default service:direct"}, []string{api, vpn}, true},
		"first route":          {[]string{dev, "lab Route=github.com service:vpn"}, []string{api, vpn}, true},
		"last route":           {[]string{"dev", lab}, []string{api, vpn}, true},
		"new network":          {[]string{dev, lab, "new Route=default service:direct"}, []string{api, vpn}, true},
		"new service":          {[]string{dev, lab}, []string{api, vpn, "web Unit=web.service"}, true},
		"service gone":         {[]string{dev, lab}, []string{vpn}, true},
		"exit's resolver":      {[]string{dev, lab}, []string{api, vpn + ",DNS=9.9.9.9"}, true},
		"new exit":             {[]string{dev, lab}, []string{api, vpn, "tor Unit=tor.service,Exit=tor0"}, false},
		"service becomes exit": {[]string{dev, lab}, []string{api + ",Exit=wg0", vpn}, false},
		"direct unused":        {[]string{"dev", lab}, []string{api}, false},
		"direct's resolver":    {[]string{dev, lab}, []string{api, vpn, "direct DNS=9.9.9.9"}, false},
		"uplink":               {[]string{dev, lab}, []string{api, vpn, "direct Uplink=eth0"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			leases := lease.Pools{}
			before := build(t, append(parse(conf.KindNetwork, dev, lab), parse(conf.KindService, api, vpn)...), leases)
			after := build(t, append(parse(conf.KindNetwork, tc.networks...), parse(conf.KindService, tc.services...)...), leases)
			if got := CanReload(before, after, conf.DefaultTenant); got != tc.want {
				t.Errorf("CanReload = %v, want %v", got, tc.want)
			}
		})
	}
}

// Interface names must fit Linux's 15 bytes at the largest indexes.
func TestNameLengths(t *testing.T) {
	n := &conf.Network{Index: conf.MaxNetworkIndex}
	b := &conf.Box{Address: n.Prefix().Addr().Next()}
	for _, name := range []string{
		bridge(n), Port(b), networkLegName(n), fmt.Sprintf("crgw%d", conf.MaxLinkIndex),
		linkOf(&conf.Service{Index: conf.MaxLinkIndex}).ifname,
		linkOf(&conf.Service{Index: conf.MaxLinkIndex, Direct: true}).ifname,
	} {
		if len(name) > 15 {
			t.Errorf("%q is longer than 15 bytes", name)
		}
	}
}

// TestNftSyntax checks every nft script in the plans with nft -c.
func TestNftSyntax(t *testing.T) {
	nft := nftChecker(t)
	check := func(_ string, p Plan) {
		for _, s := range p.Up {
			if s.Stdin != "" && slices.Contains(s.Args, "nft") {
				if out, err := nft(s.Stdin); err != nil {
					t.Errorf("nft -c: %v\n%s\n%s", err, out, s.Stdin)
				}
			}
		}
	}
	allPlans(load(t), check)
}

// A reload gives the router the table it would start with, adds the legs
// that are missing, removes those of sealed networks, and gives the services
// the virtual IPs of the routes to them.
func TestReloadRouter(t *testing.T) {
	c := load(t)
	start, reload := Router(c, "default"), ReloadRouter(c, "default")
	table := start.Up[1]
	if want := (Step{Args: table.Args, Stdin: "flush table inet router\n" + table.Stdin}); !reflect.DeepEqual(reload.Up[0], want) {
		t.Errorf("first step %+v, want %+v", reload.Up[0], want)
	}
	var got strings.Builder
	dump(&got, "reload", Plan{Up: reload.Up[1:]})
	want := `==> reload <==
up:
  [if /sys/class/net/crn0]  ip link add crnl0 type veth peer name n0 netns cradle-rt-default
  [if /sys/class/net/crn0]  ip link set crnl0 master crn0
  [if /sys/class/net/crn0]  ip link set crnl0 up
  [if /sys/class/net/crn0]  ip -n cradle-rt-default link set n0 address 02:c7:ac:00:00:01
  [if /sys/class/net/crn0]  ip -n cradle-rt-default addr add 10.44.0.1/24 dev n0
  [if /sys/class/net/crn0]  ip -n cradle-rt-default link set n0 up
  [if /sys/class/net/crn1]  ip link add crnl1 type veth peer name n1 netns cradle-rt-default
  [if /sys/class/net/crn1]  ip link set crnl1 master crn1
  [if /sys/class/net/crn1]  ip link set crnl1 up
  [if /sys/class/net/crn1]  ip -n cradle-rt-default link set n1 address 02:c7:ac:00:01:01
  [if /sys/class/net/crn1]  ip -n cradle-rt-default addr add 10.44.1.1/24 dev n1
  [if /sys/class/net/crn1]  ip -n cradle-rt-default link set n1 up
  [if /sys/class/net/crnl2]  ip link del crnl2
  [if /run/netns/cradle-svc-nanogpt]  ip -n cradle-svc-nanogpt -batch -
    <<<
    addr flush dev lo to 198.18.0.0/15
    addr add 198.18.0.3/32 dev lo
    >>>
down:

`
	if got.String() != want {
		t.Errorf("got %s\nwant %s", got.String(), want)
	}
	if reload.Up[1].Unless != "/sys/class/net/crnl0" || reload.Up[7].Unless != "/sys/class/net/crnl1" {
		t.Errorf("legs are added again: %+v", reload.Up)
	}
	if out, err := nftChecker(t)(table.Stdin + reload.Up[0].Stdin); err != nil {
		t.Errorf("nft -c: %v\n%s", err, out)
	}
}

// nftChecker returns a func running nft -c on a script, directly if that
// works and in a new user and network namespace otherwise.
func nftChecker(t *testing.T) func(string) ([]byte, error) {
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("nft not installed")
	}
	for _, argv := range [][]string{
		{"nft", "-c", "-f", "-"},
		{"unshare", "--user", "--map-root-user", "--net", "nft", "-c", "-f", "-"},
	} {
		run := func(script string) ([]byte, error) {
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Stdin = strings.NewReader(script)
			return cmd.CombinedOutput()
		}
		if _, err := run("table inet probe {\n}\n"); err == nil {
			return run
		}
	}
	t.Skip("nft -c needs netlink access, and no user namespace is available")
	return nil
}
