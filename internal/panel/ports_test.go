package panel

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/firewall"
	"github.com/makethisright/cradle/internal/core/objects"
)

type adminsWithEndpoints struct {
	admins
	eps []string
}

func (a adminsWithEndpoints) Endpoints() []string { return a.eps }

func postJSON(h http.Handler, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", Path+path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(w, req)
	return w
}

func TestBoxPorts(t *testing.T) {
	objs, bx, _ := testPanel(t, admins{"default"})
	mux := http.NewServeMux()
	who := adminsWithEndpoints{admins: admins{"default"}, eps: []string{"local", "public"}}
	New(objs, &firewall.Firewall{Objects: objs}, objs, bx, who, nil, nil).Routes(nil, mux)

	g := graphOf(t, mux, "default")
	if !slices.Equal(g.Endpoints, []string{"local", "public"}) {
		t.Fatalf("endpoints = %v", g.Endpoints)
	}

	// Expose a new port using default endpoint.
	if w := postJSON(mux, "/boxes/web/ports", `{"name":"metrics","port":9090}`); w.Code != http.StatusOK {
		t.Fatalf("expose: %d %s", w.Code, w.Body)
	}
	g = graphOf(t, mux, "default")
	edgeIdx := slices.IndexFunc(g.Edges, func(e *Edge) bool { return e.From == "endpoint:local" && e.To == "box:web" })
	if edgeIdx < 0 || !slices.ContainsFunc(g.Edges[edgeIdx].Names, func(n Name) bool { return n.Name == "metrics" && n.Port == 9090 }) {
		t.Fatalf("metrics port missing from graph: %+v", g.Edges)
	}

	// Unexpose the port.
	if w := postJSON(mux, "/boxes/web/ports/remove", `{"name":"metrics","endpoint":"local"}`); w.Code != http.StatusOK {
		t.Fatalf("unexpose: %d %s", w.Code, w.Body)
	}
	g = graphOf(t, mux, "default")
	edgeIdx = slices.IndexFunc(g.Edges, func(e *Edge) bool { return e.From == "endpoint:local" && e.To == "box:web" })
	if edgeIdx >= 0 && slices.ContainsFunc(g.Edges[edgeIdx].Names, func(n Name) bool { return n.Name == "metrics" }) {
		t.Fatalf("metrics port still in graph: %+v", g.Edges[edgeIdx].Names)
	}

	// Reject unknown endpoint and wrong tenant.
	if w := postJSON(mux, "/boxes/web/ports", `{"name":"x","port":80,"endpoint":"nope"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown endpoint: %d", w.Code)
	}
	if w := postJSON(mux, "/boxes/other.acme/ports", `{"name":"x","port":80}`); w.Code != http.StatusNotFound {
		t.Fatalf("wrong tenant: %d", w.Code)
	}
}

// A port has the same number, and is public or not, at all of its endpoints:
// cradle expose and exports rely on it.
func TestChangePort(t *testing.T) {
	objs, bx, _ := testPanel(t, admins{"default"})
	mux := http.NewServeMux()
	who := adminsWithEndpoints{admins: admins{"default"}, eps: []string{"local", "public"}}
	New(objs, &firewall.Firewall{Objects: objs}, objs, bx, who, nil, nil).Routes(nil, mux)

	// app is public at local, but not at gone.
	for _, body := range []string{
		`{"name":"app","port":81,"public":true}`,
		`{"name":"app","port":80}`,
		`{"name":"app","port":80,"endpoint":"public"}`,
	} {
		before := portRules(t, objs)
		if w := postJSON(mux, "/boxes/web/ports", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
		if after := portRules(t, objs); !slices.Equal(after, before) {
			t.Errorf("%s changed the rules to %v", body, after)
		}
	}

	if w := postJSON(mux, "/boxes/web/ports", `{"name":"app","port":81,"endpoint":"public","replace":true}`); w.Code != http.StatusOK {
		t.Fatalf("replace: %d %s", w.Code, w.Body)
	}
	want := []core.Rule{core.Expose("gone", "web", "app", 81, false), core.Expose("local", "web", "app", 81, false), core.Expose("public", "web", "app", 81, false)}
	if got := portRules(t, objs); !slices.Equal(got, want) {
		t.Errorf("rules %v, want %v", got, want)
	}

	// The same port at another endpoint changes nothing else.
	for _, ep := range []string{"local", "public", "public"} {
		if w := postJSON(mux, "/boxes/web/ports", `{"name":"api","port":3000,"public":true,"endpoint":"`+ep+`"}`); w.Code != http.StatusOK {
			t.Errorf("api at %s: %d %s", ep, w.Code, w.Body)
		}
	}
	want = append([]core.Rule{core.Expose("local", "web", "api", 3000, true), core.Expose("public", "web", "api", 3000, true)}, want...)
	if got := portRules(t, objs); !slices.Equal(got, want) {
		t.Errorf("rules %v, want %v", got, want)
	}
}

func portRules(t *testing.T, objs *objects.Objects) []core.Rule {
	t.Helper()
	st, err := objs.Load()
	if err != nil {
		t.Fatal(err)
	}
	return st.Exposed("web")
}
