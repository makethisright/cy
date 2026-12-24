package render

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/lease"
)

// loadRoutes reads testdata/routes and gives everything in it fresh leases.
func loadRoutes(t *testing.T) *conf.Config {
	t.Helper()
	c, probs, err := conf.LoadRoutes("testdata/routes")
	if err != nil || len(probs) != 0 {
		t.Fatal(err, probs)
	}
	if err := lease.Assign(t.TempDir(), c, func(string, string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	return c
}

func routePlans(c *conf.Config, each func(title string, p Plan)) {
	for _, tenant := range c.RouterTenants() {
		each("cyrouter "+tenant, Router(c, tenant))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		each("cynetwork "+name, Network(c, c.Networks[name]))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		if s := c.Services[name]; !s.Direct {
			each("cyns "+name, ServiceNetwork(c, s))
			each("cyattach "+name, Attach(c, s))
		}
	}
}

// TestRoutePlans renders every object in testdata/routes and compares the
// result with testdata/routes.golden, which is meant to be read in review.
func TestRoutePlans(t *testing.T) {
	var b strings.Builder
	routePlans(loadRoutes(t), func(title string, p Plan) { dump(&b, title, p) })
	checkGolden(t, "routes.golden", b.String())
}

// No route to an exit may stand without an unreachable one behind it.
func TestExitTablesFailClosed(t *testing.T) {
	c := loadRoutes(t)
	routePlans(c, func(title string, p Plan) {
		for _, s := range p.Up {
			line := strings.Join(s.Args, " ")
			i := strings.Index(line, " lookup ")
			if i < 0 || strings.Contains(line, "lookup main") {
				continue
			}
			ns, table := s.Args[2], strings.Fields(line[i:])[1]
			want := "ip -n " + ns + " route add unreachable default metric " + lastMetric + " table " + table
			if !slices.ContainsFunc(p.Up, func(s Step) bool { return strings.Join(s.Args, " ") == want }) {
				t.Errorf("%s: table %s in %s has no unreachable route", title, table, ns)
			}
		}
	})
}

// Interface names must fit Linux's 15 bytes at the largest indexes.
func TestRouterNameLengths(t *testing.T) {
	for _, direct := range []bool{true, false} {
		l := linkOf(&conf.Service{Index: conf.MaxLinkIndex, Direct: direct})
		if len(l.ifname) > 15 {
			t.Errorf("%q is longer than 15 bytes", l.ifname)
		}
	}
}
