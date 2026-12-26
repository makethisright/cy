package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/firewall"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/driver"
	"github.com/makethisright/cradle/internal/proxy/grants"
	"github.com/makethisright/cradle/internal/proxy/link"
	proxyplugin "github.com/makethisright/cradle/internal/proxy/plugin"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/secret"
	"github.com/makethisright/cradle/internal/state"
)

const testEndpoint = "home"

// testServer has the network dev and the boxes a and b, and the plugins for
// credentials, secrets and the proxy, with testEndpoint. Its services can have
// Type=echo. Its systemctl does nothing.
func testServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	st, err := state.Open(filepath.Join(dir, "state.db"), conf.ServiceType{
		Name:     "echo",
		Settings: []conf.TypeSetting{{Key: "Text"}, {Key: "Key", File: true}},
		Process: func(s map[string]string) (conf.Process, error) {
			return conf.Process{Program: "echo", Args: []string{s["Text"]}, Hosts: []string{"a.com"}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	store, err := grants.Open(filepath.Join(dir, "tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	rn := &run.Runner{State: t.TempDir(), Dir: filepath.Join(dir, "run")}
	objs := &objects.Objects{State: st, Run: rn, Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"), Cradle: "/bin/cradle"}
	bx := &boxes.Boxes{Objects: objs, Run: rn}
	fw := &firewall.Firewall{Objects: objs}
	px, err := proxyplugin.New(proxyplugin.Options{
		Endpoints: []proxyplugin.Endpoint{{Name: testEndpoint, Site: link.Site{Domain: "x.test"}}},
	}, objs, fw, bx, store)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		Objects: objs, Boxes: bx, Run: rn,
	}
	s.Plugins = []core.Plugin{credential.New(credentials(s), objs, bx), secret.New(secrets(s), objs, objs), px}
	fakeSystemctl(s)
	add(t, s, conf.KindNetwork, "dev")
	add(t, s, conf.KindBox, "a", "Image=i", "Network=dev")
	add(t, s, conf.KindBox, "b", "Image=i", "Network=dev")
	return s
}

func credentials(s *Server) credential.Store {
	return credential.Store{Dir: filepath.Join(s.Run.State, "credentials")}
}

func secrets(s *Server) secret.Store {
	return secret.Store{Dir: filepath.Join(s.Run.State, "secrets")}
}

// systemd is a systemctl that runs nothing but keeps what it was asked.
type systemd struct {
	calls  []string
	active []string // the units is-active finds
	fail   string   // calls that start with it fail
}

func fakeSystemctl(s *Server) *systemd {
	f := &systemd{}
	s.Objects.Systemctl = func(args ...string) error {
		if args[0] == "is-active" {
			if slices.ContainsFunc(args, func(a string) bool { return slices.Contains(f.active, a) }) {
				return nil
			}
			return errors.New("inactive")
		}
		call := strings.Join(args, " ")
		f.calls = append(f.calls, call)
		if f.fail != "" && strings.HasPrefix(call, f.fail) {
			return errors.New("boom")
		}
		return nil
	}
	s.Boxes.Systemctl = s.Objects.Systemctl
	return f
}

// add saves an object with settings, each <key>=<value>, without applying
// it.
func add(t *testing.T, s *Server, kind, name string, settings ...string) {
	t.Helper()
	o := conf.Object{Kind: kind, Name: name}
	for _, st := range settings {
		k, v, _ := strings.Cut(st, "=")
		o.Settings = append(o.Settings, conf.Setting{Key: k, Value: v})
	}
	save(t, s, core.Change{Put: []conf.Object{o}})
}

// save saves c without applying it.
func save(t *testing.T, s *Server, c core.Change) {
	t.Helper()
	if _, err := s.Objects.State.Change(s.Run.InUse, c); err != nil {
		t.Fatal(err)
	}
}

func addAcme(t *testing.T, s *Server) {
	t.Helper()
	save(t, s, core.Change{AddTenants: []string{"acme"}})
	add(t, s, conf.KindNetwork, "dev.acme")
	add(t, s, conf.KindBox, "a.acme", "Image=i", "Network=dev")
}

func startFakeBox(t *testing.T, rt driver.Runtime) *Server {
	t.Helper()
	s := testServer(t)
	s.Run.Runtime = rt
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

func handler(s *Server) http.Handler {
	api, _ := s.Handlers()
	return api
}

func mustCall(t *testing.T, h http.Handler, method, path string, in, out any) {
	t.Helper()
	if code := call(t, h, method, path, in, out); code != 200 {
		t.Fatalf("%s %s: status %d", method, path, code)
	}
}

func TestListTenant(t *testing.T) {
	s := testServer(t)
	addAcme(t, s)
	for q, want := range map[string][]string{
		"":                {"a", "a.acme", "b"},
		"?tenant=acme":    {"a.acme"},
		"?tenant=default": {"a", "b"},
		"?tenant=none":    nil,
	} {
		var boxes []api.Box
		mustCall(t, handler(s), "GET", "/v1/boxes"+q, nil, &boxes)
		var got []string
		for _, b := range boxes {
			got = append(got, b.Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", q, got, want)
		}
	}
}

// exposed are the rules from endpoints to box.
func exposed(t *testing.T, s *Server, box string) []core.Rule {
	t.Helper()
	st, err := s.Objects.Load()
	if err != nil {
		t.Fatal(err)
	}
	return st.Exposed(box)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// A box lists the credentials its image asks for, and whose it gets.
func TestCredentialSlots(t *testing.T) {
	s := testServer(t)
	h := handler(s)
	var slots []api.CredentialSlot
	if code := call(t, h, "GET", "/v1/boxes/a/credentials", nil, &slots); code == 200 {
		t.Error("listed the slots of a box that was never seeded")
	}
	writeImageRecord(t, s, "a", box.Record{Name: "a", Defaults: box.Defaults{
		Credentials:     []string{"key", "ssh", "token"},
		CredentialAbout: map[string]string{"token": "joins the tailnet"},
	}})
	credentials(s).Set(credential.Scope{Tenant: "default"}, "key", []byte("all"))
	credentials(s).Set(credential.Scope{Tenant: "default", Box: "a"}, "ssh", []byte("a"))
	mustCall(t, h, "GET", "/v1/boxes/a/credentials", nil, &slots)
	want := []api.CredentialSlot{{Name: "key", From: "tenant"}, {Name: "ssh", From: "box"}, {Name: "token", About: "joins the tailnet"}}
	if !slices.Equal(slots, want) {
		t.Errorf("got %+v, want %+v", slots, want)
	}
	if code := call(t, h, "GET", "/v1/boxes/nope/credentials", nil, nil); code == 200 {
		t.Error("listed a box that doesn't exist")
	}
}
