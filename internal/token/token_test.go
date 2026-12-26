package token

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/proxy/auth"
)

func openTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tokens.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

// Tokens list with their secrets, expire and go away.
func TestStore(t *testing.T) {
	s, path := openTestStore(t)
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("store mode: %v %v", fi, err)
	}
	in := time.Now().Add(time.Hour)
	at := []string{"public", "local", "public"}
	tok, err := s.Create(Token{Scope: auth.Scope{Tenant: "default", Box: "b"}, Endpoints: at, Note: "phone", Expires: in})
	if err != nil || len(tok.Secret) < 20 || tok.ID == 0 {
		t.Fatalf("create: %+v %v", tok, err)
	}
	other, err := s.Create(Token{Scope: auth.Scope{Tenant: "default", Box: "b", Port: "pi"}, Endpoints: at[:1], Secret: "mine"})
	if err != nil || other.Secret == "mine" {
		t.Fatalf("create: %+v %v", other, err)
	}

	ts, err := s.List()
	if err != nil || len(ts) != 2 || ts[0].Note != "phone" || ts[0].Secret != tok.Secret || ts[1].Secret != other.Secret || !ts[0].Expires.Equal(in.Truncate(time.Second)) || !ts[1].Expires.IsZero() || ts[1].Port != "pi" {
		t.Fatalf("list: %+v %v", ts, err)
	}
	if !slices.Equal(ts[0].Endpoints, []string{"local", "public"}) || !slices.Equal(ts[1].Endpoints, []string{"public"}) {
		t.Errorf("endpoints %q and %q", ts[0].Endpoints, ts[1].Endpoints)
	}
	if !ts[0].Live(time.Now()) || ts[0].Live(in.Add(time.Second)) || !ts[1].Live(time.Now().AddDate(100, 0, 0)) {
		t.Error("live")
	}
	if err := s.Expire(ts[1].ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	// Expiring later never extends a token.
	if err := s.Expire(ts[1].ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ts[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ts[0].ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted twice: %v", err)
	}
	if err := s.Expire(99, time.Time{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired a token that isn't: %v", err)
	}
	ts, _ = s.List()
	if len(ts) != 1 || ts[0].Live(time.Now().Add(time.Second)) {
		t.Errorf("after expire and delete: %+v", ts)
	}
}

func TestCreate(t *testing.T) {
	s, _ := openTestStore(t)
	local := []string{"local"}
	for _, tk := range []Token{
		{Endpoints: local},
		{Scope: auth.Scope{Tenant: "default", Port: "pi"}, Endpoints: local},
		{Scope: auth.Scope{Tenant: "default", Box: "b"}},
		{Scope: auth.Scope{Tenant: "default", Box: "b", Approve: true}},
		{Scope: auth.Scope{Tenant: "default", Approve: true}, Endpoints: local},
	} {
		if _, err := s.Create(tk); err == nil {
			t.Errorf("made %+v", tk)
		}
	}
	if _, err := s.Create(Token{Scope: auth.Scope{Tenant: "default", Approve: true}}); err != nil {
		t.Error(err)
	}
	if ts, err := s.List(); err != nil || len(ts) != 1 || !ts[0].Approve || ts[0].Endpoints != nil {
		t.Errorf("%+v, %v", ts, err)
	}
}

// A database of another version is refused, and stays as it is.
func TestOtherVersion(t *testing.T) {
	for name, stmt := range map[string]string{
		"older": `CREATE TABLE tokens (id INTEGER PRIMARY KEY, edges TEXT)`,
		"newer": `CREATE TABLE tokens (id INTEGER PRIMARY KEY); PRAGMA user_version = 99`,
	} {
		path := filepath.Join(t.TempDir(), "tokens.db")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if s, err := Open(path); err == nil {
			s.Close()
			t.Errorf("opened an %s database", name)
		}
	}
}
