// Package grants keeps who may do what at the endpoints, and the tokens, in the
// daemon's sqlite database. The proxies only get the grants and the tokens'
// identities.
//
// Secrets are stored as they are, so that the CLI can print them again.
package grants

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	_ "modernc.org/sqlite"

	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/auth/token"
)

// Token is a secret, which has the grants to its Identity. It has at least one:
// a token is deleted with its last grant.
type Token struct {
	ID       int64
	Identity string // see token.Identity
	Secret   string
	Note     string
	Created  time.Time
	Expires  time.Time // zero: never
}

// Grant is a stored auth.Grant.
type Grant struct {
	ID int64
	auth.Grant
	Created time.Time
}

// Store is the database.
type Store struct{ db *sql.DB }

// schemaVersion is counted up with every change of the schema. Databases of
// another version aren't migrated.
const schemaVersion = 2

// Times are unix seconds, and expires is NULL for never.
const schema = `CREATE TABLE tokens (
	id       INTEGER PRIMARY KEY AUTOINCREMENT,
	identity TEXT NOT NULL UNIQUE,
	secret   TEXT NOT NULL,
	note     TEXT NOT NULL,
	created  INTEGER NOT NULL,
	expires  INTEGER
);
CREATE TABLE grants (
	id       INTEGER PRIMARY KEY AUTOINCREMENT,
	identity TEXT NOT NULL, -- or a group
	action   TEXT NOT NULL,
	endpoint TEXT NOT NULL,
	tenant   TEXT NOT NULL,
	box      TEXT NOT NULL, -- '': all of the tenant's
	port     TEXT NOT NULL, -- '': all of the box's
	created  INTEGER NOT NULL,
	expires  INTEGER,
	UNIQUE (identity, action, endpoint, tenant, box, port)
);`

