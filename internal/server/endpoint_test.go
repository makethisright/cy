package server

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/proxy"
)

func TestEndpointRegistryAndAPI(t *testing.T) {
	s := testServer(t)
	h := s.Handler()

	// Before attaching, only local is active.
	var eps []api.EndpointStatus
	if code := call(t, h, "GET", "/v1/endpoints", nil, &eps); code != 200 || len(eps) != 1 || eps[0].Name != "local" || !eps[0].Active || eps[0].Domain != "x.test" {
		t.Fatalf("initial endpoints: %d %+v", code, eps)
	}

	// Cannot attach or detach local, or attach invalid names or duplicate hosts.
	if code := call(t, h, "PUT", "/v1/endpoints/local", api.EdgeAttach{Domain: "other.test"}, nil); code == 200 {
		t.Error("attached local endpoint")
	}
	if code := call(t, h, "PUT", "/v1/endpoints/BAD_NAME", api.EdgeAttach{Domain: "west.test"}, nil); code == 200 {
		t.Error("attached invalid endpoint name")
	}
	if code := call(t, h, "DELETE", "/v1/endpoints/local", nil, nil); code == 200 {
		t.Error("detached local endpoint")
	}
	if code := call(t, h, "PUT", "/v1/endpoints/perimeter", api.EdgeAttach{
		Domain: "perimeter.example.com",
		Hosts:  map[string]string{"a/web": "dup.perimeter.example.com", "b/web": "DUP.perimeter.example.com"},
	}, nil); code == 200 {
		t.Error("attached duplicate hostnames")
	}

	// Attach named edge with a VPS-assigned fallback host for a/web.
	attach := api.EdgeAttach{
		Domain:   "perimeter.example.com",
		Hosts:    map[string]string{"a/web": "web.a-f00d.perimeter.example.com"},
		Sessions: 2,
	}
	if code := call(t, h, "PUT", "/v1/endpoints/perimeter", attach, nil); code != 200 {
		t.Fatalf("attach perimeter: %d", code)
	}
	if host, ok := s.EndpointHost("perimeter", "a", "web"); !ok || host != "web.a-f00d.perimeter.example.com" {
		t.Errorf("assigned host = %q %v", host, ok)
	}
	// Unassigned port falls back to preferred <port>.<box>.<edge-domain>.
	if host, ok := s.EndpointHost("perimeter", "a", "api"); !ok || host != "api.a.perimeter.example.com" {
		t.Errorf("preferred host = %q %v", host, ok)
	}

	// Detach marks it inactive and clears live hosts.
	if code := call(t, h, "DELETE", "/v1/endpoints/perimeter", nil, nil); code != 200 {
		t.Fatalf("detach perimeter: %d", code)
	}
	if _, ok := s.EndpointHost("perimeter", "a", "web"); ok {
		t.Error("detached edge still returned host")
	}
	if code := call(t, h, "GET", "/v1/endpoints", nil, &eps); code != 200 || len(eps) != 2 || eps[1].Name != "perimeter" || eps[1].Active {
		t.Fatalf("after detach: %d %+v", code, eps)
	}
}

