package server

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/proxy"
)

func TestEndpointRegistryAndAPI(t *testing.T) {
	s := testServer(t)
	h := s.Handler()

	var eps []api.EndpointStatus
	mustCall(t, h, "GET", "/v1/endpoints", nil, &eps)
	if len(eps) != 1 || eps[0].Name != "local" || !eps[0].Active || eps[0].Domain != "x.test" {
		t.Fatalf("initial endpoints: %+v", eps)
	}

	// Cannot attach or detach local, or attach invalid names or duplicate hosts.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"PUT", "/v1/endpoints/local", api.EdgeAttach{Domain: "other.test"}},
		{"PUT", "/v1/endpoints/BAD_NAME", api.EdgeAttach{Domain: "west.test"}},
		{"DELETE", "/v1/endpoints/local", nil},
		{"PUT", "/v1/endpoints/perimeter", api.EdgeAttach{
			Domain: "perimeter.example.com",
			Hosts:  map[string]string{"a/web": "dup.perimeter.example.com", "b/web": "DUP.perimeter.example.com"},
		}},
	} {
		if code := call(t, h, tc.method, tc.path, tc.body, nil); code == 200 {
			t.Errorf("%s %s unexpectedly succeeded", tc.method, tc.path)
		}
	}

	mustCall(t, h, "PUT", "/v1/endpoints/perimeter", api.EdgeAttach{
		Domain: "perimeter.example.com", Hosts: map[string]string{"a/web": "web.a-f00d.perimeter.example.com"}, Sessions: 2,
	}, nil)
	if host, ok := s.EndpointHost("perimeter", "a", "web"); !ok || host != "web.a-f00d.perimeter.example.com" {
		t.Errorf("assigned host = %q %v", host, ok)
	}
	if host, ok := s.EndpointHost("perimeter", "a", "api"); !ok || host != "api.a.perimeter.example.com" {
		t.Errorf("preferred host = %q %v", host, ok)
	}

	mustCall(t, h, "DELETE", "/v1/endpoints/perimeter", nil, nil)
	if _, ok := s.EndpointHost("perimeter", "a", "web"); ok {
		t.Error("detached edge still returned host")
	}
	mustCall(t, h, "GET", "/v1/endpoints", nil, &eps)
	if len(eps) != 2 || eps[1].Name != "perimeter" || eps[1].Active {
		t.Fatalf("after detach: %+v", eps)
	}
}

