// Package sqlite opens the daemon's databases.
package sqlite

import (
	"database/sql"
	"fmt"
	"os"

	_ "modernc.org/sqlite"
)

// DB is a database that only the daemon opens. It has one connection, so
// transactions wait for each other.
type DB struct{ db *sql.DB }

// Open opens the database at path, or makes it (root's, 0600) with schema. It
// refuses one of another version: databases aren't migrated.
func Open(path string, version int, schema string) (*DB, error) {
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
	d := &DB{db}
	if err := d.Tx(func(tx *sql.Tx) error { return create(tx, version, schema) }); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return d, nil
}

func create(tx *sql.Tx, version int, schema string) error {
	var have, tables int
	if err := tx.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version), (SELECT count(*) FROM sqlite_schema)`).Scan(&have, &tables); err != nil {
		return err
	}
	switch {
	case have == version:
		return nil
	case have > version:
		return fmt.Errorf("version %d is of a newer cradle", have)
	case tables > 0:
		return fmt.Errorf("version %d is of an older cradle, and isn't migrated: move the file away to start anew", have)
	}
	_, err := tx.Exec(schema + fmt.Sprintf(`PRAGMA user_version = %d`, version))
	return err
}

func (d *DB) Close() error { return d.db.Close() }

// Tx runs fn in a transaction, which its error undoes. fn must not call Tx,
// which would wait for it.
func (d *DB) Tx(fn func(*sql.Tx) error) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // does nothing after Commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Each calls fn for every row that query returns.
func Each(tx *sql.Tx, query string, fn func(*sql.Rows) error, args ...any) error {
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

// Exec returns how many rows query changed.
func Exec(tx *sql.Tx, query string, args ...any) (int64, error) {
	res, err := tx.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
