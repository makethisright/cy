package mcp

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
)

func openStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "requests.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func addRequest(t *testing.T, s *Store, box string, names ...string) api.Request {
	t.Helper()
	r, err := s.addRequest(api.Request{Box: box, Network: "dev", Service: "direct", Names: names, Reason: "why"})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRequests(t *testing.T) {
	s := openStore(t)
	a, b := addRequest(t, s, "web", "a.com", "b.com"), addRequest(t, s, "web", "c.com")
	if a.Status != api.Pending || b.ID <= a.ID {
		t.Fatalf("%+v, %+v", a, b)
	}
	if err := s.startApproval(api.Request{ID: 99, Names: []string{"x.com"}}, "me"); !errors.Is(err, errNoRequest) {
		t.Errorf("approved nothing: %v", err)
	}
	if err := s.startApproval(a, "me"); err != nil {
		t.Fatal(err)
	}
	if err := s.deny(a.ID, "you"); !errors.Is(err, errNoRequest) {
		t.Errorf("denied while it is approved: %v", err)
	}
	if err := s.finishApproval(a.ID); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{s.deny(a.ID, "you"), s.startApproval(a, "you")} {
		if !errors.Is(err, errNoRequest) {
			t.Errorf("changed a decided request: %v", err)
		}
	}
	all, err := s.requests()
	if err != nil || len(all) != 2 || all[0].ID != b.ID {
		t.Fatalf("%+v, %v", all, err)
	}
	if got := all[1]; got.Status != api.Approved || got.By != "me" || got.Decided.IsZero() || len(got.Names) != 2 {
		t.Errorf("%+v", got)
	}
	if ok, err := s.approvals(); err != nil || len(ok) != 2 || ok[0].Name != "a.com" || ok[0].Box != "web" || ok[0].By != "me" || ok[0].Approved.IsZero() {
		t.Errorf("approvals %+v, %v", ok, err)
	}
}

func TestRequestLimits(t *testing.T) {
	s := openStore(t)
	exec := func(query string) {
		t.Helper()
		if err := s.Tx(func(tx *sql.Tx) error { _, err := tx.Exec(query); return err }); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(want string) {
		t.Helper()
		if _, err := s.addRequest(api.Request{Box: "web", Names: []string{"x.com"}}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
	for range maxPending {
		addRequest(t, s, "web", "x.com")
	}
	refused("still pending")
	addRequest(t, s, "other", "x.com") // has its own limit

	const denyAll = `UPDATE requests SET status = 'denied', decided = 0 WHERE box = 'web'`
	for range maxPerHour - maxPending {
		exec(denyAll)
		addRequest(t, s, "web", "x.com")
	}
	exec(denyAll)
	refused("last hour")

	// Old decided ones are dropped, and only those.
	exec(`UPDATE requests SET created = 0;
		WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 200)
		INSERT INTO requests (box, network, service, names, reason, created, status, decided)
		SELECT 'web', 'dev', 'direct', 'x.com', '', 0, 'denied', 0 FROM n`)
	addRequest(t, s, "web", "x.com")
	if all, _ := s.requests(); len(all) != keptDecided+2 {
		t.Errorf("%d requests, want %d", len(all), keptDecided+2)
	}
}
