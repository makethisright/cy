package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/credential"
	"github.com/makethisright/cy/internal/state"
	"github.com/makethisright/cy/internal/token"
)

// started makes units look started, each <kind>/<name>.
func started(t *testing.T, s *Server, units ...string) {
	t.Helper()
	if err := os.MkdirAll(s.Run.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, u := range units {
		kind, name, _ := strings.Cut(u, "/")
		if err := os.WriteFile(filepath.Join(s.Run.Dir, name+"."+kind+".json"), []byte("[]"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// refused calls the API and returns its error.
func refused(t *testing.T, s *Server, method, path string, in any) string {
	t.Helper()
	body, _ := json.Marshal(in)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(string(body))))
	if w.Code == http.StatusOK {
		t.Errorf("%s %s: accepted", method, path)
	}
	var e api.Error
	json.Unmarshal(w.Body.Bytes(), &e)
	return e.Error
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// cyac.target starts once per boot, and only then.
func TestSync(t *testing.T) {
	s := testServer(t)
	add(t, s, conf.KindNetwork, "out", "Route=default service:direct")
	f := fakeSystemctl(t)
	for _, want := range [][]string{{"daemon-reload", "start --no-block cyac.target"}, {"daemon-reload"}} {
		f.calls = nil
		if err := s.Sync(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(f.calls, want) {
			t.Errorf("systemctl %q, want %q", f.calls, want)
		}
	}
	for _, path := range []string{filepath.Join(s.Units, "cybox@a.service"), filepath.Join(s.Zones, "default.json")} {
		if !exists(path) {
			t.Errorf("no %s", path)
		}
	}
}

// Each change does no more to running routers and services than it needs.
func TestApply(t *testing.T) {
	const object, routes = "/v1/objects/", "/v1/objects/cynetwork/dev/routes"
	unit := func(settings ...string) []api.Setting {
		var out []api.Setting
		for _, s := range settings {
			k, v, _ := strings.Cut(s, "=")
			out = append(out, api.Setting{Key: k, Value: v})
		}
		return out
	}
	running := []string{"cynetwork/dev", "cyrouter/default"}
	for name, c := range map[string]struct {
		services []string // <name> <setting>,...
		routes   string   // of the network dev, separated by commas
		started  []string
		active   []string // the services' own units
		method   string
		path     string
		body     any
		want     []string // systemctl calls after daemon-reload
	}{
		"first route": {
			started: []string{"cynetwork/dev"},
			method:  "PUT", path: routes, body: api.Attach{Service: "direct"},
			want: []string{"start cyrouter@default.service"},
		},
		"first route, network stopped": {
			method: "PUT", path: routes, body: api.Attach{Service: "direct"},
		},
		"name to an exit": {
			routes:  "default service:direct",
			started: running,
			method:  "PUT", path: routes, body: api.Attach{Service: "direct", Names: []string{"a.com"}},
			want: []string{"reload cyrouter@default.service"},
		},
		"new service": {
			routes:  "default service:direct",
			started: running, active: []string{"api.service"},
			method: "POST", path: object + "cyservice/api", body: unit("Unit=api.service"),
			want: []string{"reload cyrouter@default.service", "restart api.service"},
		},
		"first route to a service": {
			services: []string{"api Unit=api.service"},
			routes:   "default service:direct",
			started:  running,
			method:   "PUT", path: routes, body: api.Attach{Service: "api"},
			want: []string{"reload cyrouter@default.service", "start cyattach@api.service"},
		},
		"another name to a service": {
			services: []string{"api Unit=api.service"},
			routes:   "api.cyac.internal service:api",
			started:  append(running, "cyns/api", "cyattach/api"),
			method:   "PUT", path: routes, body: api.Attach{Service: "api", Names: []string{"api.com"}},
			want: []string{"reload cyrouter@default.service", "restart cyattach@api.service"},
		},
		"new exit": {
			routes:  "default service:direct",
			started: running,
			method:  "POST", path: object + "cyservice/vpn", body: unit("Unit=vpn.service", "Exit=wg0"),
			want: []string{"restart cyrouter@default.service"},
		},
		"other units": {
			services: []string{"api Unit=api.service,Unit=log.service"},
			routes:   "api.cyac.internal service:api",
			started:  append(running, "cyns/api", "cyattach/api"),
			method:   "PATCH", path: object + "cyservice/api", body: api.Patch{"Unit": {"api.service"}},
			want: []string{"stop log.service", "restart cyns@api.service", "start cyattach@api.service"},
		},
		"another tenant": {
			routes:  "default service:direct",
			started: running,
			method:  "POST", path: object + "cynetwork/lab.acme", body: unit("Route=default service:direct"),
		},
		"box gone": {
			method: "DELETE", path: object + "cybox/a",
			want: []string{"stop cybox@a.service"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := testServer(t)
			addAcme(t, s)
			for _, sv := range c.services {
				name, settings, _ := strings.Cut(sv, " ")
				add(t, s, conf.KindService, name, strings.Split(settings, ",")...)
			}
			if c.routes != "" {
				mustCall(t, s.Handler(), "PATCH", object+"cynetwork/dev", api.Patch{"Route": strings.Split(c.routes, ",")}, nil)
			}
			if err := s.Sync(); err != nil {
				t.Fatal(err)
			}
			started(t, s, c.started...)
			f := fakeSystemctl(t)
			f.active = c.active
			mustCall(t, s.Handler(), c.method, c.path, c.body, nil)
			got := slices.DeleteFunc(f.calls, func(c string) bool { return c == "daemon-reload" })
			if !slices.Equal(got, c.want) {
				t.Errorf("systemctl %q, want %q", got, c.want)
			}
		})
	}
}

func TestObjects(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	const a = "/v1/objects/cybox/a"

	mustCall(t, h, "PATCH", a, api.Patch{"Memory": {"4G"}, "Env": {"A=1", "B=2"}, "Image": {"j"}}, nil)
	var o api.Object
	mustCall(t, h, "GET", a, nil, &o)
	want := []api.Setting{{Key: "Image", Value: "j"}, {Key: "Network", Value: "dev"}, {Key: "Env", Value: "A=1"}, {Key: "Env", Value: "B=2"}, {Key: "Memory", Value: "4G"}}
	if o.Kind != conf.KindBox || o.Name != "a" || o.Error != "" || !slices.Equal(o.Settings, want) {
		t.Errorf("got %+v, want settings %v", o, want)
	}
	mustCall(t, h, "PATCH", a, api.Patch{"Env": nil}, nil)
	if mustCall(t, h, "GET", a, nil, &o); len(o.Settings) != 3 {
		t.Errorf("Env wasn't removed: %+v", o)
	}
	var list []api.Object
	if mustCall(t, h, "GET", "/v1/objects/cybox?tenant=default", nil, &list); len(list) != 2 {
		t.Errorf("listed %+v", list)
	}

	for _, c := range []struct {
		method, path string
		body         any
		want         string
	}{
		{"POST", a, []api.Setting{{Key: "Network", Value: "dev"}}, "box a already exists"},
		{"POST", "/v1/objects/cybox/c", []api.Setting{{Key: "Network", Value: "nope"}}, "box c: "},
		{"POST", "/v1/objects/cybox/c.nope", []api.Setting{{Key: "Network", Value: "dev"}}, "box c.nope: "},
		{"POST", "/v1/objects/cynetwork/c.nope", nil, `no tenant "nope"`},
		{"POST", "/v1/objects/cyrouter/c", nil, "unknown kind"},
		{"PATCH", a, api.Patch{"Memory": {"lots"}}, "want a size"},
		{"PATCH", "/v1/objects/cybox/nope", api.Patch{}, "no box nope"},
		{"DELETE", "/v1/objects/cynetwork/dev", nil, "this would break box a"},
		{"DELETE", "/v1/objects/cynetwork/dev?purge=yes", nil, "only a box"},
		{"DELETE", "/v1/objects/cybox/nope", nil, "no box nope"},
		{"PUT", "/v1/objects/cynetwork/dev/routes", api.Attach{Service: "nope"}, "no service nope"},
		{"DELETE", "/v1/objects/cynetwork/dev/routes?service=direct", nil, "no route to service direct"},
	} {
		if got := refused(t, s, c.method, c.path, c.body); !strings.Contains(got, c.want) {
			t.Errorf("%s %s: %q, want %q", c.method, c.path, got, c.want)
		}
	}
}

func TestAttachDetach(t *testing.T) {
	s := testServer(t)
	add(t, s, conf.KindService, "api", "Unit=api.service")
	const path = "/v1/objects/cynetwork/dev/routes"
	mustCall(t, s.Handler(), "PUT", path, api.Attach{Service: "direct"}, nil)
	mustCall(t, s.Handler(), "PUT", path, api.Attach{Service: "api"}, nil)
	mustCall(t, s.Handler(), "PUT", path, api.Attach{Service: "api", Names: []string{"a.com", "b.com"}}, nil)
	mustCall(t, s.Handler(), "DELETE", path+"?service=api&name=a.com", nil, nil)
	var o api.Object
	mustCall(t, s.Handler(), "GET", "/v1/objects/cynetwork/dev", nil, &o)
	want := []api.Setting{{Key: "Route", Value: "default service:direct"}, {Key: "Route", Value: "api.cyac.internal service:api"}, {Key: "Route", Value: "b.com service:api"}}
	if !slices.Equal(o.Settings, want) {
		t.Errorf("got %+v, want %+v", o.Settings, want)
	}
}

// A change lists the running boxes that it doesn't reach.
func TestRestartNeeded(t *testing.T) {
	s := testServer(t)
	add(t, s, conf.KindNetwork, "lab")
	s.setState(conf.KindBox, "a", api.State{Phase: api.Running}, true)
	for _, c := range []struct {
		path  string
		patch api.Patch
		want  []string
	}{
		{"cybox/a", api.Patch{"Autostart": {"yes"}, "MemoryMin": {"512M"}}, nil},
		{"cybox/a", api.Patch{"CPU": {"2"}}, []string{"a"}},
		{"cybox/b", api.Patch{"CPU": {"2"}}, nil},
		{"cynetwork/lab", api.Patch{"Route": {"default service:direct"}}, nil},
		{"cynetwork/dev", api.Patch{"Route": {"default service:direct"}}, []string{"a"}},
		{"cynetwork/dev", api.Patch{"Route": {"default service:direct", "a.com service:direct"}}, nil},
		{"cynetwork/dev", api.Patch{"Egress": {"enforce"}}, []string{"a"}},
	} {
		var ch api.Changed
		mustCall(t, s.Handler(), "PATCH", "/v1/objects/"+c.path, c.patch, &ch)
		if !slices.Equal(ch.Restart, c.want) {
			t.Errorf("%s %v: restart %v, want %v", c.path, c.patch, ch.Restart, c.want)
		}
	}
}

func TestRemoveBox(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	s.Run.Dataset = "tank"
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	if err := os.WriteFile(filepath.Join(bin, "zfs"), []byte("#!/bin/sh\necho \"$*\" >> "+log+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	setUp := func(name string) {
		t.Helper()
		mustCall(t, h, "PUT", "/v1/boxes/"+name+"/route", api.Expose{Ports: map[string]int{"web": 80}}, nil)
		if err := s.Credentials.Set(credential.Scope{Tenant: "default", Box: name}, "ssh", []byte("x")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Tokens.Create(token.Scope{Tenant: "default", Box: name}, "", time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	left := func() (toks, creds int) {
		t.Helper()
		ts, err := s.Tokens.List()
		if err != nil {
			t.Fatal(err)
		}
		cs, err := s.Credentials.List("default")
		if err != nil {
			t.Fatal(err)
		}
		return len(ts), len(cs)
	}

	setUp("a")
	setUp("b")
	mustCall(t, h, "DELETE", "/v1/objects/cybox/b", nil, nil)
	if _, ok := exposed(t, s)["b"]; ok {
		t.Error("b is still exposed")
	}
	if toks, creds := left(); toks != 2 || creds != 2 {
		t.Errorf("without purge: %d tokens, %d credentials", toks, creds)
	}

	mustCall(t, h, "DELETE", "/v1/objects/cybox/a?purge=yes", nil, nil)
	if toks, creds := left(); toks != 1 || creds != 1 {
		t.Errorf("after purge: %d tokens, %d credentials", toks, creds)
	}
	if _, ok, _ := s.Credentials.For("default", "a", "ssh"); ok {
		t.Error("a's credential is left")
	}
	calls, _ := os.ReadFile(log)
	if strings.Contains(string(calls), "destroy -r tank/boxes/b") || !strings.Contains(string(calls), "destroy -r tank/boxes/a\n") {
		t.Errorf("zfs calls:\n%s", calls)
	}
}

func TestTenants(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	mustCall(t, h, "POST", "/v1/tenants/lab", nil, nil)
	var all []string
	if mustCall(t, h, "GET", "/v1/tenants", nil, &all); !slices.Equal(all, []string{"default", "lab"}) {
		t.Errorf("tenants %v", all)
	}
	if err := s.Credentials.Set(credential.Scope{Tenant: "lab"}, "key", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if got := refused(t, s, "DELETE", "/v1/tenants/lab", nil); got != "tenant lab still has credential key" {
		t.Errorf("got %q", got)
	}
	if err := s.Credentials.Remove(credential.Scope{Tenant: "lab"}, "key"); err != nil {
		t.Fatal(err)
	}
	tok, err := s.Tokens.Create(token.Scope{Tenant: "lab"}, "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if got := refused(t, s, "DELETE", "/v1/tenants/lab", nil); !strings.Contains(got, "still has token") {
		t.Errorf("got %q", got)
	}
	if err := s.Tokens.Delete(tok.ID); err != nil {
		t.Fatal(err)
	}
	mustCall(t, h, "DELETE", "/v1/tenants/lab", nil, nil)
	refused(t, s, "DELETE", "/v1/tenants/lab", nil)
}

// `cyac run` gets the objects with their leases, or why its own can't be
// used.
func TestUnitConfig(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "default"), 0o755); err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string]string{"api.cyservice": "[Service]\n", "dev.cynetwork": "[Network]\n", "a.cybox": "[Box]\nNetwork=dev\n"} {
		if err := os.WriteFile(filepath.Join(dir, "default", file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := state.Open(filepath.Join(dir, "state.db"), state.Old{Conf: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, _, err := st.Assign(nil); err != nil {
		t.Fatal(err)
	}
	s := &Server{State: st}
	var c conf.Config
	mustCall(t, s.Handler(), "GET", "/v1/units/cybox/a", nil, &c)
	if b := c.Boxes["a"]; b == nil || !b.Address.IsValid() || c.Networks["dev"] == nil {
		t.Errorf("got %+v", c)
	}
	for _, kind := range []string{"cyns", "cyattach", "cyservice"} {
		if got := refused(t, s, "GET", "/v1/units/"+kind+"/api", nil); got != "service api: needs Unit=" {
			t.Errorf("%s: %q", kind, got)
		}
	}
}
