package state

import (
	"cmp"
	"database/sql"
	"fmt"
	"slices"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/sqlite"
)

// The rules from networks and services are the Route= settings of those. Only
// the ones from endpoints have a table.
const rulesSchema = `
CREATE TABLE exposed_ports (
	endpoint TEXT NOT NULL,
	box      TEXT NOT NULL,  -- full name
	name     TEXT NOT NULL,
	port     INTEGER NOT NULL,
	public   INTEGER NOT NULL,
	PRIMARY KEY (endpoint, box, name)
) STRICT;
`

func exposed(tx *sql.Tx) (out []core.Rule, err error) {
	err = sqlite.Each(tx, `SELECT endpoint, box, name, port, public FROM exposed_ports ORDER BY box, name, endpoint`, func(r *sql.Rows) error {
		var endpoint, box, name string
		var port int
		var public bool
		err := r.Scan(&endpoint, &box, &name, &port, &public)
		out = append(out, core.Expose(endpoint, box, name, port, public))
		return err
	})
	return out, err
}

func saveExposed(tx *sql.Tx, before, after []core.Rule) error {
	for _, r := range before {
		if slices.Contains(after, r) {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM exposed_ports WHERE endpoint = ? AND box = ? AND name = ?`, r.From.Name, r.To.Name, r.Name); err != nil {
			return err
		}
	}
	for _, r := range after {
		if slices.Contains(before, r) {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO exposed_ports (endpoint, box, name, port, public) VALUES (?, ?, ?, ?, ?)`,
			r.From.Name, r.To.Name, r.Name, r.To.Port, r.Public); err != nil {
			return err
		}
	}
	return nil
}

// rules are the rules that objs have, and then exposed.
func rules(objs []conf.Object, exposed []core.Rule) []core.Rule {
	var out []core.Rule
	for _, o := range objs {
		out = append(out, core.RouteRules(o)...)
	}
	return append(out, exposed...)
}

// putRoutes returns c with its rules from networks and services as changes of
// those objects.
func putRoutes(before *core.State, c core.Change) (core.Change, error) {
	put := slices.Clone(c.Put)
	index := func(k conf.Key) int { return slices.IndexFunc(put, func(o conf.Object) bool { return o.Key() == k }) }
	client := func(r core.Rule) (conf.Object, error) {
		k := conf.Key{Kind: r.From.Kind, Name: r.From.Name}
		if i := index(k); i >= 0 {
			return put[i], nil
		}
		if slices.Contains(c.Remove, k) {
			return conf.Object{}, fmt.Errorf("%s is being removed", conf.Label(k.Kind, k.Name))
		}
		return before.Object(k.Kind, k.Name)
	}
	save := func(o conf.Object) {
		if i := index(o.Key()); i >= 0 {
			put[i] = o
		} else {
			put = append(put, o)
		}
	}

	for _, r := range c.RemoveRules {
		if r.From.Kind == core.KindEndpoint {
			continue
		}
		o, err := client(r)
		if err != nil || !slices.Contains(core.RouteRules(o), r) {
			continue // there is no such rule
		}
		if err := o.Detach(conf.NameOf(r.To.Name), []string{r.Name}); err != nil {
			return c, err
		}
		save(o)
	}
	for _, r := range c.AddRules {
		if r.From.Kind == core.KindEndpoint {
			continue
		}
		o, err := client(r)
		if err != nil {
			return c, err
		}
		if ok, err := isNew(core.RouteRules(o), r); err != nil {
			return c, err
		} else if !ok {
			continue
		}
		if err := o.Attach(conf.NameOf(r.To.Name), []string{r.Name}, false); err != nil {
			return c, err
		}
		if !slices.Contains(core.RouteRules(o), r) { // such as one with a port, or a name that isn't in lower case
			return c, fmt.Errorf("%s can't have a rule for %q to %s", r.From, r.Name, r.To)
		}
		save(o)
	}
	c.Put = put
	return c, nil
}

// isNew reports whether rules lack r. It fails if another one has r's name.
func isNew(rules []core.Rule, r core.Rule) (bool, error) {
	if slices.Contains(rules, r) {
		return false, nil
	}
	if i := slices.IndexFunc(rules, r.Replaces); i >= 0 {
		return false, fmt.Errorf("%s already has a rule for %s, to %s", r.From, r.Name, rules[i].To)
	}
	return true, nil
}

// changeExposed is what c makes of the rules from endpoints. after has the
// objects after c.
func changeExposed(before []core.Rule, after *core.State, c core.Change) ([]core.Rule, error) {
	out := slices.DeleteFunc(before, func(r core.Rule) bool {
		return slices.Contains(c.RemoveRules, r) || slices.Contains(c.Remove, conf.Key{Kind: conf.KindBox, Name: r.To.Name})
	})
	for _, r := range c.AddRules {
		if r.From.Kind != core.KindEndpoint {
			continue
		}
		switch ok, err := isNew(out, r); {
		case err != nil:
			return nil, err
		case !ok:
			continue
		case !conf.ValidName(r.From.Name):
			return nil, fmt.Errorf("invalid endpoint name %q", r.From.Name)
		case r != core.Expose(r.From.Name, r.To.Name, r.Name, r.To.Port, r.Public):
			return nil, fmt.Errorf("%s can't have a rule to %s", r.From, r.To)
		case !conf.ValidName(r.Name):
			return nil, fmt.Errorf("invalid port name %q", r.Name)
		case r.To.Port < 1 || r.To.Port > 65535:
			return nil, fmt.Errorf("%s: need a port between 1 and 65535", r.Name)
		}
		if _, err := after.Box(r.To.Name); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b core.Rule) int {
		return cmp.Or(cmp.Compare(a.To.Name, b.To.Name), cmp.Compare(a.Name, b.Name), cmp.Compare(a.From.Name, b.From.Name))
	})
	return out, nil
}
