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
		Networks: map[string]*conf.Network{"dev": {Name: "dev"}},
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
	if got := c.Boxes["a"].Address.String(); got != "10.42.0.3" {
		t.Errorf("box a at %s", got)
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
	if c.Boxes["a"].Address.String() != "10.42.0.3" || c.Boxes["aa"].Address.String() != "10.42.0.4" {
		t.Errorf("a %s, aa %s", c.Boxes["a"].Address, c.Boxes["aa"].Address)
	}

	// Read sees the same, and gives nothing to an object without a lease.
	r := baseConf("a", "new")
	if err := Read(dir, r); err != nil {
		t.Fatal(err)
	}
	if r.Boxes["a"].Address.String() != "10.42.0.3" || r.Boxes["new"].Address.IsValid() {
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
	if _, err := os.Stat(filepath.Join(dir, "direct")); !os.IsNotExist(err) {
		t.Errorf("an unused direct service got an uplink lease: %v", err)
	}
}

func TestFree(t *testing.T) {
	dir := t.TempDir()
	if err := Assign(dir, baseConf("a", "b"), none); err != nil {
		t.Fatal(err)
	}
	// a is .3, b .4. a's file goes while a still runs.
	c := baseConf("b", "c")
	running := func(kind, name string) bool { return kind == conf.KindBox && name == "a" }
	if err := Assign(dir, c, running); err != nil {
		t.Fatal(err)
	}
	if got := c.Boxes["c"].Address.String(); got != "10.42.0.5" {
		t.Errorf("c took %s while a still runs on .3", got)
	}
	// a stopped: .3 is freed, but d still gets the never-used .6.
	c = baseConf("b", "c", "d")
	if err := Assign(dir, c, none); err != nil {
		t.Fatal(err)
	}
	if got := c.Boxes["d"].Address.String(); got != "10.42.0.6" {
		t.Errorf("d got %s, want the never-used .6", got)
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
