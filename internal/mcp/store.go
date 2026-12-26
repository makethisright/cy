package mcp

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
	"github.com/makethisright/cradle/internal/sqlite"
)

// Store is the plugin's database: the requests, and which routes come from
// them.
type Store struct{ *sqlite.DB }

// schemaVersion counts the changes of the tables.
const schemaVersion = 1

const schema = `
CREATE TABLE requests (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	box     TEXT NOT NULL,     -- full name, as all below
	network TEXT NOT NULL,
	service TEXT NOT NULL,
	names   TEXT NOT NULL,     -- separated by spaces
	reason  TEXT NOT NULL,
	created INTEGER NOT NULL,  -- unix seconds
	status  TEXT NOT NULL,     -- see api.Request, or approving
	decided_by TEXT NOT NULL DEFAULT '',
	note    TEXT NOT NULL DEFAULT '',
	decided INTEGER            -- unix seconds; NULL: pending or approving
) STRICT;
CREATE TABLE approvals (  -- the routes that approved requests added
	network  TEXT NOT NULL,
	name     TEXT NOT NULL,
	service  TEXT NOT NULL,
	request  INTEGER NOT NULL,
	box      TEXT NOT NULL,
	approved_by TEXT NOT NULL,
	approved INTEGER NOT NULL,  -- unix seconds
	PRIMARY KEY (network, name)
) STRICT;
`

// approving is the status of a request whose routes may be saved already. The
// core saves those, so the two aren't saved at once. Everything but resume sees
// such a request as pending.
const approving = "approving"

// How many requests a box can have waiting, make in an hour, and keep once
// they are decided. Each one may cost a person's time.
const (
	maxPending  = 10
	maxPerHour  = 30
	keptDecided = 100
)

// errNoRequest is what an unknown request ID gets.
var errNoRequest = errors.New("no such request")

// OpenStore opens the database at path, or makes it.
func OpenStore(path string) (*Store, error) {
	db, err := sqlite.Open(path, schemaVersion, schema)
	if err != nil {
		return nil, err
	}
	return &Store{db}, nil
}

// addRequest saves r as a new, pending request.
func (s *Store) addRequest(r api.Request) (api.Request, error) {
	r.Created, r.Status = time.Now().Truncate(time.Second), api.Pending
	err := s.Tx(func(tx *sql.Tx) error {
		var pending, recent int
		if err := tx.QueryRow(`SELECT COUNT(*) FILTER (WHERE decided IS NULL), COUNT(*) FILTER (WHERE created > ?) FROM requests WHERE box = ?`,
			r.Created.Add(-time.Hour).Unix(), r.Box).Scan(&pending, &recent); err != nil {
			return err
		}
		switch {
		case pending >= maxPending:
			return fmt.Errorf("%d requests are still pending; wait for those", pending)
		case recent >= maxPerHour:
			return fmt.Errorf("%d requests in the last hour are too many; try again later", recent)
		}
		if _, err := tx.Exec(`DELETE FROM requests WHERE box = ?1 AND decided IS NOT NULL AND id NOT IN
			(SELECT id FROM requests WHERE box = ?1 AND decided IS NOT NULL ORDER BY id DESC LIMIT ?2)`, r.Box, keptDecided); err != nil {
			return err
		}
		return tx.QueryRow(`INSERT INTO requests (box, network, service, names, reason, created, status) VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			r.Box, r.Network, r.Service, strings.Join(r.Names, " "), r.Reason, r.Created.Unix(), r.Status).Scan(&r.ID)
	})
	return r, err
}

// requests lists the requests, newest first.
func (s *Store) requests() ([]api.Request, error) { return s.shown("TRUE") }

// request returns request id.
func (s *Store) request(id int64) (api.Request, error) {
	found, err := s.shown("id = ?", id)
	if err != nil {
		return api.Request{}, err
	}
	if len(found) == 0 {
		return api.Request{}, errNoRequest
	}
	return found[0], nil
}

// shown is requestsWhere, with those that are being approved as pending.
func (s *Store) shown(where string, args ...any) ([]api.Request, error) {
	out, err := s.requestsWhere(where, args...)
	for i := range out {
		if r := &out[i]; r.Status == approving {
			r.Status, r.By = api.Pending, ""
		}
	}
	return out, err
}

// approving lists the requests that are being approved, with who approves them.
func (s *Store) approving() ([]api.Request, error) {
	return s.requestsWhere("status = ?", approving)
}

func (s *Store) requestsWhere(where string, args ...any) (out []api.Request, err error) {
	err = s.Tx(func(tx *sql.Tx) error {
		return sqlite.Each(tx, `SELECT id, box, network, service, names, reason, created, status, decided_by, note, decided FROM requests WHERE `+where+` ORDER BY id DESC`,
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
	})
	return out, err
}

// deny makes pending request id denied.
func (s *Store) deny(id int64, by string) error {
	return s.update(id, `status = ?, decided_by = ?, note = '', decided = ? WHERE status = ?`,
		api.Denied, by, time.Now().Unix(), api.Pending)
}

// update sets columns of request id, which has to match set's condition.
func (s *Store) update(id int64, set string, args ...any) error {
	return s.Tx(func(tx *sql.Tx) error { return update(tx, id, set, args...) })
}

func update(tx *sql.Tx, id int64, set string, args ...any) error {
	n, err := sqlite.Exec(tx, `UPDATE requests SET `+set+` AND id = ?`, append(args, id)...)
	if err == nil && n == 0 {
		err = errNoRequest
	}
	return err
}

// startApproval notes who approves r, before its routes are saved: a route
// that is there without its approval couldn't be revoked on the page.
func (s *Store) startApproval(r api.Request, by string) error {
	return s.Tx(func(tx *sql.Tx) error {
		if err := update(tx, r.ID, `status = ?1, decided_by = ?, note = '' WHERE status IN (?, ?1)`, approving, by, api.Pending); err != nil {
			return err
		}
		for _, name := range r.Names {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO approvals (network, name, service, request, box, approved_by, approved) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				r.Network, name, r.Service, r.ID, r.Box, by, time.Now().Unix()); err != nil {
				return err
			}
		}
		return nil
	})
}

// finishApproval is for when the routes are saved. forget can have finished it
// already, or deleted it with its box.
func (s *Store) finishApproval(id int64) error {
	return s.Tx(func(tx *sql.Tx) error {
		_, err := tx.Exec(finish+`id = ?`, api.Approved, time.Now().Unix(), approving, id)
		return err
	})
}

const finish = `UPDATE requests SET status = ?, decided = ? WHERE status = ? AND `

// undoApproval is for when the routes can't be saved, because of why.
func (s *Store) undoApproval(id int64, why error) error {
	return s.Tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM approvals WHERE request = ?`, id); err != nil {
			return err
		}
		// Its box can be gone, and the request with it.
		_, err := tx.Exec(`UPDATE requests SET status = ?1, decided_by = '', note = ? WHERE id = ? AND status IN (?1, ?)`, api.Pending, why.Error(), id, approving)
		return err
	})
}

