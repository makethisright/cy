package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/state"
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
	handler(s).ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(string(body))))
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

// cradle.target starts once per boot, and only then.
func TestSync(t *testing.T) {
	s := testServer(t)
	add(t, s, conf.KindNetwork, "out", "Route=default service:direct")
	f := fakeSystemctl(s)
	for _, want := range [][]string{{"daemon-reload", "start --no-block cradle.target"}, {"daemon-reload"}} {
		f.calls = nil
		if err := s.Objects.Sync(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(f.calls, want) {
			t.Errorf("systemctl %q, want %q", f.calls, want)
		}
	}
	for _, path := range []string{filepath.Join(s.Objects.Units, "cradle-box@a.service"), filepath.Join(s.Objects.Zones, "default.json")} {
		if !exists(path) {
			t.Errorf("no %s", path)
		}
	}
}

// Each change does no more to running routers and services than it needs.
func TestApply(t *testing.T) {
	const object, routes = "/v1/objects/", "/v1/objects/network/dev/routes"
	unit := func(settings ...string) []api.Setting {
		var out []api.Setting
		for _, s := range settings {
			k, v, _ := strings.Cut(s, "=")
			out = append(out, api.Setting{Key: k, Value: v})
		}
		return out
	}
	running := []string{"network/dev", "router/default"}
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
			started: []string{"network/dev"},
			method:  "PUT", path: routes, body: api.Attach{Service: "direct"},
			want: []string{"start cradle-router@default.service"},
		},
		"first route, network stopped": {
			method: "PUT", path: routes, body: api.Attach{Service: "direct"},
		},
		"name to an exit": {
			routes:  "default service:direct",
			started: running,
			method:  "PUT", path: routes, body: api.Attach{Service: "direct", Names: []string{"a.com"}},
			want: []string{"reload cradle-router@default.service"},
		},
		"new service": {
			routes:  "default service:direct",
			started: running, active: []string{"api.service"},
			method: "POST", path: object + "service/api", body: unit("Unit=api.service"),
			want: []string{"reload cradle-router@default.service", "restart api.service"},
		},
		"first route to a service": {
			services: []string{"api Unit=api.service"},
			routes:   "default service:direct",
			started:  running,
			method:   "PUT", path: routes, body: api.Attach{Service: "api"},
			want: []string{"reload cradle-router@default.service", "start cradle-attach@api.service"},
		},
		"another name to a service": {
			services: []string{"api Unit=api.service"},
			routes:   "api.cyac.internal service:api",
			started:  append(running, "netns/api", "attach/api"),
			method:   "PUT", path: routes, body: api.Attach{Service: "api", Names: []string{"api.com"}},
			want: []string{"reload cradle-router@default.service", "restart cradle-attach@api.service"},
		},
		"new exit": {
			routes:  "default service:direct",
			started: running,
			method:  "POST", path: object + "service/vpn", body: unit("Unit=vpn.service", "Exit=wg0"),
			want: []string{"restart cradle-router@default.service"},
		},
		"other units": {
			services: []string{"api Unit=api.service,Unit=log.service"},
			routes:   "api.cyac.internal service:api",
			started:  append(running, "netns/api", "attach/api"),
			method:   "PATCH", path: object + "service/api", body: api.Patch{"Unit": {"api.service"}},
			want: []string{"stop log.service", "restart cradle-netns@api.service", "start cradle-attach@api.service"},
		},
		"other setting of a prefab": {
			services: []string{"api Type=echo,Text=a"},
			routes:   "api.cyac.internal service:api",
			started:  append(running, "netns/api", "attach/api"), active: []string{"cradle-service@api.service"},
			method: "PATCH", path: object + "service/api", body: api.Patch{"Text": {"b"}},
			want: []string{"restart cradle-service@api.service", "start cradle-attach@api.service"},
		},
		"prefab instead of units": {
			services: []string{"api Unit=api.service"},
			routes:   "api.cyac.internal service:api",
			started:  append(running, "netns/api", "attach/api"),
			method:   "PATCH", path: object + "service/api", body: api.Patch{"Unit": nil, "Type": {"echo"}},
			want: []string{"stop api.service", "restart cradle-netns@api.service", "start cradle-attach@api.service"},
		},
		"prefab gone": {
			services: []string{"api Type=echo"},
			routes:   "default service:direct",
			method:   "DELETE", path: object + "service/api",
			want: []string{"stop cradle-attach@api.service cradle-netns@api.service cradle-service@api.service"},
		},
		"another tenant": {
			routes:  "default service:direct",
			started: running,
			method:  "POST", path: object + "network/lab.acme", body: unit("Route=default service:direct"),
		},
		"box gone": {
			method: "DELETE", path: object + "box/a",
			want: []string{"stop cradle-box@a.service"},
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
				mustCall(t, handler(s), "PATCH", object+"network/dev", api.Patch{"Route": strings.Split(c.routes, ",")}, nil)
			}
			if err := s.Objects.Sync(); err != nil {
				t.Fatal(err)
			}
			started(t, s, c.started...)
			f := fakeSystemctl(s)
			f.active = c.active
			mustCall(t, handler(s), c.method, c.path, c.body, nil)
			got := slices.DeleteFunc(f.calls, func(c string) bool { return c == "daemon-reload" })
			if !slices.Equal(got, c.want) {
				t.Errorf("systemctl %q, want %q", got, c.want)
			}
		})
	}
}

