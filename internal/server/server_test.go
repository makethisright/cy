package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/box"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/credential"
	"github.com/makethisright/cy/internal/driver"
	"github.com/makethisright/cy/internal/proxy"
	"github.com/makethisright/cy/internal/run"
	"github.com/makethisright/cy/internal/token"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	confDir := t.TempDir()
	os.MkdirAll(filepath.Join(confDir, "default"), 0o755)
	for name, content := range map[string]string{
		"default/dev.cynetwork": "[Network]\n",
		"default/a.cybox":       "[Box]\nImage=i\nNetwork=dev\n",
		"default/b.cybox":       "[Box]\nImage=i\nNetwork=dev\n",
	} {
		if err := os.WriteFile(filepath.Join(confDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store, err := token.Open(filepath.Join(t.TempDir(), "tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return &Server{
		Conf: confDir, Leases: t.TempDir(), Routes: filepath.Join(t.TempDir(), "routes"), Domain: "X.test", Tokens: store,
		Credentials: credential.Store{Dir: t.TempDir()},
		Run:         &run.Runner{State: t.TempDir()}, RoutesChanged: func() error { return nil },
	}
}

func startFakeBox(t *testing.T, rt driver.Runtime) *Server {
	t.Helper()
	s := testServer(t)
	s.Run.Runtimes = []driver.Runtime{rt}
	os.MkdirAll(filepath.Join(s.Run.State, "run", "a"), 0o755)
	os.WriteFile(filepath.Join(s.Run.State, "run", "a", "runtime"), []byte(rt.Name()), 0o644)
	return s
}

func writeImageRecord(t *testing.T, s *Server, name string, rec box.Record) string {
	t.Helper()
	dir := filepath.Join(s.Run.State, "disks", name)
	os.MkdirAll(dir, 0o755)
	data, _ := json.Marshal(rec)
	p := filepath.Join(dir, "image.json")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func call(t *testing.T, h http.Handler, method, path string, in, out any) int {
	t.Helper()
	var body bytes.Buffer
	if in != nil {
		json.NewEncoder(&body).Encode(in)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, &body))
	if out != nil && w.Code == 200 {
		if err := json.NewDecoder(w.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code
}

func mustCall(t *testing.T, h http.Handler, method, path string, in, out any) {
	t.Helper()
	if code := call(t, h, method, path, in, out); code != 200 {
		t.Fatalf("%s %s: status %d", method, path, code)
	}
}

func TestListTenant(t *testing.T) {
	s := testServer(t)
	os.MkdirAll(filepath.Join(s.Conf, "acme"), 0o755)
	os.WriteFile(filepath.Join(s.Conf, "acme", "dev.cynetwork"), []byte("[Network]\n"), 0o644)
	os.WriteFile(filepath.Join(s.Conf, "acme", "a.cybox"), []byte("[Box]\nImage=i\nNetwork=dev\n"), 0o644)
	for q, want := range map[string][]string{
		"":                {"a", "a.acme", "b"},
		"?tenant=acme":    {"a.acme"},
		"?tenant=default": {"a", "b"},
		"?tenant=none":    nil,
	} {
		var boxes []api.Box
		mustCall(t, s.Handler(), "GET", "/v1/boxes"+q, nil, &boxes)
		var got []string
		for _, b := range boxes {
			got = append(got, b.Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", q, got, want)
		}
	}
}

func TestTokens(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	for box, ports := range map[string]map[string]int{"a": {"web": 80, "api": 3000}, "b": {"web": 80}} {
		if _, err := s.addRoute(box, api.Expose{Ports: ports}); err != nil {
			t.Fatal(err)
		}
	}
	var e api.Exposed
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80, "api": 3000}}, &e); code != 200 || e.Hosts["web.a.x.test"].Tokens != 0 {
		t.Errorf("expose without tokens: %d %+v", code, e)
	}

	in := time.Now().Add(time.Hour)
	var port, box, tenant api.Token
	if call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Port: "web", Expires: in}, &port) != 200 ||
		call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Note: "phone"}, &box) != 200 ||
		call(t, h, "POST", "/v1/tokens", api.NewToken{Tenant: "default"}, &tenant) != 200 {
		t.Fatal("create")
	}
	if port.Secret == "" || port.Login != "https://x.test/__cyac/login?to=web.a.x.test&token="+port.Secret ||
		!slices.Equal(port.Hosts, []string{"https://web.a.x.test"}) || !port.Expires.Equal(in.Truncate(time.Second)) {
		t.Errorf("port token %+v", port)
	}
	if box.Login != "https://x.test/__cyac/login?token="+box.Secret || !slices.Equal(box.Hosts, []string{"https://api.a.x.test", "https://web.a.x.test"}) || box.Note != "phone" {
		t.Errorf("box token %+v", box)
	}
	if tenant.Tenant != conf.DefaultTenant || len(tenant.Hosts) != 3 {
		t.Errorf("tenant token %+v", tenant)
	}
	for _, bad := range []api.NewToken{
		{}, {Port: "web"}, {Box: "nope"}, {Box: "a", Port: "Not valid"}, {Tenant: "other"}, {Box: "a", Expires: time.Now().Add(-time.Hour)},
	} {
		if call(t, h, "POST", "/v1/tokens", bad, nil) == 200 {
			t.Errorf("made %+v", bad)
		}
	}
	if call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80, "api": 3000}}, &e); e.Hosts["web.a.x.test"].Tokens != 3 || e.Hosts["api.a.x.test"].Tokens != 2 {
		t.Errorf("expose counts %+v", e)
	}

	ids := func(q string) []int64 {
		var ts []api.Token
		if code := call(t, h, "GET", "/v1/tokens"+q, nil, &ts); code != 200 {
			t.Fatalf("ls%s: %d", q, code)
		}
		var ids []int64
		for _, t := range ts {
			ids = append(ids, t.ID)
		}
		return ids
	}
	all := []int64{port.ID, box.ID, tenant.ID}
	os.MkdirAll(filepath.Join(s.Conf, "acme"), 0o755)
	os.WriteFile(filepath.Join(s.Conf, "acme", "dev.cynetwork"), []byte("[Network]\n"), 0o644)
	os.WriteFile(filepath.Join(s.Conf, "acme", "a.cybox"), []byte("[Box]\nImage=i\nNetwork=dev\n"), 0o644)
	var other api.Token
	if call(t, h, "POST", "/v1/tokens", api.NewToken{Tenant: "acme"}, &other) != 200 {
		t.Fatal("create acme tenant token")
	}
	for q, want := range map[string][]int64{
		"":                {port.ID, box.ID, tenant.ID, other.ID},
		"?box=a":          all,
		"?box=a&port=web": all,
		"?box=a&port=api": {box.ID, tenant.ID},
		"?box=b":          {tenant.ID},
		"?box=a.acme":     {other.ID},
	} {
		if got := ids(q); !slices.Equal(got, want) {
			t.Errorf("ls%s: %v, want %v", q, got, want)
		}
	}
	if code := call(t, h, "DELETE", "/v1/tokens/"+strconv.FormatInt(other.ID, 10), nil, nil); code != 200 {
		t.Fatalf("delete acme token: %d", code)
	}

	if call(t, h, "POST", "/v1/tokens/"+itoa(box.ID)+"/expire", api.Expire{}, nil) != 200 ||
		call(t, h, "DELETE", "/v1/tokens/"+itoa(port.ID), nil, nil) != 200 {
		t.Fatal("expire, rm")
	}
	if call(t, h, "DELETE", "/v1/tokens/"+itoa(port.ID), nil, nil) == 200 || call(t, h, "DELETE", "/v1/tokens/x", nil, nil) == 200 {
		t.Error("removed what isn't there")
	}
	if got := ids(""); !slices.Equal(got, []int64{box.ID, tenant.ID}) {
		t.Errorf("after rm: %v", got)
	}
	if call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80, "api": 3000}}, &e); e.Hosts["web.a.x.test"].Tokens != 1 {
		t.Errorf("expired token counted: %+v", e)
	}

	// Unexposing a port drops its tokens; unexposing the box drops the
	// box's port tokens, and only those.
	var p2, p3 api.Token
	call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Port: "api"}, &p2)
	call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Port: "web"}, &p3)
	if code := call(t, h, "DELETE", "/v1/boxes/a/route?port=api", nil, nil); code != 200 {
		t.Fatalf("unexpose api: %d", code)
	}
	if got := ids(""); !slices.Equal(got, []int64{box.ID, tenant.ID, p3.ID}) {
		t.Errorf("after dropping api: %v", got)
	}
	if code := call(t, h, "DELETE", "/v1/boxes/a/route", nil, nil); code != 200 {
		t.Fatalf("unexpose: %d", code)
	}
	if got := ids(""); !slices.Equal(got, []int64{box.ID, tenant.ID}) {
		t.Errorf("after unexpose: %v", got)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// A stale report doesn't overwrite a newer one, and an error stays until
// the next start.
func TestSetState(t *testing.T) {
	s := &Server{Run: &run.Runner{State: t.TempDir()}}
	if st := s.state("cybox", "a"); st.Phase != api.Stopped {
		t.Errorf("unreported: %+v", st)
	}
	report := func(st api.State) { s.setState("cybox", "a", st, true) }
	report(api.State{Phase: api.Stopping, Op: api.OpCleanup, Error: "boom"})
	s.Recovered("cybox", "a", api.State{Phase: api.Running})
	report(api.State{Phase: api.Stopped})
	if st := s.state("cybox", "a"); st.Phase != api.Stopped || st.Error != "boom" {
		t.Errorf("after stop: %+v", st)
	}
	// Starting was skipped: the next start's first report is Running.
	report(api.State{Phase: api.Running})
	if st := s.state("cybox", "a"); st.Error != "" {
		t.Errorf("error outlived a start: %+v", st)
	}
}

// expose adds and changes ports and leaves the others alone; --public
// counts for every port it gives, and giving a port without it makes it
// private again. unexpose removes ports.
func TestExposeMerge(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	expose := func(public bool, ports map[string]int) {
		t.Helper()
		mustCall(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: ports, Public: public}, nil)
	}
	route := func() map[string]proxy.Route {
		t.Helper()
		routes, err := proxy.LoadRoutes(s.Routes)
		if err != nil {
			t.Fatal(err)
		}
		return routes
	}

	expose(true, map[string]int{"service-a": 8080, "service-b": 8081})
	expose(false, map[string]int{"service-a": 8080, "service-c": 8082})
	want := proxy.Route{Ports: map[string]int{"service-a": 8080, "service-b": 8081, "service-c": 8082}, Public: map[string]bool{"service-b": true}}
	if got := route()["a"]; !reflect.DeepEqual(got, want) {
		t.Errorf("after two exposes: %+v, want %+v", got, want)
	}
	var boxes []api.Box
	mustCall(t, h, "GET", "/v1/boxes", nil, &boxes)
	if len(boxes) == 0 || boxes[0].Route == nil || !slices.Equal(boxes[0].Route.Public, []string{"service-b.a.x.test"}) {
		t.Errorf("ls: %+v", boxes)
	}

	mustCall(t, h, "DELETE", "/v1/boxes/a/route?port=service-c", nil, nil)
	if code := call(t, h, "DELETE", "/v1/boxes/a/route?port=nope", nil, nil); code == 200 {
		t.Error("unexposed a port the route doesn't have")
	}
	expose(false, map[string]int{"service-b": 9000})
	want = proxy.Route{Ports: map[string]int{"service-a": 8080, "service-b": 9000}}
	if got := route()["a"]; !reflect.DeepEqual(got, want) {
		t.Errorf("after unexpose and re-expose: %+v, want %+v", got, want)
	}

	mustCall(t, h, "DELETE", "/v1/boxes/a/route?port=service-a&port=service-b", nil, nil)
	if _, ok := route()["a"]; ok {
		t.Error("route outlived its last port")
	}
}

