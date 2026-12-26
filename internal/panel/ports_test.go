package panel

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/makethisright/cradle/internal/core/firewall"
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