func TestObjects(t *testing.T) {
	s := testServer(t)
	h := handler(s)
	const a = "/v1/objects/box/a"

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
	if mustCall(t, h, "GET", "/v1/objects/box?tenant=default", nil, &list); len(list) != 2 {
		t.Errorf("listed %+v", list)
	}

	for _, c := range []struct {
		method, path string
		body         any
		want         string
	}{
		{"POST", a, []api.Setting{{Key: "Network", Value: "dev"}}, "box a already exists"},
		{"POST", "/v1/objects/box/c", []api.Setting{{Key: "Network", Value: "nope"}}, "box c: "},
		{"POST", "/v1/objects/box/c.nope", []api.Setting{{Key: "Network", Value: "dev"}}, "box c.nope: "},
		{"POST", "/v1/objects/network/c.nope", nil, `no tenant "nope"`},
		{"POST", "/v1/objects/router/c", nil, "unknown kind"},
		{"PATCH", a, api.Patch{"Memory": {"lots"}}, "want a size"},
		{"PATCH", "/v1/objects/box/nope", api.Patch{}, "no box nope"},
		{"DELETE", "/v1/objects/network/dev", nil, "this would break box a"},
		{"DELETE", "/v1/objects/network/dev?purge=yes", nil, "only a box"},
		{"DELETE", "/v1/objects/box/nope", nil, "no box nope"},
		{"PUT", "/v1/objects/network/dev/routes", api.Attach{Service: "nope"}, "no service nope"},
		{"DELETE", "/v1/objects/network/dev/routes?service=direct", nil, "no route to service direct"},
	} {
		if got := refused(t, s, c.method, c.path, c.body); !strings.Contains(got, c.want) {
			t.Errorf("%s %s: %q, want %q", c.method, c.path, got, c.want)
		}
	}
}

