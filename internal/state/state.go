// Package state is the daemon's database: the tenants, the objects they
// declare (see package conf), the numbers leased to those (see package
// lease), the ports that boxes expose, and the access that boxes requested.
// Only the daemon opens it.
package state

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/lease"
	"github.com/makethisright/cradle/internal/proxy"
)

// Store is the database.
type Store struct {
	db      *sql.DB
	version int64 // of the objects (see core.State); only a transaction may use it
}

const schema = `
CREATE TABLE tenants (
	name TEXT PRIMARY KEY
) STRICT;
CREATE TABLE objects (
	kind   TEXT NOT NULL,
	name   TEXT NOT NULL,  -- full name
	tenant TEXT NOT NULL REFERENCES tenants (name),
	PRIMARY KEY (kind, name)
) STRICT;
CREATE TABLE settings (
	kind     TEXT NOT NULL,
	name     TEXT NOT NULL,
	position INTEGER NOT NULL,
	key      TEXT NOT NULL,
	value    TEXT NOT NULL,
	PRIMARY KEY (kind, name, position),
	FOREIGN KEY (kind, name) REFERENCES objects (kind, name) ON DELETE CASCADE
) STRICT;
CREATE TABLE leases (
	pool   TEXT NOT NULL,
	number INTEGER NOT NULL,
	owner  TEXT,     -- <kind>/<full name>; NULL: free
	freed  INTEGER,  -- unix seconds
	PRIMARY KEY (pool, number),
	UNIQUE (pool, owner)
) STRICT;
CREATE TABLE exposed_ports (
	box    TEXT NOT NULL,  -- full name
	name   TEXT NOT NULL,
	port   INTEGER NOT NULL,
	public INTEGER NOT NULL,
	edges  TEXT NOT NULL,  -- comma-separated; empty: local
	PRIMARY KEY (box, name)
) STRICT;
`

// Open opens the database at path, making it (root's, 0600) if need be.
func Open(path string) (*Store, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, version: 1}
	if err := s.tx(create); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func create(tx *sql.Tx) error {
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0: // new
	case 1:
		return nil
	default:
		return fmt.Errorf("version %d is of a newer cradle", version)
	}
	if _, err := tx.Exec(schema + requestsSchema + `PRAGMA user_version = 1`); err != nil {
		return err
	}
	return addTenant(tx, conf.DefaultTenant)
}

func (s *Store) Close() error { return s.db.Close() }

