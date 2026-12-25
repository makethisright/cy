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
	"reflect"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/lease"
	"github.com/makethisright/cy/internal/proxy"
)

// Store is the database.
type Store struct{ db *sql.DB }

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

// Open opens the database at path. If there is none, it makes one (root's,
// 0600) with what old contains, or fails and keeps nothing.
func Open(path string, old Old) (*Store, error) {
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
	s := &Store{db}
	if err := s.tx(func(tx *sql.Tx) error { return create(tx, old) }); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func create(tx *sql.Tx, old Old) error {
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version > 2 {
		return fmt.Errorf("version %d is of a newer cyac", version)
	}
	if version < 1 {
		if _, err := tx.Exec(schema); err != nil {
			return err
		}
		if err := old.load(tx); err != nil {
			return err
		}
	}
	if version < 2 {
		if _, err := tx.Exec(requestsSchema + `PRAGMA user_version = 2`); err != nil {
			return err
		}
	}
	return nil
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

// Tenants lists the tenants, sorted.
func (s *Store) Tenants() (out []string, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		out, err = tenants(tx)
		return err
	})
	return out, err
}

func tenants(tx *sql.Tx) (out []string, err error) {
	err = each(tx, `SELECT name FROM tenants ORDER BY name`, func(r *sql.Rows) error {
		var name string
		err := r.Scan(&name)
		out = append(out, name)
		return err
	})
	return out, err
}

// AddTenant adds tenant name.
func (s *Store) AddTenant(name string) error {
	if !conf.ValidName(name) {
		return fmt.Errorf("invalid name %q", name)
	}
	return s.tx(func(tx *sql.Tx) error {
		all, err := tenants(tx)
		if err != nil {
			return err
		}
		if slices.Contains(all, name) {
			return fmt.Errorf("tenant %s already exists", name)
		}
		return addTenant(tx, name)
	})
}

func addTenant(tx *sql.Tx, name string) error {
	_, err := tx.Exec(`INSERT INTO tenants (name) VALUES (?) ON CONFLICT DO NOTHING`, name)
	return err
}

// RemoveTenant removes tenant name, which must have no objects.
func (s *Store) RemoveTenant(name string) error {
	if name == conf.DefaultTenant {
		return fmt.Errorf("tenant %s always exists", name)
	}
	return s.tx(func(tx *sql.Tx) error {
		objs, err := objects(tx)
		if err != nil {
			return err
		}
		var in []string
		for _, o := range objs {
			if conf.TenantOf(o.Name) == name {
				in = append(in, conf.Label(o.Kind, o.Name))
			}
		}
		if len(in) > 0 {
			return fmt.Errorf("tenant %s has %s", name, strings.Join(in, ", "))
		}
		res, err := tx.Exec(`DELETE FROM tenants WHERE name = ?`, name)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return fmt.Errorf("no tenant %q", name)
		}
		return nil
	})
}

// Objects lists every object, sorted by kind and name.
func (s *Store) Objects() (out []conf.Object, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		out, err = objects(tx)
		return err
	})
	return out, err
}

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
	if err := removeObject(tx, keyOf(o)); err != nil {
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

func removeObject(tx *sql.Tx, k Key) error {
	_, err := tx.Exec(`DELETE FROM objects WHERE kind = ? AND name = ?`, k.Kind, k.Name)
	return err
}

// Load returns the objects that can be used, with their leases, and why the
// others can't.
func (s *Store) Load() (c *conf.Config, probs []conf.Problem, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		objs, err := objects(tx)
		if err != nil {
			return err
		}
		c, probs = conf.Build(objs)
		held, err := leases(tx)
		held.Read(c)
		return err
	})
	return c, probs, err
}

// Live reports whether the owner of a lease still uses it, although it may
// be gone from the objects (see lease.Pools.Assign).
type Live func(kind, name string) bool

// Assign is Load that first gives every object its leases, and frees
// those that nothing uses.
func (s *Store) Assign(live Live) (c *conf.Config, probs []conf.Problem, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		objs, err := objects(tx)
		if err != nil {
			return err
		}
		c, probs = conf.Build(objs)
		return assign(tx, c, live)
	})
	return c, probs, err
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

