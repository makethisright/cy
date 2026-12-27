package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/firewall"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/proxy/auth"
	"github.com/makethisright/cradle/internal/proxy/auth/token"
	"github.com/makethisright/cradle/internal/proxy/grants"
	"github.com/makethisright/cradle/internal/proxy/link"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/state"
)

// daemon is a core with the network dev and the boxes a and b, and the plugin.
type daemon struct {
	*Plugin
	t       *testing.T
	api     *http.ServeMux
	objects *objects.Objects
}

// newDaemon has endpoints, each as --endpoint takes it. The first has the pages.
func newDaemon(t *testing.T, endpoints ...string) *daemon {
	t.Helper()
	dir := t.TempDir()
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	gs, err := grants.Open(filepath.Join(dir, "tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gs.Close() })
	rn := &run.Runner{State: t.TempDir(), Dir: filepath.Join(dir, "run")}
	objs := &objects.Objects{
		State: st, Run: rn, Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"), Cradle: "/bin/cradle",
		Systemctl: func(...string) error { return nil },
	}
	d := &daemon{t: t, api: http.NewServeMux(), objects: objs}
	d.Plugin, err = New(options(t, endpoints...), objs, &firewall.Firewall{Objects: objs}, &boxes.Boxes{Objects: objs, Run: rn}, gs)
	if err != nil {
		t.Fatal(err)
	}
	d.RegisterPage(api.Approve, "/__cradle/requests")
	d.RegisterPage(api.Admin, "/__cradle/panel")
	d.Routes(d.api, http.NewServeMux())
	d.change(core.Change{Put: []conf.Object{{Kind: conf.KindNetwork, Name: "dev"}, testBox("a"), testBox("b")}})
	return d
}

func options(t *testing.T, endpoints ...string) Options {
	t.Helper()
	o := Options{}
	for _, s := range endpoints {
		e, err := ParseEndpoint(s)
		if err != nil {
			t.Fatal(err)
		}
		o.Endpoints = append(o.Endpoints, e)
		o.Pages = o.Endpoints[0].Name
	}
	return o
}

func testBox(name string) conf.Object {
	return conf.Object{Kind: conf.KindBox, Name: name, Settings: []conf.Setting{{Key: "Image", Value: "i"}, {Key: "Network", Value: "dev"}}}
}

func (d *daemon) change(c core.Change) {
	d.t.Helper()
	if _, err := d.objects.Apply(c); err != nil {
		d.t.Fatal(err)
	}
}

func (d *daemon) call(method, path string, in, out any) int {
	d.t.Helper()
	var body bytes.Buffer
	if in != nil {
		json.NewEncoder(&body).Encode(in)
	}
	w := httptest.NewRecorder()
	d.api.ServeHTTP(w, httptest.NewRequest(method, path, &body))
	if out != nil && w.Code == 200 {
		if err := json.NewDecoder(w.Body).Decode(out); err != nil {
			d.t.Fatal(err)
		}
	}
	return w.Code
}

func (d *daemon) must(method, path string, in, out any) {
	d.t.Helper()
	if code := d.call(method, path, in, out); code != 200 {
		d.t.Fatalf("%s %s: status %d", method, path, code)
	}
}

// expose exposes ports of box a.
func (d *daemon) expose(req api.Expose) (e api.Exposed) {
	d.t.Helper()
	d.must("PUT", "/v1/boxes/a/route", req, &e)
	return e
}

func (d *daemon) token(a api.Allow) (tok api.Token) {
	d.t.Helper()
	d.must("POST", "/v1/tokens", api.NewToken{Allow: a}, &tok)
	return tok
}

func (d *daemon) grant(to string, a api.Allow) (gs []api.Grant) {
	d.t.Helper()
	d.must("POST", "/v1/grants", api.NewGrant{To: to, Allow: a}, &gs)
	return gs
}

// refused reports whether neither a token nor a grant can have a.
func (d *daemon) refused(a api.Allow) bool {
	return d.call("POST", "/v1/tokens", api.NewToken{Allow: a}, nil) != 200 &&
		d.call("POST", "/v1/grants", api.NewGrant{To: "oidc:alice", Allow: a}, nil) != 200
}

func (d *daemon) rules(box string) []core.Rule {
	d.t.Helper()
	rules, _, err := d.firewall.Rules("")
	if err != nil {
		d.t.Fatal(err)
	}
	return core.Exposed(rules, box)
}

func (d *daemon) source(endpoint string) *source {
	return d.Sources(http.NotFoundHandler())[endpoint].(*source)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func hosts(e api.Exposed) []string { return slices.Sorted(maps.Keys(e.Hosts)) }

func TestOptions(t *testing.T) {
	for _, s := range []string{"", "local", "local=", "=https://x.test", "Local=https://x.test", "local=http://x.test", "local=x.test"} {
		if e, err := ParseEndpoint(s); err == nil {
			t.Errorf("%q is %+v", s, e)
		}
	}
	for name, o := range map[string]Options{
		"same name":     options(t, "local=https://x.test", "local=https://y.test"),
		"nested domain": options(t, "local=https://x.test", "public=https://a.x.test"),
		"no such pages": {Endpoints: options(t, "local=https://x.test").Endpoints, Pages: "public"},
	} {
		if _, err := New(o, nil, nil, nil, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTokens(t *testing.T) {
	d := newDaemon(t, "local=https://x.test")
	ports := api.Expose{Ports: map[string]int{"web": 80, "api": 3000}}
	d.must("PUT", "/v1/boxes/b/route", api.Expose{Ports: map[string]int{"web": 80}}, nil)
	if e := d.expose(ports); e.Hosts["web.a.x.test"] != (api.Host{URL: "https://web.a.x.test", Port: 80, Endpoint: "local"}) {
		t.Errorf("expose without tokens: %+v", e)
	}

	in := time.Now().Add(time.Hour)
	port := d.token(api.Allow{Box: "a", Port: "web", Expires: in})
	var box api.Token
	d.must("POST", "/v1/tokens", api.NewToken{Note: "phone", Allow: api.Allow{Box: "a"}}, &box)
	tenant := d.token(api.Allow{Tenant: "default"})
	if !strings.HasPrefix(port.Secret, "cradle_") || port.Login != "https://x.test/__cradle/login/token/?next=%2F&to=web.a.x.test&token="+port.Secret ||
		!slices.Equal(port.Hosts, []string{"https://web.a.x.test"}) || !port.Expires.Equal(in.Truncate(time.Second)) {
		t.Errorf("port token %+v", port)
	}
	if g := port.Grants; len(g) != 1 || g[0].To != "token:"+itoa(port.ID) || g[0].Port != "web" || !g[0].Expires.Equal(port.Expires) {
		t.Errorf("port token's grants %+v", g)
	}
	if box.Login != "https://x.test/__cradle/login/token/?next=%2F&token="+box.Secret || !slices.Equal(box.Hosts, []string{"https://api.a.x.test", "https://web.a.x.test"}) || box.Note != "phone" {
		t.Errorf("box token %+v", box)
	}
	if tenant.Grants[0].Tenant != conf.DefaultTenant || len(tenant.Hosts) != 3 {
		t.Errorf("tenant token %+v", tenant)
	}
	for _, bad := range []api.Allow{
		{}, {Port: "web"}, {Box: "nope"}, {Box: "a", Port: "ssh"}, {Tenant: "other"}, {Box: "a", Expires: time.Now().Add(-time.Hour)},
		{Box: "a", Endpoints: []string{"public"}}, {Box: "a", Action: "destroy"},
		{Box: "a", Action: api.Approve}, {Tenant: "nope", Action: api.Approve}, {Box: "a", Action: api.Admin},
	} {
		if !d.refused(bad) {
			t.Errorf("made %+v", bad)
		}
	}
	if e := d.expose(ports); e.Hosts["web.a.x.test"].Grants != 3 || e.Hosts["api.a.x.test"].Grants != 2 {
		t.Errorf("expose counts %+v", e)
	}

	ids := func(q string) []int64 {
		t.Helper()
		var ts []api.Token
		d.must("GET", "/v1/tokens"+q, nil, &ts)
		var ids []int64
		for _, t := range ts {
			ids = append(ids, t.ID)
		}
		return ids
	}
	all := []int64{port.ID, box.ID, tenant.ID}
	d.change(core.Change{AddTenants: []string{"acme"}})
	other := d.token(api.Allow{Tenant: "acme"})
	approver := d.token(api.Allow{Tenant: "default", Action: api.Approve})
	if len(approver.Hosts) != 0 || approver.Login != "https://x.test/__cradle/login/token/?next=%2F__cradle%2Frequests&token="+approver.Secret {
		t.Errorf("approver token %+v", approver)
	}
	admin := d.token(api.Allow{Tenant: "default", Action: api.Admin})
	if len(admin.Hosts) != 0 || admin.Login != "https://x.test/__cradle/login/token/?next=%2F__cradle%2Fpanel&token="+admin.Secret {
		t.Errorf("admin token %+v", admin)
	}
	d.must("DELETE", "/v1/tokens/"+itoa(admin.ID), nil, nil)
	for q, want := range map[string][]int64{
		"":                {port.ID, box.ID, tenant.ID, other.ID, approver.ID},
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
	d.must("DELETE", "/v1/tokens/"+itoa(other.ID), nil, nil)
	d.must("DELETE", "/v1/tokens/"+itoa(approver.ID), nil, nil)

	d.must("POST", "/v1/tokens/"+itoa(box.ID)+"/expire", api.Expire{}, nil)
	d.must("DELETE", "/v1/tokens/"+itoa(port.ID), nil, nil)
	if d.call("DELETE", "/v1/tokens/"+itoa(port.ID), nil, nil) == 200 || d.call("DELETE", "/v1/tokens/x", nil, nil) == 200 {
		t.Error("removed what isn't there")
	}
	if got := ids(""); !slices.Equal(got, []int64{box.ID, tenant.ID}) {
		t.Errorf("after rm: %v", got)
	}
	if e := d.expose(ports); e.Hosts["web.a.x.test"].Grants != 1 {
		t.Errorf("expired token counted: %+v", e)
	}
}

func TestGrants(t *testing.T) {
	d := newDaemon(t, "local=https://x.test", "public=https://y.test")
	both := []string{"local", "public"}
	d.expose(api.Expose{Ports: map[string]int{"web": 80, "api": 3000}, Endpoints: both})
	in := time.Now().Add(time.Hour)
	tok := d.token(api.Allow{Box: "a", Port: "web", Expires: in})
	to := "token:" + itoa(tok.ID)

	gs := d.grant(to, api.Allow{Box: "a", Port: "api", Endpoints: both})
	if len(gs) != 2 || gs[0].To != to || gs[0].Endpoint != "local" || gs[1].Endpoint != "public" || !gs[0].Expires.Equal(tok.Expires) {
		t.Errorf("more for a token: %+v", gs)
	}
	alice := d.grant("oidc:alice@example.com", api.Allow{Box: "a"})[0]
	if again := d.grant("oidc:alice@example.com", api.Allow{Box: "a", Expires: in})[0]; again.ID != alice.ID || again.Expires.IsZero() {
		t.Errorf("added again: %+v", again)
	}
	for _, bad := range []string{"", "alice", ":alice", "oidc:", "token:99", "token:" + token.Identity("x")} {
		if d.call("POST", "/v1/grants", api.NewGrant{To: bad, Allow: api.Allow{Box: "a"}}, nil) == 200 {
			t.Errorf("made a grant for %q", bad)
		}
	}

	list := func(q string) (out []string) {
		t.Helper()
		var gs []api.Grant
		d.must("GET", "/v1/grants"+q, nil, &gs)
		for _, g := range gs {
			out = append(out, fmt.Sprintf("%s %s %s/%s", g.To, g.Endpoint, g.Box, g.Port))
		}
		return out
	}
	aliceA, web := "oidc:alice@example.com local a/", to+" local a/web"
	apiLocal, apiPublic := to+" local a/api", to+" public a/api"
	if got := list(""); !slices.Equal(got, []string{web, apiLocal, apiPublic, aliceA}) {
		t.Errorf("ls: %q", got)
	}
	if got := list("?box=a&port=web"); !slices.Equal(got, []string{web, aliceA}) {
		t.Errorf("ls of web: %q", got)
	}

	// The grants for a port end when it is removed from their endpoint.
	d.must("DELETE", "/v1/boxes/a/route?port=api&endpoint=public", nil, nil)
	if d.call("DELETE", "/v1/boxes/a/route?port=api&endpoint=public", nil, nil) == 200 {
		t.Error("unexposed api at public again")
	}
	d.expose(api.Expose{Ports: map[string]int{"api": 3000}, Endpoints: both})
	if got := list(""); !slices.Equal(got, []string{web, apiLocal, aliceA}) {
		t.Errorf("after unexposing api at public: %q", got)
	}
	d.must("DELETE", "/v1/boxes/a/route", nil, nil)
	if got := list(""); !slices.Equal(got, []string{aliceA}) {
		t.Errorf("after unexposing all: %q", got)
	}
	var toks []api.Token
	if d.must("GET", "/v1/tokens", nil, &toks); len(toks) != 0 {
		t.Errorf("a token without grants is left: %+v", toks)
	}

	d.must("DELETE", "/v1/grants/"+itoa(alice.ID), nil, nil)
	if got := list(""); len(got) != 0 || d.call("DELETE", "/v1/grants/"+itoa(alice.ID), nil, nil) == 200 {
		t.Errorf("after rm: %q", got)
	}
}

// Grants for all of a box stay when it is removed, and a tenant with grants
// can't be removed.
func TestRemove(t *testing.T) {
	d := newDaemon(t, "local=https://x.test")
	d.change(core.Change{AddTenants: []string{"acme"}})
	acme := d.grant("oidc:alice", api.Allow{Tenant: "acme"})[0]
	if _, err := d.objects.Apply(core.Change{RemoveTenants: []string{"acme"}}); err == nil || !strings.Contains(err.Error(), "oidc:alice") {
		t.Errorf("removed a tenant with a grant: %v", err)
	}
	d.must("DELETE", "/v1/grants/"+itoa(acme.ID), nil, nil)
	d.change(core.Change{RemoveTenants: []string{"acme"}})

	d.expose(api.Expose{Ports: map[string]int{"web": 80}})
	d.grant("oidc:alice", api.Allow{Box: "a"})
	d.grant("oidc:alice", api.Allow{Box: "a", Port: "web"})
	d.change(core.Change{Remove: []conf.Key{{Kind: conf.KindBox, Name: "a"}}})
	if _, gs, err := d.grants.List(); err != nil || len(gs) != 1 || gs[0].Port != "" {
		t.Errorf("after removing the box: %+v, %v", gs, err)
	}
}

// expose adds and changes ports and leaves the others alone; --public
// counts for every port it gives, and giving a port without it makes it
// private again. unexpose removes ports.
func TestExposeMerge(t *testing.T) {
	d := newDaemon(t, "local=https://x.test")
	rule := func(name string, port int, public bool) core.Rule {
		return core.Expose("local", "a", name, port, public)
	}

	d.expose(api.Expose{Public: true, Ports: map[string]int{"service-a": 8080, "service-b": 8081}})
	d.expose(api.Expose{Ports: map[string]int{"service-a": 8080, "service-c": 8082}})
	want := []core.Rule{rule("service-a", 8080, false), rule("service-b", 8081, true), rule("service-c", 8082, false)}
	if got := d.rules("a"); !slices.Equal(got, want) {
		t.Errorf("after two exposes: %+v, want %+v", got, want)
	}
	list, err := d.boxes.(*boxes.Boxes).List("")
	var rt api.Route
	ok, _ := list[0].Extension("route", &rt)
	if err != nil || len(list) == 0 || !ok || !slices.Equal(rt.Public, []string{"service-b.a.x.test"}) {
		t.Errorf("ls: %+v, %v", list, err)
	}

	d.must("DELETE", "/v1/boxes/a/route?port=service-c", nil, nil)
	if d.call("DELETE", "/v1/boxes/a/route?port=nope", nil, nil) == 200 {
		t.Error("unexposed a port the route doesn't have")
	}
	d.expose(api.Expose{Ports: map[string]int{"service-b": 9000}})
	want = []core.Rule{rule("service-a", 8080, false), rule("service-b", 9000, false)}
	if got := d.rules("a"); !slices.Equal(got, want) {
		t.Errorf("after unexpose and re-expose: %+v, want %+v", got, want)
	}

	d.must("DELETE", "/v1/boxes/a/route?port=service-a&port=service-b", nil, nil)
	if got := d.rules("a"); len(got) > 0 {
		t.Errorf("left %+v", got)
	}

	// A host that Let's Encrypt has no certificates for.
	if d.call("PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"ab--c": 80}}, nil) == 200 {
		t.Error("exposed a bad host")
	}
}

func TestEndpoints(t *testing.T) {
	d := newDaemon(t, "local=https://x.internal:8443", "public=https://y.test")
	web, api3000 := map[string]int{"web": 80}, map[string]int{"api": 3000}

	if e := d.expose(api.Expose{Ports: web}); !slices.Equal(hosts(e), []string{"web.a.x.internal"}) {
		t.Errorf("the default: %+v", e)
	}
	if e := d.expose(api.Expose{Ports: web, Endpoints: []string{"public"}}); !slices.Equal(hosts(e), []string{"web.a.y.test"}) {
		t.Errorf("only public: %+v", e)
	}
	e := d.expose(api.Expose{Ports: web, Endpoints: []string{"public", "local"}})
	if h := e.Hosts["web.a.x.internal"]; len(e.Hosts) != 2 || h.Endpoint != "local" || h.URL != "https://web.a.x.internal:8443" {
		t.Errorf("both: %+v", e)
	}
	if h := e.Hosts["web.a.y.test"]; h.Endpoint != "public" || h.URL != "https://web.a.y.test" {
		t.Errorf("both: %+v", e)
	}
	// The other ports stay where they are.
	if e := d.expose(api.Expose{Ports: api3000, Endpoints: []string{"public"}}); !slices.Equal(hosts(e), []string{"api.a.y.test", "web.a.x.internal", "web.a.y.test"}) {
		t.Errorf("api at public: %+v", e)
	}
	for _, name := range []string{"BAD", "other"} {
		if d.call("PUT", "/v1/boxes/a/route", api.Expose{Ports: web, Endpoints: []string{name}}, nil) == 200 {
			t.Errorf("exposed at %q", name)
		}
	}

	local, public := d.token(api.Allow{Box: "a"}), d.token(api.Allow{Box: "a", Endpoints: []string{"public"}})
	if local.Login != "https://x.internal:8443/__cradle/login/token/?next=%2F&to=web.a.x.internal&token="+local.Secret || !slices.Equal(local.Hosts, []string{"https://web.a.x.internal:8443"}) {
		t.Errorf("local token: %+v", local)
	}
	if public.Login != "https://y.test/__cradle/login/token/?next=%2F&token="+public.Secret || !slices.Equal(public.Hosts, []string{"https://api.a.y.test", "https://web.a.y.test"}) {
		t.Errorf("public token: %+v", public)
	}

	list, err := d.boxes.(*boxes.Boxes).List("")
	if err != nil {
		t.Fatal(err)
	}
	var r api.Route
	if ok, err := list[0].Extension("route", &r); err != nil || !ok || r.URLs["web.a.x.internal"] != "https://web.a.x.internal:8443" || r.Endpoints["api.a.y.test"] != "public" || r.PortNames["api.a.y.test"] != "api" || r.Ports["api"] != 3000 {
		t.Errorf("ls: %+v (ok=%v, err=%v)", r, ok, err)
	}

	d.must("DELETE", "/v1/boxes/a/route?port=web&endpoint=public", nil, nil)
	if got, want := d.rules("a"), []core.Rule{core.Expose("local", "a", "web", 80, false), core.Expose("public", "a", "api", 3000, false)}; !sameRules(got, want) {
		t.Errorf("after unexposing web at public: %+v, want %+v", got, want)
	}
	if d.call("DELETE", "/v1/boxes/a/route?endpoint=other", nil, nil) == 200 {
		t.Error("unexposed at an endpoint where it wasn't")
	}

	// Without ports, everything is also exposed at the default endpoint.
	if e := d.expose(api.Expose{}); !slices.Equal(hosts(e), []string{"api.a.x.internal", "api.a.y.test", "web.a.x.internal"}) {
		t.Errorf("without ports: %+v", e)
	}
}

func sameRules(a, b []core.Rule) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(r core.Rule) bool { return !slices.Contains(b, r) })
}

// A daemon without endpoints exposes nothing, and one that lost an endpoint
// keeps its rules and grants, but doesn't serve them.
func TestLostEndpoint(t *testing.T) {
	none := newDaemon(t)
	if none.call("PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}}, nil) == 200 || !none.refused(api.Allow{Box: "a"}) {
		t.Error("exposed a port, or made a grant, for nothing")
	}
	if none.URL("/x") != "" || len(none.Sources(nil)) != 0 {
		t.Error("it has pages")
	}

	d := newDaemon(t, "local=https://x.test", "public=https://y.test")
	d.expose(api.Expose{Ports: map[string]int{"web": 80}, Endpoints: []string{"public"}})
	tok := d.token(api.Allow{Box: "a", Endpoints: []string{"public"}})
	d.endpoints = d.endpoints[:1]
	var toks []api.Token
	if d.must("GET", "/v1/tokens", nil, &toks); len(toks) != 1 || toks[0].ID != tok.ID || toks[0].Login != "" || len(toks[0].Hosts) != 0 {
		t.Errorf("tokens %+v", toks)
	}
	if st, err := d.source("local").State(t.Context()); err != nil || len(st.Ports)+len(st.Tokens)+len(st.Grants) != 0 {
		t.Errorf("local serves %+v, %v", st, err)
	}
	if len(d.rules("a")) != 1 {
		t.Error("the rule is gone")
	}

	// No endpoint accepts a token that is only for the pages if there are none.
	d.token(api.Allow{Tenant: "default", Action: api.Approve})
	d.token(api.Allow{Tenant: "default", Action: api.Admin})
	d.pages = nil
	if d.must("GET", "/v1/tokens", nil, &toks); len(toks) != 3 || toks[0].Login+toks[1].Login+toks[2].Login != "" {
		t.Errorf("tokens %+v", toks)
	}
}

func TestBoxInfo(t *testing.T) {
	d := newDaemon(t, "local=https://x.internal", "public=https://y.test")
	d.expose(api.Expose{Ports: map[string]int{"pi": 8787}})
	got := d.boxInfo("a", d.rules("a"))
	want := api.BoxInfo{
		Name: "a", Tenant: "default", Domain: "x.internal", Internal: "a.cyac.internal",
		Ports: map[string]api.BoxPort{"pi": {Port: 8787, Host: "pi.a.x.internal", URL: "https://pi.a.x.internal/"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if raw, _ := json.Marshal(got.Ports["pi"]); string(raw) != `{"port":8787,"host":"pi.a.x.internal","url":"https://pi.a.x.internal/"}` {
		t.Errorf("JSON %s", raw)
	}

	// A host outside .internal comes first.
	d.expose(api.Expose{Ports: map[string]int{"pi": 8787}, Endpoints: []string{"local", "public"}})
	p := d.boxInfo("a", d.rules("a")).Ports["pi"]
	if p.Host != "pi.a.y.test" || !slices.Equal(p.Hosts, []string{"pi.a.y.test", "pi.a.x.internal"}) || !slices.Equal(p.URLs, []string{"https://pi.a.y.test/", "https://pi.a.x.internal/"}) {
		t.Errorf("at both: %+v", p)
	}

	got = d.boxInfo("dev.acme", []core.Rule{core.Expose("local", "dev.acme", "pi", 80, false)})
	if got.Name != "dev" || got.Tenant != "acme" || got.Internal != "dev.cyac.internal" || got.Ports["pi"].Host != "pi.dev.acme.x.internal" {
		t.Errorf("tenant box: %+v", got)
	}
	if got := d.boxInfo("b", nil); got.Ports == nil || len(got.Ports) != 0 {
		t.Errorf("unexposed: got ports %v, want {}", got.Ports)
	}
}

// The proxy of an endpoint reaches only what is exposed there, and only that of
// Pages gets pages.
func TestSources(t *testing.T) {
	d := newDaemon(t, "local=https://x.test", "public=https://y.test")
	d.expose(api.Expose{Ports: map[string]int{"private": 1}})
	d.expose(api.Expose{Ports: map[string]int{"web": 80}, Endpoints: []string{"public"}})
	local, public := d.token(api.Allow{Box: "a"}), d.token(api.Allow{Box: "a", Endpoints: []string{"public"}})
	approver := d.token(api.Allow{Tenant: "default", Action: api.Approve})
	old := d.token(api.Allow{Box: "a", Endpoints: []string{"public"}})
	d.must("POST", "/v1/tokens/"+itoa(old.ID)+"/expire", api.Expire{}, nil)
	d.grant("oidc:alice", api.Allow{Box: "a"})

	tok := func(t api.Token) link.Token { return link.Token{ID: token.Identity(t.Secret)} }
	opens := func(endpoint, to string) auth.Grant {
		return auth.Grant{To: to, Action: auth.Open, Endpoint: endpoint, Tenant: "default", Box: "a"}
	}
	web := link.Port{Tenant: "default", Box: "a", Name: "web", Number: 80}
	private := link.Port{Tenant: "default", Box: "a", Name: "private", Number: 1}
	for name, want := range map[string]link.State{
		"local": {
			Ports: []link.Port{private}, Tokens: []link.Token{tok(local), tok(approver)}, Pages: true,
			Grants: []auth.Grant{opens("local", tok(local).ID), opens("local", "oidc:alice")},
		},
		"public": {Ports: []link.Port{web}, Tokens: []link.Token{tok(public)}, Grants: []auth.Grant{opens("public", tok(public).ID)}},
	} {
		if got, err := d.source(name).State(t.Context()); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v; want %+v", name, got, err, want)
		}
	}

	served := func(p link.Port) bool {
		_, err := d.source("public").Dial(t.Context(), p)
		return err == nil || !strings.Contains(err.Error(), "doesn't serve")
	}
	changed, public2 := web, web
	changed.Number, public2.Public = 81, true
	if !served(web) || served(private) || served(changed) || served(public2) {
		t.Errorf("served %v %v %v %v", served(web), served(private), served(changed), served(public2))
	}
	if _, err := d.source("public").Pages(t.Context(), nil); err == nil {
		t.Error("public has pages")
	}
	d.pages = nil // without --pages
	if _, err := d.source("local").Pages(t.Context(), nil); err == nil || d.URL("/x") != "" || !d.refused(api.Allow{Tenant: "default", Action: api.Approve}) {
		t.Error("there are pages without --pages")
	}
}

// Only a live grant to approve, and only for its own tenant, makes an approver,
// and one for admin an admin.
func TestApprover(t *testing.T) {
	d := newDaemon(t, "local=https://x.test")
	d.change(core.Change{AddTenants: []string{"acme"}})
	approve := api.Allow{Tenant: "default", Action: api.Approve}
	mine, hosts, old := d.token(approve), d.token(api.Allow{Tenant: "default"}), d.token(approve)
	d.must("POST", "/v1/tokens/"+itoa(old.ID)+"/expire", api.Expire{}, nil)
	d.grant("oidc-group:dev", api.Allow{Tenant: "acme", Action: api.Approve})
	admin := d.token(api.Allow{Tenant: "acme", Action: api.Admin})

	src := d.Sources(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		approver, err := d.Allowed(r, api.Approve)
		admin, err2 := d.Allowed(r, api.Admin)
		fmt.Fprint(w, approver, admin, errors.Join(err, err2))
	}))["local"]
	of := func(t api.Token) auth.Identity { return auth.Identity{ID: token.Identity(t.Secret)} }
	ask := func(who ...auth.Identity) string {
		t.Helper()
		conn, err := src.Pages(t.Context(), who)
		if err != nil {
			t.Fatal(err)
		}
		c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil }}}
		resp, err := c.Get("http://x.test/")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	alice := auth.Identity{ID: "oidc:alice", Groups: []string{"oidc-group:dev"}}
	if got, want := ask(of(hosts), of(mine), alice), "map[acme:oidc:alice default:token:"+itoa(mine.ID)+"] map[] <nil>"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got := ask(of(hosts), of(old), auth.Identity{ID: "nope"}); got != "map[] map[] <nil>" {
		t.Errorf("without a grant to approve: %q", got)
	}
	if got, want := ask(of(admin)), "map[] map[acme:token:"+itoa(admin.ID)+"] <nil>"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}
