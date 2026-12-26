package state

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
)

const requestsSchema = `
CREATE TABLE requests (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	tenant  TEXT NOT NULL REFERENCES tenants (name) ON DELETE CASCADE,
	box     TEXT NOT NULL,     -- full name, as all below
	network TEXT NOT NULL,
	service TEXT NOT NULL,
	names   TEXT NOT NULL,     -- separated by spaces
	reason  TEXT NOT NULL,
	created INTEGER NOT NULL,  -- unix seconds
	status  TEXT NOT NULL,     -- see api.Request
	decided_by TEXT NOT NULL DEFAULT '',
	note    TEXT NOT NULL DEFAULT '',
	decided INTEGER            -- unix seconds; NULL: pending
) STRICT;
CREATE TABLE approvals (  -- the routes that approved requests added
	network  TEXT NOT NULL,
	name     TEXT NOT NULL,
	service  TEXT NOT NULL,
	tenant   TEXT NOT NULL REFERENCES tenants (name) ON DELETE CASCADE,
	box      TEXT NOT NULL,
	approved_by TEXT NOT NULL,
	approved INTEGER NOT NULL,  -- unix seconds
	PRIMARY KEY (network, name)
) STRICT;
CREATE TABLE policies (
	tenant TEXT PRIMARY KEY REFERENCES tenants (name) ON DELETE CASCADE,
	model  TEXT NOT NULL,
	prompt TEXT NOT NULL
) STRICT;
`

// How many requests a box can have waiting, make in an hour, and keep once
// they are decided. Each one may cost a call of the decision model, and a
// person's time.
const (
	maxPending  = 10
	maxPerHour  = 30
	keptDecided = 100
)

// ErrNoRequest is what an unknown request ID gets.
var ErrNoRequest = errors.New("no such request")

// AddRequest saves r as a new, pending request.
func (s *Store) AddRequest(r api.Request) (api.Request, error) {
	r.Created, r.Status = time.Now().Truncate(time.Second), api.Pending
	err := s.tx(func(tx *sql.Tx) error {
		var pending, recent int
		if err := tx.QueryRow(`SELECT COUNT(*) FILTER (WHERE status = ?), COUNT(*) FILTER (WHERE created > ?) FROM requests WHERE box = ?`,
			api.Pending, r.Created.Add(-time.Hour).Unix(), r.Box).Scan(&pending, &recent); err != nil {
			return err
		}
		switch {
		case pending >= maxPending:
			return fmt.Errorf("%d requests are still pending; wait for those", pending)
		case recent >= maxPerHour:
			return fmt.Errorf("%d requests in the last hour are too many; try again later", recent)
		}
		if _, err := tx.Exec(`DELETE FROM requests WHERE box = ?1 AND status != ?2 AND id NOT IN
			(SELECT id FROM requests WHERE box = ?1 AND status != ?2 ORDER BY id DESC LIMIT ?3)`, r.Box, api.Pending, keptDecided); err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT INTO requests (tenant, box, network, service, names, reason, created, status) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			conf.TenantOf(r.Box), r.Box, r.Network, r.Service, strings.Join(r.Names, " "), r.Reason, r.Created.Unix(), r.Status)
		if err != nil {
			return err
		}
		r.ID, err = res.LastInsertId()
		return err
	})
	return r, err
}

// Requests lists the requests, newest first.
func (s *Store) Requests() (out []api.Request, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		out, err = requests(tx, "")
		return err
	})
	return out, err
}

// Request returns request id.
func (s *Store) Request(id int64) (r api.Request, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		r, err = request(tx, id)
		return err
	})
	return r, err
}

func request(tx *sql.Tx, id int64) (api.Request, error) {
	found, err := requests(tx, "WHERE id = ?", id)
	if err != nil {
		return api.Request{}, err
	}
	if len(found) == 0 {
		return api.Request{}, ErrNoRequest
	}
	return found[0], nil
}

func requests(tx *sql.Tx, where string, args ...any) (out []api.Request, err error) {
	err = each(tx, `SELECT id, box, network, service, names, reason, created, status, decided_by, note, decided FROM requests `+where+` ORDER BY id DESC`,
		func(rows *sql.Rows) error {
			var r api.Request
			var names string
			var created int64
			var decided sql.NullInt64
			if err := rows.Scan(&r.ID, &r.Box, &r.Network, &r.Service, &names, &r.Reason, &created, &r.Status, &r.By, &r.Note, &decided); err != nil {
				return err
			}
			r.Names, r.Created = strings.Fields(names), time.Unix(created, 0)
			if decided.Valid {
				r.Decided = time.Unix(decided.Int64, 0)
			}
			out = append(out, r)
			return nil
		}, args...)
	return out, err
}

