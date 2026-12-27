package panel

import (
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
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/firewall"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/secret"
	"github.com/makethisright/cradle/internal/state"
)

// admins has the tenants of every visitor.
type admins []string

func (admins) RegisterPage(string, string) {}

func (a admins) Allowed(*http.Request, string) (map[string]string, error) {
	by := map[string]string{}
	for _, t := range a {
		by[t] = "token:1"
	}
	return by, nil
}

func (admins) Endpoints() []string { return nil }

// testPanel has the tenants default and acme. In default, box web is in the
// network dev, which reaches service api and, through vpn, everything else.
func testPanel(t *testing.T, who admins) (*objects.Objects, *boxes.Boxes, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	echo := conf.ServiceType{
		Name:     "echo",
		Settings: []conf.TypeSetting{{Key: "Key", File: true}, {Key: "Word"}},
		Process: func(map[string]string) (conf.Process, error) {
			return conf.Process{Program: "echo", Hosts: []string{"up.com"}}, nil
		},
	}
	st, err := state.Open(filepath.Join(dir, "state.db"), echo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	rn := &run.Runner{State: dir, Dir: filepath.Join(dir, "run")}
	objs := &objects.Objects{
		State: st, Run: rn, Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"), Cradle: "/bin/cradle",
		Systemctl: func(...string) error { return nil },
		States: func(units ...string) (out []string, err error) {
			for _, u := range units {
				out = append(out, map[string]string{"wg.service": "failed"}[u])
				if out[len(out)-1] == "" {
					out[len(out)-1] = "active"
				}
			}
			return out, nil
		},
	}
	bx := &boxes.Boxes{Objects: objs, Run: rn}
	bx.Describe("metrics", func(_ *core.State, b *conf.Box) (any, error) {
		if b.Name != "web" {
			return nil, nil
		}
		return api.BoxMetrics{
			Unresponsive: true,
			Metrics: &api.Metrics{
				Load: [3]float64{0.5, 0.25, 0.1}, MemTotal: 2 << 30, MemAvailable: 1 << 30,
				Disks: map[string]api.Disk{"root": {Size: 50 << 30, Free: 25 << 30}},
			},
		}, nil
	})
	bx.Describe("route", func(_ *core.State, b *conf.Box) (any, error) {
		if b.Name != "web" {
			return nil, nil
		}
		return &api.Route{
			URLs:      map[string]string{"app.web.x.test": "https://app.web.x.test/"},
			Endpoints: map[string]string{"app.web.x.test": "local"},
			PortNames: map[string]string{"app.web.x.test": "app"},
		}, nil
	})
	secrets := secret.New(secret.Store{Dir: filepath.Join(dir, "secrets")}, objs, objs)
	image := filepath.Join(dir, "disks", "web", "image.json")
	if err := errors.Join(os.MkdirAll(filepath.Dir(image), 0o700), os.WriteFile(image, []byte(`{"labels": {"credential.key": "<i>a key</i>", "credential.other": ""}}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	creds := credential.New(credential.Store{Dir: filepath.Join(dir, "credentials")}, objs, bx)
	object := func(kind, name string, settings ...string) conf.Object {
		o := conf.Object{Kind: kind, Name: name}
		for _, s := range settings {
			k, v, _ := strings.Cut(s, "=")
			o.Settings = append(o.Settings, conf.Setting{Key: k, Value: v})
		}
		return o
	}
	if _, err := objs.Apply(core.Change{
		AddTenants: []string{"acme"},
		Put: []conf.Object{
			object(conf.KindNetwork, "dev", "Route=default service:vpn", "Route=api.cyac.internal service:api", "Route=b.com service:api"),
			object(conf.KindNetwork, "dev.acme"),
			object(conf.KindBox, "web", "Image=i", "Network=dev", "Env=KEY=hunter2"),
			object(conf.KindBox, "other.acme", "Image=i", "Network=dev"),
			object(conf.KindService, "api", "Type=echo"),
			object(conf.KindService, "vpn", "Unit=wg.service", "Exit=wg0", "Route=default service:direct"),
			object(conf.KindService, "idle", "Unit=wg2.service"),
		},
		AddRules: []core.Rule{core.Expose("local", "web", "app", 80, true), core.Expose("gone", "web", "app", 80, false)},
	}); err != nil {
		t.Fatal(err)
	}
	bx.Report("web", api.State{Phase: api.Stopping, Op: api.OpCleanup, Error: "<b>boom</b>"})
	mux := http.NewServeMux()
	New(objs, &firewall.Firewall{Objects: objs}, objs, bx, who, secrets, creds, echo).Routes(nil, mux)
	return objs, bx, mux
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", Path+path, nil))
	return w
}

func graphOf(t *testing.T, h http.Handler, tenant string) (g Graph) {
	t.Helper()
	w := get(h, "/graph?tenant="+tenant)
	if err := json.Unmarshal(w.Body.Bytes(), &g); err != nil || w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return g
}

func TestGraph(t *testing.T) {
	_, _, h := testPanel(t, admins{"default", "acme"})
	got := graphOf(t, h, "")
	want := Graph{
		Tenants: []string{"acme", "default"}, Tenant: "acme", DefaultImage: conf.DefaultImage,
		Nodes: []*Node{
			{ID: "box:other.acme", Kind: "box", Name: "other", Status: "stopped", Detail: got.Nodes[0].Detail, Settings: []api.Setting{{Key: "Image", Value: "i"}, {Key: "Network", Value: "dev"}}, Actions: []string{"start", "edit", "remove"}},
			{ID: "network:dev.acme", Kind: "network", Name: "dev", Detail: "sealed", Actions: []string{"route"}},
			{ID: "service:direct.acme", Kind: "service", Name: "direct", Detail: "internet", Route: "default", Direct: true},
		},
		Edges:   []*Edge{{From: "box:other.acme", To: "network:dev.acme", Kind: edgeMember}},
		Types:   []conf.ServiceType{{Name: "echo", Settings: []conf.TypeSetting{{Key: "Key", File: true}, {Key: "Word"}}}},
		Secrets: []api.Secret{}, Credentials: []api.Credential{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s", must(json.Marshal(got)))
	}

	got = graphOf(t, h, "default")
	type summary struct{ Detail, Status, Problems string }
	nodes := map[string]summary{}
	for _, n := range got.Nodes {
		if n.Kind == conf.KindBox {
			n.Detail = "" // its address
		}
		nodes[n.ID] = summary{n.Detail, n.Status, strings.Join(n.Problems, " ")}
	}
	if want := map[string]summary{
		"endpoint:gone":      {},
		"endpoint:local":     {},
		"box:web":            {"", "stopping: cleaning up", "<b>boom</b> Box doesn't respond."},
		"network:dev":        {"egress audit", "", ""},
		"service:api":        {"echo", "running", "No route to up.com."},
		"service:direct":     {"internet", "", ""},
		"service:idle":       {"wg2.service", "running", ""},
		"service:vpn":        {"exit wg0", "not running", "wg.service is not running (failed)."},
		"missing:api:up.com": {"", "no route", ""},
	}; !reflect.DeepEqual(nodes, want) {
		t.Errorf("nodes %+v", nodes)
	}
	if web := got.Nodes[slices.IndexFunc(got.Nodes, func(n *Node) bool { return n.ID == "box:web" })]; web.Metrics == nil || web.Metrics.MemTotal != 2<<30 {
		t.Errorf("web metrics = %+v", web.Metrics)
	}
	var edges []string
	for _, e := range got.Edges {
		edges = append(edges, string(must(json.Marshal(e))))
	}
	slices.Sort(edges)
	if want := []string{
		`{"from":"box:web","to":"network:dev","kind":"member"}`,
		`{"from":"endpoint:gone","to":"box:web","kind":"port","names":[{"name":"app","port":80}],"problems":["Port app isn't served, because the daemon has no endpoint gone."]}`,
		`{"from":"endpoint:local","to":"box:web","kind":"port","names":[{"name":"app","port":80,"url":"https://app.web.x.test/","public":true}]}`,
		`{"from":"network:dev","to":"service:api","kind":"route","names":[{"name":"api.cyac.internal"},{"name":"b.com"}]}`,
		`{"from":"network:dev","to":"service:vpn","kind":"route","names":[{"name":"default"}]}`,
		`{"from":"service:api","to":"missing:api:up.com","kind":"missing"}`,
		`{"from":"service:vpn","to":"service:direct","kind":"route","names":[{"name":"default"}]}`,
	}; !slices.Equal(edges, want) {
		t.Errorf("edges %s", strings.Join(edges, "\n"))
	}
	if body := get(h, "/graph?tenant=default").Body.String(); strings.Contains(body, "hunter2") || !strings.Contains(body, `{"key":"Env","value":"KEY"}`) {
		t.Errorf("Env: %s", body)
	}
}

// The graph is there without what the host can't tell.
func TestGraphWithoutStates(t *testing.T) {
	objs, bx, h := testPanel(t, admins{"default"})
	objs.States = func(...string) ([]string, error) { return nil, errors.New("no bus") }
	bx.Describe("fail", func(*core.State, *conf.Box) (any, error) { return nil, errors.New("boom") })
	g := graphOf(t, h, "default")
	if len(g.Problems) != 2 || len(g.Nodes) != 9 {
		t.Errorf("%s", must(json.Marshal(g)))
	}
	for _, e := range g.Edges {
		if len(e.Problems) > 0 {
			t.Errorf("%s", must(json.Marshal(e)))
		}
	}
}

func TestAccess(t *testing.T) {
	_, _, nobody := testPanel(t, nil)
	_, _, acme := testPanel(t, admins{"acme"})
	for _, c := range []struct {
		h    http.Handler
		path string
		code int
	}{
		{nobody, "", http.StatusForbidden},
		{nobody, "/graph", http.StatusForbidden},
		{acme, "", http.StatusOK},
		{acme, "/panel.js", http.StatusOK},
		{acme, "/graph", http.StatusOK},
		{acme, "/graph?tenant=default", http.StatusNotFound},
		{acme, "/graph?tenant=nope", http.StatusNotFound},
	} {
		if w := get(c.h, c.path); w.Code != c.code {
			t.Errorf("%s: %d, want %d", c.path, w.Code, c.code)
		}
	}
	if csp := get(acme, "").Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self';") || strings.Contains(csp, "unsafe") {
		t.Errorf("CSP %q", csp)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
