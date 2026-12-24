package render

import (
	"slices"
	"strings"
	"testing"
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
