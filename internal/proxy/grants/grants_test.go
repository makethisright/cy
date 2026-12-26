package grants

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/auth/token"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tokens.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("store mode: %v %v", fi, err)
	}
	return s
}

func opens(box, port string) auth.Grant {
	return auth.Grant{Action: auth.Open, Endpoint: "local", Tenant: "default", Box: box, Port: port}
}

func list(t *testing.T, s *Store) ([]Token, []Grant) {
	t.Helper()
	toks, grants, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	return toks, grants
}

// The grants of a token end with it.
func TestTokens(t *testing.T) {
	s := openTestStore(t)
	in := time.Now().Add(time.Hour)
	tok, gs, err := s.CreateToken("phone", in, []auth.Grant{opens("b", ""), opens("c", "")})
	if err != nil || len(tok.Secret) < 20 || len(gs) != 2 {
		t.Fatalf("create: %+v %+v %v", tok, gs, err)
	}
	if _, _, err := s.CreateToken("", time.Time{}, nil); err == nil {
		t.Error("made a token without grants")
	}
	added, err := s.AddToToken(tok.ID, []auth.Grant{opens("d", "")})
	if err != nil {
		t.Fatal(err)
	}
	if !added[0].Expires.Equal(tok.Expires) {
		t.Errorf("the token ends at %s, and its grant at %s", tok.Expires, added[0].Expires)
	}
	if _, err := s.AddToToken(99, []auth.Grant{opens("d", "")}); !errors.Is(err, ErrNoToken) {
		t.Errorf("a grant for a token that isn't: %v", err)
	}

	toks, gs := list(t, s)
	if len(toks) != 1 || toks[0] != tok || !tok.Expires.Equal(in.Truncate(time.Second)) || tok.Identity != token.Identity(tok.Secret) || len(gs) != 3 {
		t.Fatalf("list: %+v %+v", toks, gs)
	}
	for _, g := range gs {
		if g.To != tok.Identity || !g.Expires.Equal(tok.Expires) || !auth.Live(g.Expires) {
			t.Errorf("%+v", g)
		}
	}

	// Expiring later never extends a token.
	for _, at := range []time.Time{time.Now().Add(-time.Second), time.Now().Add(time.Hour)} {
		if err := s.ExpireToken(tok.ID, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ExpireToken(99, time.Time{}); !errors.Is(err, ErrNoToken) {
		t.Errorf("expired a token that isn't: %v", err)
	}
	toks, gs = list(t, s)
	if auth.Live(toks[0].Expires) || auth.Live(gs[0].Expires) || auth.Live(gs[2].Expires) {
		t.Errorf("after expiring: %+v %+v", toks, gs)
	}

	if err := s.DeleteToken(tok.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteToken(tok.ID); !errors.Is(err, ErrNoToken) {
		t.Errorf("deleted twice: %v", err)
	}
	if toks, gs := list(t, s); len(toks)+len(gs) > 0 {
		t.Errorf("after deleting: %+v %+v", toks, gs)
	}
}

func TestGrants(t *testing.T) {
	s := openTestStore(t)
	alice := opens("b", "web")
	alice.To = "oidc:alice"
	first, err := s.Add([]auth.Grant{alice})
	if err != nil {
		t.Fatal(err)
	}
	alice.Expires = time.Now().Add(time.Hour).Truncate(time.Second)
	again, err := s.Add([]auth.Grant{alice})
	if err != nil || again[0].ID != first[0].ID || !again[0].Expires.Equal(alice.Expires) {
		t.Errorf("added again: %+v %v", again, err)
	}
	for _, bad := range []auth.Grant{
		opens("b", ""), // for nobody
		{To: "oidc:alice", Action: auth.Open, Endpoint: "local", Tenant: "default", Port: "web"},
		{To: "oidc:alice", Action: auth.Open, Endpoint: "local", Box: "b"},
	} {
		if _, err := s.Add([]auth.Grant{alice, bad}); err == nil {
			t.Errorf("added %+v", bad)
		}
	}

	// A token goes with its last grant.
	public := opens("b", "web")
	public.Endpoint = "public"
	port, _, err := s.CreateToken("", time.Time{}, []auth.Grant{opens("b", "web")})
	if err != nil {
		t.Fatal(err)
	}
	both, _, err := s.CreateToken("", time.Time{}, []auth.Grant{opens("b", "web"), public})
	if err != nil {
		t.Fatal(err)
	}
	box, _, err := s.CreateToken("", time.Time{}, []auth.Grant{opens("b", "")})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeletePort("local", "b", "web"); n != 3 || err != nil {
		t.Errorf("deleted %d grants for the port, %v", n, err)
	}
	if toks, gs := list(t, s); len(toks) != 2 || toks[0].ID != both.ID || toks[1].ID != box.ID || len(gs) != 2 {
		t.Errorf("without token %d: %+v %+v", port.ID, toks, gs)
	}
	if n, err := s.DeleteBox("b"); n != 2 || err != nil {
		t.Errorf("deleted %d grants for the box, %v", n, err)
	}
	if err := s.Delete(first[0].ID); !errors.Is(err, ErrNoGrant) {
		t.Errorf("deleted twice: %v", err)
	}
	if toks, gs := list(t, s); len(toks)+len(gs) > 0 {
		t.Errorf("after deleting: %+v %+v", toks, gs)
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