// Annotate saves why pending request id is still pending.
func (s *Store) Annotate(id int64, note string) error {
	return s.tx(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE requests SET note = ? WHERE id = ? AND status = ?`, note, id, api.Pending)
		return err
	})
}

// Deny makes pending request id denied.
func (s *Store) Deny(id int64, by, note string) error {
	return s.tx(func(tx *sql.Tx) error {
		_, err := decide(tx, id, api.Denied, by, note)
		return err
	})
}

// Approve makes pending request id approved, together with the change c, which
// adds its routes. They are recorded as its approvals.
func (s *Store) Approve(live Live, id int64, by, note string, c core.Change) (*core.Event, error) {
	return s.change(live, c, func(tx *sql.Tx, _ *core.Event) error {
		r, err := decide(tx, id, api.Approved, by, note)
		if err != nil {
			return err
		}
		for _, name := range r.Names {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO approvals (network, name, service, tenant, box, approved_by, approved) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				r.Network, name, r.Service, conf.TenantOf(r.Network), r.Box, by, r.Decided.Unix()); err != nil {
				return err
			}
		}
		return nil
	})
}

func decide(tx *sql.Tx, id int64, status, by, note string) (api.Request, error) {
	res, err := tx.Exec(`UPDATE requests SET status = ?, decided_by = ?, note = ?, decided = ? WHERE id = ? AND status = ?`,
		status, by, note, time.Now().Unix(), id, api.Pending)
	if err != nil {
		return api.Request{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return api.Request{}, err
	} else if n == 0 {
		return api.Request{}, ErrNoRequest
	}
	return request(tx, id)
}

// Approvals lists the routes that approved requests added, and that still
// exist.
func (s *Store) Approvals() (out []api.Access, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		out, err = approvals(tx)
		return err
	})
	return out, err
}

func approvals(tx *sql.Tx) (out []api.Access, err error) {
	err = each(tx, `SELECT network, name, service, box, approved_by, approved FROM approvals ORDER BY network, name`, func(rows *sql.Rows) error {
		var a api.Access
		var approved int64
		err := rows.Scan(&a.Network, &a.Name, &a.Service, &a.Box, &a.By, &approved)
		a.Approved = time.Unix(approved, 0)
		out = append(out, a)
		return err
	})
	return out, err
}

// forget deletes what the change to after leaves without its object: the
// approvals of routes that are gone, and the requests of box names in gone.
func forget(tx *sql.Tx, after *conf.Config, gone []string) error {
	all, err := approvals(tx)
	if err != nil {
		return err
	}
	for _, a := range all {
		if n := after.Networks[a.Network]; n != nil && slices.Contains(n.Routes, conf.Route{Name: a.Name, Service: a.Service}) {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM approvals WHERE network = ? AND name = ?`, a.Network, a.Name); err != nil {
			return err
		}
	}
	for _, box := range gone {
		if _, err := tx.Exec(`DELETE FROM requests WHERE box = ?`, box); err != nil {
			return err
		}
	}
	return nil
}

// Policy returns tenant's decision model, or nil if it has none.
func (s *Store) Policy(tenant string) (p *api.Policy, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		return each(tx, `SELECT model, prompt FROM policies WHERE tenant = ?`, func(rows *sql.Rows) error {
			p = &api.Policy{}
			return rows.Scan(&p.Model, &p.Prompt)
		}, tenant)
	})
	return p, err
}

// SetPolicy gives tenant decision model p, or none if p is nil.
func (s *Store) SetPolicy(tenant string, p *api.Policy) error {
	return s.tx(func(tx *sql.Tx) error {
		if p == nil {
			_, err := tx.Exec(`DELETE FROM policies WHERE tenant = ?`, tenant)
			return err
		}
		_, err := tx.Exec(`INSERT OR REPLACE INTO policies (tenant, model, prompt) VALUES (?, ?, ?)`, tenant, p.Model, p.Prompt)
		return err
	})
}