func TestEdgeExposeUnexposeAndTokens(t *testing.T) {
	s := testServer(t)
	h := s.Handler()

	mustCall(t, h, "PUT", "/v1/endpoints/perimeter", api.EdgeAttach{
		Domain: "perimeter.test", Hosts: map[string]string{"a/web": "web.a-1234.perimeter.test"},
	}, nil)

	var e api.Exposed
	mustCall(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}}, &e)
	if len(e.Hosts) != 1 || e.Hosts["web.a.x.test"].Port != 80 {
		t.Fatalf("local exposed: %+v", e)
	}
	e = api.Exposed{}
	mustCall(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}, Edges: []string{"perimeter"}}, &e)
	if len(e.Hosts) != 1 || e.Hosts["web.a-1234.perimeter.test"].Endpoint != "perimeter" {
		t.Fatalf("perimeter-only exposed: %+v", e)
	}
	e = api.Exposed{}
	mustCall(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}, Edges: []string{"local", "perimeter"}}, &e)
	if len(e.Hosts) != 2 || e.Hosts["web.a.x.test"].Endpoint != "local" || e.Hosts["web.a-1234.perimeter.test"].Endpoint != "perimeter" {
		t.Fatalf("both exposed: %+v", e)
	}
	e = api.Exposed{}
	mustCall(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"api": 3000}, Edges: []string{"perimeter"}}, &e)
	if _, ok := e.Hosts["api.a.x.test"]; ok {
		t.Errorf("perimeter-only api leaked to local: %+v", e)
	}
	if e.Hosts["api.a.perimeter.test"].Port != 3000 || e.Hosts["api.a.perimeter.test"].Endpoint != "perimeter" {
		t.Errorf("perimeter-only api missing on perimeter: %+v", e)
	}

	var localTok, edgeTok api.Token
	mustCall(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a"}, &localTok)
	mustCall(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Edges: []string{"perimeter"}}, &edgeTok)
	if localTok.Login != "https://x.test/__cradle/login?to=web.a.x.test&token="+localTok.Secret || !slices.Equal(localTok.Hosts, []string{"https://web.a.x.test"}) {
		t.Errorf("local token: %+v", localTok)
	}
	if edgeTok.Login != "https://perimeter.test/__cradle/login?token="+edgeTok.Secret ||
		!slices.Equal(edgeTok.Hosts, []string{"https://api.a.perimeter.test", "https://web.a-1234.perimeter.test"}) {
		t.Errorf("edge token: %+v", edgeTok)
	}

	routes := exposed(t, s)
	info := boxInfoForEndpoints("a", s.Domain, s.activeEndpoints(), routes["a"])
	if info.Ports["web"].Host != "web.a-1234.perimeter.test" || !reflect.DeepEqual(info.Ports["web"].Hosts, []string{"web.a-1234.perimeter.test", "web.a.x.test"}) {
		t.Errorf("boxInfo web: %+v", info.Ports["web"])
	}
	if info.Ports["api"].Host != "api.a.perimeter.test" || info.Ports["api"].Hosts != nil {
		t.Errorf("boxInfo api: %+v", info.Ports["api"])
	}
	raw, _ := json.Marshal(info.Ports["api"])
	if string(raw) != `{"port":3000,"host":"api.a.perimeter.test","url":"https://api.a.perimeter.test/"}` {
		t.Errorf("single-endpoint api JSON = %s", raw)
	}

	mustCall(t, h, "DELETE", "/v1/boxes/a/route?port=web&edge=perimeter", nil, nil)
	routes = exposed(t, s)
	if !routes["a"].OnEdge("web", "local") || routes["a"].OnEdge("web", "perimeter") {
		t.Errorf("web edges after unexpose --edge perimeter: %+v", routes["a"].Edges)
	}
	mustCall(t, h, "DELETE", "/v1/boxes/a/route?port=api&edge=perimeter", nil, nil)
	routes = exposed(t, s)
	if _, ok := routes["a"].Ports["api"]; ok {
		t.Errorf("perimeter-only api still present: %+v", routes["a"])
	}

	mustCall(t, h, "DELETE", "/v1/endpoints/perimeter", nil, nil)
	var toks []api.Token
	mustCall(t, h, "GET", "/v1/tokens", nil, &toks)
	if len(toks) != 2 || toks[1].Login != "" || len(toks[1].Hosts) != 0 {
		t.Errorf("edge token after detach: %+v", toks)
	}
}

func TestEdgeValidationLoginAndPortNames(t *testing.T) {
	s := testServer(t)
	h := s.Handler()

	if call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"api": 3000}, Edges: []string{"BAD_EDGE"}}, nil) == 200 {
		t.Error("exposed on invalid edge")
	}
	if call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Edges: []string{"BAD_EDGE"}}, nil) == 200 {
		t.Error("created token for invalid edge")
	}

	mustCall(t, h, "PUT", "/v1/endpoints/west", api.EdgeAttach{Domain: "west.test", Hosts: map[string]string{"a/api": "custom.west.test"}}, nil)
	mustCall(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"api": 3000}, Edges: []string{"west"}}, nil)

	var boxes []api.Box
	mustCall(t, h, "GET", "/v1/boxes", nil, &boxes)
	var boxA *api.Box
	for i := range boxes {
		if boxes[i].Name == "a" {
			boxA = &boxes[i]
		}
	}
	if boxA == nil || boxA.Route == nil || boxA.Route.Ports["api"] != 3000 || boxA.Route.PortNames["custom.west.test"] != "api" {
		t.Fatalf("boxA route: %+v", boxA)
	}

	var tok api.Token
	mustCall(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Edges: []string{"local", "west"}}, &tok)
	wantLogin := "https://west.test/__cradle/login?to=custom.west.test&token=" + tok.Secret
	if tok.Login != wantLogin || !slices.Equal(tok.Hosts, []string{"https://custom.west.test"}) {
		t.Errorf("multi-edge token = %+v, want login %q", tok, wantLogin)
	}

	var inferred api.Exposed
	mustCall(t, h, "PUT", "/v1/boxes/a/route", api.Expose{}, &inferred)
	if len(inferred.Hosts) != 2 || inferred.Hosts["api.a.x.test"].Endpoint != "local" || inferred.Hosts["custom.west.test"].Endpoint != "west" {
		t.Errorf("inferred expose hosts = %+v", inferred.Hosts)
	}
}