// Open opens the store at path, making it (root's, 0600) if need be.
func Open(path string) (*Store, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one transaction at a time
	s := &Store{db}
	if err := s.tx(create); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func create(tx *sql.Tx) error {
	var version, tables int
	if err := tx.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version), (SELECT count(*) FROM sqlite_schema)`).Scan(&version, &tables); err != nil {
		return err
	}
	switch {
	case version == schemaVersion:
		return nil
	case version > schemaVersion:
		return fmt.Errorf("version %d is of a newer cradle", version)
	case tables > 0:
		return fmt.Errorf("version %d is of an older cradle, and isn't migrated: move the file away to start anew", version)
	}
	_, err := tx.Exec(schema + fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion))
	return err
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) tx(fn func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateToken makes a token with grants, whose To and Expires it sets.
func (s *Store) CreateToken(note string, expires time.Time, grants []auth.Grant) (Token, []Grant, error) {
	secret := token.NewSecret()
	t := Token{
		Identity: token.Identity(secret), Secret: secret, Note: note,
		Created: time.Now().Truncate(time.Second), Expires: expires.Truncate(time.Second),
	}
	if len(grants) == 0 {
		return t, nil, errors.New("a token needs a grant")
	}
	grants = slices.Clone(grants)
	for i := range grants {
		grants[i].To, grants[i].Expires = t.Identity, t.Expires
	}
	var out []Grant
	err := s.tx(func(tx *sql.Tx) error {
		err := tx.QueryRow(`INSERT INTO tokens (identity, secret, note, created, expires) VALUES (?, ?, ?, ?, ?) RETURNING id`,
			t.Identity, t.Secret, t.Note, t.Created.Unix(), unix(t.Expires)).Scan(&t.ID)
		if err != nil {
			return err
		}
		out, err = add(tx, grants)
		return err
	})
	return t, out, err
}

// Add saves grants to an identity that isn't a token's. One that is there
// already gets the new expiry.
func (s *Store) Add(grants []auth.Grant) (out []Grant, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		out, err = add(tx, grants)
		return err
	})
	return out, err
}

// AddToToken is Add for token id. The grants end with the token at the latest.
func (s *Store) AddToToken(id int64, grants []auth.Grant) (out []Grant, err error) {
	grants = slices.Clone(grants)
	err = s.tx(func(tx *sql.Tx) error {
		var identity string
		var ends sql.NullInt64
		err := tx.QueryRow(`SELECT identity, expires FROM tokens WHERE id = ?`, id).Scan(&identity, &ends)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoToken
		}
		if err != nil {
			return err
		}
		for i := range grants {
			g := &grants[i]
			g.To = identity
			if last := fromUnix(ends); !last.IsZero() && (g.Expires.IsZero() || g.Expires.After(last)) {
				g.Expires = last
			}
		}
		out, err = add(tx, grants)
		return err
	})
	return out, err
}

func add(tx *sql.Tx, grants []auth.Grant) (out []Grant, err error) {
	for _, g := range grants {
		added, err := addOne(tx, g)
		if err != nil {
			return nil, err
		}
		out = append(out, added)
	}
	return out, nil
}

func addOne(tx *sql.Tx, g auth.Grant) (Grant, error) {
	if g.To == "" || g.Action == "" || g.Endpoint == "" || g.Tenant == "" || g.Box == "" && g.Port != "" {
		return Grant{}, fmt.Errorf("bad grant %+v", g)
	}
	g.Expires = g.Expires.Truncate(time.Second)
	out := Grant{Grant: g}
	var created int64
	err := tx.QueryRow(`INSERT INTO grants (identity, action, endpoint, tenant, box, port, created, expires) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT DO UPDATE SET expires = excluded.expires RETURNING id, created`,
		g.To, g.Action, g.Endpoint, g.Tenant, g.Box, g.Port, time.Now().Unix(), unix(g.Expires)).Scan(&out.ID, &created)
	out.Created = time.Unix(created, 0)
	return out, err
}

// List returns every token and grant, expired ones too, oldest first.
func (s *Store) List() (toks []Token, grants []Grant, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		err := each(tx, `SELECT id, identity, secret, note, created, expires FROM tokens ORDER BY id`, func(rows *sql.Rows) error {
			var t Token
			var created int64
			var expires sql.NullInt64
			err := rows.Scan(&t.ID, &t.Identity, &t.Secret, &t.Note, &created, &expires)
			t.Created, t.Expires = time.Unix(created, 0), fromUnix(expires)
			toks = append(toks, t)
			return err
		})
		if err != nil {
			return err
		}
		return each(tx, `SELECT id, identity, action, endpoint, tenant, box, port, created, expires FROM grants ORDER BY id`, func(rows *sql.Rows) error {
			var g Grant
			var created int64
			var expires sql.NullInt64
			err := rows.Scan(&g.ID, &g.To, &g.Action, &g.Endpoint, &g.Tenant, &g.Box, &g.Port, &created, &expires)
			g.Created, g.Expires = time.Unix(created, 0), fromUnix(expires)
			grants = append(grants, g)
			return err
		})
	})
	return toks, grants, err
}

func each(tx *sql.Tx, query string, scan func(*sql.Rows) error) error {
	rows, err := tx.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

var (
	ErrNoToken = errors.New("no such token")
	ErrNoGrant = errors.New("no such grant")
)

// ExpireToken makes token id and its grants stop working at at (now, if zero),
// unless they already expire sooner: expiring never extends a token. It stays
// listed until deleted.
func (s *Store) ExpireToken(id int64, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	return s.tx(func(tx *sql.Tx) error {
		n, err := exec(tx, `UPDATE tokens SET expires = MIN(COALESCE(expires, ?1), ?1) WHERE id = ?2`, at.Unix(), id)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNoToken
		}
		_, err = exec(tx, `UPDATE grants SET expires = MIN(COALESCE(expires, ?1), ?1) WHERE identity = (SELECT identity FROM tokens WHERE id = ?2)`, at.Unix(), id)
		return err
	})
}

// DeleteToken deletes token id and its grants.
func (s *Store) DeleteToken(id int64) error {
	n, err := s.delete(`identity = (SELECT identity FROM tokens WHERE id = ?)`, id)
	if err == nil && n == 0 {
		err = ErrNoToken
	}
	return err
}

// Delete deletes grant id.
func (s *Store) Delete(id int64) error {
	n, err := s.delete(`id = ?`, id)
	if err == nil && n == 0 {
		err = ErrNoGrant
	}
	return err
}

// DeletePort deletes the grants for port of box at endpoint, but not those for
// the whole box or tenant.
func (s *Store) DeletePort(endpoint, box, port string) (n int64, err error) {
	return s.delete(`endpoint = ? AND box = ? AND port = ?`, endpoint, box, port)
}

// DeleteBox deletes the grants for box and for its ports.
func (s *Store) DeleteBox(box string) (n int64, err error) {
	return s.delete(`box = ?`, box)
}

// delete deletes the grants that match where, and the tokens that have none
// left.
func (s *Store) delete(where string, args ...any) (n int64, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		if n, err = exec(tx, `DELETE FROM grants WHERE `+where, args...); err != nil {
			return err
		}
		_, err := exec(tx, `DELETE FROM tokens WHERE identity NOT IN (SELECT identity FROM grants)`)
		return err
	})
	return n, err
}

func exec(tx *sql.Tx, query string, args ...any) (int64, error) {
	res, err := tx.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func unix(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Unix()
}

func fromUnix(s sql.NullInt64) time.Time {
	if !s.Valid {
		return time.Time{}
	}
	return time.Unix(s.Int64, 0)
}
