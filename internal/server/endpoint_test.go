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

	// Cannot attach or detach local, or attach unsupported names or duplicate hosts.
	if code := call(t, h, "PUT", "/v1/endpoints/local", api.EdgeAttach{Domain: "other.test"}, nil); code == 200 {
		t.Error("attached local endpoint")
	}
	if code := call(t, h, "PUT", "/v1/endpoints/west", api.EdgeAttach{Domain: "west.test"}, nil); code == 200 {
		t.Error("attached unsupported endpoint name")
	}
	if code := call(t, h, "DELETE", "/v1/endpoints/local", nil, nil); code == 200 {
		t.Error("detached local endpoint")
	}
	if code := call(t, h, "PUT", "/v1/endpoints/edge", api.EdgeAttach{
		Domain: "edge.example.com",
		Hosts:  map[string]string{"a/web": "dup.edge.example.com", "b/web": "DUP.edge.example.com"},
	}, nil); code == 200 {
		t.Error("attached duplicate hostnames")
	}

	// Attach edge with a VPS-assigned fallback host for a/web.
	attach := api.EdgeAttach{
		Domain:   "edge.example.com",
		Hosts:    map[string]string{"a/web": "web.a-f00d.edge.example.com"},
		Sessions: 2,
	}
	if code := call(t, h, "PUT", "/v1/endpoints/edge", attach, nil); code != 200 {
		t.Fatalf("attach edge: %d", code)
	}
	if host, ok := s.EndpointHost("edge", "a", "web"); !ok || host != "web.a-f00d.edge.example.com" {
		t.Errorf("assigned host = %q %v", host, ok)
	}
	// Unassigned port falls back to preferred <port>.<box>.<edge-domain>.
	if host, ok := s.EndpointHost("edge", "a", "api"); !ok || host != "api.a.edge.example.com" {
		t.Errorf("preferred host = %q %v", host, ok)
	}

	// Detach marks it inactive and clears live hosts.
	if code := call(t, h, "DELETE", "/v1/endpoints/edge", nil, nil); code != 200 {
		t.Fatalf("detach edge: %d", code)
	}
	if _, ok := s.EndpointHost("edge", "a", "web"); ok {
		t.Error("detached edge still returned host")
	}
	if code := call(t, h, "GET", "/v1/endpoints", nil, &eps); code != 200 || len(eps) != 2 || eps[1].Active {
		t.Fatalf("after detach: %d %+v", code, eps)
	}
}