func TestRestartService(t *testing.T) {
	s := testServer(t)
	add(t, s, conf.KindService, "prefab", "Type=echo")
	add(t, s, conf.KindService, "own", "Unit=a.service", "Unit=b.service")
	add(t, s, conf.KindService, "lan", "Kind=direct")
	f := fakeSystemctl(s)
	mustCall(t, handler(s), "POST", "/v1/objects/service/prefab/restart", nil, nil)
	mustCall(t, handler(s), "POST", "/v1/objects/service/own/restart", nil, nil)
	if want := []string{"restart cradle-service@prefab.service", "restart a.service b.service"}; !slices.Equal(f.calls, want) {
		t.Errorf("systemctl %q, want %q", f.calls, want)
	}
	for name, want := range map[string]string{"lan": "nothing to restart", "nope": "no service nope"} {
		if got := refused(t, s, "POST", "/v1/objects/service/"+name+"/restart", nil); !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

func TestServiceUnits(t *testing.T) {
	s := testServer(t)
	save(t, s, core.Change{AddTenants: []string{"acme"}})
	add(t, s, conf.KindService, "prefab", "Type=echo")
	add(t, s, conf.KindService, "own", "Unit=a.service", "Unit=b.service")
	add(t, s, conf.KindService, "lan", "Kind=direct")
	add(t, s, conf.KindService, "other.acme", "Type=echo")
	s.Objects.States = func(units ...string) (out []string, err error) {
		for _, u := range units {
			out = append(out, "is "+u)
		}
		return out, nil
	}
	got, err := s.Objects.ServiceUnits(conf.DefaultTenant)
	want := map[string][]core.Unit{
		"prefab": {{Name: "cradle-service@prefab.service", State: "is cradle-service@prefab.service"}},
		"own":    {{Name: "a.service", State: "is a.service"}, {Name: "b.service", State: "is b.service"}},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v, %v; want %v", got, err, want)
	}
}

// Without wait, systemd does it in the background.
func TestBoxUnits(t *testing.T) {
	s := testServer(t)
	f := fakeSystemctl(s)
	for _, path := range []string{"start", "stop", "restart"} {
		mustCall(t, handler(s), "POST", "/v1/boxes/a/"+path, nil, nil)
	}
	if err := errors.Join(s.Boxes.Start("a", false), s.Boxes.Stop("a", false), s.Boxes.Restart("a", false)); err != nil {
		t.Error(err)
	}
	const unit = " cradle-box@a.service"
	want := []string{"start" + unit, "stop" + unit, "restart" + unit, "start --no-block" + unit, "stop --no-block" + unit, "restart --no-block" + unit}
	if !slices.Equal(f.calls, want) {
		t.Errorf("systemctl %q, want %q", f.calls, want)
	}
	if err := s.Boxes.Start("nope", false); err == nil || len(f.calls) != len(want) {
		t.Errorf("started a box that isn't there: %v, %q", err, f.calls)
	}
}

func TestAttachDetach(t *testing.T) {
	s := testServer(t)
	add(t, s, conf.KindService, "api", "Unit=api.service")
	const path = "/v1/objects/network/dev/routes"
	mustCall(t, handler(s), "PUT", path, api.Attach{Service: "direct"}, nil)
	mustCall(t, handler(s), "PUT", path, api.Attach{Service: "api"}, nil)
	mustCall(t, handler(s), "PUT", path, api.Attach{Service: "api", Names: []string{"a.com", "b.com"}}, nil)
	mustCall(t, handler(s), "DELETE", path+"?service=api&name=a.com", nil, nil)
	var o api.Object
	mustCall(t, handler(s), "GET", "/v1/objects/network/dev", nil, &o)
	want := []api.Setting{{Key: "Route", Value: "default service:direct"}, {Key: "Route", Value: "api.cyac.internal service:api"}, {Key: "Route", Value: "b.com service:api"}}
	if !slices.Equal(o.Settings, want) {
		t.Errorf("got %+v, want %+v", o.Settings, want)
	}
}

func TestSecrets(t *testing.T) {
	s := testServer(t)
	h := handler(s)
	const path, service = "/v1/secrets/key", "/v1/objects/service/"
	value := api.SetSecret{Value: []byte("x\n")}
	uses := []api.Setting{{Key: "Type", Value: "echo"}, {Key: "Key", Value: "secret:key"}}

	if err := refused(t, s, "POST", service+"api", uses); !strings.Contains(err, "no secret key") {
		t.Error(err)
	}
	mustCall(t, h, "PUT", path, value, nil)
	mustCall(t, h, "POST", service+"api", uses, nil)

	// Another tenant's secret is another one.
	mustCall(t, h, "POST", "/v1/tenants/acme", nil, nil)
	if err := refused(t, s, "POST", service+"api.acme", uses); !strings.Contains(err, "no secret key.acme") {
		t.Error(err)
	}
	if err := refused(t, s, "PUT", "/v1/secrets/key.nope", value); !strings.Contains(err, "nope") {
		t.Error(err)
	}
	mustCall(t, h, "PUT", "/v1/secrets/key.acme", value, nil)
	if err := refused(t, s, "DELETE", "/v1/tenants/acme", nil); !strings.Contains(err, "still has secret key") {
		t.Error(err)
	}

	var got []api.Secret
	mustCall(t, h, "GET", "/v1/secrets", nil, &got)
	if len(got) != 2 || got[0].Name != "key.acme" || got[0].Services != nil || got[1].Name != "key" || !slices.Equal(got[1].Services, []string{"api"}) {
		t.Errorf("list: %+v", got)
	}

	f := fakeSystemctl(s)
	mustCall(t, h, "PUT", path, value, nil)
	if want := []string{"try-restart cradle-service@api.service"}; !slices.Equal(f.calls, want) {
		t.Errorf("systemctl %q, want %q", f.calls, want)
	}
	f.fail = "try-restart"
	if err := refused(t, s, "PUT", path, value); !strings.Contains(err, "saved, but not applied") {
		t.Error(err)
	}

	if err := refused(t, s, "DELETE", path, nil); !strings.Contains(err, "used by service api") {
		t.Error(err)
	}
	mustCall(t, h, "DELETE", service+"api", nil, nil)
	mustCall(t, h, "DELETE", path, nil, nil)
}

// A change lists what the services that it is about can't reach.
func TestUnreachable(t *testing.T) {
	s := testServer(t)
	hosts := []string{"a.com"}
	for _, c := range []struct {
		method, path string
		in           any
		want         map[string][]string
	}{
		{"POST", "service/api", []api.Setting{{Key: "Type", Value: "echo"}}, map[string][]string{"api": hosts}},
		{"PUT", "network/dev/routes", api.Attach{Service: "api"}, map[string][]string{"api": hosts}},
		{"PATCH", "box/a", api.Patch{"CPU": {"2"}}, nil},
		{"PUT", "service/api/routes", api.Attach{Service: "direct"}, nil},
		{"DELETE", "service/api/routes?service=direct", nil, map[string][]string{"api": hosts}},
	} {
		var got api.Changed
		mustCall(t, handler(s), c.method, "/v1/objects/"+c.path, c.in, &got)
		if !reflect.DeepEqual(got.Unreachable, c.want) {
			t.Errorf("%s %s: got %v, want %v", c.method, c.path, got.Unreachable, c.want)
		}
	}
	var o api.Object
	mustCall(t, handler(s), "GET", "/v1/objects/service/api", nil, &o)
	if !slices.Equal(o.Unreachable, hosts) {
		t.Errorf("show: got %v, want %v", o.Unreachable, hosts)
	}
}

// A change lists the running boxes that it doesn't reach.
func TestRestartNeeded(t *testing.T) {
	s := testServer(t)
	add(t, s, conf.KindNetwork, "lab")
	s.Boxes.Report("a", api.State{Phase: api.Running})
	for _, c := range []struct {
		path  string
		patch api.Patch
		want  []string
	}{
		{"box/a", api.Patch{"Autostart": {"yes"}, "MemoryMin": {"512M"}}, nil},
		{"box/a", api.Patch{"CPU": {"2"}}, []string{"a"}},
		{"box/b", api.Patch{"CPU": {"2"}}, nil},
		{"network/lab", api.Patch{"Route": {"default service:direct"}}, nil},
		{"network/dev", api.Patch{"Route": {"default service:direct"}}, []string{"a"}},
		{"network/dev", api.Patch{"Route": {"default service:direct", "a.com service:direct"}}, nil},
		{"network/dev", api.Patch{"Egress": {"enforce"}}, []string{"a"}},
	} {
		var ch api.Changed
		mustCall(t, handler(s), "PATCH", "/v1/objects/"+c.path, c.patch, &ch)
		if !slices.Equal(ch.Restart, c.want) {
			t.Errorf("%s %v: restart %v, want %v", c.path, c.patch, ch.Restart, c.want)
		}
	}
}

func TestDefaultImage(t *testing.T) {
	for _, c := range []struct {
		name     string
		settings []api.Setting
		disk     bool // a removed box left one
		want     []string
	}{
		{name: "none given", want: []string{conf.DefaultImage}},
		{name: "given", settings: []api.Setting{{Key: "Image", Value: "i"}}, want: []string{"i"}},
		{name: "disk left", disk: true},
		{name: "disk left and given", settings: []api.Setting{{Key: "Image", Value: "i"}}, disk: true, want: []string{"i"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := testServer(t)
			if c.disk {
				writeImageRecord(t, s, "c", box.Record{Name: "c", Image: "old"})
			}
			mustCall(t, handler(s), "POST", "/v1/objects/box/c", append(c.settings, api.Setting{Key: "Network", Value: "dev"}), nil)
			st, err := s.Objects.Load()
			if err != nil {
				t.Fatal(err)
			}
			o, err := st.Object(conf.KindBox, "c")
			if err != nil {
				t.Fatal(err)
			}
			if got := o.Get("Image"); !slices.Equal(got, c.want) {
				t.Errorf("Image=%q, want %q", got, c.want)
			}
		})
	}
}

func TestRemoveBox(t *testing.T) {
	s := testServer(t)
	h := handler(s)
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
		if err := credentials(s).Set(credential.Scope{Tenant: "default", Box: name}, "ssh", []byte("x")); err != nil {
			t.Fatal(err)
		}
		mustCall(t, h, "POST", "/v1/tokens", api.NewToken{Allow: api.Allow{Box: name}}, nil)
	}
	left := func() (toks, creds int) {
		t.Helper()
		var ts []api.Token
		mustCall(t, h, "GET", "/v1/tokens", nil, &ts)
		cs, err := credentials(s).List("default")
		if err != nil {
			t.Fatal(err)
		}
		return len(ts), len(cs)
	}

	setUp("a")
	setUp("b")
	mustCall(t, h, "DELETE", "/v1/objects/box/b", nil, nil)
	if len(exposed(t, s, "b")) > 0 {
		t.Error("b is still exposed")
	}
	if toks, creds := left(); toks != 2 || creds != 2 {
		t.Errorf("without purge: %d tokens, %d credentials", toks, creds)
	}

	mustCall(t, h, "DELETE", "/v1/objects/box/a?purge=yes", nil, nil)
	if toks, creds := left(); toks != 1 || creds != 1 {
		t.Errorf("after purge: %d tokens, %d credentials", toks, creds)
	}
	if _, ok, _ := credentials(s).For("default", "a", "ssh"); ok {
		t.Error("a's credential is left")
	}
	calls, _ := os.ReadFile(log)
	if strings.Contains(string(calls), "destroy -r tank/boxes/b") || !strings.Contains(string(calls), "destroy -r tank/boxes/a\n") {
		t.Errorf("zfs calls:\n%s", calls)
	}
}

func TestTenants(t *testing.T) {
	s := testServer(t)
	h := handler(s)
	mustCall(t, h, "POST", "/v1/tenants/lab", nil, nil)
	var all []string
	if mustCall(t, h, "GET", "/v1/tenants", nil, &all); !slices.Equal(all, []string{"default", "lab"}) {
		t.Errorf("tenants %v", all)
	}
	if err := credentials(s).Set(credential.Scope{Tenant: "lab"}, "key", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if got := refused(t, s, "DELETE", "/v1/tenants/lab", nil); got != "tenant lab still has credential key" {
		t.Errorf("got %q", got)
	}
	if err := credentials(s).Remove(credential.Scope{Tenant: "lab"}, "key"); err != nil {
		t.Fatal(err)
	}
	var tok api.Token
	mustCall(t, h, "POST", "/v1/tokens", api.NewToken{Allow: api.Allow{Tenant: "lab"}}, &tok)
	if got := refused(t, s, "DELETE", "/v1/tenants/lab", nil); !strings.Contains(got, "still has grant") {
		t.Errorf("got %q", got)
	}
	mustCall(t, h, "DELETE", "/v1/tokens/"+itoa(tok.ID), nil, nil)
	mustCall(t, h, "DELETE", "/v1/tenants/lab", nil, nil)
	refused(t, s, "DELETE", "/v1/tenants/lab", nil)
}

// `cradle run` gets the objects with their leases, or why its own can't be
// used.
func TestUnitConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.Change(func(string, string) bool { return false }, core.Change{Put: []conf.Object{
		{Kind: conf.KindNetwork, Name: "dev"},
		{Kind: conf.KindBox, Name: "a", Settings: []conf.Setting{{Key: "Network", Value: "dev"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	// Change refuses an object that can't be used.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO objects (kind, name, tenant) VALUES ('service', 'api', 'default')`); err != nil {
		t.Fatal(err)
	}
	s := &Server{Objects: &objects.Objects{State: st}}
	var c conf.Config
	mustCall(t, handler(s), "GET", "/v1/units/box/a", nil, &c)
	if b := c.Boxes["a"]; b == nil || !b.Address.IsValid() || c.Networks["dev"] == nil {
		t.Errorf("got %+v", c)
	}
	for _, kind := range []string{"netns", "attach", "service"} {
		if got := refused(t, s, "GET", "/v1/units/"+kind+"/api", nil); got != "service api: needs Type= or Unit=" {
			t.Errorf("%s: %q", kind, got)
		}
	}
}

// A service runs again after a change that stopped it, and failed, is reverted.
func TestRevertService(t *testing.T) {
	const path = "/v1/objects/service/api"
	s := testServer(t)
	add(t, s, conf.KindService, "api", "Type=echo")
	mustCall(t, handler(s), "PUT", "/v1/objects/network/dev/routes", api.Attach{Service: "api"}, nil)
	started(t, s, "network/dev", "router/default", "netns/api", "attach/api")
	f := fakeSystemctl(s)
	f.fail = "start cradle-attach@api.service"
	revert := api.Patch{"Type": {"echo"}, "Unit": nil}
	refused(t, s, "PATCH", path, api.Patch{"Type": nil, "Unit": {"typo.service"}})
	f.fail, f.calls = "", nil
	mustCall(t, handler(s), "PATCH", path, revert, nil)
	want := []string{"stop typo.service", "daemon-reload", "restart cradle-netns@api.service", "start cradle-attach@api.service"}
	if !slices.Equal(f.calls, want) {
		t.Errorf("systemctl %q, want %q", f.calls, want)
	}

	// The revert fails too.
	f.fail = "start cradle-attach@api.service"
	refused(t, s, "PATCH", path, api.Patch{"Type": nil, "Unit": {"typo.service"}})
	refused(t, s, "PATCH", path, revert)
	f.fail, f.calls = "", nil
	mustCall(t, handler(s), "PATCH", "/v1/objects/box/a", api.Patch{"CPU": {"2"}}, nil)
	want = []string{"restart cradle-netns@api.service", "start cradle-attach@api.service"}
	if !slices.Equal(f.calls, want) {
		t.Errorf("after a failed revert: systemctl %q, want %q", f.calls, want)
	}
}

// A failed restart leaves cradle-attach@ stopped.
func TestRevertAttach(t *testing.T) {
	const routes = "/v1/objects/network/dev/routes"
	s := testServer(t)
	add(t, s, conf.KindService, "api", "Type=echo")
	mustCall(t, handler(s), "PUT", routes, api.Attach{Service: "api"}, nil)
	started(t, s, "network/dev", "router/default", "netns/api", "attach/api")
	f := fakeSystemctl(s)
	f.fail = "restart cradle-attach@api.service"
	refused(t, s, "PUT", routes, api.Attach{Service: "api", Names: []string{"a.com"}})
	if err := os.Remove(filepath.Join(s.Run.Dir, "api.attach.json")); err != nil {
		t.Fatal(err)
	}
	f.fail, f.calls = "", nil
	mustCall(t, handler(s), "DELETE", routes+"?service=api&name=a.com", nil, nil)
	if want := "start cradle-attach@api.service"; !slices.Contains(f.calls, want) {
		t.Errorf("systemctl %q, want %q", f.calls, want)
	}
}

// What a change fails to update follows with the next one, whatever that
// changes. Services that no change touched, such as api, stay as they are.
func TestApplyBehind(t *testing.T) {
	const routes = "/v1/objects/network/dev/routes"
	for _, fail := range []string{"daemon-reload", "reload cradle-router"} {
		s := testServer(t)
		mustCall(t, handler(s), "PUT", routes, api.Attach{Service: "direct"}, nil)
		add(t, s, conf.KindService, "api", "Type=echo")
		mustCall(t, handler(s), "PUT", routes, api.Attach{Service: "api"}, nil)
		started(t, s, "network/dev", "router/default")
		f := fakeSystemctl(s)
		f.fail = fail
		s.Objects.Sync() // if daemon-reload fails, it stays due
		if err := refused(t, s, "PUT", routes, api.Attach{Service: "direct", Names: []string{"a.com"}}); !strings.Contains(err, "saved, but not applied") {
			t.Errorf("%s: %s", fail, err)
		}
		f.fail, f.calls = "", nil
		for range 2 {
			mustCall(t, handler(s), "PATCH", "/v1/objects/box/a", api.Patch{"CPU": {"2"}}, nil)
		}
		calls := slices.DeleteFunc(f.calls, func(c string) bool { return c == "daemon-reload" })
		if want := []string{"reload cradle-router@default.service"}; !slices.Equal(calls, want) {
			t.Errorf("%s: systemctl %q, want %q", fail, calls, want)
		}
	}
}
