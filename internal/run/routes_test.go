package run

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cy/internal/dns"
)

func routesRunner(t *testing.T) (*Runner, *fake) {
	t.Helper()
	r, f := runner(t, map[string]string{
		"dev.cynetwork":     "[Network]\nRoute=api.cyac.internal service:api\n",
		"api.cyservice":     "[Service]\nUnit=api.service\nRoute=default service:direct\n",
		"old.cynetwork":     "[Network]\nRoute=default service:direct\n",
		"another.cyservice": "[Service]\nUnit=another.service\n",
	})
	r.DNS = t.TempDir()
	return r, f
}

func TestStartRoutes(t *testing.T) {
	for _, tt := range []struct{ kind, name, first, down string }{
		{"cyrouter", "default", "ip netns add cyrt-default", "ip netns del cyrt-default"},
		{"cyns", "api", "ip netns add cysvc-api", "ip netns del cysvc-api"},
		{"cyattach", "api", "ip -n cyrt-default route", "ip -n cyrt-default route del"},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			r, f := routesRunner(t)
			if err := r.Start(context.Background(), tt.kind, tt.name); err != nil {
				t.Fatal(err)
			}
			if len(f.ran) == 0 || !strings.HasPrefix(f.ran[0], tt.first) {
				t.Fatalf("Up ran %q", f.ran)
			}
			f.ran = nil
			if err := r.Stop(tt.kind, tt.name); err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(f.ran, func(s string) bool { return strings.HasPrefix(s, tt.down) }) {
				t.Errorf("Down ran %q", f.ran)
			}
		})
	}
}

func TestStartRoutesRefuses(t *testing.T) {
	for _, tt := range []struct{ kind, name, want string }{
		{"cyrouter", "other", "no cyrouter other"},
		{"cyns", "direct", "no cyns direct"},
		{"cyattach", "direct", "no cyattach direct"},
	} {
		r, f := routesRunner(t)
		err := r.Start(context.Background(), tt.kind, tt.name)
		if err == nil || !strings.Contains(err.Error(), tt.want) || len(f.ran) > 0 {
			t.Errorf("%s %s: err = %v, ran %q; want %q", tt.kind, tt.name, err, f.ran, tt.want)
		}
	}
}

// The unit's drop-in mounts the resolv.conf, so it exists once cyns@ is up.
func TestNetnsWritesResolvConf(t *testing.T) {
	r, _ := routesRunner(t)
	if err := r.Start(context.Background(), "cyns", "api"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(dns.ResolvConf(r.DNS, "api"))
	if err != nil || !strings.HasPrefix(string(b), "nameserver 10.") {
		t.Errorf("resolv.conf %q, %v", b, err)
	}
}

// While a router runs, its rules contain the addresses of its networks and
// services, so nothing else may get those.
func TestInUse(t *testing.T) {
	r, _ := routesRunner(t)
	check := func(want bool) {
		t.Helper()
		for _, owner := range [][2]string{{"cynetwork", "old"}, {"cyservice", "another"}, {"vip", "api/api.cyac.internal"}} {
			if got := r.InUse(owner[0], owner[1]); got != want {
				t.Errorf("%s in use: %v, want %v", owner, got, want)
			}
		}
	}
	check(false)
	if err := r.Start(context.Background(), "cyrouter", "default"); err != nil {
		t.Fatal(err)
	}
	check(true)
	if r.InUse("cybox", "a") || r.InUse("cynetwork", "old.acme") {
		t.Error("a box, or another tenant's network, is in use")
	}
	if err := r.Stop("cyrouter", "default"); err != nil {
		t.Fatal(err)
	}
	check(false)
}