func TestEdgeExposeUnexposeAndTokens(t *testing.T) {
	s := testServer(t)
	h := s.Handler()

	// Attach remote edge.
	if code := call(t, h, "PUT", "/v1/endpoints/edge", api.EdgeAttach{
		Domain: "edge.test",
		Hosts:  map[string]string{"a/web": "web.a-1234.edge.test"},
	}, nil); code != 200 {
		t.Fatalf("attach: %d", code)
	}

	// 1. Expose web locally, then add edge (keeps local).
	var e api.Exposed
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}}, &e); code != 200 {
		t.Fatalf("expose local: %d", code)
	}
	if len(e.Hosts) != 1 || e.Hosts["web.a.x.test"].Port != 80 {
		t.Fatalf("local exposed: %+v", e)
	}

	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}, Edges: []string{"edge"}}, &e); code != 200 {
		t.Fatalf("expose +edge: %d", code)
	}
	if len(e.Hosts) != 2 || e.Hosts["web.a.x.test"].Endpoint != "local" || e.Hosts["web.a-1234.edge.test"].Endpoint != "edge" {
		t.Fatalf("both exposed: %+v", e)
	}

	// 2. Expose api as edge-only.
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"api": 3000}, Edges: []string{"edge"}, Only: true}, &e); code != 200 {
		t.Fatalf("expose edge-only: %d", code)
	}
	if _, ok := e.Hosts["api.a.x.test"]; ok {
		t.Errorf("edge-only api leaked to local: %+v", e)
	}
	if e.Hosts["api.a.edge.test"].Port != 3000 || e.Hosts["api.a.edge.test"].Endpoint != "edge" {
		t.Errorf("edge-only api missing on edge: %+v", e)
	}

	// 3. Create local token and edge token; verify login URLs and opened hosts.
	var localTok, edgeTok api.Token
	if code := call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a"}, &localTok); code != 200 {
		t.Fatalf("local token: %d", code)
	}
	if code := call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Edges: []string{"edge"}}, &edgeTok); code != 200 {
		t.Fatalf("edge token: %d", code)
	}
	if localTok.Login != "https://x.test/__cyac/login?to=web.a.x.test&token="+localTok.Secret || !slices.Equal(localTok.Hosts, []string{"https://web.a.x.test"}) {
		t.Errorf("local token: %+v", localTok)
	}
	if edgeTok.Login != "https://edge.test/__cyac/login?token="+edgeTok.Secret ||
		!slices.Equal(edgeTok.Hosts, []string{"https://api.a.edge.test", "https://web.a-1234.edge.test"}) {
		t.Errorf("edge token: %+v", edgeTok)
	}

	// 4. boxInfo reflects both endpoints for web and edge-only for api.
	routes, err := proxy.LoadRoutes(s.Routes)
	if err != nil {
		t.Fatal(err)
	}
	info := boxInfoForEndpoints("a", s.Domain, s.Endpoints().Active(), routes["a"])
	if info.Ports["web"].Host != "web.a.x.test" || !reflect.DeepEqual(info.Ports["web"].Hosts, []string{"web.a.x.test", "web.a-1234.edge.test"}) {
		t.Errorf("boxInfo web: %+v", info.Ports["web"])
	}
	if info.Ports["api"].Host != "api.a.edge.test" || info.Ports["api"].Hosts != nil {
		t.Errorf("boxInfo api: %+v", info.Ports["api"])
	}
	// Verify JSON serialization omits Hosts when single-endpoint.
	raw, _ := json.Marshal(info.Ports["api"])
	if string(raw) != `{"port":3000,"host":"api.a.edge.test","url":"https://api.a.edge.test/"}` {
		t.Errorf("single-endpoint api JSON = %s", raw)
	}

	// 5. Unexpose --edge web keeps local; unexpose --edge api removes api completely.
	if code := call(t, h, "DELETE", "/v1/boxes/a/route?port=web&edge=edge", nil, nil); code != 200 {
		t.Fatalf("unexpose edge web: %d", code)
	}
	routes, _ = proxy.LoadRoutes(s.Routes)
	if !routes["a"].OnEdge("web", "local") || routes["a"].OnEdge("web", "edge") {
		t.Errorf("web edges after unexpose --edge: %+v", routes["a"].Edges)
	}
	if code := call(t, h, "DELETE", "/v1/boxes/a/route?port=api&edge=edge", nil, nil); code != 200 {
		t.Fatalf("unexpose edge api: %d", code)
	}
	routes, _ = proxy.LoadRoutes(s.Routes)
	if _, ok := routes["a"].Ports["api"]; ok {
		t.Errorf("edge-only api still present after unexpose --edge: %+v", routes["a"])
	}

	// Detaching edge removes edge hosts and login URL from edge token.
	if code := call(t, h, "DELETE", "/v1/endpoints/edge", nil, nil); code != 200 {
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

	// Unsupported edge names are rejected on expose and token create.
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"api": 3000}, Edges: []string{"west"}}, nil); code == 200 {
		t.Error("exposed on unsupported edge")
	}
	if code := call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Edges: []string{"west"}}, nil); code == 200 {
		t.Error("created token for unsupported edge")
	}

	// Attach edge with a custom hostname that doesn't start with the logical port name.
	if code := call(t, h, "PUT", "/v1/endpoints/edge", api.EdgeAttach{
		Domain: "edge.test",
		Hosts:  map[string]string{"a/api": "custom.edge.test"},
	}, nil); code != 200 {
		t.Fatalf("attach: %d", code)
	}
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"api": 3000}, Edges: []string{"edge"}, Only: true}, nil); code != 200 {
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
	if boxA == nil || boxA.Route == nil || boxA.Route.Ports["api"] != 3000 || boxA.Route.PortNames["custom.edge.test"] != "api" {
		t.Fatalf("boxA route: %+v", boxA)
	}

	// A token covering both local and edge whose only covered host is edge-only
	// must build its login URL for the edge domain, not local.
	var tok api.Token
	if code := call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Edges: []string{"local", "edge"}}, &tok); code != 200 {
		t.Fatalf("create token: %d", code)
	}
	wantLogin := "https://edge.test/__cyac/login?to=custom.edge.test&token=" + tok.Secret
	if tok.Login != wantLogin || !slices.Equal(tok.Hosts, []string{"https://custom.edge.test"}) {
		t.Errorf("multi-edge token = %+v, want login %q", tok, wantLogin)
	}
}
