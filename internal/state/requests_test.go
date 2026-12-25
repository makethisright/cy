package state

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/conf"
)

func request1(box string, names ...string) api.Request {
	return api.Request{Box: box, Network: conf.FullName("dev", conf.TenantOf(box)), Service: conf.FullName("direct", conf.TenantOf(box)), Names: names, Reason: "why"}
}

func addRequest(t *testing.T, s *Store, r api.Request) api.Request {
	t.Helper()
	r, err := s.AddRequest(r)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// setRoutes changes what the network name routes.
func setRoutes(t *testing.T, s *Store, name string, routes ...string) {
	t.Helper()
	if _, err := s.Change(none, func(objs Objects) error {
		o, err := objs.Get(conf.KindNetwork, name)
		o.Set("Route", routes...)
		objs.Put(o)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// A database of the first version gets the new tables and keeps the rest.
func TestVersion2(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	s, err := Open(path, oldIn(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddTenant("lab"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE requests; DROP TABLE approvals; DROP TABLE policies; PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for range 2 {
		if s, err = Open(path, oldIn(dir)); err != nil {
			t.Fatal(err)
		}
		if err := s.hasTables(); err != nil {
			t.Error(err)
		}
		if all, err := s.Tenants(); err != nil || len(all) != 2 {
			t.Errorf("tenants %v, %v", all, err)
		}
		s.Close()
	}
}

func (s *Store) hasTables() error {
	_, err1 := s.Requests()
	_, err2 := s.Approvals()
	_, err3 := s.Policy("lab")
	return errors.Join(err1, err2, err3)
}

func TestRequests(t *testing.T) {
	s := open(t, files)
	a := addRequest(t, s, request1("web", "a.com", "b.com"))
	b := addRequest(t, s, request1("web", "c.com"))
	if a.Status != api.Pending || b.ID <= a.ID {
		t.Fatalf("%+v, %+v", a, b)
	}
	if err := s.Annotate(b.ID, "ask someone"); err != nil {
		t.Fatal(err)
	}

	setRoutes(t, s, "dev", "default service:direct", "a.com service:direct", "b.com service:direct")
	got, err := s.Decide(a.ID, api.Approved, "me", "fine")
	if err != nil || got.Status != api.Approved || got.By != "me" || got.Note != "fine" || got.Decided.IsZero() {
		t.Errorf("%+v, %v", got, err)
	}
	if _, err := s.Decide(a.ID, api.Denied, "you", ""); !errors.Is(err, ErrNoRequest) {
		t.Errorf("decided twice: %v", err)
	}
	if err := s.Annotate(a.ID, "late"); err != nil {
		t.Fatal(err)
	}
	all, err := s.Requests()
	if err != nil || len(all) != 2 || all[0].ID != b.ID || all[0].Note != "ask someone" || all[1].Note != "fine" || len(all[1].Names) != 2 {
		t.Errorf("%+v, %v", all, err)
	}
	if ok, err := s.Approvals(); err != nil || len(ok) != 2 || ok[0].Name != "a.com" || ok[0].Box != "web" || ok[0].By != "me" || ok[0].Approved.IsZero() {
		t.Errorf("approvals %+v, %v", ok, err)
	}

	// An approval ends with its route, also if the name then goes to another
	// service.
	setRoutes(t, s, "dev", "default service:direct", "b.com service:direct")
	setRoutes(t, s, "dev", "default service:direct", "b.com service:direct", "a.com service:direct")
	if ok, _ := s.Approvals(); len(ok) != 1 || ok[0].Name != "b.com" {
		t.Errorf("approvals %+v", ok)
	}

	// The requests go with the box, and the approvals stay with the network.
	if _, err := s.Change(none, func(objs Objects) error { return objs.Remove(conf.KindBox, "web") }); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.Requests(); len(all) != 0 {
		t.Errorf("left %+v", all)
	}
	if ok, _ := s.Approvals(); len(ok) != 1 {
		t.Errorf("approvals %+v", ok)
	}
}

func TestRequestLimits(t *testing.T) {
	s := open(t, files)
	refused := func(want string) {
		t.Helper()
		if _, err := s.AddRequest(request1("web", "x.com")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
	for range maxPending {
		addRequest(t, s, request1("web", "x.com"))
	}
	refused("still pending")
	addRequest(t, s, request1("other", "x.com")) // has its own limit

	denyAll := func() {
		t.Helper()
		if _, err := s.db.Exec(`UPDATE requests SET status = 'denied' WHERE box = 'web'`); err != nil {
			t.Fatal(err)
		}
	}
	for range maxPerHour - maxPending {
		denyAll()
		addRequest(t, s, request1("web", "x.com"))
	}
	denyAll()
	refused("last hour")

	// Old decided ones are dropped, and only those.
	if _, err := s.db.Exec(`UPDATE requests SET created = 0;
		WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 200)
		INSERT INTO requests (tenant, box, network, service, names, reason, created, status)
		SELECT 'default', 'web', 'dev', 'direct', 'x.com', '', 0, 'denied' FROM n`); err != nil {
		t.Fatal(err)
	}
	addRequest(t, s, request1("web", "x.com"))
	if all, _ := s.Requests(); len(all) != keptDecided+2 {
		t.Errorf("%d requests, want %d", len(all), keptDecided+2)
	}
}

func TestPolicy(t *testing.T) {
	s := open(t, nil)
	if err := s.AddTenant("lab"); err != nil {
		t.Fatal(err)
	}
	if p, err := s.Policy("lab"); p != nil || err != nil {
		t.Errorf("%+v, %v", p, err)
	}
	for _, model := range []string{"a", "b"} {
		if err := s.SetPolicy("lab", &api.Policy{Model: model, Prompt: "rules"}); err != nil {
			t.Fatal(err)
		}
		if p, err := s.Policy("lab"); err != nil || p == nil || p.Model != model || p.Prompt != "rules" {
			t.Errorf("%+v, %v", p, err)
		}
	}
	// A later tenant of the same name doesn't get it.
	if err := s.RemoveTenant("lab"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTenant("lab"); err != nil {
		t.Fatal(err)
	}
	if p, err := s.Policy("lab"); p != nil || err != nil {
		t.Errorf("kept %+v, %v", p, err)
	}
	if s.SetPolicy("nope", &api.Policy{Model: "a", Prompt: "b"}) == nil {
		t.Error("a policy without a tenant")
	}
}