// tx runs fn in a transaction, which its error undoes. fn must not use
// s.db: the transaction has its only connection.
func (s *Store) tx(fn func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // does nothing after Commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// each calls fn for every row that query returns.
func each(tx *sql.Tx, query string, fn func(*sql.Rows) error, args ...any) error {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// tenants lists the tenants, sorted.
func tenants(tx *sql.Tx) (out []string, err error) {
	err = each(tx, `SELECT name FROM tenants ORDER BY name`, func(r *sql.Rows) error {
		var name string
		err := r.Scan(&name)
		out = append(out, name)
		return err
	})
	return out, err
}

func addTenant(tx *sql.Tx, name string) error {
	_, err := tx.Exec(`INSERT INTO tenants (name) VALUES (?) ON CONFLICT DO NOTHING`, name)
	return err
}

// objects lists every object, sorted by kind and name.
func objects(tx *sql.Tx) (out []conf.Object, err error) {
	err = each(tx, `SELECT o.kind, o.name, s.key, s.value FROM objects o LEFT JOIN settings s USING (kind, name)
		ORDER BY o.kind, o.name, s.position`, func(r *sql.Rows) error {
		var kind, name string
		var key, value sql.NullString
		if err := r.Scan(&kind, &name, &key, &value); err != nil {
			return err
		}
		if n := len(out); n == 0 || out[n-1].Kind != kind || out[n-1].Name != name {
			out = append(out, conf.Object{Kind: kind, Name: name})
		}
		if o := &out[len(out)-1]; key.Valid {
			o.Settings = append(o.Settings, conf.Setting{Key: key.String, Value: value.String})
		}
		return nil
	})
	return out, err
}

func saveObject(tx *sql.Tx, o conf.Object) error {
	if err := removeObject(tx, o.Key()); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO objects (kind, name, tenant) VALUES (?, ?, ?)`, o.Kind, o.Name, conf.TenantOf(o.Name)); err != nil {
		return err
	}
	for i, st := range o.Settings {
		if _, err := tx.Exec(`INSERT INTO settings (kind, name, position, key, value) VALUES (?, ?, ?, ?, ?)`, o.Kind, o.Name, i, st.Key, st.Value); err != nil {
			return err
		}
	}
	return nil
}

func removeObject(tx *sql.Tx, k conf.Key) error {
	_, err := tx.Exec(`DELETE FROM objects WHERE kind = ? AND name = ?`, k.Kind, k.Name)
	return err
}

// Load returns what is saved.
func (s *Store) Load() (st *core.State, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		st, err = s.load(tx)
		return err
	})
	return st, err
}

func (s *Store) load(tx *sql.Tx) (*core.State, error) {
	st := &core.State{Version: s.version}
	var err error
	if st.Tenants, err = tenants(tx); err != nil {
		return nil, err
	}
	if st.Objects, err = objects(tx); err != nil {
		return nil, err
	}
	held, err := leases(tx)
	if err != nil {
		return nil, err
	}
	st.Config, st.Problems = conf.Build(st.Objects)
	held.Read(st.Config)
	return st, nil
}

// Live reports whether the owner of a lease still uses it, although it may
// be gone from the objects (see lease.Pools.Assign).
type Live func(kind, name string) bool

// Assign is Load that first gives every object its leases, and frees
// those that nothing uses.
func (s *Store) Assign(live Live) (st *core.State, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		if st, err = s.load(tx); err != nil {
			return err
		}
		return assign(tx, st.Config, live)
	})
	return st, err
}

func assign(tx *sql.Tx, c *conf.Config, live Live) error {
	before, err := leases(tx)
	if err != nil {
		return err
	}
	after := lease.Pools{}
	for pool, slots := range before {
		after[pool] = maps.Clone(slots)
	}
	if err := after.Assign(c, live); err != nil {
		return err
	}
	return saveLeases(tx, before, after)
}

func leases(tx *sql.Tx) (lease.Pools, error) {
	p := lease.Pools{}
	return p, each(tx, `SELECT pool, number, owner, freed FROM leases`, func(r *sql.Rows) error {
		var pool string
		var number int
		var owner sql.NullString
		var freed sql.NullInt64
		if err := r.Scan(&pool, &number, &owner, &freed); err != nil {
			return err
		}
		sl := lease.Slot{Owner: owner.String}
		if freed.Valid {
			sl.Freed = time.Unix(freed.Int64, 0)
		}
		if p[pool] == nil {
			p[pool] = map[int]lease.Slot{}
		}
		p[pool][number] = sl
		return nil
	})
}

// saveLeases saves the slots in after that before doesn't have. Freed ones
// go first, so that no owner has two.
func saveLeases(tx *sql.Tx, before, after lease.Pools) error {
	for _, free := range []bool{true, false} {
		for pool, slots := range after {
			for number, sl := range slots {
				if old, ok := before[pool][number]; ok && old == sl || (sl.Owner == "") != free {
					continue
				}
				var owner, freed any
				if free {
					freed = sl.Freed.Unix()
				} else {
					owner = sl.Owner
				}
				if _, err := tx.Exec(`INSERT INTO leases (pool, number, owner, freed) VALUES (?, ?, ?, ?)
					ON CONFLICT (pool, number) DO UPDATE SET owner = excluded.owner, freed = excluded.freed`, pool, number, owner, freed); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Change saves c, and gives the objects their leases. It saves nothing if an
// object that c changes can't be used, or if another one no longer can.
func (s *Store) Change(live Live, c core.Change) (*core.Event, error) {
	return s.change(live, c, nil)
}

// Check returns what Change would, but saves nothing.
func (s *Store) Check(live Live, c core.Change) (*core.Event, error) {
	undo := errors.New("undo")
	var ev *core.Event
	if _, err := s.change(live, c, func(_ *sql.Tx, e *core.Event) error { ev = e; return undo }); err != undo {
		return nil, err
	}
	return ev, nil
}

// change is Change, except that then, if it isn't nil, runs last in the same
// transaction. If it fails, nothing is saved.
func (s *Store) change(live Live, c core.Change, then func(*sql.Tx, *core.Event) error) (*core.Event, error) {
	ev := &core.Event{Change: c}
	err := s.tx(func(tx *sql.Tx) error {
		var err error
		if ev.Before, err = s.load(tx); err != nil {
			return err
		}
		if c.Version != 0 && c.Version != ev.Before.Version {
			return core.ErrChanged
		}
		if ev.After, err = changed(ev.Before, c); err != nil {
			return err
		}

		for _, name := range c.AddTenants {
			if err := addTenant(tx, name); err != nil {
				return err
			}
		}
		var goneBoxes []string
		for _, k := range c.Remove {
			if err := removeObject(tx, k); err != nil {
				return err
			}
			if k.Kind == conf.KindBox {
				goneBoxes = append(goneBoxes, k.Name)
			}
		}
		for _, o := range c.Put {
			if err := saveObject(tx, o); err != nil {
				return err
			}
		}
		if err := forget(tx, ev.After.Config, goneBoxes); err != nil {
			return err
		}
		for _, name := range c.RemoveTenants {
			if _, err := tx.Exec(`DELETE FROM tenants WHERE name = ?`, name); err != nil {
				return err
			}
		}
		if err := assign(tx, ev.After.Config, live); err != nil {
			return err
		}
		if then != nil {
			if err := then(tx, ev); err != nil {
				return err
			}
		}
		s.version = ev.After.Version
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ev, nil
}

// changed is the state after c, without the leases, or why c can't be made.
func changed(before *core.State, c core.Change) (*core.State, error) {
	after := &core.State{Version: before.Version + 1, Tenants: slices.Clone(before.Tenants)}
	for _, name := range c.AddTenants {
		if !conf.ValidName(name) {
			return nil, fmt.Errorf("invalid name %q", name)
		}
		if slices.Contains(after.Tenants, name) {
			return nil, fmt.Errorf("tenant %s already exists", name)
		}
		after.Tenants = append(after.Tenants, name)
	}
	slices.Sort(after.Tenants)

	objs := map[conf.Key]conf.Object{}
	for _, o := range before.Objects {
		objs[o.Key()] = o
	}
	for _, k := range c.Remove {
		if _, ok := objs[k]; !ok {
			return nil, fmt.Errorf("no %s", conf.Label(k.Kind, k.Name))
		}
		delete(objs, k)
	}
	for _, o := range c.Put {
		objs[o.Key()] = o
	}
	after.Objects = slices.SortedFunc(maps.Values(objs), func(a, b conf.Object) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	})
	after.Config, after.Problems = conf.Build(after.Objects)
	for _, o := range c.Put {
		if err := after.Problem(o.Kind, o.Name); err != nil {
			return nil, err
		}
		if err := after.HasTenant(conf.TenantOf(o.Name)); err != nil {
			return nil, err
		}
	}
	for _, p := range after.Problems {
		if before.Problem(p.Kind, p.Name) == nil {
			return nil, fmt.Errorf("this would break %w", p)
		}
	}

	for _, name := range c.RemoveTenants {
		if name == conf.DefaultTenant {
			return nil, fmt.Errorf("tenant %s always exists", name)
		}
		if err := after.HasTenant(name); err != nil {
			return nil, err
		}
		var in []string
		for _, o := range after.Objects {
			if conf.TenantOf(o.Name) == name {
				in = append(in, conf.Label(o.Kind, o.Name))
			}
		}
		if len(in) > 0 {
			return nil, fmt.Errorf("tenant %s has %s", name, strings.Join(in, ", "))
		}
		after.Tenants = slices.DeleteFunc(after.Tenants, func(t string) bool { return t == name })
	}
	return after, nil
}

// Exposed returns the exposed ports of each box, by full name.
func (s *Store) Exposed() (map[string]proxy.Route, error) {
	out := map[string]proxy.Route{}
	return out, s.tx(func(tx *sql.Tx) error {
		return each(tx, `SELECT box, name, port, public, edges FROM exposed_ports`, func(r *sql.Rows) error {
			var box, name, edges string
			var port int
			var public bool
			if err := r.Scan(&box, &name, &port, &public, &edges); err != nil {
				return err
			}
			rt := out[box]
			set(&rt.Ports, name, port)
			if public {
				set(&rt.Public, name, true)
			}
			if edges != "" {
				set(&rt.Edges, name, strings.Split(edges, ","))
			}
			out[box] = rt
			return nil
		})
	})
}

func set[V any](m *map[string]V, key string, v V) {
	if *m == nil {
		*m = map[string]V{}
	}
	(*m)[key] = v
}

// SaveExposed replaces the exposed ports of box. A nil r removes them.
func (s *Store) SaveExposed(box string, r *proxy.Route) error {
	return s.tx(func(tx *sql.Tx) error { return saveExposed(tx, box, r) })
}

func saveExposed(tx *sql.Tx, box string, r *proxy.Route) error {
	if !conf.ValidFullName(box) {
		return fmt.Errorf("invalid box name %q", box)
	}
	if _, err := tx.Exec(`DELETE FROM exposed_ports WHERE box = ?`, box); err != nil || r == nil {
		return err
	}
	for name, port := range r.Ports {
		if _, err := tx.Exec(`INSERT INTO exposed_ports (box, name, port, public, edges) VALUES (?, ?, ?, ?, ?)`,
			box, name, port, r.Public[name], strings.Join(r.Edges[name], ",")); err != nil {
			return err
		}
	}
	return nil
}