func TestEdgeExposeUnexposeAndTokens(t *testing.T) {
	s := testServer(t)
	h := s.Handler()

	// Attach remote named edge.
	if code := call(t, h, "PUT", "/v1/endpoints/perimeter", api.EdgeAttach{
		Domain: "perimeter.test",
		Hosts:  map[string]string{"a/web": "web.a-1234.perimeter.test"},
	}, nil); code != 200 {
		t.Fatalf("attach: %d", code)
	}

	// 1. Expose web locally, then move to perimeter only, then expose on both local and perimeter.
	var e api.Exposed
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}}, &e); code != 200 {
		t.Fatalf("expose local: %d", code)
	}
	if len(e.Hosts) != 1 || e.Hosts["web.a.x.test"].Port != 80 {
		t.Fatalf("local exposed: %+v", e)
	}

	e = api.Exposed{}
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}, Edges: []string{"perimeter"}}, &e); code != 200 {
		t.Fatalf("expose perimeter only: %d", code)
	}
	if len(e.Hosts) != 1 || e.Hosts["web.a-1234.perimeter.test"].Endpoint != "perimeter" {
		t.Fatalf("perimeter-only exposed: %+v", e)
	}

	e = api.Exposed{}
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}, Edges: []string{"local", "perimeter"}}, &e); code != 200 {
		t.Fatalf("expose both: %d", code)
	}
	if len(e.Hosts) != 2 || e.Hosts["web.a.x.test"].Endpoint != "local" || e.Hosts["web.a-1234.perimeter.test"].Endpoint != "perimeter" {
		t.Fatalf("both exposed: %+v", e)
	}

	// 2. Expose api on perimeter only (default when --edge is given).
	e = api.Exposed{}
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"api": 3000}, Edges: []string{"perimeter"}}, &e); code != 200 {
		t.Fatalf("expose perimeter-only api: %d", code)
	}
	if _, ok := e.Hosts["api.a.x.test"]; ok {
		t.Errorf("perimeter-only api leaked to local: %+v", e)
	}
	if e.Hosts["api.a.perimeter.test"].Port != 3000 || e.Hosts["api.a.perimeter.test"].Endpoint != "perimeter" {
		t.Errorf("perimeter-only api missing on perimeter: %+v", e)
	}

	// 3. Create local token and perimeter token; verify login URLs and opened hosts.
	var localTok, edgeTok api.Token
	if code := call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a"}, &localTok); code != 200 {
		t.Fatalf("local token: %d", code)
	}
	if code := call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Edges: []string{"perimeter"}}, &edgeTok); code != 200 {
		t.Fatalf("edge token: %d", code)
	}
	if localTok.Login != "https://x.test/__cyac/login?to=web.a.x.test&token="+localTok.Secret || !slices.Equal(localTok.Hosts, []string{"https://web.a.x.test"}) {
		t.Errorf("local token: %+v", localTok)
	}
	if edgeTok.Login != "https://perimeter.test/__cyac/login?token="+edgeTok.Secret ||
		!slices.Equal(edgeTok.Hosts, []string{"https://api.a.perimeter.test", "https://web.a-1234.perimeter.test"}) {
		t.Errorf("edge token: %+v", edgeTok)
	}

	// 4. boxInfo prefers remote edge over local when both are non-.internal.
	routes, err := proxy.LoadRoutes(s.Routes)
	if err != nil {
		t.Fatal(err)
	}
	info := boxInfoForEndpoints("a", s.Domain, s.Endpoints().Active(), routes["a"])
	if info.Ports["web"].Host != "web.a-1234.perimeter.test" || !reflect.DeepEqual(info.Ports["web"].Hosts, []string{"web.a-1234.perimeter.test", "web.a.x.test"}) {
		t.Errorf("boxInfo web: %+v", info.Ports["web"])
	}
	if info.Ports["api"].Host != "api.a.perimeter.test" || info.Ports["api"].Hosts != nil {
		t.Errorf("boxInfo api: %+v", info.Ports["api"])
	}
	// Verify JSON serialization omits Hosts when single-endpoint.
	raw, _ := json.Marshal(info.Ports["api"])
	if string(raw) != `{"port":3000,"host":"api.a.perimeter.test","url":"https://api.a.perimeter.test/"}` {
		t.Errorf("single-endpoint api JSON = %s", raw)
	}

	// 5. Unexpose --edge perimeter web keeps local; unexpose --edge perimeter api removes api completely.
	if code := call(t, h, "DELETE", "/v1/boxes/a/route?port=web&edge=perimeter", nil, nil); code != 200 {
		t.Fatalf("unexpose perimeter web: %d", code)
	}
	routes, _ = proxy.LoadRoutes(s.Routes)
	if !routes["a"].OnEdge("web", "local") || routes["a"].OnEdge("web", "perimeter") {
		t.Errorf("web edges after unexpose --edge perimeter: %+v", routes["a"].Edges)
	}
	if code := call(t, h, "DELETE", "/v1/boxes/a/route?port=api&edge=perimeter", nil, nil); code != 200 {
		t.Fatalf("unexpose perimeter api: %d", code)
	}
	routes, _ = proxy.LoadRoutes(s.Routes)
	if _, ok := routes["a"].Ports["api"]; ok {
		t.Errorf("perimeter-only api still present after unexpose --edge perimeter: %+v", routes["a"])
	}

	// Detaching perimeter removes its hosts and login URL from perimeter token.
	if code := call(t, h, "DELETE", "/v1/endpoints/perimeter", nil, nil); code != 200 {
		t.Fatalf("detach: %d", code)
	}
	var toks []api.Token
	if code := call(t, h, "GET", "/v1/tokens", nil, &toks); code != 200 || len(toks) != 2 {
		t.Fatalf("list tokens: %d %+v", code, toks)
	}
	if toks[1].Login != "" || len(toks[1].Hosts) != 0 {
		t.Errorf("edge token after detach: %+v", toks[1])
	}
}

