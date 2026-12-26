package plugin

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/makethisright/cradle/internal/proxy/link"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/state"
	"github.com/makethisright/cradle/internal/token"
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
	toks, err := token.Open(filepath.Join(dir, "tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { toks.Close() })
	rn := &run.Runner{State: t.TempDir(), Dir: filepath.Join(dir, "run")}
	objs := &objects.Objects{
		State: st, Run: rn, Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"), Cradle: "/bin/cradle",
		Systemctl: func(...string) error { return nil },
	}
	d := &daemon{t: t, api: http.NewServeMux(), objects: objs}
	d.Plugin, err = New(options(t, endpoints...), objs, &firewall.Firewall{Objects: objs}, &boxes.Boxes{Objects: objs, Run: rn}, toks)
	if err != nil {
		t.Fatal(err)
	}
	d.Routes(d.api)
	d.change(core.Change{Put: []conf.Object{{Kind: conf.KindNetwork, Name: "dev"}, testBox("a"), testBox("b")}})
	return d
}

func options(t *testing.T, endpoints ...string) Options {
	t.Helper()
	o := Options{Home: "/__cradle/requests"}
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

func (d *daemon) token(req api.NewToken) (tok api.Token) {
	d.t.Helper()
	d.must("POST", "/v1/tokens", req, &tok)
	return tok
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
	port := d.token(api.NewToken{Box: "a", Port: "web", Expires: in})
	box := d.token(api.NewToken{Box: "a", Note: "phone"})
	tenant := d.token(api.NewToken{Tenant: "default"})
	if port.Secret == "" || port.Login != "https://x.test/__cradle/login?to=web.a.x.test&token="+port.Secret ||
		!slices.Equal(port.Hosts, []string{"https://web.a.x.test"}) || !port.Expires.Equal(in.Truncate(time.Second)) {
		t.Errorf("port token %+v", port)
	}
	if box.Login != "https://x.test/__cradle/login?token="+box.Secret || !slices.Equal(box.Hosts, []string{"https://api.a.x.test", "https://web.a.x.test"}) || box.Note != "phone" {
		t.Errorf("box token %+v", box)
	}
	if tenant.Tenant != conf.DefaultTenant || len(tenant.Hosts) != 3 {
		t.Errorf("tenant token %+v", tenant)
	}
	for _, bad := range []api.NewToken{
		{}, {Port: "web"}, {Box: "nope"}, {Box: "a", Port: "Not valid"}, {Tenant: "other"}, {Box: "a", Expires: time.Now().Add(-time.Hour)},
		{Box: "a", Endpoints: []string{"public"}},
		{Box: "a", Approve: true}, {Tenant: "nope", Approve: true}, {Tenant: "default", Endpoints: []string{"local"}, Approve: true},
	} {
		if d.call("POST", "/v1/tokens", bad, nil) == 200 {
			t.Errorf("made %+v", bad)
		}
	}
	if e := d.expose(ports); e.Hosts["web.a.x.test"].Tokens != 3 || e.Hosts["api.a.x.test"].Tokens != 2 {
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
	other := d.token(api.NewToken{Tenant: "acme"})
	approver := d.token(api.NewToken{Tenant: "default", Approve: true})
	if !approver.Approve || len(approver.Hosts) != 0 || approver.Login != "https://x.test/__cradle/login?next=%2F__cradle%2Frequests&token="+approver.Secret {
		t.Errorf("approver token %+v", approver)
	}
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
	if e := d.expose(ports); e.Hosts["web.a.x.test"].Tokens != 1 {
		t.Errorf("expired token counted: %+v", e)
	}

	// Unexposing a port drops its tokens; unexposing the box drops the
	// box's port tokens, and only those.
	d.token(api.NewToken{Box: "a", Port: "api"})
	p3 := d.token(api.NewToken{Box: "a", Port: "web"})
	d.must("DELETE", "/v1/boxes/a/route?port=api", nil, nil)
	if got := ids(""); !slices.Equal(got, []int64{box.ID, tenant.ID, p3.ID}) {
		t.Errorf("after dropping api: %v", got)
	}
	d.must("DELETE", "/v1/boxes/a/route", nil, nil)
	if got := ids(""); !slices.Equal(got, []int64{box.ID, tenant.ID}) {
		t.Errorf("after unexpose: %v", got)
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
	if err != nil || len(list) == 0 || list[0].Route == nil || !slices.Equal(list[0].Route.Public, []string{"service-b.a.x.test"}) {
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

	local, public := d.token(api.NewToken{Box: "a"}), d.token(api.NewToken{Box: "a", Endpoints: []string{"public"}})
	if local.Login != "https://x.internal:8443/__cradle/login?to=web.a.x.internal&token="+local.Secret || !slices.Equal(local.Hosts, []string{"https://web.a.x.internal:8443"}) {
		t.Errorf("local token: %+v", local)
	}
	if public.Login != "https://y.test/__cradle/login?token="+public.Secret || !slices.Equal(public.Hosts, []string{"https://api.a.y.test", "https://web.a.y.test"}) {
		t.Errorf("public token: %+v", public)
	}

	list, err := d.boxes.(*boxes.Boxes).List("")
	if err != nil {
		t.Fatal(err)
	}
	if r := list[0].Route; r.URLs["web.a.x.internal"] != "https://web.a.x.internal:8443" || r.Endpoints["api.a.y.test"] != "public" || r.PortNames["api.a.y.test"] != "api" || r.Ports["api"] != 3000 {
		t.Errorf("ls: %+v", r)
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
// keeps its rules and tokens, but doesn't serve them.
func TestLostEndpoint(t *testing.T) {
	none := newDaemon(t)
	if none.call("PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}}, nil) == 200 || none.call("POST", "/v1/tokens", api.NewToken{Box: "a"}, nil) == 200 {
		t.Error("exposed a port, or made a token, for nothing")
	}
	if none.URL("/x") != "" || len(none.Sources(nil)) != 0 {
		t.Error("it has pages")
	}

	d := newDaemon(t, "local=https://x.test", "public=https://y.test")
	d.expose(api.Expose{Ports: map[string]int{"web": 80}, Endpoints: []string{"public"}})
	tok := d.token(api.NewToken{Box: "a", Endpoints: []string{"public"}})
	d.endpoints = d.endpoints[:1]
	var toks []api.Token
	if d.must("GET", "/v1/tokens", nil, &toks); len(toks) != 1 || toks[0].ID != tok.ID || toks[0].Login != "" || len(toks[0].Hosts) != 0 {
		t.Errorf("tokens %+v", toks)
	}
	if st, err := d.source("local").State(t.Context()); err != nil || len(st.Ports)+len(st.Tokens) != 0 {
		t.Errorf("local serves %+v, %v", st, err)
	}
	if len(d.rules("a")) != 1 {
		t.Error("the rule is gone")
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
	local, public := d.token(api.NewToken{Box: "a"}), d.token(api.NewToken{Box: "a", Endpoints: []string{"public"}})
	approver := d.token(api.NewToken{Tenant: "default", Approve: true})
	old := d.token(api.NewToken{Box: "a", Endpoints: []string{"public"}})
	d.must("POST", "/v1/tokens/"+itoa(old.ID)+"/expire", api.Expire{}, nil)

	hash := func(t api.Token) link.Token {
		return link.Token{Hash: auth.Hash(t.Secret), Scope: auth.Scope{Tenant: t.Tenant, Box: t.Box, Approve: t.Approve}}
	}
	web := link.Port{Tenant: "default", Box: "a", Name: "web", Number: 80}
	private := link.Port{Tenant: "default", Box: "a", Name: "private", Number: 1}
	for name, want := range map[string]link.State{
		"local":  {Ports: []link.Port{private}, Tokens: []link.Token{hash(local), hash(approver)}, Pages: true},
		"public": {Ports: []link.Port{web}, Tokens: []link.Token{hash(public)}},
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
	if _, err := d.source("local").Pages(t.Context(), nil); err == nil || d.URL("/x") != "" || d.call("POST", "/v1/tokens", api.NewToken{Tenant: "default", Approve: true}, nil) == 200 {
		t.Error("there are pages without --pages")
	}
}

// Only a live approver token, and only for its own tenant, makes an approver.
func TestApprover(t *testing.T) {
	d := newDaemon(t, "local=https://x.test")
	d.change(core.Change{AddTenants: []string{"acme"}})
	mine, hosts, old := d.token(api.NewToken{Tenant: "default", Approve: true}), d.token(api.NewToken{Tenant: "default"}), d.token(api.NewToken{Tenant: "default", Approve: true})
	d.must("POST", "/v1/tokens/"+itoa(old.ID)+"/expire", api.Expire{}, nil)

	src := d.Sources(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		by, err := d.Approver(r)
		fmt.Fprint(w, by, err)
	}))["local"]
	ask := func(secrets ...string) string {
		t.Helper()
		var who []auth.Identity
		for _, s := range secrets {
			who = append(who, auth.OfToken(auth.Hash(s)))
		}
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
	if got, want := ask(hosts.Secret, mine.Secret), "map[default:token #"+itoa(mine.ID)+"] <nil>"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got := ask(hosts.Secret, old.Secret, "nope"); got != "map[] <nil>" {
		t.Errorf("without an approver token: %q", got)
	}
}
