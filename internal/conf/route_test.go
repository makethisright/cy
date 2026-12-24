package conf

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func loadRoutes(t *testing.T, files map[string]string) (*Config, map[string]string) {
	t.Helper()
	c, probs, err := LoadRoutes(write(t, files))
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
	routedNet = "[Network]\nRoute=NanoGPT.cyac.internal. service:nanogpt\nRoute=github.com service:mullvad\nRoute=default service:direct\n"
	injector  = "[Service]\nUnit=nanogpt.service\nRoute=default service:mullvad\n"
	tunnel    = "[Service]\nUnit=mullvad@a.service\nExit=wg0\nDNS=10.64.0.1\nRoute=default service:direct\n"
)

func TestLoadRoutes(t *testing.T) {
	c, errs := loadRoutes(t, map[string]string{
		"dev.cynetwork":     routedNet,
		"nanogpt.cyservice": injector,
		"mullvad.cyservice": tunnel,
		"a.cybox":           "[Box]\nNetwork=dev\n",
	})
	if len(errs) != 0 {
		t.Fatalf("problems: %v", errs)
	}
	wantNet := &Network{Name: "dev", Routes: []Route{
		{"nanogpt.cyac.internal", "nanogpt"}, {"github.com", "mullvad"}, {"", "direct"},
	}}
	if got := c.Networks["dev"]; !reflect.DeepEqual(got, wantNet) {
		t.Errorf("dev = %+v, want %+v", got, wantNet)
	}
	wantServices := map[string]*Service{
		"direct":  {Name: "direct", Direct: true},
		"nanogpt": {Name: "nanogpt", Units: []string{"nanogpt.service"}, Routes: []Route{{"", "mullvad"}}},
		"mullvad": {Name: "mullvad", Units: []string{"mullvad@a.service"}, Exit: "wg0", DNS: "10.64.0.1", Routes: []Route{{"", "direct"}}},
	}
	if !reflect.DeepEqual(c.Services, wantServices) {
		t.Errorf("services = %+v", c.Services)
	}
	if got, want := c.NameRoutes(), []Route{{"github.com", "mullvad"}, {"nanogpt.cyac.internal", "nanogpt"}}; !slices.Equal(got, want) {
		t.Errorf("NameRoutes = %v, want %v", got, want)
	}
}

// Load, which everything in cyac uses, must not accept routes that
// nothing carries out.
func TestLoadRejectsRoutes(t *testing.T) {
	_, errs := load(t, map[string]string{"dev.cynetwork": routedNet, "nanogpt.cyservice": injector})
	if !strings.Contains(errs["dev.cynetwork"], "unknown key Route=") || errs["nanogpt.cyservice"] == "" {
		t.Errorf("problems = %v", errs)
	}
}

func TestRoutesPerTenant(t *testing.T) {
	c, errs := loadRoutes(t, map[string]string{
		"dev.cynetwork":          "[Network]\nRoute=default service:direct\n",
		"acme/dev.cynetwork":     "[Network]\nRoute=default service:mullvad\n",
		"acme/mullvad.cyservice": tunnel,
		"empty/dev.cynetwork":    "[Network]\n",
		"idle/direct.cyservice":  "[Service]\nUplink=eth0\n",
		"other/dev.cynetwork":    "[Network]\nRoute=default service:mullvad\n",
	})
	if want := map[string]string{"dev.other.cynetwork": "service mullvad.other: not usable"}; !reflect.DeepEqual(errs, want) {
		t.Errorf("problems = %v, want %v", errs, want)
	}
	if got := slices.Sorted(maps.Keys(c.Services)); !slices.Equal(got, []string{"direct", "direct.acme", "direct.idle", "mullvad.acme"}) {
		t.Errorf("services = %v", got)
	}
	if got := c.RouterTenants(); !slices.Equal(got, []string{"acme", "default"}) {
		t.Errorf("RouterTenants = %v", got)
	}
}

