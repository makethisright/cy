package render

import (
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
)

// No route to an exit may stand without an unreachable one behind it.
func TestExitTablesFailClosed(t *testing.T) {
	allPlans(load(t), func(title string, p Plan) {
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

func TestRouterExposePorts(t *testing.T) {
	c := &conf.Config{
		Networks: map[string]*conf.Network{
			"dev": {Name: "dev", Index: 1, Routes: []conf.Route{{Service: "direct"}}},
		},
		Services: map[string]*conf.Service{
			"direct": {Name: "direct", Index: 0, Direct: true},
		},
		ExposePorts: []int{80, 443, 8443},
	}
	nft := routerTable(c, routed(c, conf.DefaultTenant), linked(c, conf.DefaultTenant))
	for _, want := range []string{
		`ip daddr 10.44.1.1 tcp dport { 80, 443, 8443 } accept`,
		`iifname { "n1" } tcp dport { 80, 443, 8443 } accept`,
		`oifname "n1" ip daddr 10.44.1.0/24 meta l4proto tcp accept`,
	} {
		if !strings.Contains(nft, want) {
			t.Errorf("routerTable missing %q:\n%s", want, nft)
		}
	}
}