// A box lists the credentials its image asks for, and whose it gets.
func TestCredentialSlots(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	var slots []api.CredentialSlot
	if code := call(t, h, "GET", "/v1/boxes/a/credentials", nil, &slots); code == 200 {
		t.Error("listed the slots of a box that was never seeded")
	}
	writeImageRecord(t, s, "a", box.Record{Name: "a", Defaults: box.Defaults{
		Credentials:     []string{"key", "ssh", "token"},
		CredentialAbout: map[string]string{"token": "joins the tailnet"},
	}})
	s.Credentials.Set(credential.Scope{Tenant: "default"}, "key", []byte("all"))
	s.Credentials.Set(credential.Scope{Tenant: "default", Box: "a"}, "ssh", []byte("a"))
	mustCall(t, h, "GET", "/v1/boxes/a/credentials", nil, &slots)
	want := []api.CredentialSlot{{Name: "key", From: "tenant"}, {Name: "ssh", From: "box"}, {Name: "token", About: "joins the tailnet"}}
	if !slices.Equal(slots, want) {
		t.Errorf("got %+v, want %+v", slots, want)
	}
	if code := call(t, h, "GET", "/v1/boxes/nope/credentials", nil, nil); code == 200 {
		t.Error("listed a box that doesn't exist")
	}
}
