package sqlite

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	const schema = `CREATE TABLE a (n INTEGER); INSERT INTO a VALUES (1);`
	db, err := Open(path, 2, schema)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", fi, err)
	}
	db.Close()

	// A database is only made once, and one of another version is refused.
	for version, want := range map[int]string{1: "newer cradle", 2: "", 3: "older cradle"} {
		db, err := Open(path, version, schema)
		if want != "" {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("version %d: %v, want %q", version, err, want)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		var rows int
		if err := db.Tx(func(tx *sql.Tx) error { return tx.QueryRow(`SELECT count(*) FROM a`).Scan(&rows) }); err != nil || rows != 1 {
			t.Errorf("%d rows, %v", rows, err)
		}
		db.Close()
	}

	// So is one from before versions were counted.
	old := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE a (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if _, err := Open(old, 1, schema); err == nil || !strings.Contains(err.Error(), "older cradle") {
		t.Errorf("without a version: %v", err)
	}
}