func TestEdgeValidationLoginAndPortNames(t *testing.T) {
	s := testServer(t)
	s.Leases = t.TempDir()
	h := s.Handler()

	// Invalid edge names are rejected on expose and token create.
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"api": 3000}, Edges: []string{"BAD_EDGE"}}, nil); code == 200 {
		t.Error("exposed on invalid edge")
	}
	if code := call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Edges: []string{"BAD_EDGE"}}, nil); code == 200 {
		t.Error("created token for invalid edge")
	}

	// Attach named edge with a custom hostname that doesn't start with the logical port name.
	if code := call(t, h, "PUT", "/v1/endpoints/west", api.EdgeAttach{
		Domain: "west.test",
		Hosts:  map[string]string{"a/api": "custom.west.test"},
	}, nil); code != 200 {
		t.Fatalf("attach: %d", code)
	}
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"api": 3000}, Edges: []string{"west"}}, nil); code != 200 {
		t.Fatalf("expose: %d", code)
	}

	// GET /v1/boxes preserves logical port names separately from assigned hostnames.
	var boxes []api.Box
	if code := call(t, h, "GET", "/v1/boxes", nil, &boxes); code != 200 {
		t.Fatalf("list boxes: %d", code)
	}
	var boxA *api.Box
	for i := range boxes {
		if boxes[i].Name == "a" {
			boxA = &boxes[i]
		}
	}
	if boxA == nil || boxA.Route == nil || boxA.Route.Ports["api"] != 3000 || boxA.Route.PortNames["custom.west.test"] != "api" {
		t.Fatalf("boxA route: %+v", boxA)
	}

	// A token covering both local and west whose only covered host is west-only
	// must build its login URL for west's domain, not local.
	var tok api.Token
	if code := call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Edges: []string{"local", "west"}}, &tok); code != 200 {
		t.Fatalf("create token: %d", code)
	}
	wantLogin := "https://west.test/__cyac/login?to=custom.west.test&token=" + tok.Secret
	if tok.Login != wantLogin || !slices.Equal(tok.Hosts, []string{"https://custom.west.test"}) {
		t.Errorf("multi-edge token = %+v, want login %q", tok, wantLogin)
	}

	// No-port, no-edge expose (`cyac expose a`) adds local while keeping west.
	var inferred api.Exposed
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{}, &inferred); code != 200 {
		t.Fatalf("expose inferred: %d", code)
	}
	if len(inferred.Hosts) != 2 || inferred.Hosts["api.a.x.test"].Endpoint != "local" || inferred.Hosts["custom.west.test"].Endpoint != "west" {
		t.Errorf("inferred expose hosts = %+v", inferred.Hosts)
	}
}

func TestBoxInfoPreferredHost(t *testing.T) {
	route := proxy.Route{
		Ports: map[string]int{"web": 8000},
		Edges: map[string][]string{"web": {"local", "perimeter"}},
	}

	// 1. Local is .internal, perimeter is public: prefer perimeter.
	reg := NewEndpointRegistry("cryo.internal")
	if err := reg.Attach("perimeter", api.EdgeAttach{Domain: "perimeter.example.com"}); err != nil {
		t.Fatal(err)
	}
	info := boxInfoForEndpoints("a", "cryo.internal", reg.Active(), route)
	if info.Ports["web"].Host != "web.a.perimeter.example.com" ||
		!reflect.DeepEqual(info.Ports["web"].Hosts, []string{"web.a.perimeter.example.com", "web.a.cryo.internal"}) {
		t.Errorf("internal local + public edge: %+v", info.Ports["web"])
	}

	// 2. Local is public, edge is .internal: prefer non-.internal local.
	reg2 := NewEndpointRegistry("home.example.com")
	if err := reg2.Attach("perimeter", api.EdgeAttach{Domain: "lab.internal"}); err != nil {
		t.Fatal(err)
	}
	info2 := boxInfoForEndpoints("a", "home.example.com", reg2.Active(), route)
	if info2.Ports["web"].Host != "web.a.home.example.com" ||
		!reflect.DeepEqual(info2.Ports["web"].Hosts, []string{"web.a.home.example.com", "web.a.lab.internal"}) {
		t.Errorf("public local + internal edge: %+v", info2.Ports["web"])
	}

	// 3. Both are .internal: prefer remote edge over local.
	reg3 := NewEndpointRegistry("cryo.internal")
	if err := reg3.Attach("perimeter", api.EdgeAttach{Domain: "perimeter.internal"}); err != nil {
		t.Fatal(err)
	}
	info3 := boxInfoForEndpoints("a", "cryo.internal", reg3.Active(), route)
	if info3.Ports["web"].Host != "web.a.perimeter.internal" {
		t.Errorf("both internal: %+v", info3.Ports["web"])
	}
}