// approvals lists the routes that approved requests added. Those of a request
// that is being approved can be missing in the network.
func (s *Store) approvals() (out []api.Access, err error) {
	err = s.Tx(func(tx *sql.Tx) error {
		out, err = approvals(tx)
		return err
	})
	return out, err
}

func approvals(tx *sql.Tx) (out []api.Access, err error) {
	err = sqlite.Each(tx, `SELECT network, name, service, box, approved_by, approved FROM approvals ORDER BY network, name`, func(rows *sql.Rows) error {
		var a api.Access
		var approved int64
		err := rows.Scan(&a.Network, &a.Name, &a.Service, &a.Box, &a.By, &approved)
		a.Approved = time.Unix(approved, 0)
		out = append(out, a)
		return err
	})
	return out, err
}

// forget deletes the requests of boxes that ev removes, and the approvals whose
// route it removes, or whose request it removes before the route is saved.
func (s *Store) forget(ev *core.Event) error {
	var boxes []string
	for _, k := range ev.Remove {
		if k.Kind == conf.KindBox {
			boxes = append(boxes, k.Name)
		}
	}
	return s.Tx(func(tx *sql.Tx) error {
		all, err := approvals(tx)
		if err != nil {
			return err
		}
		for _, a := range all {
			r := routeRule(a.Network, a.Name, a.Service)
			saved := slices.Contains(ev.Before.Rules, r)
			if slices.Contains(ev.After.Rules, r) || !saved && !slices.Contains(boxes, a.Box) {
				continue
			}
			if saved { // so its request is approved, and resume must not add the route again
				if _, err := tx.Exec(finish+`id = (SELECT request FROM approvals WHERE network = ? AND name = ?)`,
					api.Approved, time.Now().Unix(), approving, a.Network, a.Name); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(`DELETE FROM approvals WHERE network = ? AND name = ?`, a.Network, a.Name); err != nil {
				return err
			}
		}
		for _, box := range boxes {
			if _, err := tx.Exec(`DELETE FROM requests WHERE box = ?`, box); err != nil {
				return err
			}
		}
		return nil
	})
}
