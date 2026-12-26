// Package token keeps the proxy's tokens: secrets that open exposed
// hosts, scoped to one named port, a box, or a whole tenant. The daemon
// holds them in sqlite; the proxy only ever gets their SHA-256.
//
// Secrets are stored as they are (Format "plain"), so the CLI can print
// them again. Format is there so they can be hashed later.
package token

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/makethisright/cradle/internal/proxy/auth"
)

// Token is a token and what it opens.
type Token struct {
	ID int64
	auth.Scope
	Endpoints []string // the ones that accept it; none for approving
	Secret    string
	Note      string
	Created   time.Time
	Expires   time.Time // zero: never
}

// Live reports whether t still works at now.
func (t Token) Live(now time.Time) bool {
	return t.Expires.IsZero() || now.Before(t.Expires)
}

// Store is the daemon's token database.
type Store struct{ db *sql.DB }

// schemaVersion is counted up with every change of the schema. Databases of
// another version aren't migrated.
const schemaVersion = 1

const schema = `CREATE TABLE tokens (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	tenant    TEXT NOT NULL,
	box       TEXT NOT NULL DEFAULT '',
	port      TEXT NOT NULL DEFAULT '',
	endpoints TEXT NOT NULL DEFAULT '', -- comma-separated
	secret    TEXT NOT NULL UNIQUE,
	format    TEXT NOT NULL,     -- how secret is stored: 'plain'
	note      TEXT NOT NULL DEFAULT '',
	created   INTEGER NOT NULL,  -- unix seconds
	expires   INTEGER,           -- unix seconds; NULL: never
	approve   INTEGER NOT NULL DEFAULT 0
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
	if err := create(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &Store{db}, nil
}

func create(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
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
	if _, err := tx.Exec(schema + fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

// Create saves t with a new ID and secret, as of now, and returns it.
func (s *Store) Create(t Token) (Token, error) {
	if t.Tenant == "" || t.Box == "" && t.Port != "" || t.Approve && t.Box != "" || t.Approve != (len(t.Endpoints) == 0) {
		return t, fmt.Errorf("bad token for %s at %q", t.Scope, t.Endpoints)
	}
	t.Secret = rand.Text()
	t.Endpoints = slices.Compact(slices.Sorted(slices.Values(t.Endpoints)))
	t.Created = time.Now().Truncate(time.Second)
	t.Expires = t.Expires.Truncate(time.Second)
	res, err := s.db.Exec(`INSERT INTO tokens (tenant, box, port, endpoints, secret, format, note, created, expires, approve) VALUES (?, ?, ?, ?, ?, 'plain', ?, ?, ?, ?)`,
		t.Tenant, t.Box, t.Port, strings.Join(t.Endpoints, ","), t.Secret, t.Note, t.Created.Unix(), unix(t.Expires), t.Approve)
	if err != nil {
		return t, err
	}
	t.ID, err = res.LastInsertId()
	return t, err
}

// List returns every token, expired ones too, oldest first.
func (s *Store) List() ([]Token, error) {
	rows, err := s.db.Query(`SELECT id, tenant, box, port, endpoints, secret, note, created, expires, approve FROM tokens ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ts []Token
	for rows.Next() {
		var t Token
		var endpoints string
		var created int64
		var expires sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Tenant, &t.Box, &t.Port, &endpoints, &t.Secret, &t.Note, &created, &expires, &t.Approve); err != nil {
			return nil, err
		}
		if endpoints != "" {
			t.Endpoints = strings.Split(endpoints, ",")
		}
		t.Created = time.Unix(created, 0)
		if expires.Valid {
			t.Expires = time.Unix(expires.Int64, 0)
		}
		ts = append(ts, t)
	}
	return ts, rows.Err()
}

// ErrNotFound is what Expire and Delete return for an ID they don't know.
var ErrNotFound = errors.New("no such token")

// Expire makes token id stop working at at (now, if zero), unless it
// already expires sooner: expiring never extends a token. It stays listed
// until deleted.
func (s *Store) Expire(id int64, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	return one(s.db.Exec(`UPDATE tokens SET expires = MIN(COALESCE(expires, ?1), ?1) WHERE id = ?2`, at.Unix(), id))
}

// DropPorts deletes box's port tokens for every port not in keep. Its box
// and tenant tokens stay.
func (s *Store) DropPorts(box string, keep []string) (int64, error) {
	q := `DELETE FROM tokens WHERE box = ? AND port != '' AND port NOT IN (` + strings.TrimSuffix(strings.Repeat("?,", len(keep)), ",") + `)`
	args := []any{box}
	for _, k := range keep {
		args = append(args, k)
	}
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DropBox deletes the tokens for box and for its ports.
func (s *Store) DropBox(box string) error {
	_, err := s.db.Exec(`DELETE FROM tokens WHERE box = ?`, box)
	return err
}

// Delete removes token id.
func (s *Store) Delete(id int64) error {
	return one(s.db.Exec(`DELETE FROM tokens WHERE id = ?`, id))
}

func one(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		err = ErrNotFound
	}
	return err
}

func unix(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Unix()
}