func TestBoxInfoPreferredHost(t *testing.T) {
	route := proxy.Route{Ports: map[string]int{"web": 8000}, Edges: map[string][]string{"web": {"local", "perimeter"}}}
	for _, tc := range []struct {
		name, localDomain, edgeDomain, wantHost string
		wantHosts                               []string
	}{
		{"internal local + public edge", "cryo.internal", "perimeter.example.com", "web.a.perimeter.example.com",
			[]string{"web.a.perimeter.example.com", "web.a.cryo.internal"}},
		{"public local + internal edge", "home.example.com", "lab.internal", "web.a.home.example.com",
			[]string{"web.a.home.example.com", "web.a.lab.internal"}},
		{"both internal", "cryo.internal", "perimeter.internal", "web.a.perimeter.internal",
			[]string{"web.a.perimeter.internal", "web.a.cryo.internal"}},
	} {
		eps := []endpoint{
			{EndpointStatus: api.EndpointStatus{Name: proxy.LocalEdge, Domain: tc.localDomain, Active: true}},
			{EndpointStatus: api.EndpointStatus{Name: "perimeter", Domain: tc.edgeDomain, Active: true}},
		}
		got := boxInfoForEndpoints("a", tc.localDomain, eps, route).Ports["web"]
		if got.Host != tc.wantHost || !reflect.DeepEqual(got.Hosts, tc.wantHosts) {
			t.Errorf("%s: got %+v", tc.name, got)
		}
	}
}

// The local proxy's port is in its links, and not in those of an edge.
func TestHTTPSPort(t *testing.T) {
	s := testServer(t)
	s.HTTPSPort = 8443
	h := s.Handler()
	mustCall(t, h, "PUT", "/v1/endpoints/west", api.EdgeAttach{Domain: "west.test"}, nil)
	var e api.Exposed
	mustCall(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}, Edges: []string{"local", "west"}}, &e)
	if got := e.Hosts["web.a.x.test"].URL; got != "https://web.a.x.test:8443" {
		t.Errorf("local URL %q", got)
	}
	if got := e.Hosts["web.a.west.test"].URL; got != "https://web.a.west.test" {
		t.Errorf("edge URL %q", got)
	}
	var boxes []api.Box
	mustCall(t, h, "GET", "/v1/boxes", nil, &boxes)
	if want := map[string]string{"web.a.x.test": "https://web.a.x.test:8443", "web.a.west.test": "https://web.a.west.test"}; !maps.Equal(boxes[0].Route.URLs, want) {
		t.Errorf("URLs %v", boxes[0].Route.URLs)
	}
	var tok api.Token
	mustCall(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a"}, &tok)
	if want := "https://x.test:8443/__cradle/login?to=web.a.x.test&token=" + tok.Secret; tok.Login != want || !slices.Equal(tok.Hosts, []string{"https://web.a.x.test:8443"}) {
		t.Errorf("token %+v, want login %s", tok, want)
	}
}
