package token

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestScope(t *testing.T) {
	tenant, box, port := Scope{Tenant: "default"}, Scope{Tenant: "default", Box: "b"}, Scope{Tenant: "default", Box: "b", Port: "pi"}
	for _, c := range []struct {
		s             Scope
		box, port     string
		tenantX, want bool
	}{
		{tenant, "a", "web", false, true},
		{tenant, "a", "web", true, false},
		{box, "b", "web", false, true},
		{box, "a", "web", false, false},
		{port, "b", "pi", false, true},
		{port, "b", "web", false, false},
		{port, "a", "pi", false, false},
		{Scope{Tenant: "default", Approve: true}, "a", "web", false, false},
	} {
		tn := "default"
		if c.tenantX {
			tn = "other"
		}
		if got := c.s.Covers(tn, c.box, c.port); got != c.want {
			t.Errorf("%v covers %s/%s/%s: %v", c.s, tn, c.box, c.port, got)
		}
	}
}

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
	tok, err := s.Create(Scope{Tenant: "default", Box: "b"}, "phone", in)
	if err != nil || len(tok.Secret) < 20 || tok.ID == 0 {
		t.Fatalf("create: %+v %v", tok, err)
	}
	if _, err := s.Add(Token{Scope: Scope{Tenant: "default", Box: "b", Port: "pi"}, Secret: "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(Token{Scope: Scope{Tenant: "default", Port: "pi"}, Secret: "x"}); err == nil {
		t.Error("added a port without a box")
	}
	if _, err := s.Add(Token{Scope: Scope{Tenant: "default"}, Secret: "old"}); err == nil {
		t.Error("added the same secret twice")
	}

	ts, err := s.List()
	if err != nil || len(ts) != 2 || ts[0].Note != "phone" || ts[0].Secret != tok.Secret || ts[1].Secret != "old" || !ts[0].Expires.Equal(in.Truncate(time.Second)) || !ts[1].Expires.IsZero() || ts[1].Port != "pi" {
		t.Fatalf("list: %+v %v", ts, err)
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

func TestEdges(t *testing.T) {
	s, _ := openTestStore(t)
	local, err := s.Create(Scope{Tenant: "default", Box: "b"}, "local", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	edge, err := s.Create(Scope{Tenant: "default", Box: "b", Edges: []string{"edge"}}, "edge", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	both, err := s.Create(Scope{Tenant: "default", Box: "b", Edges: []string{"local", "edge", "edge"}}, "both", time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	if !local.ForEdge("local") || local.ForEdge("edge") {
		t.Errorf("local token edges: %+v", local.Edges)
	}
	if edge.ForEdge("local") || !edge.ForEdge("edge") {
		t.Errorf("edge token edges: %+v", edge.Edges)
	}
	if !both.ForEdge("local") || !both.ForEdge("edge") {
		t.Errorf("both token edges: %+v", both.Edges)
	}

	ts, err := s.List()
	if err != nil || len(ts) != 3 {
		t.Fatalf("list: %+v %v", ts, err)
	}
	if len(ts[0].Edges) != 0 || len(ts[1].Edges) != 1 || ts[1].Edges[0] != "edge" || len(ts[2].Edges) != 2 {
		t.Errorf("persisted edges: %+v %+v %+v", ts[0].Edges, ts[1].Edges, ts[2].Edges)
	}
}

func TestApprove(t *testing.T) {
	s, _ := openTestStore(t)
	if _, err := s.Create(Scope{Tenant: "default", Approve: true}, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	for _, sc := range []Scope{{Tenant: "default", Box: "b", Approve: true}, {Tenant: "default", Edges: []string{"edge"}, Approve: true}} {
		if _, err := s.Create(sc, "", time.Time{}); err == nil {
			t.Errorf("made %+v", sc)
		}
	}
	if ts, err := s.List(); err != nil || len(ts) != 1 || !ts[0].Approve || ts[0].String() != "approver of tenant default" {
		t.Errorf("%+v, %v", ts, err)
	}
}

func TestMigrate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	// Simulate the first schema, then open with Open to verify migration.
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE tokens; CREATE TABLE tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		tenant TEXT NOT NULL,
		box TEXT NOT NULL DEFAULT '',
		port TEXT NOT NULL DEFAULT '',
		secret TEXT NOT NULL UNIQUE,
		format TEXT NOT NULL,
		note TEXT NOT NULL DEFAULT '',
		created INTEGER NOT NULL,
		expires INTEGER
	); INSERT INTO tokens (tenant, box, port, secret, format, note, created) VALUES ('default', 'b', '', 'sec', 'plain', '', 100);`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen migrated db: %v", err)
	}
	defer s.Close()
	ts, err := s.List()
	if err != nil || len(ts) != 1 || !ts[0].ForEdge("local") || ts[0].ForEdge("edge") || ts[0].Approve {
		t.Fatalf("migrated list: %+v %v", ts, err)
	}
}