// Each case is one bad file next to good ones, and must be the only
// problem.
func TestRouteFileErrors(t *testing.T) {
	for _, tc := range []struct {
		file, content, want string
	}{
		{"x.cynetwork", "[Network]\nAttach=gateway:out\n", "unknown key Attach="},
		{"x.cynetwork", "[Network]\nRoute=default\n", "want <name>|default service:<name>"},
		{"x.cynetwork", "[Network]\nRoute=default direct\n", "want <name>|default service:<name>"},
		{"x.cynetwork", "[Network]\nRoute=*.github.com service:direct\n", "want a full DNS name"},
		{"x.cynetwork", "[Network]\nRoute=github service:direct\n", "want a full DNS name"},
		{"x.cynetwork", "[Network]\nRoute=1.1.1.1 service:direct\n", "want a full DNS name"},
		{"x.cynetwork", "[Network]\nRoute=a.com service:direct\nRoute=A.com. service:mullvad\n", "given twice"},
		{"x.cynetwork", "[Network]\nRoute=default service:direct\nRoute=default service:mullvad\n", "given twice"},
		{"x.cynetwork", "[Network]\nRoute=default service:gone\n", "service gone: not usable"},
		{"x.cynetwork", "[Network]\nRoute=default service:nanogpt\n", "not an exit"},
		{"x.cygateway", "[Gateway]\nKind=direct\n", "replaced by Route="},
		{"x.cyservice", "[Service]\nImage=i\nUnit=x.service\n", "unknown key Image="},
		{"x.cyservice", "[Service]\n", "needs Unit="},
		{"x.cyservice", "[Service]\nUnit=x\n", "want a .service unit"},
		{"x.cyservice", "[Service]\nUnit=x@.service\n", "a template needs an instance"},
		{"x.cyservice", "[Service]\nUnit=../x.service\n", "want a .service unit"},
		{"x.cyservice", "[Service]\nUnit=x.service\nUnit=x.service\n", "given twice"},
		{"x.cyservice", "[Service]\nKind=wireguard\nUnit=x.service\n", "want direct"},
		{"x.cyservice", "[Service]\nKind=direct\nUnit=x.service\n", "has no Unit="},
		{"x.cyservice", "[Service]\nKind=direct\nRoute=default service:mullvad\n", "has no Unit="},
		{"x.cyservice", "[Service]\nUnit=x.service\nUplink=eth0\n", "only applies to Kind=direct"},
		{"x.cyservice", "[Service]\nUnit=x.service\nDNS=1.1.1.1\n", "only applies to an exit"},
		{"x.cyservice", "[Service]\nUnit=x.service\nExit=wg0\nDNS=::1\n", "want an IPv4 address"},
		{"x.cyservice", "[Service]\nUnit=x.service\nExit=router\n", "want the interface"},
		{"x.cyservice", "[Service]\nUnit=x.service\nRoute=default service:x\n", "cycle: x -> x"},
		{"nanogpt.cybox", "[Box]\nNetwork=dev\n", "already routes nanogpt.cyac.internal"},
	} {
		t.Run(tc.file+"/"+tc.want, func(t *testing.T) {
			_, errs := loadRoutes(t, map[string]string{
				"dev.cynetwork": routedNet, "nanogpt.cyservice": injector, "mullvad.cyservice": tunnel,
				tc.file: tc.content,
			})
			if len(errs) != 1 || !strings.Contains(errs[tc.file], tc.want) {
				t.Errorf("problems %v, want only %s containing %q", errs, tc.file, tc.want)
			}
		})
	}
}

// A cycle takes down its members and what routes to them.
func TestRouteCycle(t *testing.T) {
	exit := func(name, next string) string {
		return "[Service]\nUnit=" + name + ".service\nExit=wg0\nRoute=default service:" + next + "\n"
	}
	c, errs := loadRoutes(t, map[string]string{
		"a.cyservice":   exit("a", "b"),
		"b.cyservice":   exit("b", "a"),
		"c.cyservice":   exit("c", "a"),
		"d.cyservice":   exit("d", "direct"),
		"dev.cynetwork": "[Network]\nRoute=default service:c\n",
		"web.cynetwork": "[Network]\nRoute=default service:d\n",
	})
	for _, key := range []string{"a.cyservice", "b.cyservice", "c.cyservice"} {
		if !strings.Contains(errs[key], "cycle: a -> b -> a") {
			t.Errorf("%s: %q", key, errs[key])
		}
	}
	if len(errs) != 4 || errs["dev.cynetwork"] == "" {
		t.Errorf("problems = %v", errs)
	}
	if c.Services["d"] == nil || c.Networks["web"] == nil {
		t.Errorf("unrelated objects dropped: %+v", c)
	}
}

// Neither service gets a unit that two of them claim, in any tenant.
func TestSharedUnit(t *testing.T) {
	_, errs := loadRoutes(t, map[string]string{
		"mullvad.cyservice":      tunnel,
		"acme/mullvad.cyservice": tunnel,
	})
	for _, key := range []string{"mullvad.cyservice", "mullvad.acme.cyservice"} {
		if !strings.Contains(errs[key], "more than one service: mullvad, mullvad.acme") {
			t.Errorf("%s: %q", key, errs[key])
		}
	}
}

// The implicit direct service must not stand in for a broken file, whose
// Uplink= it would ignore.
func TestBrokenDirect(t *testing.T) {
	c, errs := loadRoutes(t, map[string]string{
		"direct.cyservice": "[Service]\nUplink=averyverylongname\n",
		"dev.cynetwork":    "[Network]\nRoute=default service:direct\n",
	})
	if errs["direct.cyservice"] == "" || errs["dev.cynetwork"] != "service direct: not usable" || len(c.Services) != 0 {
		t.Errorf("problems = %v, services = %v", errs, c.Services)
	}
}

func TestVIPAddr(t *testing.T) {
	for i, want := range map[int]string{1: "198.18.0.1", 256: "198.18.1.0", 65536: "198.19.0.0", MaxVIPIndex: "198.19.255.254"} {
		if got := VIPAddr(i).String(); got != want {
			t.Errorf("VIPAddr(%d) = %s, want %s", i, got, want)
		}
	}
}
