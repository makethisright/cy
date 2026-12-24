package lease

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/makethisright/cy/internal/conf"
)

func baseConf(boxes ...string) *conf.Config {
	c := &conf.Config{
		Gateways: map[string]*conf.Gateway{"out": {Name: "out", Kind: "direct"}},
		Networks: map[string]*conf.Network{"dev": {Name: "dev", Gateway: "out", Services: []string{"proxy"}}},
		Services: map[string]*conf.Service{"proxy": {Name: "proxy", Gateway: "out"}},
		Boxes:    map[string]*conf.Box{},
	}
	for _, b := range boxes {
		c.Boxes[b] = &conf.Box{Name: b, Network: "dev"}
	}
	return c
}

func none(string, string) bool { return false }

func TestAssign(t *testing.T) {
	dir := t.TempDir()
	c := baseConf("a")
	if err := Assign(dir, c, none); err != nil {
		t.Fatal(err)
	}
	if got := c.Boxes["a"].Address.String(); got != "10.42.0.4" {
		t.Errorf("box a at %s", got)
	}
	if got := c.Services["proxy"].AddressIn(c.Networks["dev"]).String(); got != "10.42.0.3" {
		t.Errorf("proxy at %s", got)
	}

	// Sticky: a new network and box that sort first get new numbers; nothing moves.
	c = baseConf("a", "aa")
	c.Networks["aa"] = &conf.Network{Name: "aa"}
	if err := Assign(dir, c, none); err != nil {
		t.Fatal(err)
	}
	if c.Networks["dev"].Index != 0 || c.Networks["aa"].Index != 1 {
		t.Errorf("dev %d, aa %d", c.Networks["dev"].Index, c.Networks["aa"].Index)
	}
	if c.Boxes["a"].Address.String() != "10.42.0.4" || c.Boxes["aa"].Address.String() != "10.42.0.5" {
		t.Errorf("a %s, aa %s", c.Boxes["a"].Address, c.Boxes["aa"].Address)
	}

	// Read sees the same, and gives nothing to an object without a lease.
	r := baseConf("a", "new")
	if err := Read(dir, r); err != nil {
		t.Fatal(err)
	}
	if r.Boxes["a"].Address.String() != "10.42.0.4" || r.Boxes["new"].Address.IsValid() {
		t.Errorf("read: a %s, new %s", r.Boxes["a"].Address, r.Boxes["new"].Address)
	}
}

// A virtual IP belongs to a name and a service: it is shared by the
// networks with that route, and stays when others go.
func TestVIPs(t *testing.T) {
	dir := t.TempDir()
	viaA, viaB := conf.Route{Name: "x.com", Service: "a"}, conf.Route{Name: "x.com", Service: "b"}
	assign := func(networks map[string]*conf.Network) *conf.Config {
		t.Helper()
		c := &conf.Config{Networks: networks, Services: map[string]*conf.Service{
			"direct": {Name: "direct", Direct: true}, // no route uses it
		}}
		if err := Assign(dir, c, none); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := assign(map[string]*conf.Network{
		"one":   {Name: "one", Routes: []conf.Route{viaA}},
		"two":   {Name: "two", Routes: []conf.Route{viaA}},
		"three": {Name: "three", Routes: []conf.Route{viaB, {Service: "a"}}},
	})
	if len(c.VIPs) != 2 || c.VIPs[viaA].String() != "198.18.0.1" || c.VIPs[viaB].String() != "198.18.0.2" {
		t.Errorf("VIPs = %v", c.VIPs)
	}
	c = assign(map[string]*conf.Network{"three": {Name: "three", Routes: []conf.Route{viaB}}})
	if len(c.VIPs) != 1 || c.VIPs[viaB].String() != "198.18.0.2" {
		t.Errorf("VIPs = %v", c.VIPs)
	}
	if _, err := os.Stat(filepath.Join(dir, "gateway")); !os.IsNotExist(err) {
		t.Errorf("an unused direct service got an uplink lease: %v", err)
	}
}

func TestFree(t *testing.T) {
	dir := t.TempDir()
	if err := Assign(dir, baseConf("a", "b"), none); err != nil {
		t.Fatal(err)
	}
	// proxy is .3, a .4, b .5. a's file goes while a still runs.
	c := baseConf("b", "c")
	running := func(kind, name string) bool { return kind == conf.KindBox && name == "a" }
	if err := Assign(dir, c, running); err != nil {
		t.Fatal(err)
	}
	if got := c.Boxes["c"].Address.String(); got != "10.42.0.6" {
		t.Errorf("c took %s while a still runs on .4", got)
	}
	// a stopped: .4 is freed, but d still gets the never-used .7.
	c = baseConf("b", "c", "d")
	if err := Assign(dir, c, none); err != nil {
		t.Fatal(err)
	}
	if got := c.Boxes["d"].Address.String(); got != "10.42.0.7" {
		t.Errorf("d got %s, want the never-used .7", got)
	}
}

func TestOldestFreed(t *testing.T) {
	pool := filepath.Join(t.TempDir(), "p")
	held := map[int]slot{}
	for _, owner := range []string{"x/1", "x/2", "x/3"} {
		if _, err := take(pool, held, owner, 0, 2, true); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	for i, when := range map[string]time.Time{"1": time.Now(), "2": old} {
		path := filepath.Join(pool, i)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	held, err := readPool(pool)
	if err != nil {
		t.Fatal(err)
	}
	if i, err := take(pool, held, "x/4", 0, 2, true); err != nil || i != 2 {
		t.Errorf("got %d, %v; want 2, freed longest ago", i, err)
	}
	if i, err := take(pool, held, "x/5", 0, 2, true); err != nil || i != 1 {
		t.Errorf("got %d, %v; want 1", i, err)
	}
	if _, err := take(pool, held, "x/6", 0, 2, true); err == nil {
		t.Error("took a lease from a full pool")
	}
}

func TestSharedPool(t *testing.T) {
	c := baseConf("a")
	c.Networks["dev"].Services = nil
	delete(c.Services, "proxy")
	for _, name := range []string{"s1", "s2", "s3", "s4", "s5", "s6", "s7", "s8", "s9", "s10"} {
		c.Services[name] = &conf.Service{Name: name, Gateway: "out"}
		c.Networks["dev"].Services = append(c.Networks["dev"].Services, name)
	}
	if err := Assign(t.TempDir(), c, none); err != nil {
		t.Fatal(err)
	}
	n := c.Networks["dev"]
	seen := map[string]string{c.Boxes["a"].Address.String(): "a"}
	for name, s := range c.Services {
		a := s.AddressIn(n).String()
		if other, ok := seen[a]; ok {
			t.Errorf("%s and %s both at %s", name, other, a)
		}
		seen[a] = name
	}
	if len(seen) != 11 {
		t.Errorf("%d addresses for 11 members: %v", len(seen), seen)
	}
}