// Key is what an object goes by.
type Key struct{ Kind, Name string }

func keyOf(o conf.Object) Key { return Key{o.Kind, o.Name} }

// Objects is every object, as a change sees and edits them (see
// Store.Change).
type Objects map[Key]conf.Object

// Get returns object kind/name.
func (objs Objects) Get(kind, name string) (conf.Object, error) {
	o, ok := objs[Key{kind, name}]
	if !ok {
		return o, fmt.Errorf("no %s", conf.Label(kind, name))
	}
	return o, nil
}

// Add adds o, which must not exist yet.
func (objs Objects) Add(o conf.Object) error {
	if _, ok := objs[keyOf(o)]; ok {
		return fmt.Errorf("%s already exists", conf.Label(o.Kind, o.Name))
	}
	objs[keyOf(o)] = o
	return nil
}

// Put replaces o.
func (objs Objects) Put(o conf.Object) { objs[keyOf(o)] = o }

// Remove removes object kind/name.
func (objs Objects) Remove(kind, name string) error {
	if _, err := objs.Get(kind, name); err != nil {
		return err
	}
	delete(objs, Key{kind, name})
	return nil
}

func (objs Objects) build() (*conf.Config, []conf.Problem) {
	return conf.Build(slices.SortedFunc(maps.Values(objs), func(a, b conf.Object) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	}))
}

// Change is what Store.Change did: the objects that can be used before and
// after it, with their leases, and why the others can't.
type Change struct {
	Before, After *conf.Config
	Problems      []conf.Problem
}

// Change saves what fn does to the objects, and gives them their leases. It
// saves nothing if fn fails, if an object that fn changed can't be used, or
// if another one no longer can.
func (s *Store) Change(live Live, fn func(Objects) error) (*Change, error) {
	return s.change(live, fn, nil)
}

// Check fails if Change would, but saves nothing.
func (s *Store) Check(live Live, fn func(Objects) error) error {
	ok := errors.New("ok")
	if _, err := s.change(live, fn, ok); err != ok {
		return err
	}
	return nil
}

// change is Change, except that end, if it isn't nil, is the error to undo
// everything with once it succeeded.
func (s *Store) change(live Live, fn func(Objects) error, end error) (*Change, error) {
	ch := &Change{}
	err := s.tx(func(tx *sql.Tx) error {
		list, err := objects(tx)
		if err != nil {
			return err
		}
		before := Objects{}
		for _, o := range list {
			before[keyOf(o)] = o
		}
		after := maps.Clone(before)
		if err := fn(after); err != nil {
			return err
		}
		changed := map[Key]bool{}
		for k, o := range after {
			if old, ok := before[k]; !ok || !reflect.DeepEqual(old, o) {
				changed[k] = true
			}
		}

		held, err := leases(tx)
		if err != nil {
			return err
		}
		var oldProbs []conf.Problem
		ch.Before, oldProbs = before.build()
		held.Read(ch.Before)
		ch.After, ch.Problems = after.build()
		for _, p := range ch.Problems {
			if changed[Key{p.Kind, p.Name}] {
				return p
			}
		}
		for _, p := range ch.Problems {
			if !slices.ContainsFunc(oldProbs, func(old conf.Problem) bool { return old.Kind == p.Kind && old.Name == p.Name }) {
				return fmt.Errorf("this would break %w", p)
			}
		}

		all, err := tenants(tx)
		if err != nil {
			return err
		}
		var goneBoxes []string
		for k := range before {
			if _, ok := after[k]; !ok {
				if err := removeObject(tx, k); err != nil {
					return err
				}
				if k.Kind == conf.KindBox {
					goneBoxes = append(goneBoxes, k.Name)
				}
			}
		}
		for k := range changed {
			if t := conf.TenantOf(k.Name); !slices.Contains(all, t) {
				return fmt.Errorf("no tenant %q", t)
			}
			if err := saveObject(tx, after[k]); err != nil {
				return err
			}
		}
		if err := forget(tx, ch.After, goneBoxes); err != nil {
			return err
		}
		return cmp.Or(assign(tx, ch.After, live), end)
	})
	if err != nil {
		return nil, err
	}
	return ch, nil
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
