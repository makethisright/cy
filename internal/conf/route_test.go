package conf

import (
	"encoding/json"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestRoutesPerTenant(t *testing.T) {
	c, errs := load(t, map[string]string{
		"dev.network":          "[Network]\nRoute=default service:direct\n",
		"acme/dev.network":     "[Network]\nRoute=default service:mullvad\n",
		"acme/mullvad.service": tunnel,
		"empty/dev.network":    "[Network]\n",
		"idle/direct.service":  "[Service]\nUplink=eth0\n",
		"other/dev.network":    "[Network]\nRoute=default service:mullvad\n",
	})
	if want := map[string]string{"dev.other.network": "service mullvad.other: not usable"}; !reflect.DeepEqual(errs, want) {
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
		{"x.network", "[Network]\nAttach=gateway:out\n", "unknown key Attach="},
		{"x.network", "[Network]\nRoute=default\n", "want <name>|default service:<name>"},
		{"x.network", "[Network]\nRoute=default direct\n", "want <name>|default service:<name>"},
		{"x.network", "[Network]\nRoute=*.github.com service:direct\n", "want a full DNS name"},
		{"x.network", "[Network]\nRoute=github service:direct\n", "want a full DNS name"},
		{"x.network", "[Network]\nRoute=1.1.1.1 service:direct\n", "want a full DNS name"},
		{"x.network", "[Network]\nRoute=a.com service:direct\nRoute=A.com. service:mullvad\n", "given twice"},
		{"x.network", "[Network]\nRoute=default service:direct\nRoute=default service:mullvad\n", "given twice"},
		{"x.network", "[Network]\nRoute=default service:gone\n", "service gone: not usable"},
		{"x.network", "[Network]\nRoute=default service:nanogpt\n", "not an exit"},
		{"x.network", "[Network]\nRoute=direct.cyac.internal service:direct\n", "can't lead to service direct"},
		{"x.network", "[Network]\nRoute=cyac.internal service:nanogpt\n", "can't lead to service nanogpt"},
		{"x.network", "[Network]\nRoute=nanogpt.acme.cyac.internal service:nanogpt\n", "can't lead to service nanogpt"},
		{"x.network", "[Network]\nRoute=default service:direct\nEgress=drop\n", "want audit or enforce"},
		{"x.network", "[Network]\nEgress=enforce\n", "Egress=enforce: needs a Route="},
		{"x.service", "[Service]\nImage=i\nUnit=x.service\n", "unknown key Image="},
		{"x.service", "[Service]\n", "needs Type= or Unit="},
		{"x.service", "[Service]\nType=nope\n", "unknown type"},
		{"x.service", "[Service]\nUnit=x\n", "want a .service unit"},
		{"x.service", "[Service]\nUnit=x@.service\n", "a template needs an instance"},
		{"x.service", "[Service]\nUnit=../x.service\n", "want a .service unit"},
		{"x.service", "[Service]\nUnit=-x.service\n", "want a .service unit"},
		{"x.service", "[Service]\nUnit=" + strings.Repeat("x", 246) + ".service\n", "want a .service unit"},
		{"x.service", "[Service]\nUnit=x.service\nUnit=x.service\n", "given twice"},
		{"x.service", "[Service]\nUnit=cradle-service@y.service\n", "cradle writes that unit"},
		{"x.service", "[Service]\nKind=wireguard\nUnit=x.service\n", "want direct"},
		{"x.service", "[Service]\nKind=direct\nUnit=x.service\n", "has no Unit="},
		{"x.service", "[Service]\nKind=direct\nRoute=default service:mullvad\n", "has no Unit="},
		{"x.service", "[Service]\nUnit=x.service\nUplink=eth0\n", "only applies to Kind=direct"},
		{"x.service", "[Service]\nUnit=x.service\nDNS=1.1.1.1\n", "only applies to an exit"},
		{"x.service", "[Service]\nUnit=x.service\nExit=wg0\nDNS=::1\n", "want an IPv4 address"},
		{"x.service", "[Service]\nUnit=x.service\nExit=router\n", "want the interface"},
		{"x.service", "[Service]\nUnit=x.service\nRoute=default service:x\n", "cycle: x -> x"},
		{"nanogpt.box", "[Box]\nNetwork=dev\n", "already routes nanogpt.cyac.internal"},
	} {
		t.Run(tc.file+"/"+tc.want, func(t *testing.T) {
			_, errs := load(t, map[string]string{
				"dev.network": dev, "nanogpt.service": injector, "mullvad.service": tunnel,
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
	c, errs := load(t, map[string]string{
		"a.service":   exit("a", "b"),
		"b.service":   exit("b", "a"),
		"c.service":   exit("c", "a"),
		"d.service":   exit("d", "direct"),
		"dev.network": "[Network]\nRoute=default service:c\n",
		"web.network": "[Network]\nRoute=default service:d\n",
	})
	for _, key := range []string{"a.service", "b.service", "c.service"} {
		if !strings.Contains(errs[key], "cycle: a -> b -> a") {
			t.Errorf("%s: %q", key, errs[key])
		}
	}
	if len(errs) != 4 || errs["dev.network"] == "" {
		t.Errorf("problems = %v", errs)
	}
	if c.Services["d"] == nil || c.Networks["web"] == nil {
		t.Errorf("unrelated objects dropped: %+v", c)
	}
}

// Neither service gets a unit that two of them claim, in any tenant.
func TestSharedUnit(t *testing.T) {
	_, errs := load(t, map[string]string{
		"mullvad.service":      tunnel,
		"acme/mullvad.service": tunnel,
	})
	for _, key := range []string{"mullvad.service", "mullvad.acme.service"} {
		if !strings.Contains(errs[key], "more than one service: mullvad, mullvad.acme") {
			t.Errorf("%s: %q", key, errs[key])
		}
	}
}

// The implicit direct service must not stand in for a broken file, whose
// Uplink= it would ignore.
func TestBrokenDirect(t *testing.T) {
	c, errs := load(t, map[string]string{
		"direct.service": "[Service]\nUplink=averyverylongname\n",
		"dev.network":    "[Network]\nRoute=default service:direct\n",
	})
	if errs["direct.service"] == "" || errs["dev.network"] != "service direct: not usable" || len(c.Services) != 0 {
		t.Errorf("problems = %v, services = %v", errs, c.Services)
	}
}

func TestAttach(t *testing.T) {
	n := Object{Kind: KindNetwork, Name: "dev"}
	attach := func(service, names string, replace bool) func() error {
		return func() error { return n.Attach(service, strings.Fields(names), replace) }
	}
	detach := func(service, names string) func() error {
		return func() error { return n.Detach(service, strings.Fields(names)) }
	}
	for _, step := range []struct {
		do        func() error
		err, want string
	}{
		{attach("direct", "default", false), "", "default service:direct"},
		{attach("vpn", "github.com GitLab.com.", false), "", "default service:direct, github.com service:vpn, gitlab.com service:vpn"},
		{attach("vpn", "default", false), "network dev already has the route default service:direct", ""},
		{attach("direct", "default", false), "", "default service:direct, github.com service:vpn, gitlab.com service:vpn"},
		{attach("tor", "GITHUB.com", false), "", "default service:direct, github.com service:tor, gitlab.com service:vpn"},
		{attach("vpn", "default", true), "", "default service:vpn, github.com service:tor, gitlab.com service:vpn"},
		{attach("vpn", "nodots", false), "want a full DNS name or default", ""},
		{attach("no.pe", "a.com", false), "want <name>|default service:<name>", ""},
		{detach("vpn", "gitlab.com github.com"), "network dev has no route github.com service:vpn", ""},
		{detach("vpn", "default"), "", "github.com service:tor, gitlab.com service:vpn"},
		{detach("vpn", ""), "", "github.com service:tor"},
		{detach("vpn", ""), "network dev has no route to service vpn", ""},
		{detach("tor", "github.com."), "", ""},
	} {
		before := strings.Join(n.Get("Route"), ", ")
		err := step.do()
		if step.err != "" {
			step.want = before
		}
		if got := strings.Join(n.Get("Route"), ", "); got != step.want {
			t.Errorf("got %q, want %q", got, step.want)
		}
		if step.err == "" && err != nil || step.err != "" && (err == nil || !strings.Contains(err.Error(), step.err)) {
			t.Errorf("got %v, want %q", err, step.err)
		}
	}
}

func TestRouteName(t *testing.T) {
	for _, c := range []struct {
		service Object
		want    string
	}{
		{Object{Name: "vpn", Settings: []Setting{{"Unit", "vpn.service"}, {"Exit", "wg0"}}}, "default"},
		{Object{Name: "lan", Settings: []Setting{{"Kind", "direct"}}}, "default"},
		{Object{Name: "direct.acme"}, "default"},
		{Object{Name: "api.acme", Settings: []Setting{{"Unit", "api.service"}}}, "api.cyac.internal"},
	} {
		if got := c.service.RouteName(); got != c.want {
			t.Errorf("%s: got %q, want %q", c.service.Name, got, c.want)
		}
	}
}

// The daemon sends a Config to `cradle run` as JSON.
func TestConfigJSON(t *testing.T) {
	c, _ := load(t, map[string]string{"dev.network": dev, "nanogpt.service": injector, "mullvad.service": tunnel, "a.box": bx})
	c.VIPs = map[Route]netip.Addr{{"github.com", "mullvad"}: VIPAddr(1)}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var got *Config
	if err := json.Unmarshal(data, &got); err != nil || !reflect.DeepEqual(got, c) {
		t.Errorf("got %+v, %v; want %+v", got, err, c)
	}
}

func TestVIPAddr(t *testing.T) {
	for i, want := range map[int]string{1: "198.18.0.1", 256: "198.18.1.0", 65536: "198.19.0.0", MaxVIPIndex: "198.19.255.254"} {
		if got := VIPAddr(i).String(); got != want {
			t.Errorf("VIPAddr(%d) = %s, want %s", i, got, want)
		}
	}
}
