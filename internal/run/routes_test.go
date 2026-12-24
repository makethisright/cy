package run

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/dns"
)

func routesRunner(t *testing.T) (*Runner, *fake) {
	t.Helper()
	r, f := runner(t, map[string]string{
		"default/dev.cynetwork":     "[Network]\nRoute=api.cyac.internal service:api\n",
		"default/api.cyservice":     "[Service]\nUnit=api.service\nRoute=default service:direct\n",
		"default/old.cynetwork":     "[Network]\nRoute=default service:direct\n",
		"default/broken.cyservice":  "[Service]\n",
		"default/another.cyservice": "[Service]\nUnit=another.service\n",
	})
	r.load, r.DNS = conf.LoadRoutes, t.TempDir()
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
		{"cyns", "broken", "Unit="},
		{"cyattach", "broken", "Unit="},
	} {
		r, f := routesRunner(t)
		err := r.Start(context.Background(), tt.kind, tt.name)
		if err == nil || !strings.Contains(err.Error(), tt.want) || len(f.ran) > 0 {
			t.Errorf("%s %s: err = %v, ran %q; want %q", tt.kind, tt.name, err, f.ran, tt.want)
		}
	}
}

// The unit's drop-in mounts the resolv.conf, and the resolver reads the
// zone, so both exist once cyns@ is up.
func TestNetnsWritesDNS(t *testing.T) {
	r, _ := routesRunner(t)
	if err := r.Start(context.Background(), "cyns", "api"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(dns.ResolvConf(r.DNS, "api"))
	if err != nil || !strings.HasPrefix(string(b), "nameserver 10.") {
		t.Errorf("resolv.conf %q, %v", b, err)
	}
	if _, err := os.Stat(dns.Path(r.DNS, "default")); err != nil {
		t.Error(err)
	}
}

// While a router runs, its rules contain the addresses of its networks and
// services, so nothing else may get those of one that is gone.
func TestRouterKeepsLeases(t *testing.T) {
	r, _ := routesRunner(t)
	ctx := context.Background()
	if err := r.Start(ctx, "cyrouter", "default"); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"another.cyservice", "old.cynetwork"} {
		if err := os.Remove(filepath.Join(r.Conf, "default", file)); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool) {
		t.Helper()
		if err := r.Start(ctx, "cynetwork", "dev"); err != nil {
			t.Fatal(err)
		}
		for _, owner := range []string{"cyservice/another", "cynetwork/old"} {
			if got := slices.Contains(owners(t, r), owner); got != want {
				t.Errorf("%s has a lease: %v, want %v", owner, got, want)
			}
		}
	}
	check(true)
	if err := r.Stop("cyrouter", "default"); err != nil {
		t.Fatal(err)
	}
	check(false)
}

// owners lists the holders of leases.
func owners(t *testing.T, r *Runner) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(r.Leases, "*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return out
}
